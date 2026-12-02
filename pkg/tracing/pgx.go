package tracing

import (
	"context"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel/trace"
)

// maxQueryText bounds the SQL stored on a span. Queries are parameterized, so the text never
// contains user data — only its size is a concern.
const maxQueryText = 2000

// PgxTracer creates a client span for every query, COPY and pool acquire made with a context
// that already belongs to a trace. Set it as pgxpool.Config.ConnConfig.Tracer.
//
// The span is named after the sqlc query ("pg PlaceOrder"), taken from the "-- name: X :one"
// comment sqlc puts in front of every query; other statements use their first keyword ("pg BEGIN").
// Statements without a trace (background polling) create no span.
type PgxTracer struct {
	tracer trace.Tracer
}

var (
	_ pgx.QueryTracer       = (*PgxTracer)(nil)
	_ pgx.CopyFromTracer    = (*PgxTracer)(nil)
	_ pgxpool.AcquireTracer = (*PgxTracer)(nil)
)

// NewPgxTracer returns a tracer using the global tracer provider.
func NewPgxTracer() *PgxTracer { return &PgxTracer{tracer: Tracer("pgx")} }

type pgxSpanKey struct{}

func (t *PgxTracer) start(ctx context.Context, name string, attrs ...trace.SpanStartOption) context.Context {
	if !trace.SpanContextFromContext(ctx).IsValid() {
		return ctx
	}
	ctx, span := t.tracer.Start(ctx, name, append(attrs, trace.WithSpanKind(trace.SpanKindClient))...)
	return context.WithValue(ctx, pgxSpanKey{}, span)
}

func end(ctx context.Context, err error, rows int64) {
	span, ok := ctx.Value(pgxSpanKey{}).(trace.Span)
	if !ok {
		return
	}
	if rows >= 0 {
		span.SetAttributes(Int("db.response.returned_rows", int(rows)))
	}
	if err != nil {
		Fail(span, err)
	}
	span.End()
}

// TraceQueryStart implements pgx.QueryTracer.
func (t *PgxTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	op := QueryName(data.SQL)
	text := data.SQL
	if len(text) > maxQueryText {
		text = text[:maxQueryText]
	}
	return t.start(ctx, "pg "+op, trace.WithAttributes(
		String("db.system.name", "postgresql"),
		String("db.operation.name", op),
		String("db.query.text", text),
	))
}

// TraceQueryEnd implements pgx.QueryTracer.
func (t *PgxTracer) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	end(ctx, data.Err, data.CommandTag.RowsAffected())
}

// TraceCopyFromStart implements pgx.CopyFromTracer.
func (t *PgxTracer) TraceCopyFromStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromStartData) context.Context {
	table := data.TableName.Sanitize()
	return t.start(ctx, "pg COPY "+strings.Trim(table, `"`), trace.WithAttributes(
		String("db.system.name", "postgresql"),
		String("db.operation.name", "COPY"),
		String("db.collection.name", table),
	))
}

// TraceCopyFromEnd implements pgx.CopyFromTracer.
func (t *PgxTracer) TraceCopyFromEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceCopyFromEndData) {
	end(ctx, data.Err, data.CommandTag.RowsAffected())
}

// TraceAcquireStart implements pgxpool.AcquireTracer: a long "pg pool.acquire" span means the pool
// is exhausted (every connection busy) — a classic cause of slow requests.
func (t *PgxTracer) TraceAcquireStart(ctx context.Context, _ *pgxpool.Pool, _ pgxpool.TraceAcquireStartData) context.Context {
	return t.start(ctx, "pg pool.acquire")
}

// TraceAcquireEnd implements pgxpool.AcquireTracer.
func (t *PgxTracer) TraceAcquireEnd(ctx context.Context, _ *pgxpool.Pool, data pgxpool.TraceAcquireEndData) {
	end(ctx, data.Err, -1)
}

// QueryName returns the sqlc name of a query ("GetOrder" for "-- name: GetOrder :one\nSELECT …"),
// or the upper-cased first keyword of the statement ("SELECT", "BEGIN").
func QueryName(sql string) string {
	s := strings.TrimSpace(sql)
	if rest, ok := strings.CutPrefix(s, "-- name: "); ok {
		if name, _, ok := strings.Cut(rest, " "); ok && name != "" {
			return name
		}
	}
	for strings.HasPrefix(s, "--") { // skip other leading comments
		_, s, _ = strings.Cut(s, "\n")
		s = strings.TrimSpace(s)
	}
	word, _, _ := strings.Cut(s, " ")
	word, _, _ = strings.Cut(word, "\n")
	if word == "" {
		return "query"
	}
	return strings.ToUpper(word)
}
