package postgres_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
	"github.com/huydevct/ticket-booking/services/booking/internal/testutil/pgtest"
)

// Integration tests: they run against a real PostgreSQL started with testcontainers.
// Skipped with `go test -short` (make test-unit).

var testDB *pgtest.DB

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping postgres integration tests in -short mode")
		os.Exit(0)
	}
	ctx := context.Background()
	var err error
	if testDB, err = pgtest.Start(ctx); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	testDB.Close()
	os.Exit(code)
}

var t0 = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func newStore(t *testing.T) (*postgres.Store, app.Repositories) {
	t.Helper()
	if err := testDB.Reset(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := postgres.NewStore(testDB.Pool, time.Now)
	return s, s.Repos()
}

func mustVenue(t *testing.T, repos app.Repositories) domain.Venue {
	t.Helper()
	v, err := domain.NewVenue(uuid.Must(uuid.NewV7()), domain.VenueDetails{Name: "Hall", Address: "1 Street"}, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := repos.Venues.Create(t.Context(), v); err != nil {
		t.Fatal(err)
	}
	return v
}

func mustEvent(t *testing.T, repos app.Repositories, venueID uuid.UUID, startsAt time.Time) domain.Event {
	t.Helper()
	e, err := domain.NewEvent(uuid.Must(uuid.NewV7()), venueID,
		domain.EventDetails{Name: "Show", StartsAt: startsAt, EndsAt: startsAt.Add(2 * time.Hour)}, "VND", t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := repos.Events.Create(t.Context(), e); err != nil {
		t.Fatal(err)
	}
	return e
}

func TestUsers(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()

	u := domain.NewUser(uuid.New(), "alice@example.com", "hash", t0)
	if err := repos.Users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}

	got, err := repos.Users.GetByEmail(ctx, "alice@example.com")
	if err != nil || got.ID != u.ID || got.Role != domain.RoleUser || !got.CreatedAt.Equal(t0) {
		t.Fatalf("GetByEmail = %+v, %v", got, err)
	}

	dup := domain.NewUser(uuid.New(), "alice@example.com", "hash", t0)
	err = repos.Users.Create(ctx, dup)
	if !errors.Is(err, domain.ErrConflict) || err.Error() != "email is already registered" {
		t.Errorf("duplicate email: want mapped conflict, got %v", err)
	}

	if _, err := repos.Users.GetByID(ctx, uuid.New()); !errors.Is(err, domain.ErrNotFound) {
		t.Errorf("missing user: want not found, got %v", err)
	}
}

func TestRefreshTokenFamily(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()

	u := domain.NewUser(uuid.New(), "bob@example.com", "hash", t0)
	if err := repos.Users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	family := uuid.New()
	mk := func(hash string) domain.RefreshToken {
		tok := domain.RefreshToken{ID: uuid.New(), UserID: u.ID, FamilyID: family, TokenHash: []byte(hash), ExpiresAt: t0.Add(time.Hour), CreatedAt: t0}
		if err := repos.RefreshTokens.Create(ctx, tok); err != nil {
			t.Fatal(err)
		}
		return tok
	}
	a, b := mk("a"), mk("b")

	if err := repos.RefreshTokens.MarkReplaced(ctx, a.ID, b.ID, t0); err != nil {
		t.Fatal(err)
	}
	gotA, _ := repos.RefreshTokens.GetByHash(ctx, []byte("a"))
	if !gotA.IsRevoked() || gotA.ReplacedBy == nil || *gotA.ReplacedBy != b.ID {
		t.Errorf("a after MarkReplaced = %+v", gotA)
	}

	if err := repos.RefreshTokens.RevokeFamily(ctx, family, t0.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	gotA, _ = repos.RefreshTokens.GetByHash(ctx, []byte("a"))
	gotB, _ := repos.RefreshTokens.GetByHash(ctx, []byte("b"))
	if !gotB.IsRevoked() {
		t.Error("b must be revoked with its family")
	}
	if !gotA.RevokedAt.Equal(t0) {
		t.Error("RevokeFamily must not overwrite an existing revocation time")
	}
}

func TestEventKeysetPagination(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()
	v := mustVenue(t, repos)

	// Three events share a start time: (starts_at, id) keeps the order stable and complete.
	start := t0.Add(24 * time.Hour)
	var want []uuid.UUID
	for i := range 5 {
		e := mustEvent(t, repos, v.ID, start.Add(time.Duration(i/3)*time.Hour))
		want = append(want, e.ID)
	}
	draftOnly := []domain.EventStatus{domain.EventDraft}

	var got []uuid.UUID
	var after *app.EventCursor
	for range 10 {
		page, err := repos.Events.List(ctx, app.EventFilter{Statuses: draftOnly, After: after, Limit: 2})
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range page {
			got = append(got, e.ID)
		}
		if len(page) < 2 {
			break
		}
		last := page[len(page)-1]
		after = &app.EventCursor{StartsAt: last.StartsAt, ID: last.ID}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) { // UUIDv7 ids are created in order, so want is sorted by (starts_at, id)
		t.Errorf("paged ids = %v\nwant       %v", got, want)
	}

	published, err := repos.Events.List(ctx, app.EventFilter{Statuses: []domain.EventStatus{domain.EventPublished}, Limit: 10})
	if err != nil || len(published) != 0 {
		t.Errorf("status filter: got %d events, err %v", len(published), err)
	}
}

func TestSeats(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()
	e := mustEvent(t, repos, mustVenue(t, repos).ID, t0.Add(24*time.Hour))

	seats, err := domain.NewSeats(e.ID, []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 3, PriceAmount: 100}}, uuid.New, t0)
	if err != nil {
		t.Fatal(err)
	}
	if err := repos.Seats.CreateMany(ctx, seats); err != nil {
		t.Fatal(err)
	}
	if n, err := repos.Seats.CountByEvent(ctx, e.ID); err != nil || n != 3 {
		t.Errorf("CountByEvent = %d, %v", n, err)
	}

	again, _ := domain.NewSeats(e.ID, []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 3, ToNumber: 4}}, uuid.New, t0)
	if err := repos.Seats.CreateMany(ctx, again); !errors.Is(err, domain.ErrConflict) {
		t.Errorf("overlapping seats: want conflict, got %v", err)
	}
	if n, _ := repos.Seats.CountByEvent(ctx, e.ID); n != 3 {
		t.Errorf("failed COPY must insert nothing, count = %d", n)
	}
}

func TestUnitOfWorkRollsBack(t *testing.T) {
	store, repos := newStore(t)
	ctx := t.Context()
	v := mustVenue(t, repos)

	boom := errors.New("boom")
	err := store.Do(ctx, func(ctx context.Context, tx app.Repositories) error {
		e, _ := domain.NewEvent(uuid.New(), v.ID, domain.EventDetails{Name: "X", StartsAt: t0.Add(time.Hour), EndsAt: t0.Add(2 * time.Hour)}, "VND", t0)
		if err := tx.Events.Create(ctx, e); err != nil {
			return err
		}
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("Do returned %v", err)
	}
	events, _ := repos.Events.List(ctx, app.EventFilter{Statuses: []domain.EventStatus{domain.EventDraft}, Limit: 10})
	if len(events) != 0 {
		t.Errorf("transaction was not rolled back: %d events", len(events))
	}
}

// TestMarkHeldFencing: a writer holding an older fencing token must not overwrite a hold written
// with a newer token (its distributed lock expired and someone else took over).
func TestMarkHeldFencing(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()
	e := mustEvent(t, repos, mustVenue(t, repos).ID, t0.Add(24*time.Hour))
	seats, _ := domain.NewSeats(e.ID, []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 1}}, uuid.New, t0)
	if err := repos.Seats.CreateMany(ctx, seats); err != nil {
		t.Fatal(err)
	}
	u := domain.NewUser(uuid.New(), "f@example.com", "hash", t0)
	if err := repos.Users.Create(ctx, u); err != nil {
		t.Fatal(err)
	}
	newOrder := func(key string) uuid.UUID {
		o := domain.Order{
			ID: uuid.New(), UserID: u.ID, EventID: e.ID, Status: domain.OrderPending, Currency: "VND",
			ExpiresAt: t0.Add(time.Hour), IdempotencyKey: key, RequestHash: []byte(key), CreatedAt: t0, UpdatedAt: t0,
		}
		if err := repos.Orders.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
		return o.ID
	}
	req := func(order uuid.UUID, fence int64) app.HoldRequest {
		return app.HoldRequest{EventID: e.ID, OrderID: order, SeatIDs: []uuid.UUID{seats[0].ID}, HeldUntil: t0.Add(time.Hour), Now: t0, Fence: fence}
	}

	newer := newOrder("newer")
	if got, err := repos.Seats.MarkHeld(ctx, req(newer, 7)); err != nil || len(got) != 1 {
		t.Fatalf("MarkHeld(fence 7) = %v, %v", got, err)
	}
	stale := newOrder("stale")
	if got, err := repos.Seats.MarkHeld(ctx, req(stale, 5)); err != nil || len(got) != 0 {
		t.Fatalf("stale token must not write: %v, %v", got, err)
	}
	current, _ := repos.Seats.GetByIDs(ctx, e.ID, []uuid.UUID{seats[0].ID})
	if current[0].OrderID == nil || *current[0].OrderID != newer {
		t.Errorf("seat must still belong to the newer order, got %v", current[0].OrderID)
	}

	// Without fencing (fence 0) the write is unconditional — used by the pessimistic strategy under row lock.
	if got, err := repos.Seats.MarkHeld(ctx, req(stale, 0)); err != nil || len(got) != 1 {
		t.Errorf("MarkHeld(fence 0) = %v, %v", got, err)
	}
}

func TestSeatConsistencyConstraints(t *testing.T) {
	_, repos := newStore(t)
	ctx := t.Context()
	e := mustEvent(t, repos, mustVenue(t, repos).ID, t0.Add(24*time.Hour))
	seats, _ := domain.NewSeats(e.ID, []domain.SeatRow{{Section: "A", Row: "1", FromNumber: 1, ToNumber: 1}}, uuid.New, t0)
	if err := repos.Seats.CreateMany(ctx, seats); err != nil {
		t.Fatal(err)
	}
	// The database refuses inconsistent seat states even if application code is buggy.
	for _, q := range []string{
		`UPDATE seats SET status = 'held' WHERE id = $1`, // held without order / held_until
		`UPDATE seats SET status = 'sold' WHERE id = $1`, // sold without order
	} {
		if _, err := testDB.Pool.Exec(ctx, q, seats[0].ID); err == nil {
			t.Errorf("%q must violate a check constraint", q)
		}
	}
}
