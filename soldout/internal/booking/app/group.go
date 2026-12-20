package app

// Групповой hold (HW1, вариация V3 «Друзья рядом», ADR-101): N мест подряд в одном ряду, всё или ничего.

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"github.com/nikolaysavelev/soldout/internal/booking/api"
	"github.com/nikolaysavelev/soldout/internal/booking/domain"
	catalogapi "github.com/nikolaysavelev/soldout/internal/catalog/api"
	"github.com/nikolaysavelev/soldout/internal/platform/otel"
	queueapi "github.com/nikolaysavelev/soldout/internal/queue/api"
)

// groupAttempts — сколько раз ищем отрезок заново, если его заняли конкуренты (K в ADR-101).
const groupAttempts = 3

// CreateGroupHold — POST /v1/hold-groups. bool: true — группа создана, false — повтор с тем же ключом.
func (s *Service) CreateGroupHold(ctx context.Context, in api.CreateGroupInput) (_ api.Group, _ bool, err error) {
	ctx, span := otel.Start(ctx, "booking.CreateGroupHold",
		otel.Int("n", in.N), otel.Int("row", in.Row), otel.String("sector", in.SectorID.String()))
	defer otel.End(span, &err)

	g, created, err := s.createGroupHold(ctx, in)
	outcome := groupOutcome(created, err)
	otel.SetAttributes(ctx, otel.String("outcome", outcome))
	s.opts.OnGroupHold(outcome)
	return g, created, err
}

// groupOutcome — исход запроса для метрики booking_group_hold_total и трейса.
func groupOutcome(created bool, err error) string {
	switch {
	case err == nil && created:
		return "created"
	case err == nil:
		return "repeat"
	case errors.Is(err, api.ErrNoAdjacentSeats):
		return "no_adjacent"
	case errors.Is(err, api.ErrSeatsContended):
		return "contended"
	default:
		return "error"
	}
}

func (s *Service) createGroupHold(ctx context.Context, in api.CreateGroupInput) (api.Group, bool, error) {
	if err := domain.ValidateGroupInput(in); err != nil {
		return api.Group{}, false, err
	}

	// FR-V3-5: повтор с тем же ключом возвращает ту же группу. Одновременный дубль получит
	// idempotency_conflict: вторую группу с тем же ключом не даст вставить уникальный индекс.
	g, holds, err := s.store.FindGroupByKey(ctx, in.IdempotencyKey)
	if err == nil {
		if !g.SameRequest(in) {
			return api.Group{}, false, api.ErrIdempotencyConflict
		}
		return domain.GroupToAPI(g, holds), false, nil
	}
	if !errors.Is(err, api.ErrGroupNotFound) {
		return api.Group{}, false, err
	}

	layout, err := s.checkGroupRequest(ctx, in)
	if err != nil {
		return api.Group{}, false, err
	}

	for attempt := 1; attempt <= groupAttempts; attempt++ {
		otel.SetAttributes(ctx, otel.Int("attempts", attempt))
		err = s.store.InTx(ctx, func(tx Tx) error {
			var err error
			g, holds, err = s.holdGroupTx(ctx, tx, in, layout, attempt)
			return err
		})
		if errors.Is(err, api.ErrSeatHeld) {
			continue // место успели занять: транзакция откатилась целиком, ищем заново
		}
		if err != nil {
			return api.Group{}, false, err
		}
		for _, h := range holds {
			s.publishSeat(ctx, h.EventID, h.SeatID, api.SeatStateHeld, h.ID)
		}
		return domain.GroupToAPI(g, holds), true, nil
	}
	return api.Group{}, false, api.ErrSeatsContended
}

// checkGroupRequest — продажи открыты, сектор на площадке мероприятия и с нумерованными местами, токен очереди действует.
func (s *Service) checkGroupRequest(ctx context.Context, in api.CreateGroupInput) (catalogapi.SectorLayout, error) {
	ev, err := s.catalog.GetEvent(ctx, in.EventID)
	if err != nil {
		return catalogapi.SectorLayout{}, err
	}
	if ev.SalesState != catalogapi.SalesOpen {
		return catalogapi.SectorLayout{}, fmt.Errorf("%w: состояние %s", api.ErrSalesClosed, ev.SalesState)
	}
	layout, err := s.catalog.SectorLayout(ctx, in.SectorID)
	if err != nil {
		return catalogapi.SectorLayout{}, err
	}
	if layout.VenueID != ev.VenueID {
		return catalogapi.SectorLayout{}, api.ErrSeatNotInEvent
	}
	if layout.Kind != catalogapi.SectorSeated {
		return catalogapi.SectorLayout{}, api.ErrSectorNotSeated
	}
	if err := s.queue.Validate(ctx, in.AdmissionToken, in.EventID, in.UserID); err != nil {
		if errors.Is(err, queueapi.ErrAdmissionInvalid) {
			return catalogapi.SectorLayout{}, fmt.Errorf("%w: %v", api.ErrAdmissionRequired, err)
		}
		return catalogapi.SectorLayout{}, err
	}
	return layout, nil
}

// holdGroupTx — одна попытка в одной транзакции:
//  1. блокировка пользователя — лимит 4 не обойти параллельными запросами (FR-V3-8);
//  2. занятость сектора читается в этой же транзакции (оптимизация 1) — данные свежие;
//  3. вставка группы и её мест по возрастанию номера. Если место уже занято, уникальный индекс
//     holds_taken_uidx (I1) не даст вставить строку, InsertHold вернёт ErrSeatHeld и транзакция
//     откатится целиком — частичной группы не бывает (I9).
func (s *Service) holdGroupTx(ctx context.Context, tx Tx, in api.CreateGroupInput, layout catalogapi.SectorLayout, attempt int) (domain.Group, []domain.Hold, error) {
	if err := tx.LockUser(ctx, in.EventID, in.UserID); err != nil {
		return domain.Group{}, nil, err
	}
	current, err := tx.CountUserHolds(ctx, in.EventID, in.UserID)
	if err != nil {
		return domain.Group{}, nil, err
	}
	if !domain.CanHoldSeats(current, in.N) {
		return domain.Group{}, nil, fmt.Errorf("%w: уже %d, в группе %d", api.ErrHoldLimit, current, in.N)
	}
	taken, err := tx.TakenSeats(ctx, in.EventID, seatIDs(layout.Seats))
	if err != nil {
		return domain.Group{}, nil, err
	}
	segments := domain.FindSegments(layout.Seats, taken, in.N, in.Row)
	if len(segments) == 0 {
		return domain.Group{}, nil, api.ErrNoAdjacentSeats
	}
	group, holds := domain.NewGroup(in, domain.PickSegment(segments, attempt), s.now(), s.opts.HoldTTL)
	if err := tx.InsertGroup(ctx, group); err != nil {
		return domain.Group{}, nil, err
	}
	for _, h := range holds {
		if err := tx.InsertHold(ctx, h); err != nil {
			return domain.Group{}, nil, err
		}
	}
	return group, holds, nil
}

func seatIDs(seats []catalogapi.Seat) []int64 {
	var ids []int64
	for _, seat := range seats {
		ids = append(ids, seat.ID)
	}
	return ids
}

// GetGroup — GET /v1/hold-groups/{id}.
func (s *Service) GetGroup(ctx context.Context, groupID uuid.UUID) (api.Group, error) {
	g, holds, err := s.store.GetGroup(ctx, groupID)
	if err != nil {
		return api.Group{}, err
	}
	return domain.GroupToAPI(g, holds), nil
}

// ReleaseGroup — DELETE /v1/hold-groups/{id}: все места группы снимаются одной транзакцией.
func (s *Service) ReleaseGroup(ctx context.Context, groupID uuid.UUID) error {
	var released []domain.Hold
	err := s.store.InTx(ctx, func(tx Tx) error {
		holds, err := tx.GetGroupHoldsForUpdate(ctx, groupID)
		if err != nil {
			return err
		}
		if len(holds) == 0 {
			return api.ErrGroupNotFound
		}
		for i := range holds {
			if err := holds[i].Release(); err != nil {
				return err // группа уже снята или оплачена
			}
			if err := tx.UpdateHold(ctx, holds[i]); err != nil {
				return err
			}
		}
		released = holds
		return nil
	})
	if err != nil {
		return err
	}
	for _, h := range released {
		s.publishSeat(ctx, h.EventID, h.SeatID, api.SeatStateFree, h.ID)
	}
	return nil
}

// checkWholeGroups — если в заказе есть место группы, в нём должны быть все её места (I9).
func checkWholeGroups(ctx context.Context, tx Tx, holds []domain.Hold) error {
	for groupID, inOrder := range domain.CountByGroup(holds) {
		size, err := tx.GroupSize(ctx, groupID)
		if err != nil {
			return err
		}
		if inOrder != size {
			return fmt.Errorf("%w: из группы %s в заказе %d мест из %d", api.ErrGroupPartial, groupID, inOrder, size)
		}
	}
	return nil
}
