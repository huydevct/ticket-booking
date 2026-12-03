// Command api runs the booking service HTTP API.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/valkey"
	"github.com/huydevct/ticket-booking/services/booking/internal/config"
	"github.com/huydevct/ticket-booking/services/booking/internal/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("booking-api stopped with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	// ctx is cancelled on the first SIGINT/SIGTERM.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.Load()
	if err != nil {
		return err
	}
	logger := logx.New(os.Stdout, cfg.LogLevel)
	slog.SetDefault(logger)
	shutdownTracing, err := tracing.Setup(ctx, "booking-api")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }() // flushes buffered spans

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pool, err := postgres.Connect(connectCtx, cfg.DB.URL, cfg.DB.MaxConns)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	var vk *redis.Client
	if cfg.Valkey.URL != "" {
		connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		vk, err = valkey.Connect(connectCtx, cfg.Valkey.URL)
		cancel()
		if err != nil {
			return err
		}
		defer vk.Close()
	} else {
		logger.WarnContext(ctx, "VALKEY_URL is not set: waiting rooms answer 503 and requests are not rate limited")
	}

	app, err := server.New(server.Deps{
		Config:         cfg,
		Pool:           pool,
		Valkey:         vk,
		Clock:          clock.System{},
		Logger:         logger,
		PasswordParams: authn.DefaultArgon2idParams,
		Registry:       admin.NewRegistry(),
	})
	if err != nil {
		return err
	}

	srv := &http.Server{
		Addr:              cfg.HTTP.Addr,
		Handler:           app.Handler,
		ReadHeaderTimeout: cfg.HTTP.ReadHeaderTimeout, // mitigates Slowloris
		ReadTimeout:       cfg.HTTP.ReadTimeout,
		WriteTimeout:      cfg.HTTP.WriteTimeout,
		IdleTimeout:       cfg.HTTP.IdleTimeout,
		ErrorLog:          slog.NewLogLogger(logger.Handler(), slog.LevelWarn),
	}

	adminSrv := &http.Server{Addr: cfg.HTTP.AdminAddr, Handler: app.Admin, ReadHeaderTimeout: 5 * time.Second}

	serveErr := make(chan error, 2)
	go func() {
		logger.Info("booking-api listening", slog.String("addr", cfg.HTTP.Addr), slog.String("admin", cfg.HTTP.AdminAddr),
			slog.Bool("docs", cfg.DocsEnabled), slog.String("hold_strategy", app.Orders.HolderName()),
			slog.Bool("trace_export", tracing.Exporting()))
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
	}()
	go func() {
		// pprof is served here: the admin port must never be exposed publicly.
		if err := adminSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- fmt.Errorf("admin server: %w", err)
		}
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	stop() // a second Ctrl+C now kills the process immediately

	// Graceful shutdown:
	// 1. report not-ready so the load balancer stops sending new traffic, and answer every request
	//    with "Connection: close" so clients drop their kept-alive connections to this instance,
	// 2. keep serving during ShutdownDelay while that propagates,
	// 3. stop accepting connections and wait for in-flight requests (bounded by ShutdownTimeout).
	logger.Info("shutdown started", slog.Duration("delay", cfg.HTTP.ShutdownDelay))
	app.Readiness.SetShuttingDown()
	time.Sleep(cfg.HTTP.ShutdownDelay)

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), cfg.HTTP.ShutdownTimeout)
	defer cancelShutdown()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	_ = adminSrv.Shutdown(shutdownCtx) // last, so /metrics can be scraped while draining
	logger.Info("shutdown complete")
	return nil
}
