package domain

import (
	"fmt"
	"math/rand/v2"
	"sort"
	"time"

	"github.com/google/uuid"

	"github.com/nikolaysavelev/soldout/internal/booking/api"
	catalogapi "github.com/nikolaysavelev/soldout/internal/catalog/api"
)

// Group — группа мест рядом (HW1, V3): N hold одного пользователя подряд в одном ряду.
// Статус группы не хранится: это общий статус её hold'ов.
type Group struct {
	ID             uuid.UUID
	EventID        uuid.UUID
	SectorID       uuid.UUID
	UserID         uuid.UUID
	N              int
	RowNo          int
	SeatFrom       int
	SeatTo         int
	IdempotencyKey string
	CreatedAt      time.Time
}

// Segment — свободные места подряд в одном ряду.
type Segment struct {
	RowNo    int
	SeatFrom int
	SeatTo   int
	SeatIDs  []int64
}

// ValidateGroupInput — FR-V3-1: обязательные поля, n от 2 до 4, ключ идемпотентности.
func ValidateGroupInput(in api.CreateGroupInput) error {
	if in.EventID == uuid.Nil || in.SectorID == uuid.Nil || in.UserID == uuid.Nil {
		return fmt.Errorf("%w: event_id, sector_id и user_id обязательны", api.ErrValidation)
	}
	if in.N < api.MinGroupSize || in.N > api.MaxTicketsPerUser {
		return fmt.Errorf("%w: n должно быть от %d до %d", api.ErrValidation, api.MinGroupSize, api.MaxTicketsPerUser)
	}
	if in.IdempotencyKey == "" {
		return fmt.Errorf("%w: заголовок Idempotency-Key обязателен", api.ErrValidation)
	}
	return nil
}

// FindSegments — FR-V3-3: все отрезки из n свободных мест подряд, лучшие первыми:
// сначала ближний к сцене ряд, внутри ряда — ближе к центру. seats отсортированы по ряду и номеру;
// row = 0 — любой ряд, иначе только этот.
func FindSegments(seats []catalogapi.Seat, taken map[int64]bool, n, row int) []Segment {
	var out []Segment
	for _, r := range splitRows(seats) {
		if row == 0 || r[0].RowNo == row {
			out = append(out, rowSegments(r, taken, n)...)
		}
	}
	return out
}

// splitRows режет отсортированный список мест на ряды.
func splitRows(seats []catalogapi.Seat) [][]catalogapi.Seat {
	var rows [][]catalogapi.Seat
	start := 0
	for i := 1; i <= len(seats); i++ {
		if i == len(seats) || seats[i].RowNo != seats[start].RowNo {
			rows = append(rows, seats[start:i])
			start = i
		}
	}
	return rows
}

// rowSegments — свободные отрезки одного ряда, ближние к центру ряда первыми.
func rowSegments(row []catalogapi.Seat, taken map[int64]bool, n int) []Segment {
	var segs []Segment
	for i := 0; i+n <= len(row); i++ {
		if isFreeRun(row[i:i+n], taken) {
			segs = append(segs, newSegment(row[i:i+n]))
		}
	}
	// Сравниваем удвоенные центры (from + to), чтобы не было дробей; при равенстве — меньший номер.
	center := row[0].SeatNo + row[len(row)-1].SeatNo
	sort.SliceStable(segs, func(a, b int) bool {
		da := abs(segs[a].SeatFrom + segs[a].SeatTo - center)
		db := abs(segs[b].SeatFrom + segs[b].SeatTo - center)
		if da != db {
			return da < db
		}
		return segs[a].SeatFrom < segs[b].SeatFrom
	})
	return segs
}

// isFreeRun — все места свободны и номера идут подряд, без пропусков.
func isFreeRun(seats []catalogapi.Seat, taken map[int64]bool) bool {
	for k, s := range seats {
		if taken[s.ID] || s.SeatNo != seats[0].SeatNo+k {
			return false
		}
	}
	return true
}

func newSegment(seats []catalogapi.Seat) Segment {
	seg := Segment{RowNo: seats[0].RowNo, SeatFrom: seats[0].SeatNo, SeatTo: seats[len(seats)-1].SeatNo}
	for _, s := range seats {
		seg.SeatIDs = append(seg.SeatIDs, s.ID)
	}
	return seg
}

func abs(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

// PickSegment — оптимизация 2: первая попытка берёт лучший отрезок, повторная — случайный отрезок
// того же ряда, чтобы проигравшие гонку не столкнулись снова на одном и том же «лучшем» месте.
func PickSegment(segments []Segment, attempt int) Segment {
	if attempt == 1 {
		return segments[0]
	}
	sameRow := 0
	for sameRow < len(segments) && segments[sameRow].RowNo == segments[0].RowNo {
		sameRow++
	}
	return segments[rand.IntN(sameRow)]
}

// NewGroup — группа на отрезке seg и её hold'ы с общим сроком.
func NewGroup(in api.CreateGroupInput, seg Segment, now time.Time, ttl time.Duration) (Group, []Hold) {
	g := Group{
		ID: uuid.New(), EventID: in.EventID, SectorID: in.SectorID, UserID: in.UserID,
		N: len(seg.SeatIDs), RowNo: seg.RowNo, SeatFrom: seg.SeatFrom, SeatTo: seg.SeatTo,
		IdempotencyKey: in.IdempotencyKey, CreatedAt: now,
	}
	var holds []Hold
	for _, seatID := range seg.SeatIDs {
		h := NewHold(in.EventID, seatID, in.UserID, now, ttl)
		h.GroupID = &g.ID
		holds = append(holds, h)
	}
	return g, holds
}

// SameRequest — FR-V3-5: повтор с тем же ключом пришёл с теми же параметрами (row = 0 — любой ряд).
func (g Group) SameRequest(in api.CreateGroupInput) bool {
	return g.EventID == in.EventID && g.SectorID == in.SectorID && g.UserID == in.UserID &&
		g.N == in.N && (in.Row == 0 || in.Row == g.RowNo)
}

// GroupToAPI — DTO. Статус и срок у всех hold'ов группы общие (I9), берём у первого.
func GroupToAPI(g Group, holds []Hold) api.Group {
	out := api.Group{
		ID: g.ID, EventID: g.EventID, SectorID: g.SectorID, UserID: g.UserID,
		N: g.N, Row: g.RowNo, SeatFrom: g.SeatFrom, SeatTo: g.SeatTo, CreatedAt: g.CreatedAt,
	}
	for _, h := range holds {
		out.Holds = append(out.Holds, h.ToAPI())
	}
	if len(holds) > 0 {
		out.Status = holds[0].Status
		out.ExpiresAt = holds[0].ExpiresAt
	}
	return out
}

// CountByGroup — сколько hold'ов каждой группы в списке (для правила «группа в заказе целиком»).
func CountByGroup(holds []Hold) map[uuid.UUID]int {
	out := map[uuid.UUID]int{}
	for _, h := range holds {
		if h.GroupID != nil {
			out[*h.GroupID]++
		}
	}
	return out
}
