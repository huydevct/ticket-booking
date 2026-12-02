package grpcx_test

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/huydevct/ticket-booking/pkg/grpcx"
	"github.com/huydevct/ticket-booking/pkg/logx"
	"github.com/huydevct/ticket-booking/pkg/svcauth"
)

var info = &grpc.UnaryServerInfo{FullMethod: "/payment.v1.PaymentService/Charge"}

// chain runs interceptors around handler like grpc.ChainUnaryInterceptor (first = outermost).
func chain(ctx context.Context, handler grpc.UnaryHandler, ics ...grpc.UnaryServerInterceptor) (any, error) {
	h := handler
	for i := len(ics) - 1; i >= 0; i-- {
		ic, next := ics[i], h
		h = func(ctx context.Context, req any) (any, error) { return ic(ctx, req, info, next) }
	}
	return h(ctx, "req")
}

func ok(context.Context, any) (any, error) { return "resp", nil }

func TestRequestIDPropagation(t *testing.T) {
	// client side: the caller's request ID goes into outgoing metadata
	var sent metadata.MD
	invoker := func(ctx context.Context, _ string, _, _ any, _ *grpc.ClientConn, _ ...grpc.CallOption) error {
		sent, _ = metadata.FromOutgoingContext(ctx)
		return nil
	}
	ctx := logx.WithRequestID(context.Background(), "req-123")
	if err := grpcx.UnaryClientRequestID()(ctx, "/m", nil, nil, nil, invoker); err != nil {
		t.Fatal(err)
	}
	if got := sent.Get(grpcx.RequestIDHeader); len(got) != 1 || got[0] != "req-123" {
		t.Fatalf("outgoing request id = %v", got)
	}

	// server side: taken from metadata, or generated
	var seen string
	capture := func(ctx context.Context, _ any) (any, error) { seen = logx.RequestID(ctx); return nil, nil }
	in := metadata.NewIncomingContext(context.Background(), metadata.Pairs(grpcx.RequestIDHeader, "req-123"))
	_, _ = chain(in, capture, grpcx.UnaryServerRequestID())
	if seen != "req-123" {
		t.Fatalf("server request id = %q", seen)
	}
	_, _ = chain(context.Background(), capture, grpcx.UnaryServerRequestID())
	if seen == "" || seen == "req-123" {
		t.Fatalf("generated request id = %q", seen)
	}
}

func TestRecoveryLoggingAndMetrics(t *testing.T) {
	var buf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&buf, nil))
	reg := prometheus.NewRegistry()
	metrics := grpcx.NewServerMetrics(reg)

	panicky := func(context.Context, any) (any, error) { panic("boom") }
	_, err := chain(context.Background(), panicky,
		grpcx.UnaryServerLogging(logger), metrics.UnaryInterceptor(), grpcx.UnaryServerRecovery(logger))
	if status.Code(err) != codes.Internal {
		t.Fatalf("panic → %v, want Internal", err)
	}
	logs := buf.String()
	if !strings.Contains(logs, "panic in grpc handler") || !strings.Contains(logs, `"code":"Internal"`) {
		t.Fatalf("logs = %s", logs)
	}
	if n := handledCount(t, reg, info.FullMethod, "Internal"); n != 1 {
		t.Fatalf("handled{Internal} = %v, want 1", n)
	}
}

// handledCount reads grpc_server_handled_total{grpc_method, grpc_code} from reg.
func handledCount(t *testing.T, reg *prometheus.Registry, method, code string) float64 {
	t.Helper()
	mfs, err := reg.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, mf := range mfs {
		if mf.GetName() != "grpc_server_handled_total" {
			continue
		}
		for _, m := range mf.GetMetric() {
			labels := map[string]string{}
			for _, l := range m.GetLabel() {
				labels[l.GetName()] = l.GetValue()
			}
			if labels["grpc_method"] == method && labels["grpc_code"] == code {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

func TestAuth(t *testing.T) {
	secret := []byte(strings.Repeat("s", 32))
	verifier, err := svcauth.NewVerifier(svcauth.VerifierConfig{Secret: secret, Audience: "payment", AllowedCallers: []string{"booking"}})
	if err != nil {
		t.Fatal(err)
	}
	token := func(service string) context.Context {
		s, err := svcauth.NewSigner(svcauth.SignerConfig{Secret: secret, Service: service, Audience: "payment", TTL: time.Minute})
		if err != nil {
			t.Fatal(err)
		}
		md, _ := s.GetRequestMetadata(context.Background())
		return metadata.NewIncomingContext(context.Background(), metadata.New(md))
	}
	var caller string
	capture := func(ctx context.Context, _ any) (any, error) { caller = svcauth.Caller(ctx); return nil, nil }
	auth := grpcx.UnaryServerAuth(verifier)

	if _, err := chain(token("booking"), capture, auth); err != nil || caller != "booking" {
		t.Fatalf("booking: err = %v, caller = %q", err, caller)
	}
	if _, err := chain(token("realtime"), capture, auth); status.Code(err) != codes.PermissionDenied {
		t.Fatalf("realtime: err = %v, want PermissionDenied", err)
	}
	if _, err := chain(context.Background(), capture, auth); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("no token: err = %v, want Unauthenticated", err)
	}
	health := &grpc.UnaryServerInfo{FullMethod: grpcx.HealthPrefix + "Check"}
	if _, err := auth(context.Background(), nil, health, ok); err != nil {
		t.Fatalf("health without token: %v", err)
	}
}
