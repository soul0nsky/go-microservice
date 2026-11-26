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

// maxBodyBytes caps a request body.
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
	// {id} has no pattern: a non-numeric id must reach parseID and get 400,
	// not fall through to 404.
	r.HandleFunc("/api/users/{id}", h.get).Methods(http.MethodGet)
	r.HandleFunc("/api/users/{id}", h.update).Methods(http.MethodPut)
	r.HandleFunc("/api/users/{id}", h.delete).Methods(http.MethodDelete)
}

// list is the hot path under load: no events and no logging here.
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
	// The id from the body is dropped by Normalized and by Create.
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
	// A client may send the user back as it received it; any other id is a
	// mistake worth reporting. Checked before touching the store.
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

// decodeInput reads and validates the request body. Content-Type is not
// checked on purpose: curl -d without -H sends a form content type with a JSON
// body, and rejecting it would make a plain POST look broken.
func (h *userHandler) decodeInput(w http.ResponseWriter, r *http.Request) (models.UserInput, bool) {
	var in models.UserInput
	if r.ContentLength > maxBodyBytes {
		h.fail(w, r, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
		return in, false
	}
	// Chunked bodies have no ContentLength, so the reader enforces the cap too.
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			h.fail(w, r, http.StatusRequestEntityTooLarge, CodeBodyTooLarge, "request body too large")
			return in, false
		}
		// Includes io.EOF for an empty body and unknown fields.
		h.fail(w, r, http.StatusBadRequest, CodeInvalidJSON, "invalid JSON: "+err.Error())
		return in, false
	}
	// Decode stops after the first value; anything but EOF is trailing junk.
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

// publish sends a user event after a successful operation.
func (h *userHandler) publish(r *http.Request, ev services.Event) {
	ev.Kind = services.KindUser
	ev.RequestID = utils.RequestID(r.Context())
	ev.At = time.Now().UTC()
	h.events.Publish(ev)
}

// fail writes the error response. Only 400 and 413 are reported to the error
// worker; a 404 is an ordinary outcome.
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
