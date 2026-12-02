// Command worker runs the reconciliation job: it settles payments whose outcome was unknown,
// compares our payments with the bank and checks the ledger, every RECONCILE_INTERVAL.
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

	"github.com/prometheus/client_golang/prometheus"

	"github.com/huydevct/ticket-booking/pkg/clock"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/services/payment/internal/adapter/postgres"
	"github.com/huydevct/ticket-booking/services/payment/internal/app"
	"github.com/huydevct/ticket-booking/services/payment/internal/config"
	"github.com/huydevct/ticket-booking/services/payment/internal/server"
)

func main() {
	if err := run(); err != nil {
		slog.Error("payment-worker stopped with error", slog.Any("error", err))
		os.Exit(1)
	}
}

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := config.LoadWorker()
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

	reg := server.NewRegistry()
	findings := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "reconciliation_findings_total",
		Help: "Findings of the reconciliation job, by kind.",
	}, []string{"kind"})
	runs := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "reconciliation_runs_total",
		Help: "Reconciliation runs, by result.",
	}, []string{"result"})
	reg.MustRegister(findings, runs)

	bankClient, err := server.NewBank(cfg.Bank, reg, logger)
	if err != nil {
		return err
	}
	svc := server.NewService(pool, bankClient, clock.System{}, logger, time.Minute)
	reconciler := app.NewReconciler(svc, app.ReconcilerConfig{
		PendingGrace: cfg.PendingGrace, AbandonAfter: cfg.AbandonAfter, Window: cfg.Window, BatchSize: cfg.BatchSize,
	}, logger)

	admin := &http.Server{Addr: cfg.AdminAddr, Handler: server.AdminHandler(reg, pool.Ping), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		if err := admin.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin server stopped", slog.Any("error", err))
		}
	}()
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = admin.Shutdown(shutdownCtx)
	}()

	logger.Info("payment-worker started", slog.Duration("interval", cfg.Interval), slog.String("admin", cfg.AdminAddr))
	ticker := time.NewTicker(cfg.Interval)
	defer ticker.Stop()
	for {
		// A run is not interrupted half-way by SIGTERM: each step is idempotent, but finishing the
		// current one keeps the logs and metrics consistent.
		runCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cfg.Interval+time.Minute)
		rep, err := reconciler.Run(runCtx)
		cancel()
		for kind, n := range rep.Counts {
			findings.WithLabelValues(kind).Add(float64(n))
		}
		switch {
		case err != nil:
			runs.WithLabelValues("error").Inc()
			logger.Error("reconciliation failed", slog.Any("error", err))
		case rep.NeedsAttention():
			runs.WithLabelValues("needs_attention").Inc()
			logger.Error("reconciliation found problems", slog.Any("counts", rep.Counts))
		default:
			runs.WithLabelValues("ok").Inc()
			logger.Info("reconciliation done", slog.Any("counts", rep.Counts))
		}

		select {
		case <-ctx.Done():
			logger.Info("payment-worker stopped")
			return nil
		case <-ticker.C:
		}
	}
}
