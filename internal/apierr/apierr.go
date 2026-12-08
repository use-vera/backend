// Package apierr is the one error type handlers return to clients.
//
// Anything that is not an *Error is treated as an internal failure: the
// client gets a generic message and the detail goes to the log only.
package apierr

import (
	"errors"
	"net/http"
)

type Error struct {
	Status  int
	Code    string
	Message string
	// Details is safe-to-show structured context, such as which fields failed.
	Details any
	// RetryAfterSeconds sets the Retry-After header when above zero.
	RetryAfterSeconds int
}

func (e *Error) Error() string { return e.Message }

func New(status int, code, message string) *Error {
	return &Error{Status: status, Code: code, Message: message}
}

func (e *Error) WithDetails(details any) *Error {
	copied := *e
	copied.Details = details
	return &copied
}

func BadRequest(code, message string) *Error { return New(http.StatusBadRequest, code, message) }
func Unauthorized(message string) *Error {
	return New(http.StatusUnauthorized, "UNAUTHORIZED", message)
}
func Forbidden(message string) *Error      { return New(http.StatusForbidden, "FORBIDDEN", message) }
func NotFound(message string) *Error       { return New(http.StatusNotFound, "NOT_FOUND", message) }
func Conflict(code, message string) *Error { return New(http.StatusConflict, code, message) }

func TooManyRequests(retryAfterSeconds int) *Error {
	return &Error{
		Status:            http.StatusTooManyRequests,
		Code:              "RATE_LIMITED",
		Message:           "Too many attempts. Try again shortly.",
		RetryAfterSeconds: retryAfterSeconds,
	}
}

// From returns err as an *Error when it is one.
func From(err error) (*Error, bool) {
	var apiError *Error
	if errors.As(err, &apiError) {
		return apiError, true
	}
	return nil, false
}
