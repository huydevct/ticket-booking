// Package ws serves the live seat map of an event over WebSocket.
//
// Protocol (server → client only, JSON text messages):
//
//	{"type":"subscribed","event_id":"…"}                                  once, as soon as updates flow
//	{"type":"seats_changed","event_id":"…","seats":[{"seat_id":"…","status":"held","version":3}]}
//
// A client connects, waits for "subscribed", then loads the seat map over REST
// (GET /v1/events/{id}/seats, every seat has a version) and applies an update to a seat only if
// its version is higher than the one it has. Updates received before the snapshot are merged the
// same way, so nothing is lost between the two (ADR-0013).
//
// Data messages from the client are not expected: one closes the connection (policy violation).
//
// Closing: on shutdown the server sends 1001 (going away). A client that falls behind is dropped
// without a close frame — its socket is likely full, and a close handshake would wait on it for
// seconds. Clients must therefore treat every unexpected close the same way: reconnect (with
// backoff and jitter) and reload the seat map.
package ws

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/google/uuid"

	"github.com/huydevct/ticket-booking/services/realtime/internal/hub"
)

// Config tunes the connections.
type Config struct {
	PingInterval   time.Duration // how often the server pings an idle connection
	PingTimeout    time.Duration // a pong must arrive within this, or the peer is considered gone
	WriteTimeout   time.Duration // a single message must be written within this
	MaxConnections int           // above this, new connections get 503
	AllowedOrigins []string      // browser origins allowed besides the same origin (host patterns)
}

// Close reasons, used in metrics.
const (
	ReasonClient   = "client_closed" // the client closed or the network dropped the connection
	ReasonSlow     = "slow_consumer" // the client could not keep up (buffer full)
	ReasonPing     = "ping_timeout"  // no pong in time
	ReasonWrite    = "write_failed"
	ReasonProtocol = "protocol_violation" // the client sent a data message
	ReasonShutdown = "shutdown"
)

// Metrics observes connections.
type Metrics interface {
	Opened()
	Closed(reason string)
	Rejected(reason string)
}

// Handler accepts WebSocket connections and streams the hub's messages to them.
type Handler struct {
	cfg     Config
	hub     *hub.Hub
	logger  *slog.Logger
	metrics Metrics

	conns atomic.Int64
	wg    sync.WaitGroup // open connections, for Shutdown
	done  chan struct{}  // closed by Shutdown

	mu     sync.Mutex // orders wg.Add against Shutdown's wg.Wait
	closed bool
}

// New returns a Handler.
func New(cfg Config, h *hub.Hub, logger *slog.Logger, metrics Metrics) *Handler {
	return &Handler{cfg: cfg, hub: h, logger: logger, metrics: metrics, done: make(chan struct{})}
}

// Connections returns the number of open connections.
func (h *Handler) Connections() int64 { return h.conns.Load() }

// ServeHTTP handles GET /v1/events/{id}/seats/live.
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	eventID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		http.Error(w, "event id must be a UUID", http.StatusBadRequest)
		return
	}
	if !h.track() {
		h.metrics.Rejected("shutting_down")
		w.Header().Set("Retry-After", "1")
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	defer h.wg.Done()
	if n := h.conns.Add(1); h.cfg.MaxConnections > 0 && n > int64(h.cfg.MaxConnections) {
		h.conns.Add(-1)
		h.metrics.Rejected("max_connections")
		w.Header().Set("Retry-After", "5")
		http.Error(w, "too many connections", http.StatusServiceUnavailable)
		return
	}
	defer h.conns.Add(-1)

	c, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: h.cfg.AllowedOrigins})
	if err != nil {
		h.metrics.Rejected("handshake") // Accept has already written the error response
		return
	}
	defer func() { _ = c.CloseNow() }()

	h.metrics.Opened()
	reason := h.stream(r.Context(), c, eventID.String())
	h.metrics.Closed(reason)
	h.logger.DebugContext(r.Context(), "websocket closed", slog.String("event_id", eventID.String()), slog.String("reason", reason))
}

// stream runs the connection: this goroutine writes, a reader goroutine processes incoming frames
// (pongs and close are handled inside Read) so that Ping works and a leaving peer is noticed at once.
func (h *Handler) stream(reqCtx context.Context, c *websocket.Conn, eventID string) string {
	sub := h.hub.Subscribe(eventID)
	defer h.hub.Unsubscribe(sub)

	// Detached from the request context: a hijacked connection outlives net/http's bookkeeping;
	// shutdown goes through h.done. ctx ends when the reader stops (peer gone or data message).
	ctx, violated, readDone := readLoop(context.WithoutCancel(reqCtx), c)
	defer func() {
		_ = c.CloseNow() // no-op if already closed; unblocks the reader
		<-readDone
	}()

	hello, _ := json.Marshal(map[string]string{"type": "subscribed", "event_id": eventID})
	if err := h.write(ctx, c, hello); err != nil {
		return ReasonWrite
	}

	ping := time.NewTicker(h.cfg.PingInterval)
	defer ping.Stop()
	for {
		select {
		case <-ctx.Done():
			if violated.Load() {
				_ = c.Close(websocket.StatusPolicyViolation, "this endpoint does not accept messages")
				return ReasonProtocol
			}
			return ReasonClient
		case <-h.done:
			_ = c.Close(websocket.StatusGoingAway, "server shutting down; reconnect")
			return ReasonShutdown
		case <-sub.Dropped():
			// Updates were lost; the client reconnects and reloads. No close handshake (see package doc).
			_ = c.CloseNow()
			return ReasonSlow
		case msg := <-sub.Messages():
			if err := h.write(ctx, c, msg); err != nil {
				if ctx.Err() != nil {
					return ReasonClient
				}
				return ReasonWrite
			}
		case <-ping.C:
			pctx, cancel := context.WithTimeout(ctx, h.cfg.PingTimeout)
			err := c.Ping(pctx)
			cancel()
			if err != nil {
				if ctx.Err() != nil {
					return ReasonClient
				}
				return ReasonPing
			}
		}
	}
}

// maxClientMessage bounds what a client may send; we expect nothing but control frames.
const maxClientMessage = 512

// readLoop reads until the connection fails or the client sends a data message (not part of the
// protocol: violated is set). The returned context is cancelled when it stops; done is closed when
// the goroutine has exited.
//
// It reads whole messages with Read (not CloseRead): CloseRead closes the connection from inside
// its own reader while still holding the read lock, which stalls the close handshake for seconds.
func readLoop(parent context.Context, c *websocket.Conn) (ctx context.Context, violated *atomic.Bool, done <-chan struct{}) {
	c.SetReadLimit(maxClientMessage)
	ctx, cancel := context.WithCancel(parent)
	violated = &atomic.Bool{}
	d := make(chan struct{})
	go func() {
		defer close(d)
		defer cancel()
		if _, _, err := c.Read(ctx); err == nil {
			violated.Store(true)
		}
	}()
	return ctx, violated, d
}

// track registers a new connection unless Shutdown has begun. Taking the lock guarantees no
// wg.Add happens once Shutdown may be waiting.
func (h *Handler) track() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return false
	}
	h.wg.Add(1)
	return true
}

func (h *Handler) write(ctx context.Context, c *websocket.Conn, msg []byte) error {
	wctx, cancel := context.WithTimeout(ctx, h.cfg.WriteTimeout)
	defer cancel()
	return c.Write(wctx, websocket.MessageText, msg)
}

// Shutdown tells every connection to close (1001 Going Away, so clients reconnect to another
// replica) and waits until they have, or until ctx ends. New connections are refused.
func (h *Handler) Shutdown(ctx context.Context) error {
	h.mu.Lock()
	if !h.closed {
		h.closed = true
		close(h.done)
	}
	h.mu.Unlock()
	finished := make(chan struct{})
	go func() {
		h.wg.Wait()
		close(finished)
	}()
	select {
	case <-finished:
		return nil
	case <-ctx.Done():
		return errors.New("websocket shutdown: " + strconv.FormatInt(h.conns.Load(), 10) + " connections still open: " + ctx.Err().Error())
	}
}
