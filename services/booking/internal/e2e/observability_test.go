package e2e_test

import (
	"net/http"
	"slices"
	"testing"
	"time"

	dto "github.com/prometheus/client_model/go"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

// traceSpans returns the ended spans of one trace.
func traceSpans(traceID string) []sdktrace.ReadOnlySpan {
	var out []sdktrace.ReadOnlySpan
	for _, s := range spans.Ended() {
		if s.SpanContext().TraceID().String() == traceID {
			out = append(out, s)
		}
	}
	return out
}

func spanNames(ss []sdktrace.ReadOnlySpan) []string {
	names := make([]string, len(ss))
	for i, s := range ss {
		names[i] = s.Name()
	}
	return names
}

// metric returns the series of family name whose labels include want.
func metric(t *testing.T, e *env, name string, want map[string]string) *dto.Metric {
	t.Helper()
	families, err := e.metrics.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
	series:
		for _, m := range f.GetMetric() {
			for k, v := range want {
				if !slices.ContainsFunc(m.GetLabel(), func(l *dto.LabelPair) bool { return l.GetName() == k && l.GetValue() == v }) {
					continue series
				}
			}
			return m
		}
	}
	t.Fatalf("no series %s%v", name, want)
	return nil
}

// TestRequestIsTracedAndMeasured follows one request from its RED metrics to its trace: the duration
// histogram holds an exemplar with the trace ID, and the trace holds the request span named after
// the route with the SQL statements it ran as children — exactly the path from a slow point on a
// Grafana latency graph to the span that made it slow.
func TestRequestIsTracedAndMeasured(t *testing.T) {
	e := newEnv(t)
	eventID, seats := e.publishedEvent(e.admin(), 2)
	alice := e.user("alice@example.com")

	r := e.do(http.MethodPost, "/v1/orders", placeBody(eventID, seats[0]), bearer(alice), header("Idempotency-Key", "o1"))
	expectStatus(t, r, http.StatusCreated)
	traceID := r.header.Get("X-Trace-ID")
	if traceID == "" {
		t.Fatal("no X-Trace-ID")
	}

	// The server span ends just after the response is written.
	var got []sdktrace.ReadOnlySpan
	waitFor(t, 5*time.Second, "request span", func() bool {
		got = traceSpans(traceID)
		return slices.Contains(spanNames(got), "POST /v1/orders")
	})
	var root sdktrace.ReadOnlySpan
	for _, s := range got {
		if s.Name() == "POST /v1/orders" {
			root = s
		}
	}
	if root.SpanKind() != trace.SpanKindServer || root.Parent().IsValid() {
		t.Fatalf("request span: kind %v, parent %v", root.SpanKind(), root.Parent())
	}
	attrs := map[string]string{}
	for _, a := range root.Attributes() {
		attrs[string(a.Key)] = a.Value.String()
	}
	if attrs["http.route"] != "/v1/orders" || attrs["http.response.status_code"] != "201" {
		t.Fatalf("request span attributes: %v", attrs)
	}

	// SQL spans are children (directly or through pool.acquire's siblings) of the request span.
	names := spanNames(got)
	for _, want := range []string{"pg BEGIN", "pg HoldSeatsConditional", "pg CreateOrder", "pg COMMIT", "pg pool.acquire"} {
		if !slices.Contains(names, want) {
			t.Errorf("trace has no %q span; spans: %v", want, names)
		}
	}
	for _, s := range got {
		if s != root && s.Parent().SpanID() != root.SpanContext().SpanID() {
			t.Errorf("span %q is not a child of the request span", s.Name())
		}
		if s.EndTime().Before(s.StartTime()) || s.EndTime().After(root.EndTime()) {
			t.Errorf("span %q ends outside the request span", s.Name())
		}
	}

	// RED metrics: the request is counted under its route pattern, and its duration observation
	// carries the trace ID as an exemplar.
	if c := metric(t, e, "http_server_requests_total", map[string]string{"method": "POST", "route": "/v1/orders", "code": "201"}); c.GetCounter().GetValue() != 1 {
		t.Fatalf("requests_total = %v", c.GetCounter().GetValue())
	}
	h := metric(t, e, "http_server_request_duration_seconds", map[string]string{"method": "POST", "route": "/v1/orders"})
	var exemplars []string
	for _, b := range h.GetHistogram().GetBucket() {
		for _, l := range b.GetExemplar().GetLabel() {
			if l.GetName() == "trace_id" {
				exemplars = append(exemplars, l.GetValue())
			}
		}
	}
	if !slices.Contains(exemplars, traceID) {
		t.Fatalf("no exemplar with trace %s; exemplars: %v", traceID, exemplars)
	}

	// Path parameters never become label values: one series per route, not per order.
	order := e.placeOrder(alice, "o2", eventID, seats[1])
	e.order(alice, order.ID)
	metric(t, e, "http_server_requests_total", map[string]string{"method": "GET", "route": "/v1/orders/{id}", "code": "200"})

	// Unknown paths and rejected tokens are counted under "unmatched".
	res, err := http.Get(e.url + "/no/such/path") //nolint:noctx // test
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	metric(t, e, "http_server_requests_total", map[string]string{"route": "unmatched", "code": "404"})
}
