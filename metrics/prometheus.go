package metrics

import (
	"errors"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// latencyBuckets начинаются с 25 микросекунд. Обработчики отвечают за десятки
// микросекунд, и со стандартными корзинами почти всё попало бы в первую.
var latencyBuckets = []float64{
	0.000025, 0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005,
	0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5,
}

// Metrics держит собственный реестр. Глобально ничего не регистрируется, поэтому
// второй экземпляр, как в тестах, не падает с паникой из-за повторной регистрации.
type Metrics struct {
	Registry *prometheus.Registry

	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	inFlight     prometheus.Gauge
	rateLimited  prometheus.Counter
	workerEvents *prometheus.CounterVec
	s3Ops        *prometheus.CounterVec
}

// New регистрирует метрики сервиса и стандартные коллекторы Go runtime и процесса.
func New() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "HTTP requests by method, endpoint template and status code.",
		}, []string{"method", "endpoint", "status"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Time spent inside the handler chain, by method and endpoint template.",
			Buckets: latencyBuckets,
		}, []string{"method", "endpoint"}),
		inFlight: prometheus.NewGauge(prometheus.GaugeOpts{
			Name: "http_requests_in_flight",
			Help: "HTTP requests currently being served.",
		}),
		rateLimited: prometheus.NewCounter(prometheus.CounterOpts{
			Name: "http_rate_limited_total",
			Help: "Requests rejected by the rate limiter.",
		}),
		workerEvents: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "worker_events_total",
			Help: "Events handled by background workers, by result.",
		}, []string{"worker", "result"}),
		s3Ops: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "s3_operations_total",
			Help: "Object storage operations by result.",
		}, []string{"op", "result"}),
	}
	m.Registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		m.requests, m.duration, m.inFlight, m.rateLimited, m.workerEvents, m.s3Ops,
	)
	return m
}

// Handler отдаёт реестр в текстовом формате Prometheus.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}

// Middleware считает каждый запрос, дошедший до next. Он оборачивает
// роутер, а не подключается через router.Use, потому что Use не видит
// обработчики 404 и 405. router нужен только для шаблона маршрута в метке endpoint.
// Middleware стоит снаружи лимитера, поэтому ответы 429 попадают в
// http_requests_total{status="429"}.
func (m *Metrics) Middleware(router *mux.Router, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		start := time.Now()
		// Маршрут определяется до вызова next, потому
		// что обработчики могут изменить запрос.
		endpoint := endpointLabel(router, r)
		method := methodLabel(r.Method)
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)

		m.requests.WithLabelValues(method, endpoint, strconv.Itoa(rec.code)).Inc()
		m.duration.WithLabelValues(method, endpoint).Observe(time.Since(start).Seconds())
	})
}

// endpointLabel возвращает шаблон маршрута, чтобы число рядов метрики
// оставалось ограниченным: с сырым путём на каждый id появился бы свой
// ряд. Результат Match не используется, при заданном NotFoundHandler
// он true даже для 404, поэтому исход читается из MatchErr.
func endpointLabel(router *mux.Router, r *http.Request) string {
	var mm mux.RouteMatch
	router.Match(r, &mm)
	if mm.Route != nil && mm.MatchErr == nil {
		if tpl, err := mm.Route.GetPathTemplate(); err == nil {
			return tpl
		}
		return "unmatched"
	}
	if errors.Is(mm.MatchErr, mux.ErrMethodMismatch) {
		return "method_not_allowed"
	}
	return "unmatched"
}

// methodLabel сводит незнакомые методы в OTHER, чтобы ограничить число рядов.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
		return method
	}
	return "OTHER"
}

type statusRecorder struct {
	http.ResponseWriter
	code        int
	wroteHeader bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wroteHeader {
		s.code = code
		s.wroteHeader = true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(p []byte) (int, error) {
	// Write без WriteHeader означает 200, это и есть начальное значение code.
	s.wroteHeader = true
	return s.ResponseWriter.Write(p)
}

// Unwrap даёт http.ResponseController добраться до исходного writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// RateLimited учитывает запрос, отклонённый лимитером.
func (m *Metrics) RateLimited() { m.rateLimited.Inc() }

// WorkerEvent учитывает событие воркера, result принимает
// значения ok, dropped или panic. Метод подходит под интерфейс
// наблюдателя воркеров, и пакет services импортировать не нужно.
func (m *Metrics) WorkerEvent(worker, result string) {
	m.workerEvents.WithLabelValues(worker, result).Inc()
}

// RegisterQueueLength публикует длину очереди воркера, она читается при каждом
// опросе Prometheus. Повторная регистрация того же воркера возвращает ошибку.
func (m *Metrics) RegisterQueueLength(worker string, f func() int) error {
	return m.Registry.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        "worker_queue_length",
		Help:        "Events waiting in a worker queue.",
		ConstLabels: prometheus.Labels{"worker": worker},
	}, func() float64 { return float64(f()) }))
}

// S3Op учитывает операцию с объектным хранилищем. op принимает значения
// put_audit или ensure_bucket, result это ok или error.
func (m *Metrics) S3Op(op, result string) {
	m.s3Ops.WithLabelValues(op, result).Inc()
}
