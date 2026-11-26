package metrics

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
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
		want := `http_requests_total{code="404",method="GET",route="unmatched"} 1`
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
	want := `http_requests_total{code="200",method="GET",route="/api/users/{id}"} 3`
	if !metricsHasLine(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	for _, id := range []string{"1", "2", "3"} {
		if strings.Contains(out, `route="/api/users/`+id+`"`) {
			t.Fatalf("raw path leaked into a label:\n%s", out)
		}
	}
}

func TestMetrics_MethodNotAllowedLabel(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	metricsServe(m.Middleware(router, router), http.MethodPatch, "/api/users/1")
	out := metricsScrape(t, m)
	want := `http_requests_total{code="405",method="OTHER",route="method_not_allowed"} 1`
	if !metricsHasLine(out, want) {
		t.Fatalf("missing %q in:\n%s", want, out)
	}
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, `route="/api/users/{id}"`) && strings.Contains(l, `code="405"`) {
			t.Fatalf("405 got a route template: %s", l)
		}
	}
}

func TestMetrics_HistogramBuckets(t *testing.T) {
	router := metricsNewRouter(true)
	m := New()
	metricsServe(m.Middleware(router, router), http.MethodGet, "/api/users")
	out := metricsScrape(t, m)
	prefix := `http_request_duration_seconds_bucket{method="GET",route="/api/users",`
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
	m.S3Op("put_export", "ok")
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
		`s3_operations_total{op="put_export",result="ok"} 1`,
	} {
		if !metricsHasLine(out, want) {
			t.Fatalf("missing %q in:\n%s", want, out)
		}
	}
}
