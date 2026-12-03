// Package httpapi exposes the booking use cases over HTTP/JSON.
package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/booking/api"
	"github.com/huydevct/ticket-booking/services/booking/internal/app"
	"github.com/huydevct/ticket-booking/services/booking/internal/domain"
)

// Options configures the HTTP handler.
type Options struct {
	Auth     *app.AuthService
	Catalog  *app.CatalogService
	Orders   *app.OrderService
	Queue    *app.QueueService
	Verifier TokenVerifier
	// Limiter limits the write endpoints of a buyer per user (token bucket); nil disables it.
	Limiter   app.RateLimiter
	Readiness *Readiness
	// Metrics records RED metrics per route; nil records nothing (unit tests).
	Metrics     *Metrics
	Clock       app.Clock
	Logger      *slog.Logger
	DocsEnabled bool // serve Swagger UI at /docs and the spec at /openapi.yaml
}

type handler struct {
	Options
}

// New returns the root HTTP handler with all routes and middleware.
func New(o Options) http.Handler {
	h := &handler{Options: o}
	mux := http.NewServeMux()

	// Operational endpoints.
	mux.HandleFunc("GET /healthz", h.healthz)
	mux.HandleFunc("GET /readyz", o.Readiness.handle)
	if o.DocsEnabled {
		mux.HandleFunc("GET /openapi.yaml", serveSpec)
		mux.HandleFunc("GET /docs", serveSwaggerUI)
	}

	// Auth.
	mux.Handle("POST /v1/auth/register", h.api(h.register))
	mux.Handle("POST /v1/auth/login", h.api(h.login))
	mux.Handle("POST /v1/auth/refresh", h.api(h.refresh))
	mux.Handle("POST /v1/auth/logout", h.api(h.logout))
	mux.Handle("GET /v1/me", h.api(h.me))

	// Venues.
	mux.Handle("POST /v1/venues", h.api(h.createVenue))
	mux.Handle("GET /v1/venues", h.api(h.listVenues))
	mux.Handle("GET /v1/venues/{id}", h.api(h.getVenue))

	// Events and seats.
	mux.Handle("POST /v1/events", h.api(h.createEvent))
	mux.Handle("GET /v1/events", h.api(h.listEvents))
	mux.Handle("GET /v1/events/{id}", h.api(h.getEvent))
	mux.Handle("PUT /v1/events/{id}", h.api(h.updateEvent))
	mux.Handle("POST /v1/events/{id}/publish", h.api(h.publishEvent))
	mux.Handle("POST /v1/events/{id}/cancel", h.api(h.cancelEvent))
	mux.Handle("POST /v1/events/{id}/seats", h.api(h.addSeats))
	mux.Handle("GET /v1/events/{id}/seats", h.api(h.listSeats))

	// Waiting room of flash-sale events.
	mux.Handle("POST /v1/events/{id}/queue", h.limited(h.api(h.joinQueue)))
	mux.Handle("GET /v1/events/{id}/queue", h.api(h.queueStatus))

	// Orders (seat holds). Writes are rate limited per user.
	mux.Handle("POST /v1/orders", h.limited(h.api(h.placeOrder)))
	mux.Handle("GET /v1/orders/{id}", h.api(h.getOrder))
	mux.Handle("POST /v1/orders/{id}/confirm", h.limited(h.api(h.confirmOrder)))
	mux.Handle("POST /v1/orders/{id}/cancel", h.limited(h.api(h.cancelOrder)))

	// Outermost first: every request gets an ID and a span, is logged, and panics are recovered.
	root := capturePattern(mux)
	root = authenticate(o.Verifier, o.Logger)(root)
	root = securityHeaders(root)
	root = recoverer(o.Logger)(root)
	root = accessLog(o.Logger)(root)
	if o.Metrics != nil {
		root = o.Metrics.instrument(root)
	}
	root = traceRequests(root)
	root = requestID(root)
	root = o.Readiness.closeConnectionsWhenDraining(root)
	return root
}

// api adapts an error-returning handler: errors are rendered as RFC 9457 problems.
func (h *handler) api(fn func(w http.ResponseWriter, r *http.Request) error) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeError(w, r, h.Logger, err)
		}
	})
}

// ---- health ----

func (h *handler) healthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// Readiness reports whether the instance should receive traffic.
// It turns unready as soon as shutdown starts, so load balancers stop routing to it
// before the server stops accepting connections.
type Readiness struct {
	shuttingDown atomic.Bool
	check        func(ctx context.Context) error
	logger       *slog.Logger
}

// NewReadiness returns a Readiness that runs check (e.g. a database ping) on every probe.
func NewReadiness(check func(ctx context.Context) error, logger *slog.Logger) *Readiness {
	return &Readiness{check: check, logger: logger}
}

// closeConnectionsWhenDraining answers with "Connection: close" once shutdown has started, so
// clients close their kept-alive connections themselves and open new ones — through the load
// balancer, to another instance. Without it, http.Server.Shutdown closes idle connections from
// the server side, and a client that sends a request on one at that moment gets EOF or a reset
// (measured: ~1 failed request per rollout, see docs/kubernetes.md › Zero-downtime rollouts).
func (rd *Readiness) closeConnectionsWhenDraining(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if rd.shuttingDown.Load() {
			w.Header().Set("Connection", "close")
		}
		next.ServeHTTP(w, r)
	})
}

// SetShuttingDown marks the instance as not ready.
func (rd *Readiness) SetShuttingDown() { rd.shuttingDown.Store(true) }

// Check returns nil when the instance is ready (used by the admin port's /readyz).
func (rd *Readiness) Check(ctx context.Context) error {
	if rd.shuttingDown.Load() {
		return errors.New("shutting down")
	}
	return rd.check(ctx)
}

func (rd *Readiness) handle(w http.ResponseWriter, r *http.Request) {
	if rd.shuttingDown.Load() {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "shutting_down"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := rd.check(ctx); err != nil {
		rd.logger.WarnContext(ctx, "readiness check failed", slog.Any("error", err))
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

// ---- docs ----

func serveSpec(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/yaml")
	_, _ = w.Write(api.OpenAPI)
}

func serveSwaggerUI(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write([]byte(swaggerUIPage))
}

// swaggerUIPage loads a pinned Swagger UI from a CDN and points it at /openapi.yaml.
const swaggerUIPage = `<!doctype html>
<html lang="en">
<head>
  <meta charset="utf-8">
  <meta name="viewport" content="width=device-width, initial-scale=1">
  <title>Ticket Booking API</title>
  <link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui.css">
</head>
<body>
  <div id="swagger-ui"></div>
  <script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5.17.14/swagger-ui-bundle.js" crossorigin></script>
  <script>
    window.ui = SwaggerUIBundle({ url: "/openapi.yaml", dom_id: "#swagger-ui", persistAuthorization: true });
  </script>
</body>
</html>`

// ---- auth ----

func (h *handler) register(w http.ResponseWriter, r *http.Request) error {
	var req credentialsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	u, err := h.Auth.Register(r.Context(), req.Email, req.Password)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, toUserResponse(u))
	return nil
}

func (h *handler) login(w http.ResponseWriter, r *http.Request) error {
	var req credentialsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	pair, err := h.Auth.Login(r.Context(), req.Email, req.Password)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toTokenResponse(pair, h.Clock.Now()))
	return nil
}

func (h *handler) refresh(w http.ResponseWriter, r *http.Request) error {
	var req refreshRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if req.RefreshToken == "" {
		return domain.Invalid("refresh_token", "is required")
	}
	pair, err := h.Auth.Refresh(r.Context(), req.RefreshToken)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toTokenResponse(pair, h.Clock.Now()))
	return nil
}

func (h *handler) logout(w http.ResponseWriter, r *http.Request) error {
	var req refreshRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	if req.RefreshToken == "" {
		return domain.Invalid("refresh_token", "is required")
	}
	if err := h.Auth.Logout(r.Context(), req.RefreshToken); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (h *handler) me(w http.ResponseWriter, r *http.Request) error {
	u, err := h.Auth.Me(r.Context(), principalFrom(r.Context()))
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toUserResponse(u))
	return nil
}

// ---- venues ----

func (h *handler) createVenue(w http.ResponseWriter, r *http.Request) error {
	var req venueRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	v, err := h.Catalog.CreateVenue(r.Context(), principalFrom(r.Context()), domain.VenueDetails{Name: req.Name, Address: req.Address})
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/venues/"+v.ID.String())
	writeJSON(w, http.StatusCreated, toVenueResponse(v))
	return nil
}

func (h *handler) getVenue(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	v, err := h.Catalog.GetVenue(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toVenueResponse(v))
	return nil
}

type venueCursor struct {
	ID uuid.UUID `json:"i"`
}

func (h *handler) listVenues(w http.ResponseWriter, r *http.Request) error {
	limit, err := queryLimit(r)
	if err != nil {
		return err
	}
	var (
		cur   venueCursor
		after *uuid.UUID
	)
	if ok, err := decodeCursor(r, &cur); err != nil {
		return err
	} else if ok {
		after = &cur.ID
	}

	venues, next, err := h.Catalog.ListVenues(r.Context(), principalFrom(r.Context()), after, limit)
	if err != nil {
		return err
	}
	resp := listResponse[venueResponse]{Items: mapSlice(venues, toVenueResponse)}
	if next != nil {
		resp.NextCursor = encodeCursor(venueCursor{ID: *next})
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

// ---- events ----

func (h *handler) createEvent(w http.ResponseWriter, r *http.Request) error {
	var req createEventRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	e, err := h.Catalog.CreateEvent(r.Context(), principalFrom(r.Context()), req.VenueID, req.toDomain(), req.Currency)
	if err != nil {
		return err
	}
	w.Header().Set("Location", "/v1/events/"+e.ID.String())
	writeJSON(w, http.StatusCreated, toEventResponse(e))
	return nil
}

func (h *handler) getEvent(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	e, err := h.Catalog.GetEvent(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toEventResponse(e))
	return nil
}

func (h *handler) listEvents(w http.ResponseWriter, r *http.Request) error {
	var q app.ListEventsQuery
	var err error
	if q.Limit, err = queryLimit(r); err != nil {
		return err
	}
	if s := r.URL.Query().Get("status"); s != "" {
		st, err := domain.ParseEventStatus(s)
		if err != nil {
			return err
		}
		q.Status = &st
	}
	var cur app.EventCursor
	if ok, err := decodeCursor(r, &cur); err != nil {
		return err
	} else if ok {
		q.After = &cur
	}

	events, next, err := h.Catalog.ListEvents(r.Context(), principalFrom(r.Context()), q)
	if err != nil {
		return err
	}
	resp := listResponse[eventResponse]{Items: mapSlice(events, toEventResponse)}
	if next != nil {
		resp.NextCursor = encodeCursor(next)
	}
	writeJSON(w, http.StatusOK, resp)
	return nil
}

func (h *handler) updateEvent(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var req eventDetailsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	e, err := h.Catalog.UpdateEvent(r.Context(), principalFrom(r.Context()), id, req.toDomain())
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toEventResponse(e))
	return nil
}

func (h *handler) publishEvent(w http.ResponseWriter, r *http.Request) error {
	return h.eventAction(w, r, h.Catalog.PublishEvent)
}

func (h *handler) cancelEvent(w http.ResponseWriter, r *http.Request) error {
	return h.eventAction(w, r, h.Catalog.CancelEvent)
}

func (h *handler) eventAction(w http.ResponseWriter, r *http.Request,
	action func(context.Context, app.Principal, uuid.UUID) (domain.Event, error),
) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	e, err := action(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toEventResponse(e))
	return nil
}

// ---- seats ----

func (h *handler) addSeats(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	var req addSeatsRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	rows := make([]domain.SeatRow, len(req.Rows))
	for i, row := range req.Rows {
		rows[i] = domain.SeatRow{Section: row.Section, Row: row.Row, FromNumber: row.From, ToNumber: row.To, PriceAmount: row.Price}
	}
	seats, err := h.Catalog.AddSeats(r.Context(), principalFrom(r.Context()), id, rows)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusCreated, toSeatsResponse(id, seats, h.Clock.Now()))
	return nil
}

func (h *handler) listSeats(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	seats, err := h.Catalog.ListSeats(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toSeatsResponse(id, seats, h.Clock.Now()))
	return nil
}

// ---- orders ----

func (h *handler) placeOrder(w http.ResponseWriter, r *http.Request) error {
	var req placeOrderRequest
	if err := decodeJSON(w, r, &req); err != nil {
		return err
	}
	o, replayed, err := h.Orders.PlaceOrder(r.Context(), principalFrom(r.Context()), app.PlaceOrderInput{
		EventID:        req.EventID,
		SeatIDs:        req.SeatIDs,
		IdempotencyKey: r.Header.Get("Idempotency-Key"),
		AdmissionToken: r.Header.Get("Admission-Token"),
	})
	if err != nil {
		return err
	}
	if replayed {
		// Same status and body as the first response; the header tells the client it is a replay.
		w.Header().Set("Idempotent-Replayed", "true")
	}
	w.Header().Set("Location", "/v1/orders/"+o.ID.String())
	writeJSON(w, http.StatusCreated, toOrderResponse(o))
	return nil
}

func (h *handler) getOrder(w http.ResponseWriter, r *http.Request) error {
	return h.orderAction(w, r, h.Orders.GetOrder)
}

// confirmOrder answers 202 Accepted while the payment saga runs (status "confirming"; poll
// GET /v1/orders/{id}) and 200 once the order is confirmed.
func (h *handler) confirmOrder(w http.ResponseWriter, r *http.Request) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	o, err := h.Orders.ConfirmOrder(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	code := http.StatusOK
	if o.Status == domain.OrderConfirming {
		code = http.StatusAccepted
		w.Header().Set("Location", "/v1/orders/"+o.ID.String())
		w.Header().Set("Retry-After", "1")
	}
	writeJSON(w, code, toOrderResponse(o))
	return nil
}

func (h *handler) cancelOrder(w http.ResponseWriter, r *http.Request) error {
	return h.orderAction(w, r, h.Orders.CancelOrder)
}

func (h *handler) orderAction(w http.ResponseWriter, r *http.Request,
	action func(context.Context, app.Principal, uuid.UUID) (domain.Order, error),
) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	o, err := action(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	writeJSON(w, http.StatusOK, toOrderResponse(o))
	return nil
}

// ---- waiting room ----

func (h *handler) joinQueue(w http.ResponseWriter, r *http.Request) error {
	return h.queueAction(w, r, h.Queue.Join)
}

func (h *handler) queueStatus(w http.ResponseWriter, r *http.Request) error {
	return h.queueAction(w, r, h.Queue.Status)
}

func (h *handler) queueAction(w http.ResponseWriter, r *http.Request,
	fn func(ctx context.Context, p app.Principal, eventID uuid.UUID) (app.QueueStatus, error),
) error {
	id, err := pathID(r)
	if err != nil {
		return err
	}
	st, err := fn(r.Context(), principalFrom(r.Context()), id)
	if err != nil {
		return err
	}
	if !st.Place.Admitted {
		// Tell the client when its place is worth asking about again.
		w.Header().Set("Retry-After", strconv.Itoa(max(1, int(math.Ceil(st.Place.Wait.Seconds())))))
	}
	writeJSON(w, http.StatusOK, toQueueResponse(st))
	return nil
}
