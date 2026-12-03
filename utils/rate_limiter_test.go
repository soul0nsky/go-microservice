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

// Прогон 2 задания: RATE_LIMIT=1000, RATE_BURST=100, wrk шлёт GET.
func TestLimiter_AllowsBurstThen1000PerSecond(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	now := t0
	clock := func() time.Time { return now }
	h := NewRateLimiter(1000, 100, clock).Middleware(limiterNext())

	for i := 0; i < 100; i++ {
		if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusCreated {
			t.Fatalf("burst request %d: status %d, want 201", i+1, got)
		}
	}
	if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusTooManyRequests {
		t.Fatalf("request 101: status %d, want 429", got)
	}

	// За 50 мс набегает 50 токенов.
	now = t0.Add(50 * time.Millisecond)
	for i := 0; i < 50; i++ {
		if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusCreated {
			t.Fatalf("refill request %d: status %d, want 201", i+1, got)
		}
	}
	if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusTooManyRequests {
		t.Fatalf("request after refill: status %d, want 429", got)
	}
}

// Прогон 1 задания: RATE_LIMIT=1000000 с тем же burst 100 не режет поток.
func TestLimiter_HighLimitDoesNotReject(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	now := t0
	h := NewRateLimiter(1_000_000, 100, func() time.Time { return now }).Middleware(limiterNext())

	// 20 соединений wrk приходят пачками по 20 запросов в один момент, пачка
	// каждые 100 мкс: 200 000 запросов в секунду, больше 126 831 из прогона 1.
	for i := 0; i < 10_000; i++ {
		now = t0.Add(time.Duration(i) * 100 * time.Microsecond)
		for c := 0; c < 20; c++ {
			if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusCreated {
				t.Fatalf("batch %d, request %d: status %d, want 201", i+1, c+1, got)
			}
		}
	}
}

func TestLimiter_LimitsAllMethods(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := NewRateLimiter(1, 1, func() time.Time { return t0 }).Middleware(limiterNext())

	if got := limiterStatus(h, http.MethodGet, "/api/users"); got != http.StatusCreated {
		t.Fatalf("first GET: status %d, want 201", got)
	}
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch} {
		if got := limiterStatus(h, m, "/api/users/1"); got != http.StatusTooManyRequests {
			t.Fatalf("%s: status %d, want 429", m, got)
		}
	}
}

func TestLimiter_ServicePathsBypass(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	h := NewRateLimiter(1, 1, func() time.Time { return t0 }).Middleware(limiterNext())
	limiterStatus(h, http.MethodGet, "/api/users") // единственный токен

	for _, p := range []string{"/healthz", "/readyz", "/metrics"} {
		for i := 0; i < 100; i++ {
			if got := limiterStatus(h, http.MethodGet, p); got != http.StatusCreated {
				t.Fatalf("GET %s %d: status %d, want pass-through", p, i+1, got)
			}
		}
	}
}

func TestLimiter_Returns429WithRetryAfter(t *testing.T) {
	t0 := time.Unix(1_700_000_000, 0)
	lim := NewRateLimiter(1, 1, func() time.Time { return t0 })
	limited := 0
	lim.OnLimited = func() { limited++ }
	h := Recover(NewLogger("info", &bytes.Buffer{}), nil)(lim.Middleware(limiterNext()))

	if got := limiterStatus(h, http.MethodPost, "/api/users"); got != http.StatusCreated {
		t.Fatalf("first POST: status %d, want 201", got)
	}
	for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete} {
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
	if limited != 4 {
		t.Fatalf("OnLimited called %d times, want 4", limited)
	}
}
