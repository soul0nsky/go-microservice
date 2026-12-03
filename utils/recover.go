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

// Коды ошибок, общие для utils и handlers.
const (
	CodeInternal    = "internal"
	CodeRateLimited = "rate_limited"
)

// PanicHook вызывается после того, как паника перехвачена и записана в журнал.
type PanicHook func(r *http.Request, v any, stack []byte)

type ctxKey struct{}

// RequestID возвращает id запроса, сохранённый Recover, а вне Recover пустую строку.
func RequestID(ctx context.Context) string {
	id, _ := ctx.Value(ctxKey{}).(string)
	return id
}

// Recover стоит сразу под middleware метрик. Он назначает id запроса и превращает
// панику во внутреннем обработчике в ответ 500 с записью в журнале, а не в
// оборванное соединение, и метрики видят этот 500. Он оборачивает роутер, а не подключается через
// router.Use, потому что Use не видит обработчики 404 и 405.
func Recover(log *slog.Logger, hook PanicHook) func(http.Handler) http.Handler {
	// Случайный префикс берётся один раз на процесс. crypto/rand
	// на каждый запрос попал бы на горячий путь каждого GET.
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
					// net/http использует это значение, чтобы намеренно оборвать ответ.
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
					// Строка статуса уже отправлена, остаётся только журнал.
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

// headerTracker запоминает, начат ли ответ.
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

// Unwrap даёт http.ResponseController добраться до исходного writer.
func (h *headerTracker) Unwrap() http.ResponseWriter { return h.ResponseWriter }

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

// WriteError пишет общее тело ошибки:
// {"error":{"code","message","request_id"}}.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	WriteJSON(w, status, errorBody{Error: errorDetail{
		Code:      code,
		Message:   message,
		RequestID: RequestID(r.Context()),
	}})
}
