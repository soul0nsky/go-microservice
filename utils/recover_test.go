package utils

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRecover_PanicReturns500JSON(t *testing.T) {
	var logBuf bytes.Buffer
	log := NewLogger("info", &logBuf)
	hooked := false
	hook := func(r *http.Request, v any, stack []byte) {
		hooked = true
		if len(stack) == 0 {
			t.Error("empty stack in hook")
		}
	}
	h := Recover(log, hook)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("secret panic text")
	}))

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/boom", nil))

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status %d", rec.Code)
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("content type %q", ct)
	}
	if strings.Contains(rec.Body.String(), "secret panic text") {
		t.Fatalf("panic text leaked to the client: %s", rec.Body)
	}
	var raw map[string]map[string]string
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("bad json %q: %v", rec.Body, err)
	}
	if raw["error"]["code"] != CodeInternal {
		t.Fatalf("code %q", raw["error"]["code"])
	}
	if raw["error"]["request_id"] == "" {
		t.Fatalf("empty request_id: %s", rec.Body)
	}
	if !hooked {
		t.Fatal("hook not called")
	}
	logged := logBuf.String()
	if !strings.Contains(logged, `"msg":"panic recovered"`) || !strings.Contains(logged, `"level":"ERROR"`) ||
		!strings.Contains(logged, "secret panic text") {
		t.Fatalf("panic not logged properly: %s", logged)
	}
}

func TestRecover_RequestIDPropagated(t *testing.T) {
	var seen string
	h := Recover(NewLogger("info", &bytes.Buffer{}), nil)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = RequestID(r.Context())
		WriteError(w, r, http.StatusBadRequest, "x", "m")
	}))

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", "abc-123")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got != "abc-123" {
		t.Fatalf("header %q", got)
	}
	if seen != "abc-123" {
		t.Fatalf("context id %q", seen)
	}
	if !strings.Contains(rec.Body.String(), `"request_id":"abc-123"`) {
		t.Fatalf("body %s", rec.Body)
	}

	// Without a header ids are generated and differ between requests.
	rec1, rec2 := httptest.NewRecorder(), httptest.NewRecorder()
	h.ServeHTTP(rec1, httptest.NewRequest(http.MethodGet, "/", nil))
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/", nil))
	id1, id2 := rec1.Header().Get("X-Request-ID"), rec2.Header().Get("X-Request-ID")
	if id1 == "" || id1 == id2 {
		t.Fatalf("generated ids %q %q", id1, id2)
	}

	// An unusable incoming id is replaced.
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.Header.Set("X-Request-ID", strings.Repeat("a", 65))
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if got := rec.Header().Get("X-Request-ID"); got == "" || len(got) > 64 {
		t.Fatalf("long id not replaced: %q", got)
	}
}

func TestRecover_AbortHandlerRepanics(t *testing.T) {
	h := Recover(NewLogger("info", &bytes.Buffer{}), nil)(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("recovered %v, want http.ErrAbortHandler", v)
		}
	}()
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
	t.Fatal("expected a panic")
}
