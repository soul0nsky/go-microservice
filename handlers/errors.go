package handlers

import (
	"net/http"

	"go-microservice/utils"
)

// Коды ошибок API, клиент получает их в поле error.code.
const (
	CodeInvalidJSON        = "invalid_json"
	CodeValidationFailed   = "validation_failed"
	CodeInvalidID          = "invalid_id"
	CodeIDMismatch         = "id_mismatch"
	CodeNotFound           = "not_found"
	CodeMethodNotAllowed   = "method_not_allowed"
	CodeBodyTooLarge       = "body_too_large"
	CodeStorageUnavailable = "storage_unavailable"
)

func writeJSON(w http.ResponseWriter, status int, v any) {
	utils.WriteJSON(w, status, v)
}

func writeError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	utils.WriteError(w, r, status, code, message)
}
