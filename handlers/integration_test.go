package handlers

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"go-microservice/services"
	"go-microservice/utils"
)

var integrationDiscardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

// integrationFakeStore это services.ObjectStore в памяти.
type integrationFakeStore struct {
	mu      sync.Mutex
	objects map[string][]byte
}

func (f *integrationFakeStore) EnsureBucket(context.Context) error { return nil }

func (f *integrationFakeStore) Put(_ context.Context, key string, body []byte, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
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

type integrationReady bool

func (r integrationReady) Ready() bool { return bool(r) }

func integrationDo(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, rd))
	return rec
}

// Сквозной сценарий журнала операций: обработчики, диспетчер и сервис S3
// настоящие, подменено только хранилище. POST, PUT и DELETE дают по
// JSON-объекту, чтение в бакет ничего не пишет, самих пользователей там нет.
func TestAuditLog_ObjectPerWriteOperation(t *testing.T) {
	store := &integrationFakeStore{}
	integ := services.NewIntegrationService(store, "users-audit", integrationDiscardLogger)
	disp := services.NewDispatcher(services.DefaultDispatcherConfig(), integrationDiscardLogger, integ, nil)
	disp.Start()
	h := utils.Recover(integrationDiscardLogger, nil)(NewRouter(Deps{
		Users: services.NewUserService(), Events: disp, Integration: integ, Log: integrationDiscardLogger,
	}))

	steps := []struct {
		method, path, body string
		want               int
	}{
		{http.MethodPost, "/api/users", `{"name":"Ivan","email":"ivan@example.com"}`, http.StatusCreated},
		{http.MethodGet, "/api/users", "", http.StatusOK},
		{http.MethodGet, "/api/users/1", "", http.StatusOK},
		{http.MethodPut, "/api/users/1", `{"name":"Ivan P","email":"ivan@example.com"}`, http.StatusOK},
		{http.MethodDelete, "/api/users/1", "", http.StatusNoContent},
	}
	for _, s := range steps {
		if rec := integrationDo(h, s.method, s.path, s.body); rec.Code != s.want {
			t.Fatalf("%s %s: status %d, want %d: %s", s.method, s.path, rec.Code, s.want, rec.Body)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := disp.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}

	objects := store.snapshot()
	if len(objects) != 3 {
		t.Fatalf("objects %d, want 3: %v", len(objects), objects)
	}
	var actions []string
	for key, body := range objects {
		if !strings.HasPrefix(key, "audit/") || !strings.HasSuffix(key, ".json") {
			t.Errorf("key %q is not audit/…/.json", key)
		}
		var ev services.Event
		if err := json.Unmarshal(body, &ev); err != nil {
			t.Fatalf("%s: not one JSON object: %v", key, err)
		}
		if ev.UserID != 1 || ev.RequestID == "" {
			t.Errorf("%s: event %+v", key, ev)
		}
		actions = append(actions, ev.Action)
	}
	sort.Strings(actions)
	if strings.Join(actions, ",") != "CREATE,DELETE,UPDATE" {
		t.Errorf("actions %v", actions)
	}
}

func TestReadyz_ReportsBucket(t *testing.T) {
	for _, tc := range []struct {
		integ Integration
		want  string
	}{
		{integrationReady(true), `"s3":"ok"`},
		{integrationReady(false), `"s3":"degraded"`},
	} {
		h := NewRouter(Deps{Integration: tc.integ, Log: integrationDiscardLogger})
		rec := integrationDo(h, http.MethodGet, "/readyz", "")
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), tc.want) {
			t.Fatalf("readyz %d %s, want %s", rec.Code, rec.Body, tc.want)
		}
	}
}

// Выгрузка пользователей в S3 убрана: по заданию пользователей в S3 не храним.
func TestExportRouteRemoved(t *testing.T) {
	h := NewRouter(Deps{Users: services.NewUserService(), Log: integrationDiscardLogger})
	if rec := integrationDo(h, http.MethodPost, "/api/users/export", ""); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/users/export: status %d, want 405", rec.Code)
	}
}
