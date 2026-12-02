// Command api runs the payment service gRPC API (plus /metrics and health on the admin port).
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huydevct/ticket-booking/pkg/admin"
	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("payment-api stopped with error", slog.Any("error", err))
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
	shutdownTracing, err := tracing.Setup(ctx, "payment-api")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()

	connectCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	pool, err := postgres.Connect(connectCtx, cfg.DB.URL, cfg.DB.MaxConns)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()

	srv, err := server.New(server.Deps{Config: cfg, Pool: pool, Clock: clock.System{}, Logger: logger, Registry: admin.NewRegistry()})
	if err != nil {
		return err
	}

	lis, err := (&net.ListenConfig{}).Listen(ctx, "tcp", cfg.GRPCAddr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", cfg.GRPCAddr, err)
	}
	admin := &http.Server{Addr: cfg.AdminAddr, Handler: srv.Admin, ReadHeaderTimeout: 5 * time.Second}

	errc := make(chan error, 2)
	go func() {
		logger.Info("payment-api listening", slog.String("grpc", cfg.GRPCAddr), slog.String("admin", cfg.AdminAddr),
			slog.String("bank", cfg.Bank.URL), slog.Bool("reflection", cfg.Reflection))
		errc <- srv.GRPC.Serve(lis)
	}()
	go func() {
		if err := admin.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errc <- fmt.Errorf("admin server: %w", err)
		}
	}()

	select {
	case err := <-errc:
		return fmt.Errorf("server stopped: %w", err)
	case <-ctx.Done():
	}
	stop()

	// Graceful shutdown: report NOT_SERVING to health checks, wait for load balancers to notice,
	// then stop accepting calls and let in-flight ones finish (bounded by ShutdownTimeout).
	logger.Info("shutdown started", slog.Duration("delay", cfg.ShutdownDelay))
	srv.Health.Shutdown()
	time.Sleep(cfg.ShutdownDelay)

	done := make(chan struct{})
	go func() { srv.GRPC.GracefulStop(); close(done) }()
	select {
	case <-done:
	case <-time.After(cfg.ShutdownTimeout):
		logger.Warn("graceful stop timed out; cancelling in-flight calls")
		srv.GRPC.Stop()
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = admin.Shutdown(shutdownCtx)
	logger.Info("shutdown complete")
	return nil
}
