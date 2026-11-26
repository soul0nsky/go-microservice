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

// exportTimeout bounds one export. The storage client retries network errors
// on its own, so without a deadline a dead S3 would hang the request.
const exportTimeout = 5 * time.Second

type integrationHandler struct {
	users   *services.UserService
	events  *services.Dispatcher
	integ   Integration
	log     *slog.Logger
	timeout time.Duration
}

// exportBody is the 201 response of the export endpoint.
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

// export writes a snapshot of all users to object storage. The request body
// and Content-Type are ignored on purpose.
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
	// No UserID: an export has no single user, and user_id=0 in the audit log
	// would look like a bug.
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
