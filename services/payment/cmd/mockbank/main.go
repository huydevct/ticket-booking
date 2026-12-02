// Command mockbank runs the mock bank: an HTTP card acquirer with random latency and failures.
// Change its faults at runtime with PUT /admin/faults (see docs/payments.md).
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/tracing"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

func main() {
	if err := run(); err != nil {
		slog.Error("mockbank stopped with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadMockBank()
	if err != nil {
		return err
	}
	logger := logx.New(os.Stdout, cfg.LogLevel)
	shutdownTracing, err := tracing.Setup(ctx, "mockbank")
	if err != nil {
		return err
	}
	defer func() { _ = shutdownTracing(context.Background()) }()
	bank, err := mockbank.New(cfg.Faults(), logger)
	if err != nil {
		return err
	}
	// The server span shows the bank's injected latency and hangs inside the payment worker's trace.
	srv := &http.Server{Addr: cfg.Addr, Handler: tracing.Handler(bank, "mockbank"), ReadHeaderTimeout: 5 * time.Second}
	errc := make(chan error, 1)
	go func() {
		logger.Info("mockbank listening", slog.String("addr", cfg.Addr), slog.Any("faults", cfg.Faults()))
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	select {
	case err := <-errc:
		return err
	case <-ctx.Done():
	}
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx) // hanging requests are simply cut off
	return nil
}
