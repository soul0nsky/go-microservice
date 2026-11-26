package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/mux"

	"go-microservice/models"
	"go-microservice/services"
	"go-microservice/utils"
)

var integrationDiscardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// integrationFakeStore is an in-memory services.ObjectStore.
type integrationFakeStore struct {
	mu      sync.Mutex
	putErr  error
	objects map[string][]byte
}

func (f *integrationFakeStore) EnsureBucket(context.Context) error { return nil }

func (f *integrationFakeStore) Put(_ context.Context, key string, body []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.putErr != nil {
		return f.putErr
	}
	if f.objects == nil {
		f.objects = map[string][]byte{}
	}
	f.objects[key] = append([]byte(nil), body...)
	return nil
}

func (f *integrationFakeStore) snapshot() map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make(map[string][]byte, len(f.objects))
	for k, v := range f.objects {
		out[k] = v
	}
	return out
}

// integrationFakeExporter is a handlers.Integration with scripted behavior.
type integrationFakeExporter struct {
	ready bool
	err   error
	// block makes ExportUsers wait for ctx cancellation.
	block bool
	calls int
}

func (f *integrationFakeExporter) ExportUsers(ctx context.Context, _ []models.User) (string, error) {
	f.calls++
	if f.block {
		<-ctx.Done()
		return "", ctx.Err()
	}
	if f.err != nil {
		return "", f.err
	}
	return "exports/users-fake.json", nil
}

func (f *integrationFakeExporter) Ready() bool    { return f.ready }
func (f *integrationFakeExporter) Bucket() string { return "fake-bucket" }

func integrationNewTestServer(d Deps) http.Handler {
	d.Log = integrationDiscardLogger
	return utils.Recover(integrationDiscardLogger, nil)(NewRouter(d))
}

func integrationDo(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// integrationAssertUnavailable checks the 503 storage_unavailable response.
func integrationAssertUnavailable(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type %q", ct)
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	if body.Error.Code != "storage_unavailable" {
		t.Fatalf("error code %q", body.Error.Code)
	}
}

func TestExport_WritesObject(t *testing.T) {
	store := &integrationFakeStore{}
	svc := services.NewIntegrationService(store, "users-audit", integrationDiscardLogger)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	svc.Start(ctx)
	deadline := time.Now().Add(5 * time.Second)
	for !svc.Ready() {
		if time.Now().After(deadline) {
			t.Fatal("service did not become ready")
		}
		time.Sleep(time.Millisecond)
	}
	h := integrationNewTestServer(Deps{Users: services.NewUserService(), Integration: svc})

	for _, body := range []string{
		`{"name":"Ivan","email":"ivan@example.com"}`,
		`{"name":"Anna","email":"anna@example.com"}`,
	} {
		if rec := integrationDo(h, http.MethodPost, "/api/users", body); rec.Code != http.StatusCreated {
			t.Fatalf("create: %d %s", rec.Code, rec.Body)
		}
	}

	rec := integrationDo(h, http.MethodPost, "/api/users/export", "")
	if rec.Code != http.StatusCreated {
		t.Fatalf("export: %d %s", rec.Code, rec.Body)
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type %q", ct)
	}
	var resp struct {
		Bucket string `json:"bucket"`
		Key    string `json:"key"`
		Count  int    `json:"count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("body %q: %v", rec.Body, err)
	}
	if resp.Count != 2 || resp.Bucket != "users-audit" {
		t.Fatalf("response %+v", resp)
	}
	if !regexp.MustCompile(`^exports/users-\d{8}T\d{6}\.\d{3}Z-[0-9a-f]{4}\.json$`).MatchString(resp.Key) {
		t.Fatalf("key %q", resp.Key)
	}

	raw, ok := store.snapshot()[resp.Key]
	if !ok {
		t.Fatalf("object %q not stored: %v", resp.Key, store.snapshot())
	}
	var stored []models.User
	if err := json.Unmarshal(raw, &stored); err != nil {
		t.Fatalf("stored %q: %v", raw, err)
	}
	if len(stored) != 2 || stored[0] != (models.User{ID: 1, Name: "Ivan", Email: "ivan@example.com"}) ||
		stored[1] != (models.User{ID: 2, Name: "Anna", Email: "anna@example.com"}) {
		t.Fatalf("stored users %+v", stored)
	}
}

func TestExport_IgnoresBodyAndContentType(t *testing.T) {
	h := integrationNewTestServer(Deps{
		Users:       services.NewUserService(),
		Integration: &integrationFakeExporter{ready: true},
	})
	req := httptest.NewRequest(http.MethodPost, "/api/users/export", strings.NewReader("not json at all"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
}

func TestExport_StorageDown503(t *testing.T) {
	cases := []struct {
		name string
		deps func() Deps
	}{
		{"put fails", func() Deps {
			store := &integrationFakeStore{putErr: errors.New("boom")}
			svc := services.NewIntegrationService(store, "b", integrationDiscardLogger)
			ctx, cancel := context.WithCancel(context.Background())
			limit := time.Now().Add(5 * time.Second)
			svc.Start(ctx)
			for !svc.Ready() && time.Now().Before(limit) {
				time.Sleep(time.Millisecond)
			}
			cancel()
			return Deps{Integration: svc}
		}},
		{"not ready", func() Deps { return Deps{Integration: &integrationFakeExporter{ready: false}} }},
		{"nil integration", func() Deps { return Deps{} }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d := tc.deps()
			d.Users = services.NewUserService()
			h := integrationNewTestServer(d)
			integrationAssertUnavailable(t, integrationDo(h, http.MethodPost, "/api/users/export", ""))
		})
	}
}

func TestExport_NotReadyDoesNotCallExporter(t *testing.T) {
	ex := &integrationFakeExporter{ready: false}
	h := integrationNewTestServer(Deps{Users: services.NewUserService(), Integration: ex})
	integrationAssertUnavailable(t, integrationDo(h, http.MethodPost, "/api/users/export", ""))
	if ex.calls != 0 {
		t.Fatalf("exporter called %d times", ex.calls)
	}
}

func TestExport_TimeoutReturns503(t *testing.T) {
	ex := &integrationFakeExporter{ready: true, block: true}
	h := &integrationHandler{
		users:   services.NewUserService(),
		integ:   ex,
		log:     integrationDiscardLogger,
		timeout: 50 * time.Millisecond,
	}
	r := mux.NewRouter()
	r.HandleFunc("/api/users/export", h.export).Methods(http.MethodPost)

	start := time.Now()
	rec := integrationDo(r, http.MethodPost, "/api/users/export", "")
	integrationAssertUnavailable(t, rec)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("took %v", elapsed)
	}
}

func TestExport_RouteNotCapturedByID(t *testing.T) {
	h := integrationNewTestServer(Deps{
		Users:       services.NewUserService(),
		Integration: &integrationFakeExporter{ready: true},
	})
	rec := integrationDo(h, http.MethodPost, "/api/users/export", "")
	if rec.Code == http.StatusBadRequest {
		t.Fatalf("export taken for an id: %s", rec.Body)
	}
}
