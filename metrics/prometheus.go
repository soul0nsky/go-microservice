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

// latencyBuckets start at 25 microseconds because handlers answer in tens of
// microseconds; the default buckets would put nearly everything in the first.
var latencyBuckets = []float64{
	0.000025, 0.00005, 0.0001, 0.00025, 0.0005, 0.001, 0.0025, 0.005,
	0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5,
}

// Metrics owns a private registry. Nothing is registered globally, so creating
// it twice (as tests do) does not panic with a duplicate registration.
type Metrics struct {
	Registry *prometheus.Registry

	requests     *prometheus.CounterVec
	duration     *prometheus.HistogramVec
	inFlight     prometheus.Gauge
	rateLimited  prometheus.Counter
	workerEvents *prometheus.CounterVec
	s3Ops        *prometheus.CounterVec
}

// New returns Metrics with the Go runtime and process collectors and the
// service metrics registered.
func New() *Metrics {
	m := &Metrics{
		Registry: prometheus.NewRegistry(),
		requests: prometheus.NewCounterVec(prometheus.CounterOpts{
			Name: "http_requests_total",
			Help: "HTTP requests by method, route template and status code.",
		}, []string{"method", "route", "code"}),
		duration: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Time spent inside the handler chain, by method and route template.",
			Buckets: latencyBuckets,
		}, []string{"method", "route"}),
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

// Handler serves the registry in the Prometheus text format.
func (m *Metrics) Handler() http.Handler {
	return promhttp.HandlerFor(m.Registry, promhttp.HandlerOpts{})
}

// Middleware counts every request that reaches next. It wraps the router
// instead of using router.Use, which never sees the 404 and 405 handlers.
// router is only used to find the route template for the label.
func (m *Metrics) Middleware(router *mux.Router, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.inFlight.Inc()
		defer m.inFlight.Dec()

		start := time.Now()
		// Resolved before next runs: handlers may rewrite the request.
		route := routeLabel(router, r)
		method := methodLabel(r.Method)
		rec := &statusRecorder{ResponseWriter: w, code: http.StatusOK}
		next.ServeHTTP(rec, r)

		m.requests.WithLabelValues(method, route, strconv.Itoa(rec.code)).Inc()
		m.duration.WithLabelValues(method, route).Observe(time.Since(start).Seconds())
	})
}

// routeLabel returns the route template, which keeps the label cardinality
// bounded (a raw path would create one series per id). The result of Match is
// ignored: with NotFoundHandler set it is true even for a 404, so the outcome
// is read from MatchErr.
func routeLabel(router *mux.Router, r *http.Request) string {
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

// methodLabel folds unknown methods into OTHER to bound the cardinality.
func methodLabel(method string) string {
	switch method {
	case http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete:
		return method
	}
	return "OTHER"
}

// statusRecorder remembers the status code written by the handler.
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
	// A Write without WriteHeader implies 200, which is the initial code.
	s.wroteHeader = true
	return s.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// RateLimited counts a request rejected by the rate limiter.
func (m *Metrics) RateLimited() { m.rateLimited.Inc() }

// WorkerEvent counts an event handled by a worker; result is ok, dropped or
// panic. It satisfies the workers' observer interface without importing them.
func (m *Metrics) WorkerEvent(worker, result string) {
	m.workerEvents.WithLabelValues(worker, result).Inc()
}

// RegisterQueueLength exposes the length of a worker queue, read on every
// scrape. A second registration for the same worker returns an error.
func (m *Metrics) RegisterQueueLength(worker string, f func() int) error {
	return m.Registry.Register(prometheus.NewGaugeFunc(prometheus.GaugeOpts{
		Name:        "worker_queue_length",
		Help:        "Events waiting in a worker queue.",
		ConstLabels: prometheus.Labels{"worker": worker},
	}, func() float64 { return float64(f()) }))
}

// S3Op counts an object storage operation: op is put_audit, put_export or
// ensure_bucket, result is ok or error.
func (m *Metrics) S3Op(op, result string) {
	m.s3Ops.WithLabelValues(op, result).Inc()
}
