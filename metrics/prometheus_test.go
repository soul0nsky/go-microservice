package metrics

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"go-microservice/utils"
)

func metricsNewRouter(withErrorHandlers bool) *mux.Router {
	r := mux.NewRouter()
	ok := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	r.Handle("/api/users", ok).Methods(http.MethodGet, http.MethodPost)
	r.Handle("/api/users/{id}", ok).Methods(http.MethodGet, http.MethodPut, http.MethodDelete)
	if withErrorHandlers {
		r.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNotFound)
		})
		r.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusMethodNotAllowed)
		})
	}
	return r
}

func metricsServe(h http.Handler, method, path string) {
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(method, path, nil))
}

func metricsScrape(t *testing.T, m *Metrics) string {
	t.Helper()
	rec := httptest.NewRecorder()
	m.Handler().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("scrape status %d", rec.Code)
	}
	return rec.Body.String()
}

func metricsHasLine(out, line string) bool {
	for _, l := range strings.Split(out, "\n") {
		if l == line {
			return true
		}
	}
	return false
}

func TestMetrics_CountsUnmatched404(t *testing.T) {
	for _, withHandlers := range []bool{true, false} {
		router := metricsNewRouter(withHandlers)
		m := New()
		metricsServe(m.Middleware(router, router), http.MethodGet, "/nope")
		out := metricsScrape(t, m)
		want := `http_requests_total{endpoint="unmatched",method="GET",status="404"} 1`
		if !metricsHasLine(out, want) {
			t.Fatalf("withHandlers=%v: missing %q in:\n%s", withHandlers, want, out)
		}
	}
}

func TestMetrics_TwoServersNoPanic(t *testing.T) {
	for i := 0; i < 2; i++ {
		router := metricsNewRouter(true)
		m := New()
		if err := m.RegisterQueueLength("audit", func() int { return 0 }); err != nil {
			t.Fatalf("server %d: %v", i, err)
		}
		metricsServe(m.Middleware(router, router), http.MethodGet, "/api/users")
		if out := metricsScrape(t, m); !strings.Contains(out, "http_requests_total") {
			t.Fatalf("server %d: no counter in output", i)
		}
	}
}

func TestMetrics_RouteTemplateNotPath(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	h := m.Middleware(router, router)
	for _, id := range []string{"1", "2", "3"} {
		metricsServe(h, http.MethodGet, "/api/users/"+id)
	}
	out := metricsScrape(t, m)
	want := `http_requests_total{endpoint="/api/users/{id}",method="GET",status="200"} 3`
	if !metricsHasLine(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	for _, id := range []string{"1", "2", "3"} {
		if strings.Contains(out, `endpoint="/api/users/`+id+`"`) {
			t.Fatalf("raw path leaked into a label:\n%s", out)
		}
	}
}

func TestMetrics_MethodNotAllowedLabel(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	metricsServe(m.Middleware(router, router), http.MethodPatch, "/api/users/1")
	out := metricsScrape(t, m)
	want := `http_requests_total{endpoint="method_not_allowed",method="OTHER",status="405"} 1`
	if !metricsHasLine(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `endpoint="/api/users/{id}"`) && strings.Contains(l, `status="405"`) {
			t.Fatalf("405 got a route template: %s", l)
		}
	}
}

func TestMetrics_HistogramBuckets(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	metricsServe(m.Middleware(router, router), http.MethodGet, "/api/users")
	out := metricsScrape(t, m)
	prefix := `http_request_duration_seconds_bucket{endpoint="/api/users",method="GET",`
	n := 0
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	if n != 17 {
		t.Fatalf("got %d bucket lines, want 17:\n%s", n, out)
	}
	for _, le := range []string{`le="2.5e-05"`, `le="2.5"`, `le="+Inf"`} {
		if !strings.Contains(out, prefix+le) {
			t.Fatalf("missing bucket %s", le)
		}
	}
}

func TestMetrics_CountersAndGauges(t *testing.T) {
	m := New()
	m.RateLimited()
	m.RateLimited()
	m.WorkerEvent("audit", "dropped")
	m.S3Op("put_audit", "ok")
	if err := m.RegisterQueueLength("audit", func() int { return 7 }); err != nil {
		t.Fatal(err)
	}
	if err := m.RegisterQueueLength("audit", func() int { return 1 }); err == nil {
		t.Fatal("second registration for the same worker must fail")
	}
	out := metricsScrape(t, m)
	for _, want := range []string{
		`http_rate_limited_total 2`,
		`worker_events_total{result="dropped",worker="audit"} 1`,
		`worker_queue_length{worker="audit"} 7`,
		`s3_operations_total{op="put_audit",result="ok"} 1`,
	} {
		if !metricsHasLine(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// Прогон 2 задания ищет в /metrics строку http_requests_total со status="429".
// Цепочка та же, что в main.go: метрики снаружи, лимитер внутри.
func TestMetrics_RateLimited429InRequestsTotal(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	t0 := time.Unix(1_700_000_000, 0)
	lim := utils.NewRateLimiter(1000, 100, func() time.Time { return t0 })
	lim.OnLimited = m.RateLimited
	h := m.Middleware(router, lim.Middleware(router))
	for i := 0; i < 150; i++ {
		metricsServe(h, http.MethodGet, "/api/users")
	}
	out := metricsScrape(t, m)
	for _, want := range []string{
		`http_requests_total{endpoint="/api/users",method="GET",status="200"} 100`,
		`http_requests_total{endpoint="/api/users",method="GET",status="429"} 50`,
		`http_rate_limited_total 50`,
	} {
		if !metricsHasLine(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}

// Паника в обработчике превращается Recover в 500, и метрики стоят снаружи
// Recover, поэтому ошибка видна как http_requests_total{status="500"}.
func TestMetrics_PanicCountedAs500(t *testing.T) {
	r := mux.NewRouter()
	r.HandleFunc("/api/users", func(http.ResponseWriter, *http.Request) { panic("boom") }).Methods(http.MethodGet)
	m := New()
	lim := utils.NewRateLimiter(1000, 100, nil)
	h := m.Middleware(r, utils.Recover(utils.NewLogger("info", &bytes.Buffer{}), nil)(lim.Middleware(r)))
	metricsServe(h, http.MethodGet, "/api/users")
	out := metricsScrape(t, m)
	want := `http_requests_total{endpoint="/api/users",method="GET",status="500"} 1`
	if !metricsHasLine(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
}
