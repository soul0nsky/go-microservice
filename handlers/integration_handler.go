package handlers

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/gorilla/mux"

	"go-microservice/services"
	"go-microservice/utils"
)

// exportTimeout ограничивает одну выгрузку. Клиент хранилища сам повторяет
// запрос при сетевой ошибке, и без срока недоступный S3 подвесил бы запрос.
const exportTimeout = 5 * time.Second

type integrationHandler struct {
	users   *services.UserService
	events  *services.Dispatcher
	integ   Integration
	log     *slog.Logger
	timeout time.Duration
}

// exportBody это тело ответа 201 на выгрузку.
type exportBody struct {
	Bucket string `json:"bucket"`
	Key    string `json:"key"`
	Count  int    `json:"count"`
}

func registerIntegrationRoutes(r *mux.Router, d Deps) {
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	h := &integrationHandler{users: d.Users, events: d.Events, integ: d.Integration, log: log, timeout: exportTimeout}
	r.HandleFunc("/api/users/export", h.export).Methods(http.MethodPost)
}

// export сохраняет снимок всех пользователей в объектное
// хранилище. Тело запроса и Content-Type намеренно не читаются.
func (h *integrationHandler) export(w http.ResponseWriter, r *http.Request) {
	if h.integ == nil || !h.integ.Ready() {
		h.unavailable(w, r)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), h.timeout)
	defer cancel()

	users := h.users.List()
	key, err := h.integ.ExportUsers(ctx, users)
	if err != nil {
		h.log.Warn("export failed", "error", err, "request_id", utils.RequestID(r.Context()))
		h.events.Publish(services.Event{
			Kind:      services.KindError,
			Action:    "put_export",
			Code:      http.StatusServiceUnavailable,
			Err:       err.Error(),
			RequestID: utils.RequestID(r.Context()),
			At:        time.Now().UTC(),
		})
		h.unavailable(w, r)
		return
	}
	// UserID не заполняется. У выгрузки нет одного пользователя,
	// а user_id=0 в журнале аудита выглядел бы как ошибка.
	h.events.Publish(services.Event{
		Kind:      services.KindExport,
		Action:    services.ActionExport,
		Count:     len(users),
		Key:       key,
		RequestID: utils.RequestID(r.Context()),
		At:        time.Now().UTC(),
	})
	writeJSON(w, http.StatusCreated, exportBody{Bucket: h.integ.Bucket(), Key: key, Count: len(users)})
}

func (h *integrationHandler) unavailable(w http.ResponseWriter, r *http.Request) {
	writeError(w, r, http.StatusServiceUnavailable, CodeStorageUnavailable, "object storage is unavailable")
}
