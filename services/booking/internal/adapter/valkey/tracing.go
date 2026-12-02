package valkey

import (
	"context"
	"errors"
	"net"
	"strings"

	"github.com/redis/go-redis/v9"
	"go.opentelemetry.io/otel/trace"

	"github.com/huydevct/ticket-booking/pkg/tracing"
)

// tracingHook creates a client span for every Valkey command sent with a context that belongs to a
// trace. Scripts (EVALSHA) also record their first key, which tells them apart:
// booking:rate-limit:…, booking:waiting-room:…, booking:seat-lock:….
type tracingHook struct{ tracer trace.Tracer }

var _ redis.Hook = tracingHook{}

func (tracingHook) DialHook(next redis.DialHook) redis.DialHook {
	return func(ctx context.Context, network, addr string) (net.Conn, error) { return next(ctx, network, addr) }
}

func (h tracingHook) ProcessHook(next redis.ProcessHook) redis.ProcessHook {
	return func(ctx context.Context, cmd redis.Cmder) error {
		name := strings.ToUpper(cmd.Name())
		attrs := []trace.SpanStartOption{
			trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(tracing.String("db.system.name", "valkey"), tracing.String("db.operation.name", name)),
		}
		if key := scriptKey(cmd); key != "" {
			attrs = append(attrs, trace.WithAttributes(tracing.String("db.valkey.key", key)))
		}
		ctx, span := tracing.Start(ctx, h.tracer, "valkey "+name, attrs...)
		defer span.End()
		err := next(ctx, cmd)
		if err != nil && !errors.Is(err, redis.Nil) { // a missing key is an answer, not a failure
			tracing.Fail(span, err)
		}
		return err
	}
}

func (h tracingHook) ProcessPipelineHook(next redis.ProcessPipelineHook) redis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []redis.Cmder) error {
		ctx, span := tracing.Start(ctx, h.tracer, "valkey PIPELINE", trace.WithSpanKind(trace.SpanKindClient),
			trace.WithAttributes(tracing.String("db.system.name", "valkey"), tracing.Int("db.operation.batch.size", len(cmds))))
		defer span.End()
		err := next(ctx, cmds)
		if err != nil && !errors.Is(err, redis.Nil) {
			tracing.Fail(span, err)
		}
		return err
	}
}

// scriptKey returns the first key of an EVAL/EVALSHA command: [evalsha, sha, numkeys, key1, …].
func scriptKey(cmd redis.Cmder) string {
	n := strings.ToLower(cmd.Name())
	if n != "evalsha" && n != "eval" && n != "evalsha_ro" && n != "eval_ro" {
		return ""
	}
	args := cmd.Args()
	if len(args) < 4 {
		return ""
	}
	key, _ := args[3].(string)
	return key
}
