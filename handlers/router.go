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

// Integration описывает объектное хранилище так, как его видят
// обработчики. Интерфейс объявлен здесь, рядом с потребителем,
// чтобы handlers не зависели от конкретного сервиса.
type Integration interface {
	ExportUsers(ctx context.Context, users []models.User) (key string, err error)
	Ready() bool
	Bucket() string
}

// Deps передаёт обработчикам все зависимости, глобальных переменных в пакете нет.
type Deps struct {
	Users       *services.UserService
	Events      *services.Dispatcher
	Integration Integration
	Log         *slog.Logger
}

// readyBody сделан структурой, чтобы status шёл первым:
// ключи map пакет encoding/json сортирует по алфавиту.
type readyBody struct {
	Status string `json:"status"`
	S3     string `json:"s3"`
}

var allowedMethods = []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete}

// NewRouter собирает роутер API.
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

	// Маршрут export регистрируется до /api/users/{id},
	// иначе слово export попадёт в {id}.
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

// allowHeader перечисляет методы, которые подошли бы к пути запроса. При
// заданных NotFoundHandler и MethodNotAllowedHandler mux.Router.Match
// возвращает true и для 404, и для 405, поэтому результат определяется
// по RouteMatch.MatchErr и Route, а не по возвращённому bool.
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
