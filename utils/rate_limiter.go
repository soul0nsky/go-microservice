package utils

import (
	"net/http"
	"time"

	"golang.org/x/time/rate"
)

// WritesLimiter is a token-bucket limiter for the methods that change data.
type WritesLimiter struct {
	lim *rate.Limiter
	now func() time.Time
	// OnLimited, if set, is called for every rejected request.
	OnLimited func()
}

// NewWritesLimiter allows rps requests per second with a burst of burst
// tokens. now is injected so tests can control time; nil means time.Now.
// rate.Limit(rps) is events per second; building the limit from an interval
// instead would silently turn 1000 into one event per second.
func NewWritesLimiter(rps float64, burst int, now func() time.Time) *WritesLimiter {
	if now == nil {
		now = time.Now
	}
	return &WritesLimiter{lim: rate.NewLimiter(rate.Limit(rps), burst), now: now}
}

// Middleware rejects POST, PUT and DELETE with 429 once the bucket is empty.
// Reads and the service endpoints pass untouched: wrk keeps one request in
// flight per connection, so by Little's law a global limit of 1000 req/s
// would cap the average latency far above 10 ms and reject most of the load.
func (l *WritesLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics", "/healthz", "/readyz":
			next.ServeHTTP(w, r)
			return
		}
		switch r.Method {
		case http.MethodPost, http.MethodPut, http.MethodDelete:
		default:
			next.ServeHTTP(w, r)
			return
		}
		if l.lim.AllowN(l.now(), 1) {
			next.ServeHTTP(w, r)
			return
		}
		w.Header().Set("Retry-After", "1")
		WriteError(w, r, http.StatusTooManyRequests, CodeRateLimited, "rate limit exceeded")
		if l.OnLimited != nil {
			l.OnLimited()
		}
	})
}
