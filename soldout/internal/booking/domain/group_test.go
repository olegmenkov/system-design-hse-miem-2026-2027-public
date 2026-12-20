package domain

import (
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/nikolaysavelev/soldout/internal/booking/api"
	catalogapi "github.com/nikolaysavelev/soldout/internal/catalog/api"
)

// testSeats — сектор rows × perRow мест; id места = ряд*100 + номер (ряд 1, место 5 → 105).
func testSeats(rows, perRow int) []catalogapi.Seat {
	var out []catalogapi.Seat
	for r := 1; r <= rows; r++ {
		for s := 1; s <= perRow; s++ {
			out = append(out, catalogapi.Seat{ID: int64(r*100 + s), RowNo: r, SeatNo: s})
		}
	}
	return out
}

func takenSet(ids ...int64) map[int64]bool {
	out := map[int64]bool{}
	for _, id := range ids {
		out[id] = true
	}
	return out
}

func TestFindSegments_CenterFirst(t *testing.T) {
	// ряд из 10 мест, n = 2: центр ряда между 5 и 6, лучший отрезок 5–6
	segs := FindSegments(testSeats(1, 10), nil, 2, 0)
	if len(segs) != 9 {
		t.Fatalf("в ряду из 10 мест 9 отрезков по 2, получено %d", len(segs))
	}
	if segs[0].SeatFrom != 5 || segs[0].SeatTo != 6 {
		t.Fatalf("первый отрезок должен быть 5–6, получено %d–%d", segs[0].SeatFrom, segs[0].SeatTo)
	}
	// дальше 4–5 и 6–7 на одном расстоянии от центра: меньший номер первым
	if segs[1].SeatFrom != 4 || segs[2].SeatFrom != 6 {
		t.Fatalf("при равенстве расстояния — меньший номер: %d, %d", segs[1].SeatFrom, segs[2].SeatFrom)
	}
	if got := segs[0].SeatIDs; len(got) != 2 || got[0] != 105 || got[1] != 106 {
		t.Fatalf("id мест отрезка: %v", got)
	}
}

func TestFindSegments_NearestRowFirst(t *testing.T) {
	// ряд 1 полностью занят — первым идёт ряд 2
	taken := takenSet(101, 102, 103, 104, 105)
	segs := FindSegments(testSeats(3, 5), taken, 3, 0)
	if len(segs) == 0 || segs[0].RowNo != 2 {
		t.Fatalf("ожидали первый отрезок в ряду 2, получено %+v", segs)
	}
	for i := 1; i < len(segs); i++ {
		if segs[i].RowNo < segs[i-1].RowNo {
			t.Fatal("ряды должны идти по возрастанию")
		}
	}
}

func TestFindSegments_Holes(t *testing.T) {
	// ряд 1..8, заняты 3 и 6: свободные куски 1–2, 4–5, 7–8; трёх подряд нет
	taken := takenSet(103, 106)
	if segs := FindSegments(testSeats(1, 8), taken, 3, 0); len(segs) != 0 {
		t.Fatalf("трёх свободных подряд нет, получено %+v", segs)
	}
	segs := FindSegments(testSeats(1, 8), taken, 2, 0)
	if len(segs) != 3 {
		t.Fatalf("ожидали 3 отрезка по 2 (1–2, 4–5, 7–8), получено %+v", segs)
	}
	if segs[0].SeatFrom != 4 {
		t.Fatalf("ближе всего к центру 4–5, получено %d", segs[0].SeatFrom)
	}
}

func TestFindSegments_GapInNumbers(t *testing.T) {
	// мест с номером 3 в ряду нет (проход): 2 и 4 соседи по списку, но не по номеру
	seats := []catalogapi.Seat{
		{ID: 1, RowNo: 1, SeatNo: 1}, {ID: 2, RowNo: 1, SeatNo: 2},
		{ID: 4, RowNo: 1, SeatNo: 4}, {ID: 5, RowNo: 1, SeatNo: 5},
	}
	for _, s := range FindSegments(seats, nil, 3, 0) {
		t.Fatalf("отрезок через пропуск номера недопустим: %+v", s)
	}
	if segs := FindSegments(seats, nil, 2, 0); len(segs) != 2 {
		t.Fatalf("ожидали 1–2 и 4–5, получено %+v", segs)
	}
}

func TestFindSegments_StrictRow(t *testing.T) {
	// ряд 1 занят: со строгим row = 1 отрезков нет, хотя ряд 2 свободен
	taken := takenSet(101, 102, 103, 104)
	if segs := FindSegments(testSeats(2, 4), taken, 2, 1); len(segs) != 0 {
		t.Fatalf("строгий ряд 1 занят, получено %+v", segs)
	}
	segs := FindSegments(testSeats(2, 4), taken, 2, 2)
	if len(segs) == 0 || segs[0].RowNo != 2 {
		t.Fatalf("в ряду 2 должны быть отрезки, получено %+v", segs)
	}
}

func TestValidateGroupInput(t *testing.T) {
	ok := api.CreateGroupInput{EventID: uuid.New(), SectorID: uuid.New(), UserID: uuid.New(), N: 2, IdempotencyKey: "k"}
	if err := ValidateGroupInput(ok); err != nil {
		t.Fatalf("корректный запрос: %v", err)
	}
	bad := []func(*api.CreateGroupInput){
		func(in *api.CreateGroupInput) { in.N = 1 },
		func(in *api.CreateGroupInput) { in.N = 5 },
		func(in *api.CreateGroupInput) { in.IdempotencyKey = "" },
		func(in *api.CreateGroupInput) { in.SectorID = uuid.Nil },
	}
	for i, change := range bad {
		in := ok
		change(&in)
		if err := ValidateGroupInput(in); !errors.Is(err, api.ErrValidation) {
			t.Fatalf("случай %d: ожидали ErrValidation, получено %v", i, err)
		}
	}
}

func TestNewGroup(t *testing.T) {
	now := time.Now()
	in := api.CreateGroupInput{EventID: uuid.New(), SectorID: uuid.New(), UserID: uuid.New(), N: 3, IdempotencyKey: "k"}
	seg := Segment{RowNo: 4, SeatFrom: 10, SeatTo: 12, SeatIDs: []int64{410, 411, 412}}
	g, holds := NewGroup(in, seg, now, 10*time.Minute)

	if g.N != 3 || g.RowNo != 4 || g.SeatFrom != 10 || g.SeatTo != 12 {
		t.Fatalf("группа: %+v", g)
	}
	if len(holds) != 3 {
		t.Fatalf("ожидали 3 hold, получено %d", len(holds))
	}
	for i, h := range holds {
		if h.GroupID == nil || *h.GroupID != g.ID || h.SeatID != seg.SeatIDs[i] || !h.ExpiresAt.Equal(now.Add(10*time.Minute)) {
			t.Fatalf("hold %d: %+v", i, h)
		}
	}
}

func TestGroup_SameRequest(t *testing.T) {
	in := api.CreateGroupInput{EventID: uuid.New(), SectorID: uuid.New(), UserID: uuid.New(), N: 2, IdempotencyKey: "k"}
	g, _ := NewGroup(in, Segment{RowNo: 3, SeatFrom: 1, SeatTo: 2, SeatIDs: []int64{1, 2}}, time.Now(), time.Minute)

	if !g.SameRequest(in) {
		t.Fatal("тот же запрос (ряд любой) должен совпасть")
	}
	in.Row = 1
	if g.SameRequest(in) {
		t.Fatal("другой ряд — другой запрос")
	}
}

func TestCanHoldSeats(t *testing.T) {
	if !CanHoldSeats(0, 4) || !CanHoldSeats(2, 2) {
		t.Fatal("до 4 мест включительно можно")
	}
	if CanHoldSeats(1, 4) || CanHoldSeats(3, 2) {
		t.Fatal("больше 4 мест нельзя (FR-V3-8)")
	}
}

func TestPickSegment(t *testing.T) {
	// ряд 1 занят целиком, свободны ряды 2 и 3: все отрезки по 2 места
	taken := takenSet(101, 102, 103, 104, 105, 106, 107, 108, 109, 110)
	segs := FindSegments(testSeats(3, 10), taken, 2, 0)

	if got := PickSegment(segs, 1); got.RowNo != 2 || got.SeatFrom != 5 {
		t.Fatalf("первая попытка — лучший отрезок 5–6 ряда 2, получено %+v", got)
	}
	seen := map[int]bool{}
	for i := 0; i < 200; i++ {
		got := PickSegment(segs, 2)
		if got.RowNo != 2 {
			t.Fatalf("повторная попытка должна остаться в лучшем ряду 2, получено ряд %d", got.RowNo)
		}
		seen[got.SeatFrom] = true
	}
	if len(seen) < 2 {
		t.Fatalf("повторные попытки должны расходиться по ряду, получено %v", seen)
	}
}
