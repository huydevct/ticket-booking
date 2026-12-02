// Package grpcx holds the gRPC interceptors shared by every service:
// request ID propagation, logging, panic recovery, service authentication and metrics.
//
// Recommended server chain (outermost first):
//
//	RequestID → Logging → Metrics → Recovery → Auth → handler
//
// so a panic or an auth failure is still logged and counted with its final status code.
// Add ServerTracing (a stats handler) for spans: it runs before every interceptor, so the span is
// already in the context when they log or record metrics (trace_id in logs, exemplars).
package grpcx

import (
	"context"
	"crypto/rand"
	"log/slog"
	"runtime/debug"
	"strings"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
)

// RequestIDHeader is the metadata key carrying the request ID across services.
const RequestIDHeader = "x-request-id"

// HealthPrefix is the full-method prefix of the standard gRPC health service.
const HealthPrefix = "/grpc.health.v1.Health/"

// ReflectionPrefix is the full-method prefix of the server reflection service (grpcurl, Postman).
const ReflectionPrefix = "/grpc.reflection."

// IsInfraMethod reports whether method belongs to a platform service (health, reflection)
// rather than to the business API.
func IsInfraMethod(method string) bool {
	return strings.HasPrefix(method, HealthPrefix) || strings.HasPrefix(method, ReflectionPrefix)
}

// UnaryClientRequestID forwards the request ID of the caller's context to the called service,
// so one user request can be followed in the logs of every service it touches.
func UnaryClientRequestID() grpc.UnaryClientInterceptor {
	return func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
		if id := logx.RequestID(ctx); id != "" {
			ctx = metadata.AppendToOutgoingContext(ctx, RequestIDHeader, id)
		}
		return invoker(ctx, method, req, reply, cc, opts...)
	}
}

// UnaryServerRequestID takes the request ID from the incoming metadata (or generates one)
// and stores it in the context for logx.
func UnaryServerRequestID() grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		id := firstMD(ctx, RequestIDHeader)
		if id == "" || len(id) > 128 {
			id = rand.Text()
		}
		return handler(logx.WithRequestID(ctx, id), req)
	}
}

// UnaryServerLogging logs one line per call with its method, status code, duration and caller.
// Health and reflection calls are not logged.
func UnaryServerLogging(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if IsInfraMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		// The auth interceptor runs later and stores the caller in its own context, so we hand it
		// a holder to fill in.
		holder := &callerHolder{}
		start := time.Now()
		resp, err := handler(context.WithValue(ctx, callerHolderKey{}, holder), req)
		st := status.Convert(err)
		attrs := []slog.Attr{
			slog.String("method", info.FullMethod),
			slog.String("code", st.Code().String()),
			slog.Duration("duration", time.Since(start)),
		}
		if holder.caller != "" {
			attrs = append(attrs, slog.String("caller", holder.caller))
		}
		if err != nil {
			attrs = append(attrs, slog.String("error", st.Message()))
		}
		logger.LogAttrs(ctx, levelFor(st.Code()), "grpc call", attrs...)
		return resp, err
	}
}

type (
	callerHolderKey struct{}
	callerHolder    struct{ caller string }
)

func levelFor(c codes.Code) slog.Level {
	switch c {
	case codes.OK, codes.Canceled, codes.InvalidArgument, codes.NotFound, codes.AlreadyExists,
		codes.FailedPrecondition, codes.OutOfRange, codes.Unauthenticated, codes.PermissionDenied:
		return slog.LevelInfo
	case codes.DeadlineExceeded, codes.Unavailable, codes.ResourceExhausted, codes.Aborted:
		return slog.LevelWarn
	default:
		return slog.LevelError
	}
}

// UnaryServerRecovery turns a panic in a handler into an Internal error instead of crashing
// the process, and logs the stack trace.
func UnaryServerRecovery(logger *slog.Logger) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (resp any, err error) {
		defer func() {
			if r := recover(); r != nil {
				logger.ErrorContext(ctx, "panic in grpc handler",
					slog.String("method", info.FullMethod), slog.Any("panic", r), slog.String("stack", string(debug.Stack())))
				resp, err = nil, status.Error(codes.Internal, "internal error")
			}
		}()
		return handler(ctx, req)
	}
}

// UnaryServerAuth requires a valid service token on every business call.
// Health and reflection calls are allowed without one.
func UnaryServerAuth(v *svcauth.Verifier) grpc.UnaryServerInterceptor {
	return func(ctx context.Context, req any, info *grpc.UnaryServerInfo, handler grpc.UnaryHandler) (any, error) {
		if IsInfraMethod(info.FullMethod) {
			return handler(ctx, req)
		}
		caller, err := v.Verify(firstMD(ctx, "authorization"))
		if h, ok := ctx.Value(callerHolderKey{}).(*callerHolder); ok {
			h.caller = caller
		}
		switch {
		case err == nil:
			return handler(svcauth.WithCaller(ctx, caller), req)
		case caller != "": // authenticated, but not on the allowlist
			return nil, status.Error(codes.PermissionDenied, "caller is not allowed to use this service")
		default:
			return nil, status.Error(codes.Unauthenticated, "missing or invalid service token")
		}
	}
}

func firstMD(ctx context.Context, key string) string {
	md, _ := metadata.FromIncomingContext(ctx)
	if v := md.Get(key); len(v) > 0 {
		return v[0]
	}
	return ""
}
