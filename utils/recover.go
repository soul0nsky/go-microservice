package utils

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"sync/atomic"
)

// Error codes shared by utils and handlers.
const (
	CodeInternal    = "internal"
	CodeRateLimited = "rate_limited"
)

// PanicHook is called after a panic was recovered and logged.
type PanicHook func(r *http.Request, v any, stack []byte)

type ctxKey struct{}

// RequestID returns the request id stored by Recover, or "" outside of it.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// Recover is the outermost middleware. It assigns a request id, then turns a
// panic in any inner handler into a logged 500 response instead of a dropped
// connection. It wraps the router rather than using router.Use, because Use
// does not see the 404 and 405 handlers.
func Recover(log *slog.Logger, hook PanicHook) func(http.Handler) http.Handler {
	// The random prefix is drawn once per process; per-request crypto/rand
	// would sit on the hot path of every GET.
	var b [4]byte
	_, _ = rand.Read(b[:])
	prefix := hex.EncodeToString(b[:])
	var counter atomic.Uint64

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			id := r.Header.Get("X-Request-ID")
			if !validRequestID(id) {
				id = prefix + "-" + strconv.FormatUint(counter.Add(1), 16)
			}
			w.Header().Set("X-Request-ID", id)
			r = r.WithContext(context.WithValue(r.Context(), ctxKey{}, id))

			rw := &headerTracker{ResponseWriter: w}
			defer func() {
				v := recover()
				if v == nil {
					return
				}
				if v == http.ErrAbortHandler {
					// net/http uses this value to abort a response on purpose.
					panic(v)
				}
				stack := debug.Stack()
				log.Error("panic recovered",
					"request_id", id,
					"method", r.Method,
					"path", r.URL.Path,
					"panic", v,
					"stack", string(stack))
				if hook != nil {
					hook(r, v, stack)
				}
				if rw.wrote {
					// Status line is already on the wire; only the log can help.
					return
				}
				WriteError(w, r, http.StatusInternalServerError, CodeInternal, "internal server error")
			}()
			next.ServeHTTP(rw, r)
		})
	}
}

func validRequestID(s string) bool {
	if len(s) < 1 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// headerTracker records whether the response has been started.
type headerTracker struct {
	http.ResponseWriter
	wrote bool
}

func (h *headerTracker) WriteHeader(code int) {
	h.wrote = true
	h.ResponseWriter.WriteHeader(code)
}

func (h *headerTracker) Write(p []byte) (int, error) {
	h.wrote = true
	return h.ResponseWriter.Write(p)
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (h *headerTracker) Unwrap() http.ResponseWriter { return h.ResponseWriter }

// WriteJSON writes v as a JSON response with the given status.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
}

// WriteError writes the common error body:
// {"error":{"code","message","request_id"}}.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	WriteJSON(w, status, errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
	}})
}
