# Getting started

How to set up the local development environment, run the code and run the tests.

## Requirements

| Tool | Version | Check |
|---|---|---|
| Go | 1.27+ | `go version` |
| Docker + Compose v2 | Docker 24+, Compose v2 | `docker compose version` |
| GNU Make | 4+ | `make --version` |
| curl, git | any | |

Go must be on your `PATH` (e.g. add `export PATH=$PATH:/usr/local/go/bin:$HOME/go/bin` to `~/.zshrc`).

## First-time setup

```bash
git clone https://github.com/huydevct/ticket-booking.git
cd ticket-booking

cp .env.example .env   # optional — defaults are used when .env is missing
make tools             # install golangci-lint, goose, sqlc (pinned) into ./bin
make up                # start local infrastructure and wait until healthy
make ps                # every container should be (healthy)
```

After `make up`:

| Component | Address from the host |
|---|---|
| PostgreSQL | `localhost:5432` (user/password/db: `booking`) |
| Valkey | `localhost:16379` |
| Redpanda (Kafka API) | `localhost:19092` |
| Redpanda Console | http://localhost:8080 |

To change ports, see [configuration.md](configuration.md).

## Running the code

```bash
make run                     # run the booking API (SERVICE=booking by default)
make run SERVICE=<name>      # run another service
make build                   # check that every module compiles
```

Equivalent plain Go commands:

```bash
go run ./services/booking/cmd/api
go build -o bin/booking-api ./services/booking/cmd/api
```

**Debugging in VS Code:** open the service's `main.go`, set a breakpoint, press **F5** → *Go: Launch Package*.

## Running tests

```bash
make test    # go test -race -count=1 ./... for every module
make cover   # with coverage → coverage/<module>.out
make lint    # golangci-lint
make fmt     # auto-format (gofumpt + goimports)
make check   # lint + test — same as CI
```

Running a subset (from inside the module directory):

```bash
cd services/booking
go test -race -count=1 -v -run 'TestName' ./...
```

| Flag | Meaning |
|---|---|
| `-race` | Detect data races |
| `-count=1` | Bypass the test result cache |
| `-v` | Verbose output |
| `-run <regex>` | Only run tests whose name matches |

View coverage as HTML: `go tool cover -html=coverage/booking.out`.

## Cleaning up

```bash
make down    # stop containers, keep data
make nuke    # stop containers and delete all local data (reset the DB)
make clean   # remove coverage/, dist/
```

## Troubleshooting

| Symptom | Cause / fix |
|---|---|
| `Bind for 0.0.0.0:<port> failed: port is already allocated` | The port is in use → change it in `.env` (e.g. `POSTGRES_PORT=15432`) and run `make up` again |
| `go: command not found` when running `make` | Go is not on your shell's `PATH` |
| `permission denied ... docker.sock` | Your user is not in the `docker` group: `sudo usermod -aG docker $USER`, then log in again |
| `goose run: ... no migration files found` | The service has no migrations yet — expected |
| A container never becomes `healthy` | Check its logs: `make logs s=<service>`; reset data with `make nuke && make up` |
| Lint reports formatting issues | Run `make fmt` |
