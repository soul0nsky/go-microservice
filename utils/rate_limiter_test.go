package utils

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func limiterNext() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusCreated)
	})
}

func limiterStatus(h http.Handler, method, path string) int {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec.Code
}

func TestLimiter_AllowsBurstThen1000PerSecond(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	now := t0
	clock := func() time.Time { return now }
	h := NewWritesLimiter(1000, 5000, clock).Middleware(limiterNext())

	for i := 0; i < 5000; i++ {
		if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusCreated {
			t.Fatalf("burst request %d: status %d, want 201", i+1, got)
		}
	}
	if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusTooManyRequests {
		t.Fatalf("request 5001: status %d, want 429", got)
	}

	now = t0.Add(time.Second)
	for i := 0; i < 1000; i++ {
		if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusCreated {
			t.Fatalf("refill request %d: status %d, want 201", i+1, got)
		}
	}
	if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusTooManyRequests {
		t.Fatalf("request after refill: status %d, want 429", got)
	}
}

func TestLimiter_DoesNotLimitGET(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := NewWritesLimiter(1, 1, func() time.Time { return t0 }).Middleware(limiterNext())

	for i := 0; i < 1000; i++ {
		if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusCreated {
			t.Fatalf("GET %d: status %d, want pass-through", i+1, got)
		}
	}
	for _, m := range []string{http.MethodHead, http.MethodOptions, http.MethodPatch} {
		for i := 0; i < 5; i++ {
			if got := limiterStatus(h, m, "/api/users"); got != http.StatusCreated {
				t.Fatalf("%s %d: status %d, want pass-through", m, i+1, got)
			}
		}
	}
	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		for i := 0; i < 3; i++ {
			if got := limiterStatus(h, http.MethodPost, p); got != http.StatusCreated {
				t.Fatalf("POST %s %d: status %d, want pass-through", p, i+1, got)
			}
		}
	}
}

func TestLimiter_Returns429WithRetryAfter(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	lim := NewWritesLimiter(1, 1, func() time.Time { return t0 })
	limited := 0
	lim.OnLimited = func() { limited++ }
	h := Recover(NewLogger("info", &bytes.Buffer{}), nil)(lim.Middleware(limiterNext()))

	if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusCreated {
		t.Fatalf("first POST: status %d, want 201", got)
	}
	for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodDelete} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(m, "/api/users/1", nil))
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("%s: status %d, want 429", m, rec.Code)
		}
		if got := rec.Header().Get("Retry-After"); got != "1" {
			t.Fatalf("%s: Retry-After %q", m, got)
		}
		if got := rec.Header().Get("Content-Type"); got != "application/json" {
			t.Fatalf("%s: Content-Type %q", m, got)
		}
		var body map[string]map[string]string
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("%s: bad json %q: %v", m, rec.Body, err)
		}
		if body["error"]["code"] != CodeRateLimited || body["error"]["request_id"] == "" {
			t.Fatalf("%s: unexpected body %s", m, rec.Body)
		}
	}
	// У PATCH нет маршрута, и лимит на него не действует.
	if got := limiterStatus(h, http.MethodPatch, "/api/users/1"); got != http.StatusCreated {
		t.Fatalf("PATCH: status %d, want pass-through", got)
	}
	if limited != 3 {
		t.Fatalf("OnLimited called %d times, want 3", limited)
	}
}
