# Development

Working conventions for this repo. For setup and running, see [getting-started.md](getting-started.md).

## Repository layout

```
ticket-booking/
├── go.work                     # Go workspace — lists every module
├── services/
│   └── booking/                # booking service module
│       ├── cmd/api/            # entrypoint
│       ├── api/openapi.yaml    # HTTP contract
│       ├── internal/           # domain, app, adapters, ... (see architecture.md)
│       ├── migrations/         # goose SQL migrations
│       ├── sqlc.yaml           # sqlc configuration
│       ├── api.http            # manual requests (REST Client)
│       └── .env.example        # service config template
├── docs/                       # documentation + ADRs
├── compose.yaml                # local infrastructure
├── Makefile                    # all dev commands
├── .golangci.yml               # lint/format configuration
├── .env.example                # infrastructure config template
├── bin/                        # installed tools (git-ignored)
└── dist/                       # built binaries (git-ignored)
```

## Make targets

Run `make` (or `make help`) for the full list.

| Group | Target | Description |
|---|---|---|
| Tools | `tools` | Install pinned tools into `./bin` |
| Infrastructure | `up` / `down` / `nuke` | Start / stop / stop and delete data |
| | `ps`, `logs s=<svc>`, `psql` | Status, logs, open a psql shell |
| Dev | `run SERVICE=<svc>` | Run a service's API with `services/<svc>/.env` |
| | `generate SERVICE=<svc>` | Regenerate sqlc code |
| | `promote-admin email=<x>` | Give a registered user the admin role |
| | `build`, `build-bin`, `tidy` | Compile all / build a binary into `dist/` / `go mod tidy` all |
| Quality | `fmt`, `lint`, `test`, `test-unit`, `cover`, `check` | Format, lint, all tests, unit tests only, coverage, lint + test |
| Migrations | `migrate-create name=<x>`, `migrate-up`, `migrate-down`, `migrate-status` | Manage migrations (goose) |
| Cleanup | `clean` | Remove `coverage/`, `dist/` |

`build`, `tidy`, `fmt`, `lint`, `test`, `test-unit` and `cover` loop over **every module** in `go.work`.

## Tooling

| Tool | Version | Used for |
|---|---|---|
| golangci-lint | v2.15.0 | Linting + formatting |
| goose | v3.30.2 | Database migrations (CLI via Make, library in tests) |
| sqlc | v1.31.1 | Generating type-safe Go code from SQL |

Versions are pinned in the `Makefile`. To upgrade, change the `*_VERSION` variable and run `make tools` — the tool reinstalls automatically thanks to the `bin/.<tool>-<version>` stamp file.

Key libraries of the booking service: `pgx/v5` (Postgres driver), `golang-jwt/jwt/v5`, `x/crypto/argon2`, `google/uuid` (UUIDv7), `caarlos0/env` (config), `testcontainers-go` and `kin-openapi` (tests only).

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
  - `gosec` — common security issues. Suppress only with a reason: `//nolint:gosec // why`.
- Logging: `log/slog` through `logx.New`; log with the `*Context` methods so `request_id` is attached.
- Errors: domain/app code returns `domain.NotFound/Conflict/Invalid/...` with a **client-safe** message. Wrap unexpected errors with `fmt.Errorf("doing x: %w", err)`; they become a 500 and are logged.
- Time: never call `time.Now()` in domain/app code — take `now` as a parameter or use the injected `Clock`.

## Adding an endpoint (checklist)

1. Domain rule (if any) + unit test in `internal/domain`.
2. Use case in `internal/app` (authorization + transaction if it reads-then-writes).
3. SQL in `internal/adapter/postgres/queries/*.sql` → `make generate` → repository method.
4. Handler + DTOs in `internal/adapter/httpapi`, route in `handler.go`.
5. Describe it in `api/openapi.yaml` — **every status code it can return**.
6. E2E test in `internal/e2e` — responses are validated against the spec automatically.
7. Add a request to `api.http`; update `docs/api.md` and `docs/api-flows.md` (and `docs/database.md` if the schema or queries changed).

## Testing

| Kind | Where | Needs Docker | What it covers |
|---|---|---|---|
| Unit | `internal/domain`, `internal/adapter/authn`, `internal/config` | No | Business rules, crypto, config parsing — table-driven |
| Integration | `internal/adapter/postgres` | Yes | Repositories against a real PostgreSQL (constraints, locking, pagination, rollback) |
| End-to-end + contract | `internal/e2e` | Yes | The whole app over HTTP; every response is validated against `api/openapi.yaml` |

- Always run with `-race`. `make test-unit` (`-short`) skips the Docker-based packages.
- Integration/e2e packages start **one** PostgreSQL container per package in `TestMain` (`internal/testutil/pgtest`), apply the embedded migrations, and truncate tables before each test.
- E2E tests use `clock.Manual` to move time forward (token expiry) and cheap argon2 parameters for speed.
- Prefer **table-driven tests** with `t.Run`; mark independent tests `t.Parallel()` (not when using `t.Setenv` or a shared database).
- `make cover` uses `-coverpkg=./...`, so code exercised through e2e tests counts towards each package's coverage.

## Database migrations

- Each service has its own `migrations/` directory; pick the service with `SERVICE=<svc>`.
- Create one: `make migrate-create name=create_orders` → `NNNNN_create_orders.sql` (sequential numbering).
- Every file contains both `-- +goose Up` and `-- +goose Down`; check the Down works with `make migrate-down && make migrate-up`.
- Never edit a merged migration — add a new one instead.
- Name constraints explicitly (`CONSTRAINT users_email_key UNIQUE (email)`): `postgres.mapErr` uses the name to return a friendly conflict message.
- After changing the schema or queries run `make generate` and commit the generated `sqlcgen/` code.

## API documentation (OpenAPI / Swagger)

- The contract lives in `services/booking/api/openapi.yaml` (OpenAPI 3.0.3), written by hand ([ADR-0004](adr/0004-openapi-contract-first.md)).
- It is embedded in the binary and served at `/openapi.yaml`; Swagger UI is at `/docs` (`DOCS_ENABLED=false` turns both off).
- E2E tests fail when a response does not match the spec or returns an undocumented status code — update the spec in the same change as the code.

## Architecture Decision Records

- Record significant architecture decisions in `docs/adr/NNNN-<title>.md` using the [template](adr/0000-template.md).
- Do not edit an `Accepted` ADR; to change a decision, write a new ADR and mark the old one `Superseded`.
- Add new ADRs to the table in [architecture.md](architecture.md#architecture-decisions).
- ADRs (and `ROADMAP.md`) are written in Vietnamese; all other documentation is in English.

## Documentation

Docs are organized **by topic**, not by phase. When code changes, update the matching topic file in the same PR:

| Change | Update |
|---|---|
| New/changed endpoint, auth or error behaviour | `api.md`, `api-flows.md`, `services/<svc>/api/openapi.yaml` |
| New/changed table, column, constraint, index or query | `database.md` |
| New service, infrastructure component, layer or data flow | `architecture.md` |
| New/changed environment variable or port | `configuration.md` (+ `.env.example`) |
| New Make target, tool or convention | `development.md` |
| Changed setup/run steps | `getting-started.md`, `README.md` |
| Architecture decision | New ADR + table in `architecture.md` |

When a new topic appears, create a new file in `docs/` and link it from the table in `README.md` (expected: `deployment.md`, `ci-cd.md`, `observability.md`, `operations.md`).
