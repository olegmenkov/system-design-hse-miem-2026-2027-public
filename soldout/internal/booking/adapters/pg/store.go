// Package pg — PostgreSQL-хранилище booking: holds, orders, order_items.
package pg

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/nikolaysavelev/soldout/internal/booking/api"
	"github.com/nikolaysavelev/soldout/internal/booking/app"
	"github.com/nikolaysavelev/soldout/internal/booking/domain"
	"github.com/nikolaysavelev/soldout/internal/platform/db"
	"github.com/nikolaysavelev/soldout/internal/platform/outbox"
)

// Store — реализация app.Store поверх пула.
type Store struct {
	pool *db.Pool
	queries
}

// Option — настройка хранилища.
type Option func(*Store)

// WithOutbox задаёт писателя outbox (режим CDC или polling). По умолчанию — CDC: строка удаляется в той же транзакции.
func WithOutbox(w *outbox.Writer) Option { return func(s *Store) { s.outbox = w } }

// New создаёт хранилище.
func New(pool *db.Pool, opts ...Option) *Store {
	s := &Store{pool: pool, queries: queries{db: pool, outbox: outbox.NewWriter(outbox.Options{DeleteAfterInsert: true})}}
	for _, o := range opts {
		o(s)
	}
	return s
}

// InTx выполняет fn в транзакции.
func (s *Store) InTx(ctx context.Context, fn func(tx app.Tx) error) error {
	return db.WithTx(ctx, s.pool, func(tx pgx.Tx) error {
		return fn(&queries{db: tx, outbox: s.outbox})
	})
}

// queries — запросы, одинаковые для пула и транзакции.
type queries struct {
	db     db.DBTX
	outbox *outbox.Writer
}

// AppendOutbox — событие в outbox в текущей транзакции (platform/outbox).
func (q *queries) AppendOutbox(ctx context.Context, e api.OrderPaidEvent) error {
	return q.outbox.Append(ctx, q.db, e)
}

var _ app.Tx = (*queries)(nil)

// LockSeat — advisory-lock на (event, seat) до конца транзакции. Ключ: hashtext(event_id), seat_id.
func (q *queries) LockSeat(ctx context.Context, eventID uuid.UUID, seatID int64) error {
	_, err := q.db.Exec(ctx, "/* booking.lock_seat */ SELECT pg_advisory_xact_lock(hashtext($1::text), $2::int)", eventID, seatID)
	if err != nil {
		return fmt.Errorf("booking/pg: lock seat: %w", err)
	}
	return nil
}

// LockUser — блокировка пользователя на мероприятии до конца транзакции (HW1, FR-V3-8).
// Ключ bigint — другое пространство ключей, чем у блокировки места (int, int), поэтому они не пересекаются.
func (q *queries) LockUser(ctx context.Context, eventID, userID uuid.UUID) error {
	_, err := q.db.Exec(ctx, "/* booking.lock_user */ SELECT pg_advisory_xact_lock(hashtextextended($1::text || ':' || $2::text, 0))", eventID, userID)
	if err != nil {
		return fmt.Errorf("booking/pg: lock user: %w", err)
	}
	return nil
}

// CountUserHolds — активные и подтверждённые hold пользователя на мероприятие (лимит FR-7).
func (q *queries) CountUserHolds(ctx context.Context, eventID, userID uuid.UUID) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, `/* booking.count_user_holds */
		SELECT count(*) FROM holds WHERE event_id = $1 AND user_id = $2 AND status IN ('active', 'confirmed')`,
		eventID, userID).Scan(&n)
	if err != nil {
		return 0, fmt.Errorf("booking/pg: count user holds: %w", err)
	}
	return n, nil
}

// SeatSold — есть ли подтверждённый hold на место (с шага A — по индексу holds_taken_uidx).
func (q *queries) SeatSold(ctx context.Context, eventID uuid.UUID, seatID int64) (bool, error) {
	var sold bool
	err := q.db.QueryRow(ctx, `/* booking.seat_sold */
		SELECT EXISTS (SELECT 1 FROM holds WHERE event_id = $1 AND seat_id = $2 AND status = 'confirmed')`,
		eventID, seatID).Scan(&sold)
	if err != nil {
		return false, fmt.Errorf("booking/pg: seat sold: %w", err)
	}
	return sold, nil
}

// InsertHold — новый hold; место уже занято (уникальные индексы, I1) → ErrSeatHeld.
// ON CONFLICT DO NOTHING (HW1, оптимизация 3): при конфликте транзакция не обрывается, в ней можно продолжить.
func (q *queries) InsertHold(ctx context.Context, h domain.Hold) error {
	tag, err := q.db.Exec(ctx, `/* booking.insert_hold */
		INSERT INTO holds (id, event_id, seat_id, user_id, status, expires_at, created_at, group_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		ON CONFLICT DO NOTHING`,
		h.ID, h.EventID, h.SeatID, h.UserID, h.Status, h.ExpiresAt, h.CreatedAt, h.GroupID)
	if err != nil {
		return fmt.Errorf("booking/pg: insert hold: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return api.ErrSeatHeld
	}
	return nil
}

const holdCols = "id, event_id, seat_id, user_id, status, expires_at, created_at, group_id"

func scanHold(row pgx.Row) (domain.Hold, error) {
	var h domain.Hold
	err := row.Scan(&h.ID, &h.EventID, &h.SeatID, &h.UserID, &h.Status, &h.ExpiresAt, &h.CreatedAt, &h.GroupID)
	return h, err
}

// scanHolds — все строки запроса hold'ов.
func scanHolds(rows pgx.Rows) ([]domain.Hold, error) {
	defer rows.Close()
	var out []domain.Hold
	for rows.Next() {
		h, err := scanHold(rows)
		if err != nil {
			return nil, fmt.Errorf("booking/pg: scan hold: %w", err)
		}
		out = append(out, h)
	}
	return out, rows.Err()
}

// GetHoldsForUpdate — hold'ы по id с блокировкой строк (в порядке id, чтобы избежать deadlock).
func (q *queries) GetHoldsForUpdate(ctx context.Context, ids []uuid.UUID) ([]domain.Hold, error) {
	rows, err := q.db.Query(ctx, "/* booking.holds_for_update */ SELECT "+holdCols+" FROM holds WHERE id = ANY($1) ORDER BY id FOR UPDATE", ids)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: holds for update: %w", err)
	}
	return scanHolds(rows)
}

// UpdateHold — смена статуса.
func (q *queries) UpdateHold(ctx context.Context, h domain.Hold) error {
	tag, err := q.db.Exec(ctx, "/* booking.update_hold */ UPDATE holds SET status = $2, expires_at = $3 WHERE id = $1", h.ID, h.Status, h.ExpiresAt)
	if err != nil {
		return fmt.Errorf("booking/pg: update hold: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return api.ErrHoldNotFound
	}
	return nil
}

// HoldsInOpenOrders — входит ли хоть один hold в pending/paid заказ.
func (q *queries) HoldsInOpenOrders(ctx context.Context, ids []uuid.UUID) (bool, error) {
	var busy bool
	err := q.db.QueryRow(ctx, `/* booking.holds_in_open_orders */
		SELECT EXISTS (
			SELECT 1 FROM order_items oi JOIN orders o ON o.id = oi.order_id
			WHERE oi.hold_id = ANY($1) AND o.status IN ('pending', 'paid'))`, ids).Scan(&busy)
	if err != nil {
		return false, fmt.Errorf("booking/pg: holds in open orders: %w", err)
	}
	return busy, nil
}

// InsertOrder — заказ и позиции; дубль idempotency_key → ErrIdempotencyConflict.
func (q *queries) InsertOrder(ctx context.Context, o domain.Order) error {
	_, err := q.db.Exec(ctx, `/* booking.insert_order */
		INSERT INTO orders (id, event_id, user_id, status, amount, idempotency_key, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5::numeric, $6, $7, $8)`,
		o.ID, o.EventID, o.UserID, o.Status, o.AmountString(), o.IdempotencyKey, o.CreatedAt, o.UpdatedAt)
	if db.IsUniqueViolation(err, "orders_idempotency_key_key") {
		return api.ErrIdempotencyConflict
	}
	if err != nil {
		return fmt.Errorf("booking/pg: insert order: %w", err)
	}
	for _, hid := range o.HoldIDs {
		if _, err := q.db.Exec(ctx, "/* booking.insert_order_item */ INSERT INTO order_items (order_id, hold_id) VALUES ($1, $2)", o.ID, hid); err != nil {
			return fmt.Errorf("booking/pg: insert order item: %w", err)
		}
	}
	return nil
}

const orderSelect = `SELECT o.id, o.event_id, o.user_id, o.status, o.amount::text, o.idempotency_key, o.created_at, o.updated_at,
		coalesce(array_agg(oi.hold_id ORDER BY h.id) FILTER (WHERE oi.hold_id IS NOT NULL), '{}'),
		coalesce(array_agg(h.seat_id ORDER BY h.id) FILTER (WHERE h.seat_id IS NOT NULL), '{}')
	FROM orders o
	LEFT JOIN order_items oi ON oi.order_id = o.id
	LEFT JOIN holds h ON h.id = oi.hold_id`

func scanOrder(row pgx.Row) (domain.Order, error) {
	var o domain.Order
	var amount string
	err := row.Scan(&o.ID, &o.EventID, &o.UserID, &o.Status, &amount, &o.IdempotencyKey, &o.CreatedAt, &o.UpdatedAt, &o.HoldIDs, &o.SeatIDs)
	if err != nil {
		return o, err
	}
	o.AmountMinor, err = parseMinor(amount)
	return o, err
}

func parseMinor(amount string) (int64, error) {
	whole, frac, _ := strings.Cut(amount, ".")
	frac = (frac + "00")[:2]
	n, err := strconv.ParseInt(whole+frac, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("booking/pg: amount %q: %w", amount, err)
	}
	return n, nil
}

func (q *queries) getOrder(ctx context.Context, name, where, lock string, arg any) (domain.Order, error) {
	sql := fmt.Sprintf("/* %s */ %s WHERE %s GROUP BY o.id %s", name, orderSelect, where, lock)
	o, err := scanOrder(q.db.QueryRow(ctx, sql, arg))
	if errors.Is(err, pgx.ErrNoRows) {
		return o, api.ErrOrderNotFound
	}
	if err != nil {
		return o, fmt.Errorf("booking/pg: get order: %w", err)
	}
	return o, nil
}

// GetOrderForUpdate — заказ с блокировкой строки (FOR UPDATE OF o).
func (q *queries) GetOrderForUpdate(ctx context.Context, id uuid.UUID) (domain.Order, error) {
	// FOR UPDATE несовместим с GROUP BY, поэтому блокируем отдельным запросом.
	if _, err := q.db.Exec(ctx, "/* booking.lock_order */ SELECT id FROM orders WHERE id = $1 FOR UPDATE", id); err != nil {
		return domain.Order{}, fmt.Errorf("booking/pg: lock order: %w", err)
	}
	return q.getOrder(ctx, "booking.get_order_locked", "o.id = $1", "", id)
}

// UpdateOrder — смена статуса.
func (q *queries) UpdateOrder(ctx context.Context, o domain.Order) error {
	tag, err := q.db.Exec(ctx, "/* booking.update_order */ UPDATE orders SET status = $2, updated_at = $3 WHERE id = $1", o.ID, o.Status, o.UpdatedAt)
	if err != nil {
		return fmt.Errorf("booking/pg: update order: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return api.ErrOrderNotFound
	}
	return nil
}

// GetHold — чтение без блокировки.
func (q *queries) GetHold(ctx context.Context, id uuid.UUID) (domain.Hold, error) {
	h, err := scanHold(q.db.QueryRow(ctx, "/* booking.get_hold */ SELECT "+holdCols+" FROM holds WHERE id = $1", id))
	if errors.Is(err, pgx.ErrNoRows) {
		return h, api.ErrHoldNotFound
	}
	if err != nil {
		return h, fmt.Errorf("booking/pg: get hold: %w", err)
	}
	return h, nil
}

// GetOrder — чтение без блокировки.
func (q *queries) GetOrder(ctx context.Context, id uuid.UUID) (domain.Order, error) {
	return q.getOrder(ctx, "booking.get_order", "o.id = $1", "", id)
}

// FindOrderByIdempotencyKey — заказ по ключу идемпотентности.
func (q *queries) FindOrderByIdempotencyKey(ctx context.Context, key string) (domain.Order, error) {
	return q.getOrder(ctx, "booking.get_order_by_key", "o.idempotency_key = $1", "", key)
}

// ListUserOrders — заказы пользователя (новые первыми).
func (q *queries) ListUserOrders(ctx context.Context, userID uuid.UUID) ([]domain.Order, error) {
	rows, err := q.db.Query(ctx, "/* booking.list_user_orders */ "+orderSelect+" WHERE o.user_id = $1 GROUP BY o.id ORDER BY o.created_at DESC", userID)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: list user orders: %w", err)
	}
	defer rows.Close()
	var out []domain.Order
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, fmt.Errorf("booking/pg: scan order: %w", err)
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// SeatStates — held/sold по мероприятию. Индекса по (event_id, status) нет намеренно (ADR-001).
func (q *queries) SeatStates(ctx context.Context, eventID uuid.UUID) (map[int64]api.SeatState, error) {
	rows, err := q.db.Query(ctx, `/* booking.seat_states */
		SELECT seat_id, status FROM holds WHERE event_id = $1 AND status IN ('active', 'confirmed')`, eventID)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: seat states: %w", err)
	}
	defer rows.Close()
	out := map[int64]api.SeatState{}
	for rows.Next() {
		var seatID int64
		var status api.HoldStatus
		if err := rows.Scan(&seatID, &status); err != nil {
			return nil, fmt.Errorf("booking/pg: scan seat state: %w", err)
		}
		if status == api.HoldConfirmed {
			out[seatID] = api.SeatStateSold
		} else if _, sold := out[seatID]; !sold {
			out[seatID] = api.SeatStateHeld
		}
	}
	return out, rows.Err()
}

// SoldCount — подтверждённые hold мероприятия.
func (q *queries) SoldCount(ctx context.Context, eventID uuid.UUID) (int, error) {
	var n int
	if err := q.db.QueryRow(ctx, "/* booking.sold_count */ SELECT count(*) FROM holds WHERE event_id = $1 AND status = 'confirmed'", eventID).Scan(&n); err != nil {
		return 0, fmt.Errorf("booking/pg: sold count: %w", err)
	}
	return n, nil
}

// ExpireHoldsBatch — до limit просроченных active hold → released одним UPDATE; конкурентные
// транзакции (pay, release) не блокируются: строки берутся FOR UPDATE SKIP LOCKED.
// Hold'ы групп (V3) не берёт: SKIP LOCKED и LIMIT могли бы разрезать группу.
func (q *queries) ExpireHoldsBatch(ctx context.Context, now time.Time, limit int) ([]app.ReleasedHold, error) {
	rows, err := q.db.Query(ctx, `/* booking.expire_holds_batch */
		WITH batch AS (
			SELECT id FROM holds WHERE status = 'active' AND expires_at <= $1 AND group_id IS NULL
			ORDER BY expires_at LIMIT $2 FOR UPDATE SKIP LOCKED)
		UPDATE holds h SET status = 'released' FROM batch WHERE h.id = batch.id
		RETURNING h.id, h.event_id, h.seat_id`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: expire holds: %w", err)
	}
	return scanReleased(rows)
}

// ExpireGroupsBatch — HW1 (V3): до limit просроченных групп снимаются целиком (I9). Строки блокируются
// по возрастанию id, как у заказа и оплаты, — без взаимоблокировок. Группу, которую успели оплатить, не трогает.
func (q *queries) ExpireGroupsBatch(ctx context.Context, now time.Time, limit int) ([]app.ReleasedHold, error) {
	rows, err := q.db.Query(ctx, `/* booking.expire_groups_batch */
		WITH expired AS (
			SELECT DISTINCT group_id FROM holds
			WHERE status = 'active' AND expires_at <= $1 AND group_id IS NOT NULL
			LIMIT $2),
		locked AS (
			SELECT h.id FROM holds h JOIN expired e ON e.group_id = h.group_id
			WHERE h.status = 'active'
			ORDER BY h.id FOR UPDATE OF h)
		UPDATE holds h SET status = 'released' FROM locked WHERE h.id = locked.id
		RETURNING h.id, h.event_id, h.seat_id`, now, limit)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: expire groups: %w", err)
	}
	return scanReleased(rows)
}

func scanReleased(rows pgx.Rows) ([]app.ReleasedHold, error) {
	defer rows.Close()
	var out []app.ReleasedHold
	for rows.Next() {
		var r app.ReleasedHold
		if err := rows.Scan(&r.ID, &r.EventID, &r.SeatID); err != nil {
			return nil, fmt.Errorf("booking/pg: scan released: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// ExpireOrders — pending заказы, у которых хотя бы один hold released → expired.
func (q *queries) ExpireOrders(ctx context.Context, now time.Time) (int64, error) {
	tag, err := q.db.Exec(ctx, `/* booking.expire_orders */
		UPDATE orders SET status = 'expired', updated_at = $1
		WHERE status = 'pending' AND EXISTS (
			SELECT 1 FROM order_items oi JOIN holds h ON h.id = oi.hold_id
			WHERE oi.order_id = orders.id AND h.status = 'released')`, now)
	if err != nil {
		return 0, fmt.Errorf("booking/pg: expire orders: %w", err)
	}
	return tag.RowsAffected(), nil
}

// CountActiveHolds — для gauge holds_active.
func (q *queries) CountActiveHolds(ctx context.Context) (int64, error) {
	var n int64
	if err := q.db.QueryRow(ctx, "/* booking.count_active_holds */ SELECT count(*) FROM holds WHERE status = 'active'").Scan(&n); err != nil {
		return 0, fmt.Errorf("booking/pg: count active holds: %w", err)
	}
	return n, nil
}

// ---------- HW1, V3: группы мест рядом ----------

// TakenSeats — какие из мест заняты (active или confirmed hold).
func (q *queries) TakenSeats(ctx context.Context, eventID uuid.UUID, seatIDs []int64) (map[int64]bool, error) {
	rows, err := q.db.Query(ctx, `/* booking.taken_seats */
		SELECT seat_id FROM holds WHERE event_id = $1 AND seat_id = ANY($2) AND status IN ('active', 'confirmed')`,
		eventID, seatIDs)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: taken seats: %w", err)
	}
	defer rows.Close()
	taken := map[int64]bool{}
	for rows.Next() {
		var seatID int64
		if err := rows.Scan(&seatID); err != nil {
			return nil, fmt.Errorf("booking/pg: scan taken seat: %w", err)
		}
		taken[seatID] = true
	}
	return taken, rows.Err()
}

// InsertGroup — новая группа; дубль Idempotency-Key → ErrIdempotencyConflict.
func (q *queries) InsertGroup(ctx context.Context, g domain.Group) error {
	_, err := q.db.Exec(ctx, `/* booking.insert_group */
		INSERT INTO hold_groups (id, event_id, sector_id, user_id, n, row_no, seat_from, seat_to, idempotency_key, created_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)`,
		g.ID, g.EventID, g.SectorID, g.UserID, g.N, g.RowNo, g.SeatFrom, g.SeatTo, g.IdempotencyKey, g.CreatedAt)
	if db.IsUniqueViolation(err, "hold_groups_idempotency_key_key") {
		return api.ErrIdempotencyConflict
	}
	if err != nil {
		return fmt.Errorf("booking/pg: insert group: %w", err)
	}
	return nil
}

// getGroup — группа по условию where и её hold'ы по возрастанию места.
func (q *queries) getGroup(ctx context.Context, where string, arg any) (domain.Group, []domain.Hold, error) {
	var g domain.Group
	err := q.db.QueryRow(ctx, `/* booking.get_group */
		SELECT id, event_id, sector_id, user_id, n, row_no, seat_from, seat_to, idempotency_key, created_at
		FROM hold_groups WHERE `+where, arg).Scan(
		&g.ID, &g.EventID, &g.SectorID, &g.UserID, &g.N, &g.RowNo, &g.SeatFrom, &g.SeatTo, &g.IdempotencyKey, &g.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, nil, api.ErrGroupNotFound
	}
	if err != nil {
		return g, nil, fmt.Errorf("booking/pg: get group: %w", err)
	}
	rows, err := q.db.Query(ctx, "/* booking.group_holds */ SELECT "+holdCols+" FROM holds WHERE group_id = $1 ORDER BY seat_id", g.ID)
	if err != nil {
		return g, nil, fmt.Errorf("booking/pg: group holds: %w", err)
	}
	holds, err := scanHolds(rows)
	return g, holds, err
}

// GetGroup — группа по id.
func (q *queries) GetGroup(ctx context.Context, id uuid.UUID) (domain.Group, []domain.Hold, error) {
	return q.getGroup(ctx, "id = $1", id)
}

// FindGroupByKey — группа по Idempotency-Key.
func (q *queries) FindGroupByKey(ctx context.Context, key string) (domain.Group, []domain.Hold, error) {
	return q.getGroup(ctx, "idempotency_key = $1", key)
}

// GetGroupHoldsForUpdate — hold'ы группы с блокировкой строк в порядке id.
func (q *queries) GetGroupHoldsForUpdate(ctx context.Context, groupID uuid.UUID) ([]domain.Hold, error) {
	rows, err := q.db.Query(ctx, "/* booking.group_holds_for_update */ SELECT "+holdCols+" FROM holds WHERE group_id = $1 ORDER BY id FOR UPDATE", groupID)
	if err != nil {
		return nil, fmt.Errorf("booking/pg: group holds for update: %w", err)
	}
	return scanHolds(rows)
}

// GroupSize — сколько мест в группе.
func (q *queries) GroupSize(ctx context.Context, groupID uuid.UUID) (int, error) {
	var n int
	err := q.db.QueryRow(ctx, "/* booking.group_size */ SELECT n FROM hold_groups WHERE id = $1", groupID).Scan(&n)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, api.ErrGroupNotFound
	}
	if err != nil {
		return 0, fmt.Errorf("booking/pg: group size: %w", err)
	}
	return n, nil
}
