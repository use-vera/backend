// Package httpx is the HTTP plumbing every handler shares: the response
// envelope, request decoding and the middleware stack.
package httpx

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/use-vera/backend/internal/apierr"
)

// The envelope matches what the app and web already read from the first
// backend, so clients keep one way of handling responses.
type successBody struct {
	Success bool `json:"success"`
	Data    any  `json:"data"`
}

type errorBody struct {
	Success bool   `json:"success"`
	Message string `json:"message"`
	Code    string `json:"code"`
	Details any    `json:"details"`
}

func JSON(w http.ResponseWriter, status int, data any) {
	writeJSON(w, status, successBody{Success: true, Data: data})
}

// Error writes err to the client. Only an *apierr.Error is shown as written;
// anything else is logged and replaced by a generic message, so internal
// details (SQL, stack traces, file paths) never leave the server.
func Error(w http.ResponseWriter, r *http.Request, err error) {
	apiError, ok := apierr.From(err)
	if !ok {
		slog.ErrorContext(r.Context(), "unhandled error",
			"error", err, "method", r.Method, "path", r.URL.Path, "request_id", RequestID(r.Context()))
		apiError = apierr.New(http.StatusInternalServerError, "INTERNAL", "Something went wrong. Try again.")
	}

	if apiError.RetryAfterSeconds > 0 {
		w.Header().Set("Retry-After", strconv.Itoa(apiError.RetryAfterSeconds))
	}
	writeJSON(w, apiError.Status, errorBody{
		Message: apiError.Message,
		Code:    apiError.Code,
		Details: apiError.Details,
	})
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(body); err != nil {
		slog.Error("writing response", "error", err)
	}
}

// DecodeJSON reads one JSON object into dst and rejects anything else:
// unknown fields (a client sending `isAdmin` or `price` gets an error instead
// of being silently ignored), trailing data, and bodies over the size limit.
func DecodeJSON(r *http.Request, dst any) error {
	if contentType := r.Header.Get("Content-Type"); contentType != "" &&
		!strings.HasPrefix(strings.ToLower(contentType), "application/json") {
		return apierr.New(http.StatusUnsupportedMediaType, "UNSUPPORTED_MEDIA_TYPE", "Send JSON.")
	}

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	if err := decoder.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		var syntax *json.SyntaxError
		var wrongType *json.UnmarshalTypeError
		switch {
		case errors.As(err, &tooLarge):
			return apierr.New(http.StatusRequestEntityTooLarge, "BODY_TOO_LARGE", "That request is too large.")
		case errors.Is(err, io.EOF):
			return apierr.BadRequest("INVALID_BODY", "The request body is empty.")
		case errors.As(err, &syntax), errors.Is(err, io.ErrUnexpectedEOF):
			return apierr.BadRequest("INVALID_BODY", "The request body is not valid JSON.")
		case errors.As(err, &wrongType):
			return apierr.BadRequest("INVALID_BODY", fmt.Sprintf("%q has the wrong type.", wrongType.Field))
		case strings.HasPrefix(err.Error(), "json: unknown field "):
			field := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
			return apierr.BadRequest("UNKNOWN_FIELD", fmt.Sprintf("%q is not a field this request accepts.", field))
		default:
			return apierr.BadRequest("INVALID_BODY", "The request body could not be read.")
		}
	}

	if decoder.More() {
		return apierr.BadRequest("INVALID_BODY", "Send a single JSON object.")
	}
	return nil
}
