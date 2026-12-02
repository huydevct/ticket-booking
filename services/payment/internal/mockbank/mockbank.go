// Package mockbank is a fake card acquirer ("the bank") with realistic failure modes.
//
// It is NOT a stub that always succeeds: it adds random latency and injects the three failures
// that make payments hard:
//
//   - fail before processing (503): nothing happened — safe to retry;
//   - fail after processing (500): the charge WAS made, but the caller sees an error;
//   - hang after processing: the charge WAS made, but the caller times out.
//
// The last two are "ambiguous" outcomes: the caller cannot tell whether money moved. They are
// why charges carry an idempotency key, and why the payment service reconciles with the bank.
//
// State lives in memory: restarting the mock bank forgets every charge.
package mockbank

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Faults controls latency and failure injection. Rates are probabilities in [0,1] and are
// evaluated in order (fail-before, fail-after, hang); their sum must be <= 1.
type Faults struct {
	LatencyMin     Duration `json:"latency_min"`
	LatencyMax     Duration `json:"latency_max"`
	FailBeforeRate float64  `json:"fail_before_rate"` // 503, nothing recorded
	FailAfterRate  float64  `json:"fail_after_rate"`  // 500 after the charge was recorded
	HangRate       float64  `json:"hang_rate"`        // no answer for HangDuration after the charge was recorded
	HangDuration   Duration `json:"hang_duration"`
	// Charges above this amount are declined with "insufficient_funds" (0 = never).
	DeclineAbove int64 `json:"decline_above"`
}

// Validate checks the rates.
func (f Faults) Validate() error {
	for _, r := range []float64{f.FailBeforeRate, f.FailAfterRate, f.HangRate} {
		if r < 0 || r > 1 {
			return errors.New("rates must be within [0,1]")
		}
	}
	if f.FailBeforeRate+f.FailAfterRate+f.HangRate > 1 {
		return errors.New("the sum of the rates must be <= 1")
	}
	if f.LatencyMin < 0 || f.LatencyMax < f.LatencyMin {
		return errors.New("latency_max must be >= latency_min >= 0")
	}
	return nil
}

// Duration is a time.Duration that reads and writes JSON as a Go duration string ("250ms").
type Duration time.Duration

// MarshalJSON implements json.Marshaler.
func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(time.Duration(d).String()) }

// UnmarshalJSON implements json.Unmarshaler.
func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	*d = Duration(v)
	return nil
}

// Charge statuses.
const (
	StatusSucceeded = "succeeded"
	StatusDeclined  = "declined"
	StatusRefunded  = "refunded"
)

// Charge is a charge as recorded by the bank.
type Charge struct {
	ID             string     `json:"id"`
	IdempotencyKey string     `json:"idempotency_key"`
	Amount         int64      `json:"amount"`
	Currency       string     `json:"currency"`
	Status         string     `json:"status"`
	DeclineCode    string     `json:"decline_code,omitempty"`
	CreatedAt      time.Time  `json:"created_at"`
	RefundedAt     *time.Time `json:"refunded_at,omitempty"`
}

// ChargeRequest is the body of POST /v1/charges.
type ChargeRequest struct {
	Amount   int64  `json:"amount"`
	Currency string `json:"currency"`
}

// Bank is the mock bank. It is an http.Handler.
type Bank struct {
	logger *slog.Logger
	rand   func() float64
	now    func() time.Time
	mux    *http.ServeMux

	mu      sync.Mutex
	faults  Faults
	charges map[string]*Charge // by idempotency key
	seq     int
}

// Option customizes a Bank.
type Option func(*Bank)

// WithRand replaces the random source (tests use it to choose failures deterministically).
// A nil r keeps the default source.
func WithRand(r func() float64) Option {
	return func(b *Bank) {
		if r != nil {
			b.rand = r
		}
	}
}

// New returns a bank with the given faults.
func New(faults Faults, logger *slog.Logger, opts ...Option) (*Bank, error) {
	if err := faults.Validate(); err != nil {
		return nil, err
	}
	b := &Bank{
		logger: logger, rand: rand.Float64, now: func() time.Time { return time.Now().UTC() },
		faults: faults, charges: map[string]*Charge{}, mux: http.NewServeMux(),
	}
	for _, o := range opts {
		o(b)
	}
	b.mux.HandleFunc("POST /v1/charges", b.createCharge)
	b.mux.HandleFunc("GET /v1/charges", b.listCharges)
	b.mux.HandleFunc("GET /v1/charges/{key}", b.getCharge)
	b.mux.HandleFunc("POST /v1/charges/{key}/refund", b.refund)
	b.mux.HandleFunc("GET /admin/faults", b.getFaults)
	b.mux.HandleFunc("PUT /admin/faults", b.putFaults)
	b.mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	return b, nil
}

func (b *Bank) ServeHTTP(w http.ResponseWriter, r *http.Request) { b.mux.ServeHTTP(w, r) }

// SetFaults changes the failure injection at runtime.
func (b *Bank) SetFaults(f Faults) error {
	if err := f.Validate(); err != nil {
		return err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.faults = f
	return nil
}

// Charges returns a copy of every recorded charge, oldest first.
func (b *Bank) Charges() []Charge {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Charge, 0, len(b.charges))
	for _, c := range b.charges {
		out = append(out, *c)
	}
	slices.SortFunc(out, func(a, b Charge) int { return a.CreatedAt.Compare(b.CreatedAt) })
	return out
}

type fault int

const (
	faultNone fault = iota
	faultBefore
	faultAfter
	faultHang
)

// inject waits for the simulated latency and draws the fault for this request.
// ok is false when the client went away during the latency (nothing must be recorded).
func (b *Bank) inject(ctx context.Context) (f fault, hang time.Duration, ok bool) {
	cfg, roll, jitter := b.draw()

	latency := time.Duration(cfg.LatencyMin) + time.Duration(jitter*float64(cfg.LatencyMax-cfg.LatencyMin))
	if !sleep(ctx, latency) {
		return faultNone, 0, false
	}
	switch {
	case roll < cfg.FailBeforeRate:
		return faultBefore, 0, true
	case roll < cfg.FailBeforeRate+cfg.FailAfterRate:
		return faultAfter, 0, true
	case roll < cfg.FailBeforeRate+cfg.FailAfterRate+cfg.HangRate:
		return faultHang, time.Duration(cfg.HangDuration), true
	}
	return faultNone, 0, true
}

func (b *Bank) draw() (cfg Faults, roll, jitter float64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.faults, b.rand(), b.rand()
}

// deliver answers according to the fault drawn after the operation was recorded.
func (b *Bank) deliver(w http.ResponseWriter, r *http.Request, f fault, hang time.Duration, status int, c *Charge) {
	switch f {
	case faultAfter:
		b.logger.InfoContext(r.Context(), "mockbank: injected failure AFTER processing", slog.String("key", c.IdempotencyKey))
		writeError(w, http.StatusInternalServerError, "internal_error")
		return
	case faultHang:
		b.logger.InfoContext(r.Context(), "mockbank: injected hang AFTER processing", slog.String("key", c.IdempotencyKey))
		sleep(r.Context(), hang)
		writeError(w, http.StatusGatewayTimeout, "timeout")
		return
	case faultNone, faultBefore:
	}
	writeJSON(w, status, c)
}

func (b *Bank) createCharge(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	var req ChargeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&req); err != nil || key == "" || req.Amount <= 0 || len(req.Currency) != 3 {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	f, hang, ok := b.inject(r.Context())
	if !ok {
		return // the client gave up before we processed anything
	}
	if f == faultBefore {
		b.logger.InfoContext(r.Context(), "mockbank: injected failure BEFORE processing", slog.String("key", key))
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}

	b.mu.Lock()
	c, exists := b.charges[key]
	if exists && (c.Amount != req.Amount || c.Currency != req.Currency) {
		b.mu.Unlock()
		writeError(w, http.StatusUnprocessableEntity, "idempotency_key_reused")
		return
	}
	if !exists {
		b.seq++
		c = &Charge{
			ID: "ch_" + strconv.Itoa(b.seq), IdempotencyKey: key, Amount: req.Amount, Currency: req.Currency,
			Status: StatusSucceeded, CreatedAt: b.now(),
		}
		if b.faults.DeclineAbove > 0 && req.Amount > b.faults.DeclineAbove {
			c.Status, c.DeclineCode = StatusDeclined, "insufficient_funds"
		}
		b.charges[key] = c
	}
	snapshot := *c
	b.mu.Unlock()

	status := http.StatusCreated
	switch {
	case snapshot.Status == StatusDeclined:
		status = http.StatusPaymentRequired
	case exists:
		status = http.StatusOK // replay of an earlier request with the same key
	}
	b.deliver(w, r, f, hang, status, &snapshot)
}

func (b *Bank) refund(w http.ResponseWriter, r *http.Request) {
	key := r.PathValue("key")
	f, hang, ok := b.inject(r.Context())
	if !ok {
		return
	}
	if f == faultBefore {
		writeError(w, http.StatusServiceUnavailable, "temporarily_unavailable")
		return
	}
	b.mu.Lock()
	c, exists := b.charges[key]
	if !exists {
		b.mu.Unlock()
		writeError(w, http.StatusNotFound, "charge_not_found")
		return
	}
	if c.Status == StatusDeclined {
		b.mu.Unlock()
		writeError(w, http.StatusConflict, "charge_not_refundable")
		return
	}
	if c.Status == StatusSucceeded { // refunding twice is a no-op
		now := b.now()
		c.Status, c.RefundedAt = StatusRefunded, &now
	}
	snapshot := *c
	b.mu.Unlock()
	b.deliver(w, r, f, hang, http.StatusOK, &snapshot)
}

func (b *Bank) getCharge(w http.ResponseWriter, r *http.Request) {
	b.mu.Lock()
	c, ok := b.charges[r.PathValue("key")]
	var snapshot Charge
	if ok {
		snapshot = *c
	}
	b.mu.Unlock()
	if !ok {
		writeError(w, http.StatusNotFound, "charge_not_found")
		return
	}
	writeJSON(w, http.StatusOK, snapshot)
}

func (b *Bank) listCharges(w http.ResponseWriter, r *http.Request) {
	var since time.Time
	if s := r.URL.Query().Get("since"); s != "" {
		t, err := time.Parse(time.RFC3339Nano, s)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_since")
			return
		}
		since = t
	}
	out := []Charge{}
	for _, c := range b.Charges() {
		if !c.CreatedAt.Before(since) {
			out = append(out, c)
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"charges": out})
}

func (b *Bank) getFaults(w http.ResponseWriter, _ *http.Request) {
	b.mu.Lock()
	f := b.faults
	b.mu.Unlock()
	writeJSON(w, http.StatusOK, f)
}

func (b *Bank) putFaults(w http.ResponseWriter, r *http.Request) {
	var f Faults
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&f); err != nil {
		writeError(w, http.StatusBadRequest, "invalid_request")
		return
	}
	if err := b.SetFaults(f); err != nil {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	b.logger.InfoContext(r.Context(), "mockbank: faults changed", slog.Any("faults", f))
	writeJSON(w, http.StatusOK, f)
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, code string) {
	writeJSON(w, status, map[string]string{"error": code, "message": fmt.Sprintf("%d %s", status, http.StatusText(status))})
}
