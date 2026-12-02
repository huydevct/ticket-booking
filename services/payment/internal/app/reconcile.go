package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
)

// ReconcilerConfig configures a Reconciler.
type ReconcilerConfig struct {
	// PendingGrace: pending payments younger than this probably have a call in flight, so they are
	// not looked up one by one (they are still settled if the bank's charge list shows them).
	PendingGrace time.Duration
	// AbandonAfter: a pending payment the bank has never seen is failed ("abandoned") after this long.
	AbandonAfter time.Duration
	// Window: how far back bank charges and settled payments are compared.
	Window time.Duration
	// BatchSize: max stale pending payments resolved per run.
	BatchSize int
}

// Finding kinds reported by reconciliation.
const (
	FindingResolved       = "resolved"        // a pending payment settled from the bank's record
	FindingAbandoned      = "abandoned"       // a pending payment the bank never saw was failed
	FindingHealed         = "healed"          // our status was behind the bank and was corrected
	FindingOrphanCharge   = "orphan_charge"   // the bank has a charge we have no payment for
	FindingAmountMismatch = "amount_mismatch" // the bank charged a different amount
	FindingStatusConflict = "status_conflict" // our status contradicts the bank's (needs a human)
	FindingMissingAtBank  = "missing_at_bank" // we think we were paid but the bank has no charge
	FindingLedger         = "ledger_mismatch" // balances derived from the ledger disagree with payments
)

// Finding is one thing reconciliation found.
type Finding struct {
	Kind      string
	PaymentID string
	Detail    string
}

// Report summarizes one reconciliation run.
type Report struct {
	Findings []Finding
	// Counts by kind, including the self-healing ones (resolved, abandoned, healed).
	Counts map[string]int
}

// NeedsAttention reports whether a human should look at the report.
func (r Report) NeedsAttention() bool {
	for _, f := range r.Findings {
		switch f.Kind {
		case FindingOrphanCharge, FindingAmountMismatch, FindingStatusConflict, FindingMissingAtBank, FindingLedger:
			return true
		}
	}
	return false
}

func (r *Report) add(kind, paymentID, detail string) {
	r.Findings = append(r.Findings, Finding{Kind: kind, PaymentID: paymentID, Detail: detail})
	r.Counts[kind]++
}

// Reconciler compares our payments and ledger with the bank, the source of truth for money movement.
// It settles payments whose outcome was unknown, corrects statuses that fell behind the bank, and
// reports what it cannot fix. Every step is idempotent, so it is safe to run on several replicas.
type Reconciler struct {
	svc    *Service
	cfg    ReconcilerConfig
	logger *slog.Logger
}

// NewReconciler builds a Reconciler on top of the Service (it reuses its settle logic).
func NewReconciler(svc *Service, cfg ReconcilerConfig, logger *slog.Logger) *Reconciler {
	if cfg.BatchSize < 1 {
		cfg.BatchSize = 100
	}
	return &Reconciler{svc: svc, cfg: cfg, logger: logger}
}

// Run performs one reconciliation pass.
func (r *Reconciler) Run(ctx context.Context) (Report, error) {
	rep := Report{Counts: map[string]int{}}
	if err := r.resolvePending(ctx, &rep); err != nil {
		return rep, fmt.Errorf("resolve pending payments: %w", err)
	}
	if err := r.compareWithBank(ctx, &rep); err != nil {
		return rep, fmt.Errorf("compare with bank: %w", err)
	}
	if err := r.checkLedger(ctx, &rep); err != nil {
		return rep, fmt.Errorf("check ledger: %w", err)
	}
	for _, f := range rep.Findings {
		level := slog.LevelError // needs a human
		switch f.Kind {
		case FindingResolved, FindingAbandoned:
			level = slog.LevelInfo // normal operation
		case FindingHealed:
			level = slog.LevelWarn // fixed automatically, but our state had drifted
		}
		r.logger.Log(ctx, level, "reconciliation finding",
			slog.String("kind", f.Kind), slog.String("payment_id", f.PaymentID), slog.String("detail", f.Detail))
	}
	return rep, nil
}

// resolvePending asks the bank about payments stuck in pending (an earlier call timed out or the
// process died mid-call).
func (r *Reconciler) resolvePending(ctx context.Context, rep *Report) error {
	now := r.svc.clock.Now()
	stale, err := r.svc.repos.Payments.ListStalePending(ctx, now.Add(-r.cfg.PendingGrace), r.cfg.BatchSize)
	if err != nil {
		return err
	}
	for _, p := range stale {
		charge, err := r.svc.bank.GetCharge(ctx, p.ID.String())
		switch {
		case errors.Is(err, ErrBankChargeNotFound):
			// The bank never processed it. Give up only when it is old enough that no attempt can be
			// in flight; the conditional update loses to a concurrent attempt.
			if !p.UpdatedAt.After(now.Add(-r.cfg.AbandonAfter)) {
				ok, err := r.svc.repos.Payments.Abandon(ctx, p.ID, now.Add(-r.cfg.AbandonAfter), now)
				if err != nil {
					return err
				}
				if ok {
					rep.add(FindingAbandoned, p.ID.String(), "pending and unknown to the bank")
				}
			}
		case err != nil:
			return err // bank unavailable: try again next run
		default:
			settled, err := r.svc.settle(ctx, p.ID, charge)
			if err != nil {
				return err
			}
			rep.add(FindingResolved, p.ID.String(), fmt.Sprintf("pending → %s (bank: %s)", settled.Status, charge.Status))
		}
	}
	return nil
}

// expectedStatus is the payment status matching a bank charge status.
func expectedStatus(s BankChargeStatus) domain.PaymentStatus {
	switch s {
	case BankSucceeded:
		return domain.PaymentSucceeded
	case BankRefunded:
		return domain.PaymentRefunded
	case BankDeclined:
		return domain.PaymentFailed
	}
	return ""
}

// compareWithBank matches every recent bank charge with our payment, and every recent settled
// payment with a bank charge.
func (r *Reconciler) compareWithBank(ctx context.Context, rep *Report) error {
	since := r.svc.clock.Now().Add(-r.cfg.Window)
	charges, err := r.svc.bank.ListCharges(ctx, since)
	if err != nil {
		return err
	}
	atBank := make(map[uuid.UUID]bool, len(charges))
	for _, c := range charges {
		id, err := uuid.Parse(c.Key)
		if err != nil {
			rep.add(FindingOrphanCharge, "", fmt.Sprintf("bank charge %s has a foreign key %q", c.ID, c.Key))
			continue
		}
		atBank[id] = true
		p, err := r.svc.repos.Payments.Get(ctx, id)
		if errors.Is(err, domain.ErrNotFound) {
			rep.add(FindingOrphanCharge, c.Key, fmt.Sprintf("bank charge %s (%s) has no payment", c.ID, c.Amount))
			continue
		}
		if err != nil {
			return err
		}
		if c.Amount != p.Amount {
			rep.add(FindingAmountMismatch, p.ID.String(), fmt.Sprintf("bank %s, payment %s", c.Amount, p.Amount))
			continue
		}
		want := expectedStatus(c.Status)
		if p.Status == want {
			continue
		}
		// We may only move forward to follow the bank: pending/failed → succeeded/refunded,
		// succeeded → refunded, pending → failed (declined). Anything else is a contradiction.
		behind := (p.Status == domain.PaymentPending) ||
			(p.Status == domain.PaymentFailed && (c.Status == BankSucceeded || c.Status == BankRefunded)) ||
			(p.Status == domain.PaymentSucceeded && c.Status == BankRefunded)
		if !behind {
			rep.add(FindingStatusConflict, p.ID.String(), fmt.Sprintf("payment %s, bank %s", p.Status, c.Status))
			continue
		}
		settled, err := r.svc.settle(ctx, p.ID, c)
		if err != nil {
			return err
		}
		// Settling a pending payment is routine (its call timed out); correcting a final status is not.
		kind := FindingHealed
		if p.Status == domain.PaymentPending {
			kind = FindingResolved
		}
		rep.add(kind, p.ID.String(), fmt.Sprintf("%s → %s (bank: %s)", p.Status, settled.Status, c.Status))
	}

	settled, err := r.svc.repos.Payments.ListSettledSince(ctx, since)
	if err != nil {
		return err
	}
	for _, p := range settled {
		if !atBank[p.ID] {
			rep.add(FindingMissingAtBank, p.ID.String(), fmt.Sprintf("payment is %s but the bank has no charge", p.Status))
		}
	}
	return nil
}

// checkLedger verifies that balances recomputed from the ledger agree with the payments table.
func (r *Reconciler) checkLedger(ctx context.Context, rep *Report) error {
	unbalanced, err := r.svc.repos.Ledger.CountUnbalanced(ctx)
	if err != nil {
		return err
	}
	if unbalanced > 0 {
		rep.add(FindingLedger, "", fmt.Sprintf("%d unbalanced ledger transactions", unbalanced))
	}
	balances, err := r.svc.repos.Ledger.Balances(ctx)
	if err != nil {
		return err
	}
	expected, err := r.svc.repos.Payments.ExpectedClearing(ctx)
	if err != nil {
		return err
	}
	clearing := map[string]int64{}
	total := map[string]int64{}
	for _, b := range balances {
		total[b.Currency] += b.Balance
		if b.Code == domain.AccountBankClearing {
			clearing[b.Currency] = b.Balance
		}
	}
	for cur, sum := range total {
		if sum != 0 {
			rep.add(FindingLedger, "", fmt.Sprintf("%s: ledger does not sum to zero (%d)", cur, sum))
		}
	}
	for _, cur := range unionKeys(clearing, expected) {
		if clearing[cur] != expected[cur] {
			rep.add(FindingLedger, "", fmt.Sprintf("%s: bank_clearing is %d but succeeded payments sum to %d", cur, clearing[cur], expected[cur]))
		}
	}
	return nil
}

func unionKeys(a, b map[string]int64) []string {
	seen := map[string]bool{}
	var out []string
	for _, m := range []map[string]int64{a, b} {
		for k := range m {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}
