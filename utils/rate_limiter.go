package utils

import (
	"net/http"
	"time"

	"golang.org/x/time/rate"
)

// RateLimiter ограничивает поток запросов к API по алгоритму token bucket.
// Ведро общее на весь сервис, а не на клиента: в задании нужен лимит на
// сервис целиком, и wrk ходит с одного адреса.
type RateLimiter struct {
	lim *rate.Limiter
	now func() time.Time
	// OnLimited, если задан, вызывается на каждый отклонённый запрос.
	OnLimited func()
}

// NewRateLimiter пропускает rps запросов в секунду с запасом burst токенов.
// now передаётся снаружи, чтобы тесты управляли временем, nil означает
// time.Now. rate.Limit(rps) задаётся в событиях в секунду. Если строить лимит
// из интервала, 1000 незаметно превратилось бы в одно событие в секунду.
func NewRateLimiter(rps float64, burst int, now func() time.Time) *RateLimiter {
	if now == nil {
		now = time.Now
	}
	return &RateLimiter{lim: rate.NewLimiter(rate.Limit(rps), burst), now: now}
}

// Middleware отвечает 429 на любой запрос к API, когда токены кончились,
// GET тоже: wrk без Lua-скрипта шлёт только GET, и прогон 2 должен упереться
// в лимит. Служебные /metrics, /healthz и /readyz идут мимо лимита, чтобы
// Prometheus и healthcheck Docker видели сервис и под нагрузкой.
//
// Лимитер не ждёт токен (Allow, а не Wait). Лишний запрос сразу получает 429,
// поэтому задержка принятых запросов не растёт. При RATE_LIMIT=1000000 токены
// пополняются раз в микросекунду, и прогон 1 лимит не замечает.
func (l *RateLimiter) Middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics", "/healthz", "/readyz":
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
