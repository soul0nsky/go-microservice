package handlers

import (
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"go-microservice/models"
	"go-microservice/services"
	"go-microservice/utils"
)

var userDiscardLogger = slog.New(slog.NewTextHandler(io.Discard, nil))

func userNewTestServer(t *testing.T) http.Handler {
	t.Helper()
	return utils.Recover(userDiscardLogger, nil)(NewRouter(Deps{Users: services.NewUserService(), Log: userDiscardLogger}))
}

func userDo(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	req := httptest.NewRequest(method, path, rd)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func userDecode[T any](t *testing.T, rec *httptest.ResponseRecorder) T {
	t.Helper()
	var v T
	if err := json.Unmarshal(rec.Body.Bytes(), &v); err != nil {
		t.Fatalf("body %q: %v", rec.Body.String(), err)
	}
	return v
}

const userIvanBody = `{"name":"Ivan","email":"ivan@example.com"}`

func TestCreateUser_Returns201LocationAndID(t *testing.T) {
	h := userNewTestServer(t)
	rec := userDo(h, http.MethodPost, "/api/users", userIvanBody)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	if loc := rec.Header().Get("Location"); loc != "/api/users/1" {
		t.Fatalf("Location %q", loc)
	}
	u := userDecode[models.User](t, rec)
	if u.ID != 1 || u.Name != "Ivan" || u.Email != "ivan@example.com" {
		t.Fatalf("user %+v", u)
	}
	rec = userDo(h, http.MethodPost, "/api/users", userIvanBody)
	if u2 := userDecode[models.User](t, rec); u2.ID != 2 {
		t.Fatalf("second id %d, want 2", u2.ID)
	}
}

func TestListUsers(t *testing.T) {
	h := userNewTestServer(t)
	rec := userDo(h, http.MethodGet, "/api/users", "")
	if rec.Code != http.StatusOK || strings.TrimSpace(rec.Body.String()) != "[]" {
		t.Fatalf("empty list: %d %q", rec.Code, rec.Body)
	}
	userDo(h, http.MethodPost, "/api/users", `{"name":"A","email":"a@x.io"}`)
	userDo(h, http.MethodPost, "/api/users", `{"name":"B","email":"b@x.io"}`)
	rec = userDo(h, http.MethodGet, "/api/users", "")
	list := userDecode[[]models.User](t, rec)
	if len(list) != 2 || list[0].ID != 1 || list[1].ID != 2 || list[0].Name != "A" {
		t.Fatalf("list %+v", list)
	}
}

func TestGetUser(t *testing.T) {
	h := userNewTestServer(t)
	userDo(h, http.MethodPost, "/api/users", userIvanBody)
	rec := userDo(h, http.MethodGet, "/api/users/1", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d", rec.Code)
	}
	if u := userDecode[models.User](t, rec); u.Name != "Ivan" {
		t.Fatalf("user %+v", u)
	}
	if rec := userDo(h, http.MethodGet, "/api/users/2", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("missing: status %d", rec.Code)
	}
}

func TestUpdateUser(t *testing.T) {
	h := userNewTestServer(t)
	userDo(h, http.MethodPost, "/api/users", userIvanBody)
	rec := userDo(h, http.MethodPut, "/api/users/1", `{"name":"  Ivan P ","email":"ivan.p@example.com"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	u := userDecode[models.User](t, rec)
	if u.ID != 1 || u.Name != "Ivan P" || u.Email != "ivan.p@example.com" {
		t.Fatalf("user %+v", u)
	}
	got := userDecode[models.User](t, userDo(h, http.MethodGet, "/api/users/1", ""))
	if got != u {
		t.Fatalf("stored %+v, want %+v", got, u)
	}
	if rec := userDo(h, http.MethodPut, "/api/users/7", userIvanBody); rec.Code != http.StatusNotFound {
		t.Fatalf("missing: status %d", rec.Code)
	}
}

func TestDeleteUser_Returns204(t *testing.T) {
	h := userNewTestServer(t)
	userDo(h, http.MethodPost, "/api/users", userIvanBody)
	rec := userDo(h, http.MethodDelete, "/api/users/1", "")
	if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
		t.Fatalf("status %d body %q", rec.Code, rec.Body)
	}
	if rec := userDo(h, http.MethodGet, "/api/users/1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("after delete: status %d", rec.Code)
	}
	if rec := userDo(h, http.MethodDelete, "/api/users/1", ""); rec.Code != http.StatusNotFound {
		t.Fatalf("second delete: status %d", rec.Code)
	}
}

func TestBadRequests(t *testing.T) {
	// A valid JSON prefix, so the 413 comes from the size cap and not from the decoder.
	big := `{"name":"` + strings.Repeat("a", 1_100_000) + `","email":"a@b.io"}`
	cases := []struct {
		name, method, path, body string
		status                   int
		code                     string
	}{
		{"broken json", "POST", "/api/users", `{"name":`, 400, "invalid_json"},
		{"empty body", "POST", "/api/users", "", 400, "invalid_json"},
		{"unknown field", "POST", "/api/users", `{"name":"Bob","email":"b@x.io","age":3}`, 400, "invalid_json"},
		{"trailing data", "POST", "/api/users", userIvanBody + `{}`, 400, "invalid_json"},
		{"bad email", "POST", "/api/users", `{"name":"Bob","email":"bob"}`, 400, "validation_failed"},
		{"empty name", "POST", "/api/users", `{"name":"  ","email":"b@x.io"}`, 400, "validation_failed"},
		{"id abc", "GET", "/api/users/abc", "", 400, "invalid_id"},
		{"id zero", "GET", "/api/users/0", "", 400, "invalid_id"},
		{"put id abc", "PUT", "/api/users/abc", userIvanBody, 400, "invalid_id"},
		{"missing user", "GET", "/api/users/999999", "", 404, "not_found"},
		{"patch", "PATCH", "/api/users/1", "", 405, "method_not_allowed"},
		{"too large", "POST", "/api/users", big, 413, "body_too_large"},
		{"id mismatch", "PUT", "/api/users/1", `{"id":2,"name":"Bob","email":"b@x.io"}`, 400, "id_mismatch"},
	}
	h := userNewTestServer(t)
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			rec := userDo(h, c.method, c.path, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d, want %d: %.200s", rec.Code, c.status, rec.Body)
			}
			if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
				t.Fatalf("content type %q", ct)
			}
			var body struct {
				Error struct {
					Code      string `json:"code"`
					Message   string `json:"message"`
					RequestID string `json:"request_id"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatalf("body %q: %v", rec.Body, err)
			}
			if body.Error.Code != c.code || body.Error.Message == "" || body.Error.RequestID == "" {
				t.Fatalf("error body %+v, want code %q", body.Error, c.code)
			}
		})
	}
}

func TestCreateUser_NoContentTypeAndBodyID(t *testing.T) {
	h := userNewTestServer(t)
	// httptest.NewRequest sets no Content-Type, like a bare `curl -d` minus the form header.
	rec := userDo(h, http.MethodPost, "/api/users", `{"id":99,"name":"Ivan","email":"ivan@example.com"}`)
	if rec.Code != http.StatusCreated {
		t.Fatalf("status %d: %s", rec.Code, rec.Body)
	}
	u := userDecode[models.User](t, rec)
	if u.ID == 99 || u.ID != 1 {
		t.Fatalf("id %d, want server-assigned 1", u.ID)
	}
	// PUT with the body of a GET response, id included.
	got := userDo(h, http.MethodGet, "/api/users/1", "")
	req := httptest.NewRequest(http.MethodPut, "/api/users/1", strings.NewReader(got.Body.String()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("PUT status %d: %s", rec.Code, rec.Body)
	}
}
