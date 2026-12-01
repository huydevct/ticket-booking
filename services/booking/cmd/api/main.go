// Command api is the entrypoint of the booking service HTTP API.
//
// Phase 0 scaffold only — the real server (timeouts, graceful shutdown,
// health checks, ...) is built in Phase 1. See docs/ROADMAP.md.
package main

import (
	"log/slog"
	"os"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	logger.Info("booking-api scaffold: nothing to serve yet, see docs/ROADMAP.md Phase 1")
}
