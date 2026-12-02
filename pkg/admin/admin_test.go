package admin

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestHandler(t *testing.T) {
	t.Parallel()
	var down bool
	srv := httptest.NewServer(Handler(NewRegistry(), func(context.Context) error {
		if down {
			return errors.New("db down")
		}
		return nil
	}))
	defer srv.Close()

	get := func(path string) (int, string) {
		t.Helper()
		res, err := http.Get(srv.URL + path) //nolint:noctx // test
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(b)
	}

	if code, body := get("/metrics"); code != 200 || !strings.Contains(body, "go_goroutines") {
		t.Fatalf("/metrics = %d", code)
	}
	if code, _ := get("/healthz"); code != 204 {
		t.Fatalf("/healthz = %d", code)
	}
	if code, _ := get("/readyz"); code != 204 {
		t.Fatalf("/readyz = %d", code)
	}
	down = true
	if code, _ := get("/readyz"); code != 503 {
		t.Fatalf("/readyz while down = %d", code)
	}
	if code, body := get("/debug/pprof/"); code != 200 || !strings.Contains(body, "goroutine") {
		t.Fatalf("/debug/pprof/ = %d", code)
	}
	if code, _ := get("/debug/pprof/goroutine?debug=1"); code != 200 {
		t.Fatalf("goroutine profile = %d", code)
	}
}
