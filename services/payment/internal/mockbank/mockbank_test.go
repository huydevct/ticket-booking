package mockbank_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/huydevct/ticket-booking/services/payment/internal/mockbank"
)

var discard = slog.New(slog.DiscardHandler)

func newBank(t *testing.T, f mockbank.Faults, rand func() float64) (*mockbank.Bank, *httptest.Server) {
	t.Helper()
	b, err := mockbank.New(f, discard, mockbank.WithRand(rand))
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(b)
	t.Cleanup(srv.Close)
	return b, srv
}

func do(ctx context.Context, t *testing.T, method, url, key, body string) (int, map[string]any) {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, method, url, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, nil
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestFaultsAreDrawnInOrder(t *testing.T) {
	rolls := []float64{mockbank.RollFailBefore, mockbank.RollFailAfter, mockbank.RollOK}
	b, srv := newBank(t, mockbank.TestFaults(), mockbank.Script(rolls...))
	ctx := context.Background()
	body := `{"amount": 1000, "currency": "VND"}`

	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", body); code != http.StatusServiceUnavailable {
		t.Fatalf("fail-before: status %d, want 503", code)
	}
	if len(b.Charges()) != 0 {
		t.Fatal("a fail-before request recorded a charge")
	}
	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", body); code != http.StatusInternalServerError {
		t.Fatalf("fail-after: status %d, want 500", code)
	}
	if len(b.Charges()) != 1 {
		t.Fatal("a fail-after request must record the charge")
	}
	code, out := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", body)
	if code != http.StatusOK || out["id"] != b.Charges()[0].ID {
		t.Fatalf("replay: status %d body %v, want 200 with the same charge", code, out)
	}
}

func TestIdempotencyKeyReuseAndDecline(t *testing.T) {
	_, srv := newBank(t, mockbank.TestFaults(), mockbank.Script())
	ctx := context.Background()

	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", `{"amount": 1000, "currency": "VND"}`); code != http.StatusCreated {
		t.Fatalf("status %d", code)
	}
	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", `{"amount": 2000, "currency": "VND"}`); code != http.StatusUnprocessableEntity {
		t.Fatalf("key reuse: status %d, want 422", code)
	}
	code, out := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "big", `{"amount": 60000000, "currency": "VND"}`)
	if code != http.StatusPaymentRequired || out["status"] != "declined" {
		t.Fatalf("decline: status %d body %v", code, out)
	}
	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges/big/refund", "", ""); code != http.StatusConflict {
		t.Fatalf("refund of a declined charge: status %d, want 409", code)
	}
	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "", `{"amount": 1, "currency": "VND"}`); code != http.StatusBadRequest {
		t.Fatalf("missing key: status %d, want 400", code)
	}
}

func TestClientGoneDuringLatencyRecordsNothing(t *testing.T) {
	f := mockbank.TestFaults()
	f.LatencyMin, f.LatencyMax = mockbank.Duration(300*time.Millisecond), mockbank.Duration(300*time.Millisecond)
	b, srv := newBank(t, f, mockbank.Script())

	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", `{"amount": 1000, "currency": "VND"}`)
	time.Sleep(400 * time.Millisecond)
	if n := len(b.Charges()); n != 0 {
		t.Fatalf("bank recorded %d charges for a request abandoned before processing", n)
	}
}

func TestAdminFaults(t *testing.T) {
	_, srv := newBank(t, mockbank.Faults{}, nil)
	ctx := context.Background()
	if code, _ := do(ctx, t, http.MethodPut, srv.URL+"/admin/faults", "", `{"fail_before_rate": 0.8, "hang_rate": 0.5}`); code != http.StatusBadRequest {
		t.Fatalf("rates summing above 1: status %d, want 400", code)
	}
	code, out := do(ctx, t, http.MethodPut, srv.URL+"/admin/faults", "", `{"fail_before_rate": 1, "latency_max": "50ms"}`)
	if code != http.StatusOK || out["latency_max"] != "50ms" {
		t.Fatalf("status %d body %v", code, out)
	}
	if code, _ := do(ctx, t, http.MethodPost, srv.URL+"/v1/charges", "k", `{"amount": 1, "currency": "VND"}`); code != http.StatusServiceUnavailable {
		t.Fatalf("bank set to always fail: status %d, want 503", code)
	}
}
