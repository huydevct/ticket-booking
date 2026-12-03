package e2e_test

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOpsEndpoints(t *testing.T) {
	e := newEnv(t)

	expectStatus(t, e.do(http.MethodGet, "/healthz", nil), http.StatusOK)
	expectStatus(t, e.do(http.MethodGet, "/readyz", nil), http.StatusOK)

	spec := e.do(http.MethodGet, "/openapi.yaml", nil)
	expectStatus(t, spec, http.StatusOK)
	if !strings.HasPrefix(string(spec.body), "openapi: 3.0.3") {
		t.Errorf("unexpected spec body: %.40s", spec.body)
	}
	docs := e.do(http.MethodGet, "/docs", nil)
	expectStatus(t, docs, http.StatusOK)
	if !strings.Contains(string(docs.body), "swagger-ui") {
		t.Error("/docs must serve Swagger UI")
	}

	if e.do(http.MethodGet, "/healthz", nil).close {
		t.Error(`"Connection: close" before shutdown, want keep-alive`)
	}
	e.srv.Readiness.SetShuttingDown()
	expectStatus(t, e.do(http.MethodGet, "/readyz", nil), http.StatusServiceUnavailable)
	live := e.do(http.MethodGet, "/healthz", nil)
	expectStatus(t, live, http.StatusOK) // liveness is unaffected
	// While draining, clients are told to drop their kept-alive connection (and reconnect through
	// the load balancer to another instance) instead of having it closed under them by Shutdown.
	if !live.close {
		t.Error(`no "Connection: close" while shutting down`)
	}
}

func TestAuthFlow(t *testing.T) {
	e := newEnv(t)

	t.Run("register validates input", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/auth/register", map[string]string{"email": "nope", "password": "short"})
		expectStatus(t, r, http.StatusBadRequest)
		p := r.problem(t)
		if errs, _ := p["errors"].([]any); len(errs) != 1 {
			t.Errorf("want 1 field error (email is checked first), got %v", p["errors"])
		}
	})

	e.register("Alice@Example.com")

	t.Run("duplicate email is a conflict", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/auth/register", map[string]string{"email": "alice@example.com", "password": "s3cret-passw0rd"})
		expectStatus(t, r, http.StatusConflict)
	})

	t.Run("wrong password", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/auth/login", map[string]string{"email": "alice@example.com", "password": "wrong-password"})
		expectStatus(t, r, http.StatusUnauthorized)
		if r.header.Get("WWW-Authenticate") == "" {
			t.Error("401 must carry WWW-Authenticate")
		}
		unknown := e.do(http.MethodPost, "/v1/auth/login", map[string]string{"email": "ghost@example.com", "password": "wrong-password"})
		if unknown.problem(t)["detail"] != r.problem(t)["detail"] {
			t.Error("unknown email and wrong password must be indistinguishable")
		}
	})

	tokens := e.login("alice@example.com")
	if tokens.ExpiresIn != 900 {
		t.Errorf("expires_in = %d, want 900", tokens.ExpiresIn)
	}

	t.Run("me", func(t *testing.T) {
		r := e.do(http.MethodGet, "/v1/me", nil, bearer(tokens.AccessToken))
		expectStatus(t, r, http.StatusOK)
		var me struct{ Email, Role string }
		r.json(t, &me)
		if me.Email != "alice@example.com" || me.Role != "user" {
			t.Errorf("me = %+v", me)
		}
		expectStatus(t, e.do(http.MethodGet, "/v1/me", nil), http.StatusUnauthorized)
		expectStatus(t, e.do(http.MethodGet, "/v1/me", nil, bearer("garbage")), http.StatusUnauthorized)
		expectStatus(t, e.do(http.MethodGet, "/v1/me", nil, header("Authorization", "Basic abc")), http.StatusUnauthorized)
	})

	t.Run("refresh rotates and detects reuse", func(t *testing.T) {
		first := e.login("alice@example.com")

		r := e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": first.RefreshToken})
		expectStatus(t, r, http.StatusOK)
		var second tokenPair
		r.json(t, &second)
		if second.RefreshToken == first.RefreshToken {
			t.Fatal("refresh token must rotate")
		}

		// Replaying the rotated token = theft: rejected AND the whole session is revoked.
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": first.RefreshToken}), http.StatusUnauthorized)
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": second.RefreshToken}), http.StatusUnauthorized)

		// Other sessions of the same user are unaffected.
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": tokens.RefreshToken}), http.StatusOK)
	})

	t.Run("logout revokes the session and is idempotent", func(t *testing.T) {
		s := e.login("alice@example.com")
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/logout", map[string]string{"refresh_token": s.RefreshToken}), http.StatusNoContent)
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/logout", map[string]string{"refresh_token": s.RefreshToken}), http.StatusNoContent)
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/logout", map[string]string{"refresh_token": "unknown"}), http.StatusNoContent)
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": s.RefreshToken}), http.StatusUnauthorized)
	})

	t.Run("tokens expire", func(t *testing.T) {
		s := e.login("alice@example.com")
		e.clock.Advance(16 * time.Minute)
		r := e.do(http.MethodGet, "/v1/me", nil, bearer(s.AccessToken))
		expectStatus(t, r, http.StatusUnauthorized)
		if r.problem(t)["detail"] != "access token expired" {
			t.Errorf("detail = %v", r.problem(t)["detail"])
		}
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": s.RefreshToken}), http.StatusOK)

		s = e.login("alice@example.com")
		e.clock.Advance(25 * time.Hour)
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/refresh", map[string]string{"refresh_token": s.RefreshToken}), http.StatusUnauthorized)
	})
}

func TestCatalogFlow(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	e.register("bob@example.com")
	user := e.login("bob@example.com").AccessToken

	venueBody := map[string]string{"name": "Hall", "address": "1 Street"}
	expectStatus(t, e.do(http.MethodPost, "/v1/venues", venueBody), http.StatusUnauthorized)
	expectStatus(t, e.do(http.MethodPost, "/v1/venues", venueBody, bearer(user)), http.StatusForbidden)

	venueID := e.createVenue(admin)
	expectStatus(t, e.do(http.MethodGet, "/v1/venues/"+venueID, nil, bearer(admin)), http.StatusOK)
	expectStatus(t, e.do(http.MethodGet, "/v1/venues/not-a-uuid", nil, bearer(admin)), http.StatusBadRequest)
	expectStatus(t, e.do(http.MethodGet, "/v1/venues/0193e1c4-0000-7000-8000-000000000000", nil, bearer(admin)), http.StatusNotFound)

	t.Run("event needs an existing venue", func(t *testing.T) {
		r := e.do(http.MethodPost, "/v1/events", map[string]any{
			"venue_id": "0193e1c4-0000-7000-8000-000000000000", "currency": "VND", "name": "X",
			"starts_at": t0.Add(time.Hour), "ends_at": t0.Add(2 * time.Hour),
		}, bearer(admin))
		expectStatus(t, r, http.StatusBadRequest)
	})

	eventID := e.createEvent(admin, venueID, 7*24*time.Hour)
	path := "/v1/events/" + eventID

	// Drafts are invisible to everyone but admins.
	expectStatus(t, e.do(http.MethodGet, path, nil), http.StatusNotFound)
	expectStatus(t, e.do(http.MethodGet, path, nil, bearer(user)), http.StatusNotFound)
	expectStatus(t, e.do(http.MethodGet, path+"/seats", nil), http.StatusNotFound)
	expectStatus(t, e.do(http.MethodGet, path, nil, bearer(admin)), http.StatusOK)

	expectStatus(t, e.do(http.MethodPost, path+"/publish", nil, bearer(admin)), http.StatusConflict) // no seats yet

	r := e.do(http.MethodPost, path+"/seats", seatRows(1, 20), bearer(admin))
	expectStatus(t, r, http.StatusCreated)
	var seatMap struct{ Items []struct{ Number int } }
	r.json(t, &seatMap)
	if len(seatMap.Items) != 20 {
		t.Fatalf("created %d seats, want 20", len(seatMap.Items))
	}
	expectStatus(t, e.do(http.MethodPost, path+"/seats", seatRows(20, 25), bearer(admin)), http.StatusConflict) // seat 20 exists

	update := map[string]any{"name": "Rock Night (updated)", "starts_at": t0.Add(8 * 24 * time.Hour), "ends_at": t0.Add(8*24*time.Hour + time.Hour)}
	expectStatus(t, e.do(http.MethodPut, path, update, bearer(admin)), http.StatusOK)

	r = e.do(http.MethodPost, path+"/publish", nil, bearer(admin))
	expectStatus(t, r, http.StatusOK)
	var ev idBody
	r.json(t, &ev)
	if ev.Status != "published" {
		t.Fatalf("status = %s", ev.Status)
	}

	// Published: public, but frozen.
	expectStatus(t, e.do(http.MethodGet, path, nil), http.StatusOK)
	expectStatus(t, e.do(http.MethodGet, path+"/seats", nil), http.StatusOK)
	expectStatus(t, e.do(http.MethodPut, path, update, bearer(admin)), http.StatusConflict)
	expectStatus(t, e.do(http.MethodPost, path+"/seats", seatRows(30, 31), bearer(admin)), http.StatusConflict)
	expectStatus(t, e.do(http.MethodPost, path+"/publish", nil, bearer(admin)), http.StatusConflict)

	// Non-admins only list published events, even when asking for drafts.
	e.createEvent(admin, venueID, 9*24*time.Hour) // stays draft
	var page struct{ Items []idBody }
	r = e.do(http.MethodGet, "/v1/events?status=draft", nil)
	expectStatus(t, r, http.StatusOK)
	r.json(t, &page)
	if len(page.Items) != 1 || page.Items[0].ID != eventID {
		t.Errorf("anonymous list = %+v, want only the published event", page.Items)
	}
	r = e.do(http.MethodGet, "/v1/events?status=draft", nil, bearer(admin))
	r.json(t, &page)
	if len(page.Items) != 1 || page.Items[0].Status != "draft" {
		t.Errorf("admin draft filter = %+v", page.Items)
	}

	expectStatus(t, e.do(http.MethodPost, path+"/cancel", nil, bearer(user)), http.StatusForbidden)
	expectStatus(t, e.do(http.MethodPost, path+"/cancel", nil, bearer(admin)), http.StatusOK)
	expectStatus(t, e.do(http.MethodGet, path, nil), http.StatusNotFound)
}

func TestPagination(t *testing.T) {
	e := newEnv(t)
	admin := e.admin()
	venueID := e.createVenue(admin)
	created := map[string]bool{}
	for i := range 5 {
		created[e.createEvent(admin, venueID, time.Duration(i+1)*time.Hour)] = true
	}

	seen := map[string]bool{}
	path := "/v1/events?limit=2"
	for pages := 0; ; pages++ {
		if pages > 5 {
			t.Fatal("pagination does not terminate")
		}
		r := e.do(http.MethodGet, path, nil, bearer(admin))
		expectStatus(t, r, http.StatusOK)
		var page struct {
			Items      []idBody
			NextCursor *string `json:"next_cursor"`
		}
		r.json(t, &page)
		for _, it := range page.Items {
			if seen[it.ID] {
				t.Fatalf("event %s returned twice", it.ID)
			}
			seen[it.ID] = true
		}
		if page.NextCursor == nil {
			break
		}
		path = "/v1/events?limit=2&cursor=" + *page.NextCursor
	}
	if len(seen) != len(created) {
		t.Errorf("paged through %d events, want %d", len(seen), len(created))
	}

	expectStatus(t, e.do(http.MethodGet, "/v1/events?cursor=%25%25bad", nil), http.StatusBadRequest)
	expectStatus(t, e.do(http.MethodGet, "/v1/events?limit=0", nil), http.StatusBadRequest)
	expectStatus(t, e.do(http.MethodGet, "/v1/events?limit=abc", nil), http.StatusBadRequest)
}

func TestRequestHandling(t *testing.T) {
	e := newEnv(t)

	tests := []struct {
		name      string
		body      string
		wantField string
	}{
		{"malformed json", `{"email":`, "body"},
		{"empty body", ``, "body"},
		{"unknown field", `{"email":"a@b.co","password":"12345678","admin":true}`, "admin"},
		{"wrong type", `{"email":42,"password":"12345678"}`, "email"},
		{"two objects", `{"email":"a@b.co","password":"12345678"}{}`, "body"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := e.do(http.MethodPost, "/v1/auth/register", tt.body)
			expectStatus(t, r, http.StatusBadRequest)
			errs, _ := r.problem(t)["errors"].([]any)
			var first map[string]any
			if len(errs) > 0 {
				first, _ = errs[0].(map[string]any)
			}
			if len(errs) != 1 || first["field"] != tt.wantField {
				t.Errorf("errors = %v, want field %q", errs, tt.wantField)
			}
		})
	}

	t.Run("oversized body", func(t *testing.T) {
		big := `{"email":"` + strings.Repeat("a", 2<<20) + `"}`
		expectStatus(t, e.do(http.MethodPost, "/v1/auth/register", big), http.StatusBadRequest)
	})

	t.Run("request id is propagated", func(t *testing.T) {
		r := e.do(http.MethodGet, "/v1/me", nil, header("X-Request-ID", "trace-abc.123"))
		if r.header.Get("X-Request-ID") != "trace-abc.123" || r.problem(t)["request_id"] != "trace-abc.123" {
			t.Errorf("request id not propagated: header %q, body %s", r.header.Get("X-Request-ID"), r.body)
		}
		r = e.do(http.MethodGet, "/healthz", nil, header("X-Request-ID", "bad id with spaces"))
		if id := r.header.Get("X-Request-ID"); id == "" || id == "bad id with spaces" {
			t.Errorf("invalid request id must be replaced, got %q", id)
		}
	})

	t.Run("api responses are not cacheable", func(t *testing.T) {
		r := e.do(http.MethodGet, "/v1/events", nil)
		if r.header.Get("Cache-Control") != "no-store" || r.header.Get("X-Content-Type-Options") != "nosniff" {
			t.Errorf("headers = %v", r.header)
		}
	})
}
