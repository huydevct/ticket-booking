package migrate

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// Querier is satisfied by *pgxpool.Pool, *pgx.Conn and pgx.Tx.
type Querier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// Latest returns the highest migration version in fsys (from file names like 00005_name.sql).
func Latest(fsys fs.FS) (int64, error) {
	files, err := fs.Glob(fsys, "*.sql")
	if err != nil {
		return 0, err
	}
	var latest int64
	for _, f := range files {
		prefix, _, ok := strings.Cut(f, "_")
		if !ok {
			continue
		}
		v, err := strconv.ParseInt(prefix, 10, 64)
		if err != nil {
			continue
		}
		latest = max(latest, v)
	}
	if latest == 0 {
		return 0, errors.New("no migrations found")
	}
	return latest, nil
}

// SchemaCheck returns a readiness check that passes only when the database has at least the
// latest migration of fsys applied. It doubles as a database ping.
//
// Why in readiness: on Kubernetes the migration Job and the new pods start together. Until the Job
// has finished, the new pods stay unready — the rolling update waits, and the old pods (which
// work with the old and, by the expand/contract rule, the new schema) keep serving. A database
// that is *ahead* of the code is fine for the same reason.
func SchemaCheck(fsys fs.FS, db Querier) (func(context.Context) error, error) {
	want, err := Latest(fsys)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) error {
		var have int64
		err := db.QueryRow(ctx, `SELECT coalesce(max(version_id), 0) FROM goose_db_version WHERE is_applied`).Scan(&have)
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "42P01" { // undefined_table: never migrated
			return fmt.Errorf("database schema not migrated (need version %d)", want)
		}
		if err != nil {
			return fmt.Errorf("postgres: %w", err)
		}
		if have < want {
			return fmt.Errorf("database schema at version %d, this build needs %d: migration not applied yet", have, want)
		}
		return nil
	}, nil
}
