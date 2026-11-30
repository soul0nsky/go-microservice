package utils

import (
	"net/http"
	"time"

	"golang.org/x/time/rate"
)

// WritesLimiter это лимитер по алгоритму token bucket для методов, которые меняют данные.
type WritesLimiter struct {
	lim *rate.Limiter
	now func() time.Time
	// OnLimited, если задан, вызывается на каждый отклонённый запрос.
	OnLimited func()
}

// NewWritesLimiter пропускает rps запросов в секунду с запасом burst токенов.
// now передаётся снаружи, чтобы тесты управляли временем, nil означает
// time.Now. rate.Limit(rps) задаётся в событиях в секунду. Если строить лимит
// из интервала, 1000 незаметно превратилось бы в одно событие в секунду.
func NewWritesLimiter(rps float64, burst int, now func() time.Time) *WritesLimiter {
	if now == nil {
		now = time.Now
	}
	return &WritesLimiter{lim: rate.NewLimiter(rate.Limit(rps), burst), now: now}
}

// Middleware отвечает 429 на POST, PUT и DELETE, когда токены кончились.
// Чтение и служебные пути проходят без проверки. wrk держит по одному
// запросу на соединение, и по закону Литтла общий лимит 1000 req/s поднял бы
// среднюю задержку намного выше 10 мс и отклонил бы большую часть нагрузки.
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
