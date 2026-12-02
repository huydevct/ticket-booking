package postgres_test

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
	"github.com/huydevct/ticket-booking/services/payment/internal/testutil/pgtest"
)

var testDB *pgtest.DB

func TestMain(m *testing.M) {
	flag.Parse()
	if testing.Short() {
		fmt.Println("skipping postgres integration tests in -short mode")
		os.Exit(0)
	}
	var err error
	if testDB, err = pgtest.Start(context.Background()); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	code := m.Run()
	testDB.Close()
	os.Exit(code)
}

func setup(t *testing.T) *postgres.Store {
	t.Helper()
	if err := testDB.Reset(context.Background()); err != nil {
		t.Fatal(err)
	}
	return postgres.NewStore(testDB.Pool, time.Now)
}

var now = time.Date(2030, 1, 1, 12, 0, 0, 0, time.UTC)

func createPayment(t *testing.T, s *postgres.Store) domain.Payment {
	t.Helper()
	p, err := domain.NewPayment(uuid.New(), uuid.New(), uuid.New(), domain.Money{Amount: 1000, Currency: "VND"}, now)
	if err != nil {
		t.Fatal(err)
	}
	stored, created, err := s.Repos().Payments.GetOrCreate(context.Background(), p)
	if err != nil || !created {
		t.Fatalf("GetOrCreate = %v, %v", created, err)
	}
	return stored
}

func pgCode(err error) string {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		return pgErr.Code
	}
	return ""
}

func TestGetOrCreateIsIdempotentPerOrder(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	p := createPayment(t, s)

	again := p
	again.ID = uuid.New()
	stored, created, err := s.Repos().Payments.GetOrCreate(ctx, again)
	if err != nil || created || stored.ID != p.ID {
		t.Fatalf("second GetOrCreate = %v, %v, %v; want the first payment", stored.ID, created, err)
	}
}

func TestStartAttemptAndAbandon(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	repos := s.Repos()
	p := createPayment(t, s)

	attempted, err := repos.Payments.StartAttempt(ctx, p.ID, now.Add(time.Minute))
	if err != nil || attempted.Attempts != 1 {
		t.Fatalf("StartAttempt = %+v, %v", attempted, err)
	}
	// Not stale enough: the attempt bumped updated_at past the cutoff.
	if ok, err := repos.Payments.Abandon(ctx, p.ID, now, now.Add(2*time.Minute)); err != nil || ok {
		t.Fatalf("Abandon of a recently attempted payment = %v, %v", ok, err)
	}
	if ok, err := repos.Payments.Abandon(ctx, p.ID, now.Add(time.Hour), now.Add(time.Hour)); err != nil || !ok {
		t.Fatalf("Abandon = %v, %v", ok, err)
	}
	if _, err := repos.Payments.StartAttempt(ctx, p.ID, now); !errors.Is(err, app.ErrNotPending) {
		t.Fatalf("StartAttempt on a failed payment err = %v, want ErrNotPending", err)
	}
}

func TestLedgerPostAndBalances(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	p := createPayment(t, s)

	err := s.Do(ctx, func(ctx context.Context, r app.Repositories) error {
		return r.Ledger.Post(ctx, domain.ChargeTransaction(uuid.New(), &p, now))
	})
	if err != nil {
		t.Fatal(err)
	}
	err = s.Do(ctx, func(ctx context.Context, r app.Repositories) error {
		return r.Ledger.Post(ctx, domain.ChargeTransaction(uuid.New(), &p, now))
	})
	if !errors.Is(err, app.ErrAlreadyPosted) {
		t.Fatalf("second charge posting err = %v, want ErrAlreadyPosted", err)
	}

	balances, err := s.Repos().Ledger.Balances(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[domain.AccountCode]int64{}
	for _, b := range balances {
		got[b.Code] = b.Balance
	}
	if got[domain.AccountBankClearing] != 1000 || got[domain.AccountTicketSales] != -1000 {
		t.Fatalf("balances = %v", got)
	}
}

func TestConcurrentPostsCreateAccountsOnce(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	payments := make([]domain.Payment, 20)
	for i := range payments {
		payments[i] = createPayment(t, s)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(payments))
	for i := range payments {
		wg.Go(func() {
			errs <- s.Do(ctx, func(ctx context.Context, r app.Repositories) error {
				return r.Ledger.Post(ctx, domain.ChargeTransaction(uuid.New(), &payments[i], now))
			})
		})
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	var accounts int
	if err := testDB.Pool.QueryRow(ctx, `SELECT count(*) FROM ledger_accounts`).Scan(&accounts); err != nil {
		t.Fatal(err)
	}
	if accounts != 2 {
		t.Fatalf("accounts = %d, want 2", accounts)
	}
}

// The database enforces the double-entry rules even if the application has a bug.
func TestLedgerConstraints(t *testing.T) {
	s := setup(t)
	ctx := context.Background()
	p := createPayment(t, s)
	if err := s.Do(ctx, func(ctx context.Context, r app.Repositories) error {
		return r.Ledger.Post(ctx, domain.ChargeTransaction(uuid.New(), &p, now))
	}); err != nil {
		t.Fatal(err)
	}
	var clearing, sales uuid.UUID
	if err := testDB.Pool.QueryRow(ctx, `SELECT id FROM ledger_accounts WHERE code = 'bank_clearing'`).Scan(&clearing); err != nil {
		t.Fatal(err)
	}
	if err := testDB.Pool.QueryRow(ctx, `SELECT id FROM ledger_accounts WHERE code = 'ticket_sales'`).Scan(&sales); err != nil {
		t.Fatal(err)
	}

	// insertTx writes a raw transaction with the given entries, bypassing the domain checks.
	insertTx := func(kind, currency string, entries ...[2]any) error {
		return pgx.BeginFunc(ctx, testDB.Pool, func(tx pgx.Tx) error {
			id := uuid.New()
			if _, err := tx.Exec(ctx, `INSERT INTO ledger_transactions (id, kind, payment_id, currency, created_at) VALUES ($1, $2, $3, $4, now())`,
				id, kind, p.ID, currency); err != nil {
				return err
			}
			for _, e := range entries {
				if _, err := tx.Exec(ctx, `INSERT INTO ledger_entries (transaction_id, account_id, currency, amount) VALUES ($1, $2, $3, $4)`,
					id, e[0], currency, e[1]); err != nil {
					return err
				}
			}
			return nil
		})
	}

	t.Run("unbalanced transaction is rejected at commit", func(t *testing.T) {
		err := insertTx("refund", "VND", [2]any{clearing, int64(-1000)}, [2]any{sales, int64(999)})
		if pgCode(err) != "23514" || !strings.Contains(err.Error(), "unbalanced") {
			t.Fatalf("err = %v, want check_violation (unbalanced)", err)
		}
	})
	t.Run("transaction without entries is rejected", func(t *testing.T) {
		if err := insertTx("refund", "VND"); pgCode(err) != "23514" {
			t.Fatalf("err = %v, want check_violation", err)
		}
	})
	t.Run("single entry is rejected", func(t *testing.T) {
		if err := insertTx("refund", "VND", [2]any{clearing, int64(-1000)}); pgCode(err) != "23514" {
			t.Fatalf("err = %v, want check_violation", err)
		}
	})
	t.Run("currency mismatch with the account is rejected", func(t *testing.T) {
		err := insertTx("refund", "USD", [2]any{clearing, int64(-1000)}, [2]any{sales, int64(1000)})
		if pgCode(err) != "23503" {
			t.Fatalf("err = %v, want foreign_key_violation", err)
		}
	})
	t.Run("entries are append-only", func(t *testing.T) {
		_, err := testDB.Pool.Exec(ctx, `UPDATE ledger_entries SET amount = amount * 2`)
		if pgCode(err) != "23001" {
			t.Fatalf("UPDATE err = %v, want restrict_violation", err)
		}
		_, err = testDB.Pool.Exec(ctx, `DELETE FROM ledger_transactions`)
		if pgCode(err) != "23001" {
			t.Fatalf("DELETE err = %v, want restrict_violation", err)
		}
	})
	t.Run("a balanced reversal is accepted", func(t *testing.T) {
		if err := insertTx("refund", "VND", [2]any{clearing, int64(-1000)}, [2]any{sales, int64(1000)}); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("payment status consistency", func(t *testing.T) {
		_, err := testDB.Pool.Exec(ctx, `UPDATE payments SET status = 'succeeded' WHERE id = $1`, p.ID)
		if pgCode(err) != "23514" {
			t.Fatalf("succeeded without bank_charge_id: err = %v, want check_violation", err)
		}
	})
}
