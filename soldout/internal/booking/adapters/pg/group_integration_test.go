package pg_test

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	bookingpg "github.com/nikolaysavelev/soldout/internal/booking/adapters/pg"
	"github.com/nikolaysavelev/soldout/internal/booking/api"
	"github.com/nikolaysavelev/soldout/internal/booking/app"
)

// Сектор 1 мероприятия 1 из seed (нумерованный) и сектор 2 (танцпол в fakeCatalog).
var (
	seatedSector   = uuid.MustParse("30000000-0000-4000-8000-0000000003e9")
	standingSector = uuid.MustParse("30000000-0000-4000-8000-0000000003ea")
)

// HW1, V3 «Друзья рядом»: групповой hold на настоящем PostgreSQL. Требует Docker; пропускается с -short.
func TestGroupHolds(t *testing.T) {
	if testing.Short() {
		t.Skip("интеграционный тест: нужен Docker (пропуск с -short)")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()

	pool := startDB(ctx, t)
	store := bookingpg.New(pool)
	eventID := uuid.MustParse("10000000-0000-4000-8000-000000000001")
	venueID := uuid.MustParse("20000000-0000-4000-8000-000000000001")
	svc := app.New(store, fakeCatalog{eventID: eventID, venueID: venueID}, fakeQueue{}, fakePayment{}, fakeTickets{},
		app.Options{HoldTTL: time.Minute, TicketPriceMinor: 100}, slog.Default())

	// newInput — запрос группы от нового пользователя с новым ключом.
	newInput := func(n, row int) api.CreateGroupInput {
		return api.CreateGroupInput{EventID: eventID, SectorID: seatedSector, UserID: uuid.New(), N: n, Row: row,
			AdmissionToken: "ok", IdempotencyKey: uuid.NewString()}
	}
	// wantStatus — все места группы в статусе want.
	wantStatus := func(t *testing.T, groupID uuid.UUID, want api.HoldStatus) {
		t.Helper()
		g, err := svc.GetGroup(ctx, groupID)
		if err != nil {
			t.Fatal(err)
		}
		for _, h := range g.Holds {
			if h.Status != want {
				t.Fatalf("место %d в статусе %s, ожидали %s", h.SeatID, h.Status, want)
			}
		}
	}

	t.Run("50 конкурентов на один ряд: ни одной частичной группы, ни одного места дважды", func(t *testing.T) {
		const workers = 50
		var wg sync.WaitGroup
		groups := make(chan api.Group, workers)
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(n int) {
				defer wg.Done()
				g, _, err := svc.CreateGroupHold(ctx, newInput(n, 1))
				switch {
				case err == nil:
					groups <- g
				case errors.Is(err, api.ErrNoAdjacentSeats), errors.Is(err, api.ErrSeatsContended):
					// честный проигрыш: ряд кончился или отрезок заняли быстрее
				default:
					t.Errorf("неожиданная ошибка: %v", err)
				}
			}(2 + i%3)
		}
		wg.Wait()
		close(groups)

		seen := map[int64]bool{}
		count := 0
		for g := range groups {
			count++
			if g.Row != 1 || g.SeatTo-g.SeatFrom+1 != g.N || len(g.Holds) != g.N {
				t.Fatalf("группа не отрезок ряда 1: %+v", g)
			}
			for i, h := range g.Holds {
				if h.SeatID != int64(g.SeatFrom+i) { // ряд 1: id места = номер
					t.Fatalf("места группы не подряд: %+v", g)
				}
				if seen[h.SeatID] {
					t.Fatalf("место %d досталось двум группам", h.SeatID)
				}
				seen[h.SeatID] = true
			}
		}
		if count == 0 {
			t.Fatal("ни одна группа не удержана")
		}
		var partial int
		if err := pool.QueryRow(ctx, `/* test */ SELECT count(*) FROM hold_groups g
			WHERE (SELECT count(*) FROM holds h WHERE h.group_id = g.id AND h.status = 'active') NOT IN (0, g.n)`).Scan(&partial); err != nil {
			t.Fatal(err)
		}
		if partial != 0 {
			t.Fatalf("частично удержанных групп: %d (I9)", partial)
		}
		t.Logf("удержано групп: %d из %d, мест: %d из 50", count, workers, len(seen))
	})

	t.Run("ряд занят: no_adjacent_seats; танцпол: sector_not_seated; n вне 2..4: validation", func(t *testing.T) {
		// ряд 2 заполняем целиком: 25 групп по 2 места, 26-я уже не помещается
		for i := 0; i < 25; i++ {
			if _, _, err := svc.CreateGroupHold(ctx, newInput(2, 2)); err != nil {
				t.Fatalf("ряд 2, группа %d: %v", i, err)
			}
		}
		if _, _, err := svc.CreateGroupHold(ctx, newInput(2, 2)); !errors.Is(err, api.ErrNoAdjacentSeats) {
			t.Fatalf("ряд 2 полон, ожидали ErrNoAdjacentSeats: %v", err)
		}
		in := newInput(2, 0)
		in.SectorID = standingSector
		if _, _, err := svc.CreateGroupHold(ctx, in); !errors.Is(err, api.ErrSectorNotSeated) {
			t.Fatalf("танцпол: ожидали ErrSectorNotSeated: %v", err)
		}
		if _, _, err := svc.CreateGroupHold(ctx, newInput(5, 0)); !errors.Is(err, api.ErrValidation) {
			t.Fatalf("n = 5: ожидали ErrValidation: %v", err)
		}
	})

	t.Run("параллельные запросы одного пользователя: не больше 4 мест", func(t *testing.T) {
		user := uuid.New()
		var wg sync.WaitGroup
		for i := 0; i < 10; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				if i%2 == 0 {
					in := newInput(2, 5)
					in.UserID = user
					_, _, _ = svc.CreateGroupHold(ctx, in)
				} else {
					_, _ = svc.CreateHold(ctx, api.CreateHoldInput{EventID: eventID, SeatID: int64(9*50 + i), UserID: user, AdmissionToken: "ok"})
				}
			}(i)
		}
		wg.Wait()
		var n int
		if err := pool.QueryRow(ctx, `/* test */ SELECT count(*) FROM holds WHERE event_id = $1 AND user_id = $2 AND status IN ('active', 'confirmed')`,
			eventID, user).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n > api.MaxTicketsPerUser || n == 0 {
			t.Fatalf("у пользователя %d мест, ожидали 1..4 (I10)", n)
		}
	})

	t.Run("повтор с тем же ключом: та же группа; другие параметры: idempotency_conflict", func(t *testing.T) {
		in := newInput(3, 0)
		first, created, err := svc.CreateGroupHold(ctx, in)
		if err != nil || !created {
			t.Fatalf("первый запрос: created=%v err=%v", created, err)
		}
		again, created, err := svc.CreateGroupHold(ctx, in)
		if err != nil || created || again.ID != first.ID || len(again.Holds) != 3 {
			t.Fatalf("повтор должен вернуть ту же группу: %+v created=%v err=%v", again, created, err)
		}
		in.N = 2
		if _, _, err := svc.CreateGroupHold(ctx, in); !errors.Is(err, api.ErrIdempotencyConflict) {
			t.Fatalf("тот же ключ с другим n: ожидали ErrIdempotencyConflict: %v", err)
		}
	})

	t.Run("группа целиком: снятие одного места и заказ части — group_partial; заказ всей группы и оплата", func(t *testing.T) {
		in := newInput(3, 0)
		g, _, err := svc.CreateGroupHold(ctx, in)
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.ReleaseHold(ctx, g.Holds[0].ID); !errors.Is(err, api.ErrGroupPartial) {
			t.Fatalf("снятие одного места группы: ожидали ErrGroupPartial: %v", err)
		}
		part := []uuid.UUID{g.Holds[0].ID, g.Holds[1].ID}
		if _, _, err := svc.CreateOrder(ctx, api.CreateOrderInput{HoldIDs: part, UserID: in.UserID, IdempotencyKey: uuid.NewString()}); !errors.Is(err, api.ErrGroupPartial) {
			t.Fatalf("заказ части группы: ожидали ErrGroupPartial: %v", err)
		}
		all := []uuid.UUID{g.Holds[0].ID, g.Holds[1].ID, g.Holds[2].ID}
		order, _, err := svc.CreateOrder(ctx, api.CreateOrderInput{HoldIDs: all, UserID: in.UserID, IdempotencyKey: uuid.NewString()})
		if err != nil {
			t.Fatalf("заказ всей группы: %v", err)
		}
		if _, err := svc.PayOrder(ctx, api.PayOrderInput{OrderID: order.ID}); err != nil {
			t.Fatalf("оплата: %v", err)
		}
		wantStatus(t, g.ID, api.HoldConfirmed)
		if err := svc.ReleaseGroup(ctx, g.ID); !errors.Is(err, api.ErrHoldNotActive) {
			t.Fatalf("оплаченную группу снять нельзя: %v", err)
		}
	})

	t.Run("снятие группы освобождает все места", func(t *testing.T) {
		g, _, err := svc.CreateGroupHold(ctx, newInput(4, 0))
		if err != nil {
			t.Fatal(err)
		}
		if err := svc.ReleaseGroup(ctx, g.ID); err != nil {
			t.Fatalf("снятие группы: %v", err)
		}
		wantStatus(t, g.ID, api.HoldReleased)
	})

	t.Run("истечение: одиночный батч не трогает группу, групповой снимает её целиком", func(t *testing.T) {
		g, _, err := svc.CreateGroupHold(ctx, newInput(3, 0))
		if err != nil {
			t.Fatal(err)
		}
		later := time.Now().Add(time.Hour)
		if _, err := store.ExpireHoldsBatch(ctx, later, 1000); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, g.ID, api.HoldActive) // батч одиночных hold группу не трогает
		if _, err := store.ExpireGroupsBatch(ctx, later, 1000); err != nil {
			t.Fatal(err)
		}
		wantStatus(t, g.ID, api.HoldReleased)
	})
}
