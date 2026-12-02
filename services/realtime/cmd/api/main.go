// Command api runs the realtime service: it streams seat changes of an event to browsers over
// WebSocket (GET /v1/events/{id}/seats/live). Every replica reads the whole booking.seat-events
// topic, so a client may connect to any replica (ADR-0013).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/kafkax"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/realtime/internal/config"
	"github.com/huydevct/ticket-booking/services/realtime/internal/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("realtime stopped with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logx.New(os.Stdout, cfg.LogLevel)
	slog.SetDefault(logger)
	shutdownTracing, err := tracing.Setup(ctx, "realtime")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	kcfg := kafkax.Config{Brokers: cfg.Kafka.Brokers, ClientID: "realtime"}
	ensureCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	if err := kafkax.EnsureTopics(ensureCtx, kcfg, cfg.Kafka.Topic); err != nil {
		logger.Warn("could not create the seat events topic yet", slog.Any("error", err))
	}
	cancel()
	reader, err := kafkax.NewTailReader(kcfg, cfg.Kafka.Topic)
	if err != nil {
		return err
	}
	defer reader.Close()

	srv := server.New(cfg, reader, admin.NewRegistry(), logger)

	feedCtx, stopFeed := context.WithCancel(context.Background())
	var feedDone sync.WaitGroup
	feedDone.Go(func() { srv.Feed.Run(feedCtx) })

	public := &http.Server{Addr: cfg.HTTPAddr, Handler: srv.Handler, ReadHeaderTimeout: 5 * time.Second}
	admin := &http.Server{Addr: cfg.AdminAddr, Handler: srv.Admin, ReadHeaderTimeout: 5 * time.Second}
	errs := make(chan error, 2)
	for _, s := range []*http.Server{public, admin} {
		go func() {
			if err := s.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
				errs <- err
			}
		}()
	}
	logger.Info("realtime started", slog.String("addr", cfg.HTTPAddr), slog.String("admin", cfg.AdminAddr),
		slog.Any("brokers", cfg.Kafka.Brokers), slog.String("topic", cfg.Kafka.Topic))

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errs:
	}

	// Shutdown: refuse new connections, tell open ones to reconnect elsewhere (1001), then stop.
	// http.Server.Shutdown does not wait for hijacked (WebSocket) connections — ws.Shutdown does.
	logger.Info("shutting down", slog.Int64("connections", srv.WS.Connections()))
	shutdownCtx, cancel := context.WithTimeout(context.Background(), cfg.ShutdownTimeout)
	defer cancel()
	if err := srv.WS.Shutdown(shutdownCtx); err != nil {
		logger.Warn("websocket shutdown incomplete", slog.Any("error", err))
	}
	_ = public.Shutdown(shutdownCtx)
	_ = admin.Shutdown(shutdownCtx)
	stopFeed()
	feedDone.Wait()
	logger.Info("realtime stopped")
	return runErr
}
