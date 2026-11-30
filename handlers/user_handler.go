package handlers

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/gorilla/mux"

	"go-microservice/models"
	"go-microservice/services"
	"go-microservice/utils"
)

// maxBodyBytes это предел тела запроса, 1 МиБ.
const maxBodyBytes = 1 << 20

type userHandler struct {
	users  *services.UserService
	events *services.Dispatcher
	log    *slog.Logger
}

func registerUserRoutes(r *mux.Router, d Deps) {
	h := &userHandler{users: d.Users, events: d.Events, log: d.Log}
	r.HandleFunc("/api/users", h.list).Methods(http.MethodGet)
	r.HandleFunc("/api/users", h.create).Methods(http.MethodPost)
	// У {id} нет шаблона, чтобы нечисловой id дошёл до parseID и получил 400, а не 404.
	r.HandleFunc("/api/users/{id}", h.get).Methods(http.MethodGet)
	r.HandleFunc("/api/users/{id}", h.update).Methods(http.MethodPut)
	r.HandleFunc("/api/users/{id}", h.delete).Methods(http.MethodDelete)
}

// list самый нагруженный путь под wrk, поэтому здесь нет ни событий, ни журнала.
func (h *userHandler) list(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, h.users.List())
}

func (h *userHandler) get(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseID(w, r)
	if !ok {
		return
	}
	u, err := h.users.Get(id)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, CodeNotFound, "user not found")
		return
	}
	writeJSON(w, http.StatusOK, u)
}

func (h *userHandler) create(w http.ResponseWriter, r *http.Request) {
	in, ok := h.decodeInput(w, r)
	if !ok {
		return
	}
	// id из тела отбрасывают и Normalized, и Create.
	saved := h.users.Create(in.Normalized())
	h.publish(r, services.Event{Action: services.ActionCreate, UserID: saved.ID, Email: saved.Email})
	w.Header().Set("Location", "/api/users/"+strconv.FormatInt(saved.ID, 10))
	writeJSON(w, http.StatusCreated, saved)
}

func (h *userHandler) update(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseID(w, r)
	if !ok {
		return
	}
	in, ok := h.decodeInput(w, r)
	if !ok {
		return
	}
	// Клиент может прислать пользователя обратно в том виде, в каком получил. Любой
	// другой id считается ошибкой клиента, и проверка идёт до обращения к хранилищу.
	if in.ID != 0 && in.ID != id {
		h.fail(w, r, http.StatusBadRequest, CodeIDMismatch, "id in body does not match path")
		return
	}
	saved, err := h.users.Update(id, in.Normalized())
	if err != nil {
		h.fail(w, r, http.StatusNotFound, CodeNotFound, "user not found")
		return
	}
	h.publish(r, services.Event{Action: services.ActionUpdate, UserID: saved.ID})
	writeJSON(w, http.StatusOK, saved)
}

func (h *userHandler) delete(w http.ResponseWriter, r *http.Request) {
	id, ok := h.parseID(w, r)
	if !ok {
		return
	}
	removed, err := h.users.Delete(id)
	if err != nil {
		h.fail(w, r, http.StatusNotFound, CodeNotFound, "user not found")
		return
	}
	h.publish(r, services.Event{Action: services.ActionDelete, UserID: removed.ID, Email: removed.Email})
	w.WriteHeader(http.StatusNoContent)
}

func (h *userHandler) parseID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(mux.Vars(r)["id"], 10, 64)
	if err != nil || id < 1 {
		h.fail(w, r, http.StatusBadRequest, CodeInvalidID, "id must be a positive integer")
		return 0, false
	}
	return id, true
}

// decodeInput читает и проверяет тело запроса. Content-Type
// намеренно не проверяется: curl -d без -H отправляет JSON с
// типом формы, и отказ сделал бы обычный POST похожим на поломку.
func (h *userHandler) decodeInput(w http.ResponseWriter, r *http.Request) (models.UserInput, bool) {
	var in models.UserInput
	if r.ContentLength > maxBodyBytes {
		h.fail(w, r, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
		return in, false
	}
	// У chunked-тела нет ContentLength, поэтому предел соблюдает и сам reader.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.fail(w, r, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
			return in, false
		}
		// Сюда же попадают io.EOF на пустом теле и неизвестные поля.
		h.fail(w, r, http.StatusBadRequest, CodeInvalidJSON, "invalid JSON: "+err.Error())
		return in, false
	}
	// Decode останавливается после первого значения,
	// всё, кроме EOF, это лишние данные после объекта.
	if err := dec.Decode(&struct{}{}); err != io.EOF {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.fail(w, r, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
			return in, false
		}
		h.fail(w, r, http.StatusBadRequest, CodeInvalidJSON, "invalid JSON: unexpected data after object")
		return in, false
	}
	if err := in.Validate(); err != nil {
		h.fail(w, r, http.StatusBadRequest, CodeValidationFailed, err.Error())
		return in, false
	}
	return in, true
}

func (h *userHandler) publish(r *http.Request, ev services.Event) {
	ev.Kind = services.KindUser
	ev.RequestID = utils.RequestID(r.Context())
	ev.At = time.Now().UTC()
	h.events.Publish(ev)
}

// fail пишет ответ с ошибкой. В воркер ошибок уходят
// только 400 и 413, а 404 считается обычным исходом.
func (h *userHandler) fail(w http.ResponseWriter, r *http.Request, status int, code, msg string) {
	writeError(w, r, status, code, msg)
	if status != http.StatusBadRequest && status != http.StatusRequestEntityTooLarge {
		return
	}
	h.events.Publish(services.Event{
		Kind:      services.KindError,
		Action:    code,
		Code:      status,
		Err:       r.Method + " " + r.URL.Path + ": " + msg,
		RequestID: utils.RequestID(r.Context()),
		At:        time.Now().UTC(),
	})
}
