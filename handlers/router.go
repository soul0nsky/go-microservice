package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"strings"

	"github.com/gorilla/mux"

	"go-microservice/models"
	"go-microservice/services"
)

// Integration is the object-storage side of the API as the handlers see it.
// It is declared here, next to its consumer, so handlers do not depend on the
// concrete service.
type Integration interface {
	ExportUsers(ctx context.Context, users []models.User) (key string, err error)
	Ready() bool
	Bucket() string
}

// Deps carries everything the handlers need; there are no globals.
type Deps struct {
	Users       *services.UserService
	Events      *services.Dispatcher
	Integration Integration
	Log         *slog.Logger
}

// readyBody is a struct rather than a map so the key order is stable.
type readyBody struct {
	Status string `json:"status"`
	S3     string `json:"s3"`
}

var allowedMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}

// NewRouter builds the API router.
func NewRouter(d Deps) *mux.Router {
	r := mux.NewRouter()

	r.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	}).Methods(http.MethodGet)

	r.HandleFunc("/readyz", func(w http.ResponseWriter, _ *http.Request) {
		s3 := "degraded"
		if d.Integration != nil && d.Integration.Ready() {
			s3 = "ok"
		}
		writeJSON(w, http.StatusOK, readyBody{Status: "ready", S3: s3})
	}).Methods(http.MethodGet)

	// The export route must be registered before /api/users/{id}, otherwise
	// "export" would be taken for an id.
	registerIntegrationRoutes(r, d)
	registerUserRoutes(r, d)

	r.NotFoundHandler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		writeError(w, req, http.StatusNotFound, CodeNotFound, "resource not found")
	})
	r.MethodNotAllowedHandler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if allow := allowHeader(r, req); allow != "" {
			w.Header().Set("Allow", allow)
		}
		writeError(w, req, http.StatusMethodNotAllowed, CodeMethodNotAllowed, "method not allowed")
	})
	return r
}

// allowHeader lists the methods that would match the request's path. With
// NotFoundHandler and MethodNotAllowedHandler set, mux.Router.Match returns
// true even for 404 and 405, so the result is judged by RouteMatch.MatchErr
// and Route instead of the boolean.
func allowHeader(r *mux.Router, req *http.Request) string {
	var allowed []string
	for _, method := range allowedMethods {
		probe := req.Clone(req.Context())
		probe.Method = method
		var m mux.RouteMatch
		r.Match(probe, &m)
		if m.MatchErr == nil && m.Route != nil {
			allowed = append(allowed, method)
		}
	}
	return strings.Join(allowed, ", ")
}
