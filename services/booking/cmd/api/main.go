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

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/authn"
	"github.com/huydevct/ticket-booking/services/booking/internal/adapter/paymentgrpc"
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
	}

	// Service token for calls to the payment service (see pkg/svcauth).
	signer, err := svcauth.NewSigner(svcauth.SignerConfig{
		Secret: []byte(cfg.Payment.InternalAuthSecret), Service: "booking", Audience: "payment", TTL: 5 * time.Minute,
	})
	if err != nil {
		return err
	}
	paymentConn, err := paymentgrpc.Dial(cfg.Payment.Addr, signer)
	if err != nil {
		return err
	}
	defer paymentConn.Close()

	app, err := server.New(server.Deps{
		Config:         cfg,
		Pool:           pool,
		Valkey:         vk,
		Payments:       paymentgrpc.New(paymentConn, cfg.Payment.Timeout),
		Clock:          clock.System{},
		Logger:         logger,
		PasswordParams: authn.DefaultArgon2idParams,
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

	serveErr := make(chan error, 1)
	go func() {
		logger.Info("booking-api listening", slog.String("addr", cfg.HTTP.Addr), slog.Bool("docs", cfg.DocsEnabled),
			slog.String("hold_strategy", app.Orders.HolderName()), slog.String("payment", cfg.Payment.Addr))
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			serveErr <- err
		}
		close(serveErr)
	}()

	select {
	case err := <-serveErr:
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	stop() // a second Ctrl+C now kills the process immediately

	// Graceful shutdown:
	// 1. report not-ready so the load balancer stops sending new traffic,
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
	logger.Info("shutdown complete")
	return nil
}
