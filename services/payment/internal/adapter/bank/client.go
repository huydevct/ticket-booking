// Package bank is the HTTP client of the (mock) bank. It implements app.Bank with
// per-attempt timeouts, retries with exponential backoff and jitter, and a circuit breaker.
//
// Retrying a charge is only safe because every request carries an idempotency key:
// if the first attempt was processed but its answer was lost, the retry returns the
// same charge instead of charging the customer twice.
package bank

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/domain"
	"github.com/huydevct/ticket-booking/services/payment/internal/resilience"
)

// Config configures a Client.
type Config struct {
	BaseURL        string
	AttemptTimeout time.Duration // per HTTP attempt, also bounded by the caller's deadline
	Retry          resilience.Policy
	Breaker        resilience.BreakerConfig
}

// Client talks to the bank.
type Client struct {
	base    *url.URL
	http    *http.Client
	cfg     Config
	breaker *resilience.Breaker
	metrics *metrics
	logger  *slog.Logger
}

// New returns a Client. Metrics are registered on reg.
func New(cfg Config, reg prometheus.Registerer, logger *slog.Logger) (*Client, error) {
	base, err := url.Parse(cfg.BaseURL)
	if err != nil || base.Scheme == "" || base.Host == "" {
		return nil, fmt.Errorf("bank: invalid base URL %q", cfg.BaseURL)
	}
	if cfg.AttemptTimeout <= 0 {
		return nil, errors.New("bank: attempt timeout must be positive")
	}
	m := newMetrics(reg)
	userHook := cfg.Breaker.OnStateChange
	cfg.Breaker.OnStateChange = func(from, to resilience.State) {
		m.breakerState.Set(float64(to))
		logger.Warn("bank circuit breaker changed state", slog.String("from", from.String()), slog.String("to", to.String()))
		if userHook != nil {
			userHook(from, to)
		}
	}
	return &Client{
		base: base,
		// No client-wide timeout: each attempt gets its own context deadline instead.
		http:    &http.Client{Transport: tracing.Transport(http.DefaultTransport.(*http.Transport).Clone(), "bank")}, //nolint:errcheck,forcetypeassert // DefaultTransport is always *http.Transport
		cfg:     cfg,
		breaker: resilience.NewBreaker(cfg.Breaker),
		metrics: m,
		logger:  logger,
	}, nil
}

// BreakerState exposes the circuit breaker state (for tests and health reporting).
func (c *Client) BreakerState() resilience.State { return c.breaker.State() }

type chargeJSON struct {
	ID             string    `json:"id"`
	IdempotencyKey string    `json:"idempotency_key"`
	Amount         int64     `json:"amount"`
	Currency       string    `json:"currency"`
	Status         string    `json:"status"`
	DeclineCode    string    `json:"decline_code"`
	CreatedAt      time.Time `json:"created_at"`
}

func (j chargeJSON) toApp() (app.BankCharge, error) {
	amount, err := domain.NewMoney(j.Amount, j.Currency)
	if err != nil {
		return app.BankCharge{}, fmt.Errorf("bank returned an invalid amount: %w", err)
	}
	status := app.BankChargeStatus(j.Status)
	switch status {
	case app.BankSucceeded, app.BankDeclined, app.BankRefunded:
	default:
		return app.BankCharge{}, fmt.Errorf("bank returned unknown status %q", j.Status)
	}
	return app.BankCharge{
		ID: j.ID, Key: j.IdempotencyKey, Amount: amount, Status: status,
		DeclineCode: j.DeclineCode, CreatedAt: j.CreatedAt.UTC(),
	}, nil
}

// Charge charges amount under the idempotency key.
func (c *Client) Charge(ctx context.Context, key string, amount domain.Money) (app.BankCharge, error) {
	body, err := json.Marshal(map[string]any{"amount": amount.Amount, "currency": amount.Currency})
	if err != nil {
		return app.BankCharge{}, err
	}
	var out chargeJSON
	if err := c.call(ctx, "charge", http.MethodPost, "/v1/charges", key, body, &out); err != nil {
		return app.BankCharge{}, err
	}
	return out.toApp()
}

// Refund refunds the charge made under key.
func (c *Client) Refund(ctx context.Context, key string) (app.BankCharge, error) {
	var out chargeJSON
	if err := c.call(ctx, "refund", http.MethodPost, "/v1/charges/"+url.PathEscape(key)+"/refund", "", nil, &out); err != nil {
		return app.BankCharge{}, err
	}
	return out.toApp()
}

// GetCharge looks up the charge made under key.
func (c *Client) GetCharge(ctx context.Context, key string) (app.BankCharge, error) {
	var out chargeJSON
	if err := c.call(ctx, "get_charge", http.MethodGet, "/v1/charges/"+url.PathEscape(key), "", nil, &out); err != nil {
		return app.BankCharge{}, err
	}
	return out.toApp()
}

// ListCharges returns every charge created since the given time.
func (c *Client) ListCharges(ctx context.Context, since time.Time) ([]app.BankCharge, error) {
	var out struct {
		Charges []chargeJSON `json:"charges"`
	}
	path := "/v1/charges?since=" + url.QueryEscape(since.UTC().Format(time.RFC3339Nano))
	if err := c.call(ctx, "list_charges", http.MethodGet, path, "", nil, &out); err != nil {
		return nil, err
	}
	charges := make([]app.BankCharge, 0, len(out.Charges))
	for _, j := range out.Charges {
		ch, err := j.toApp()
		if err != nil {
			return nil, err
		}
		charges = append(charges, ch)
	}
	return charges, nil
}

// errAttemptTimeout is one attempt running out of time. It deliberately does NOT wrap
// context.DeadlineExceeded, so it is not confused with the caller's own deadline.
var errAttemptTimeout = errors.New("bank attempt timed out")

// retryableError is a failure worth another attempt.
type retryableError struct{ msg string }

func (e retryableError) Error() string { return e.msg }

func (c *Client) call(ctx context.Context, op, method, path, idemKey string, body []byte, out any) error {
	err := resilience.Retry(ctx, c.cfg.Retry, func(ctx context.Context, attempt int) error {
		done, err := c.breaker.Allow()
		if err != nil {
			c.metrics.requests.WithLabelValues(op, "circuit_open").Inc()
			return resilience.Permanent(fmt.Errorf("%w: %w", app.ErrBankUnavailable, err))
		}
		outcome, err := c.attempt(ctx, op, method, path, idemKey, body, out)
		done(outcome)
		if err != nil {
			c.logger.DebugContext(ctx, "bank attempt failed", slog.String("op", op), slog.Int("attempt", attempt), slog.Any("error", err))
		}
		return err
	})
	if err == nil {
		return nil
	}
	switch {
	case errors.Is(err, app.ErrBankChargeNotFound), errors.Is(err, app.ErrBankUnavailable):
		return err
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return fmt.Errorf("bank %s: %w", op, err) // our caller ran out of time: outcome unknown
	case resilience.IsPermanent(err):
		return fmt.Errorf("bank %s: %w", op, err) // a bug: bad request, unexpected answer
	default:
		return fmt.Errorf("%w: %s: %w", app.ErrBankUnavailable, op, err) // retries exhausted
	}
}

// attempt makes one HTTP request and classifies the result for both the retry loop and the breaker.
func (c *Client) attempt(ctx context.Context, op, method, path, idemKey string, body []byte, out any) (resilience.Outcome, error) {
	actx, cancel := context.WithTimeout(ctx, c.cfg.AttemptTimeout)
	defer cancel()

	ref, err := url.Parse(path)
	if err != nil {
		return resilience.Ignore, resilience.Permanent(err)
	}
	u := c.base.ResolveReference(ref)

	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(actx, method, u.String(), reader)
	if err != nil {
		return resilience.Ignore, resilience.Permanent(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}

	start := time.Now()
	resp, err := c.http.Do(req)
	c.metrics.duration.WithLabelValues(op).Observe(time.Since(start).Seconds())
	if err != nil {
		if ctx.Err() != nil { // our caller gave up: says nothing about the bank's health
			c.metrics.requests.WithLabelValues(op, "cancelled").Inc()
			return resilience.Ignore, ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) {
			c.metrics.requests.WithLabelValues(op, "timeout").Inc()
			return resilience.Failure, errAttemptTimeout
		}
		c.metrics.requests.WithLabelValues(op, "network_error").Inc()
		return resilience.Failure, retryableError{"bank request failed: " + err.Error()}
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		if ctx.Err() != nil {
			return resilience.Ignore, ctx.Err()
		}
		c.metrics.requests.WithLabelValues(op, "network_error").Inc()
		return resilience.Failure, retryableError{"read bank response: " + err.Error()}
	}

	switch {
	case resp.StatusCode < 300, resp.StatusCode == http.StatusPaymentRequired: // 402 = declined, still a charge
		if err := json.Unmarshal(data, out); err != nil {
			c.metrics.requests.WithLabelValues(op, "bad_response").Inc()
			return resilience.Success, resilience.Permanent(fmt.Errorf("decode bank response: %w", err))
		}
		outcome := "ok"
		if resp.StatusCode == http.StatusPaymentRequired {
			outcome = "declined"
		}
		c.metrics.requests.WithLabelValues(op, outcome).Inc()
		return resilience.Success, nil
	case resp.StatusCode == http.StatusNotFound:
		c.metrics.requests.WithLabelValues(op, "not_found").Inc()
		return resilience.Success, resilience.Permanent(app.ErrBankChargeNotFound)
	case resp.StatusCode == http.StatusConflict && op == "charge", resp.StatusCode == http.StatusTooManyRequests:
		// The bank is healthy but busy with the same key / rate limiting us: retry later.
		c.metrics.requests.WithLabelValues(op, "busy").Inc()
		return resilience.Success, retryableError{fmt.Sprintf("bank busy: %d", resp.StatusCode)}
	case resp.StatusCode >= 500:
		c.metrics.requests.WithLabelValues(op, "server_error").Inc()
		return resilience.Failure, retryableError{fmt.Sprintf("bank server error: %d", resp.StatusCode)}
	default: // other 4xx: our request is wrong; retrying cannot help
		c.metrics.requests.WithLabelValues(op, "client_error").Inc()
		return resilience.Success, resilience.Permanent(fmt.Errorf("bank rejected the request: %d %s", resp.StatusCode, bytes.TrimSpace(data)))
	}
}

type metrics struct {
	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	breakerState prometheus.Gauge
}

func newMetrics(reg prometheus.Registerer) *metrics {
	m := &metrics{
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "bank_requests_total",
			Help: "HTTP attempts to the bank, by operation and outcome.",
		}, []string{"operation", "outcome"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "bank_request_duration_seconds",
			Help:    "Duration of single HTTP attempts to the bank.",
			Buckets: []float64{.01, .025, .05, .1, .25, .5, 1, 2, 5},
		}, []string{"operation"}),
		breakerState: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "bank_circuit_breaker_state",
			Help: "State of the bank circuit breaker: 0 closed, 1 open, 2 half-open.",
		}),
	}
	reg.MustRegister(m.requests, m.duration, m.breakerState)
	return m
}
