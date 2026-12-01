# Development

Working conventions for this repo. For setup and running, see [getting-started.md](getting-started.md).

## Repository layout

```
ticket-booking/
├── go.work                 # Go workspace — lists every module
├── services/
│   └── booking/            # booking service module
│       ├── cmd/api/
│       └── migrations/
├── docs/                   # documentation + ADRs
├── compose.yaml            # local infrastructure
├── Makefile                # all dev commands
├── .golangci.yml           # lint/format configuration
├── .env.example            # local configuration template
└── bin/                    # installed tools (git-ignored)
```

## Make targets

Run `make` (or `make help`) for the full list.

| Group | Target | Description |
|---|---|---|
| Tools | `tools` | Install pinned tools into `./bin` |
| Infrastructure | `up` / `down` / `nuke` | Start / stop / stop and delete data |
| | `ps`, `logs s=<svc>`, `psql` | Status, logs, open a psql shell |
| Dev | `run SERVICE=<svc>` | Run a service's API |
| | `build`, `tidy` | Build / `go mod tidy` every module |
| Quality | `fmt`, `lint`, `test`, `cover`, `check` | Format, lint, test, coverage, lint + test |
| Migrations | `migrate-create name=<x>`, `migrate-up`, `migrate-down`, `migrate-status` | Manage migrations (goose) |
| Cleanup | `clean` | Remove `coverage/`, `dist/` |

`build`, `tidy`, `fmt`, `lint`, `test` and `cover` loop over **every module** in `go.work`.

## Tooling

| Tool | Version | Used for |
|---|---|---|
| golangci-lint | v2.15.0 | Linting + formatting |
| goose | v3.30.2 | Database migrations |
| sqlc | v1.31.1 | Generating type-safe Go code from SQL |

Versions are pinned in the `Makefile`. To upgrade, change the `*_VERSION` variable and run `make tools` — the tool reinstalls automatically thanks to the `bin/.<tool>-<version>` stamp file.

## Adding a new module / service

```bash
mkdir -p services/<name>/cmd/api
cd services/<name> && go mod init github.com/huydevct/ticket-booking/services/<name> && cd -
go work use ./services/<name>
```

The new module is picked up by `make lint/test/build` automatically.

## Code style

- Formatting: **gofumpt** + **goimports** (`make fmt`). Internal imports (`github.com/huydevct/ticket-booking/...`) go in their own group.
- Linting: see `.golangci.yml`. Notable rules:
  - `errorlint` — use `errors.Is`/`errors.As` and `%w`.
  - `noctx`, `contextcheck` — every I/O call takes a `context.Context`.
  - `sqlclosecheck`, `rowserrcheck`, `bodyclose` — close your resources.
  - `gosec` — common security issues.
- Logging: `log/slog` with the JSON handler.

## Testing

- Always run with `-race`.
- Prefer **table-driven tests** with `t.Run`.
- Domain logic is covered by plain unit tests, no database needed.
- Time-dependent code takes a `Clock` interface instead of calling `time.Now()` directly.

## Database migrations

- Each service has its own `migrations/` directory; pick the service with `SERVICE=<svc>`.
- Create one: `make migrate-create name=create_events` → `NNNNN_create_events.sql` (sequential numbering).
- Every file contains both `-- +goose Up` and `-- +goose Down`.
- Never edit a merged migration — add a new one instead.

## Architecture Decision Records

- Record significant architecture decisions in `docs/adr/NNNN-<title>.md` using the [template](adr/0000-template.md).
- Do not edit an `Accepted` ADR; to change a decision, write a new ADR and mark the old one `Superseded`.
- Add new ADRs to the table in [architecture.md](architecture.md#architecture-decisions).
- ADRs (and `ROADMAP.md`) are written in Vietnamese; all other documentation is in English.

## Documentation

Docs are organized **by topic**, not by phase. When code changes, update the matching topic file in the same PR:

| Change | Update |
|---|---|
| New service, infrastructure component or data flow | `architecture.md` |
| New/changed environment variable or port | `configuration.md` |
| New Make target, tool or convention | `development.md` |
| Changed setup/run steps | `getting-started.md`, `README.md` |
| Architecture decision | New ADR + table in `architecture.md` |

When a new topic appears, create a new file in `docs/` and link it from the table in `README.md` (expected: `api.md`, `deployment.md`, `ci-cd.md`, `observability.md`, `operations.md`).
