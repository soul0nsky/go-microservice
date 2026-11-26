package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func serve(method, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	NewRouter(Deps{}).ServeHTTP(rec, httptest.NewRequest(method, path, nil))
	return rec
}

func TestRouter_Healthz(t *testing.T) {
	rec := serve(http.MethodGet, "/healthz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ok"}` {
		t.Fatalf("body %q", got)
	}
}

func TestRouter_ReadyzDegradedWithoutS3(t *testing.T) {
	rec := serve(http.MethodGet, "/readyz")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if got := strings.TrimSpace(rec.Body.String()); got != `{"status":"ready","s3":"degraded"}` {
		t.Fatalf("body %q", got)
	}
}

func TestRouter_NotFoundJSON(t *testing.T) {
	rec := serve(http.MethodGet, "/nope")
	if rec.Code != http.StatusNotFound {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `"code":"not_found"`) {
		t.Fatalf("body %s", rec.Body)
	}
}

func TestRouter_MethodNotAllowedJSONWithAllow(t *testing.T) {
	rec := serve(http.MethodPost, "/healthz")
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("status %d", rec.Code)
	}
	if got := rec.Header().Get("Allow"); got != "GET" {
		t.Fatalf("Allow %q, want GET", got)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if !strings.Contains(rec.Body.String(), `"code":"method_not_allowed"`) {
		t.Fatalf("body %s", rec.Body)
	}
}
