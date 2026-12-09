// Package webtextclient maps internal web text line errors to the public,
// source-neutral errors returned to clients. It has no dependency on the web
// text executor or the auth manager so both can use it.
package webtextclient

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"time"
)

// Public error codes of the web text line.
const (
	// CodeContextLength is deliberately not "context_length_exceeded" and its
	// message avoids "context window" wording: downstream gateways treat those as
	// request errors and would not fail over to a channel with a larger window.
	CodeContextLength      = "input_too_long"
	CodeUnsupportedInput   = "unsupported_input"
	CodeUnsupportedRequest = "unsupported_request"
	CodeModelUnavailable   = "model_unavailable"
	CodeRateLimited        = "rate_limited"
	CodeInvalidRequest     = "invalid_request"
)

// DefaultStatus is used when no configured status is available.
const DefaultStatus = 529

var publicMessages = map[string]string{
	CodeContextLength:      "the input is too long for this model",
	CodeUnsupportedInput:   "this model does not support image, file or audio inputs",
	CodeUnsupportedRequest: "this request is not supported by the selected model",
	CodeModelUnavailable:   "the model is temporarily unavailable, please retry",
	CodeRateLimited:        "the model is temporarily rate limited, please retry later",
	CodeInvalidRequest:     "the request is invalid for this model",
}

var publicTypes = map[string]string{
	CodeContextLength:      "invalid_request_error",
	CodeUnsupportedInput:   "invalid_request_error",
	CodeUnsupportedRequest: "invalid_request_error",
	CodeModelUnavailable:   "server_error",
	CodeRateLimited:        "rate_limit_error",
	CodeInvalidRequest:     "invalid_request_error",
}

// Classifier is implemented by internal errors that know their public class.
type Classifier interface {
	WebTextClientCode() string
}

// StatusClassifier is optionally implemented by classified errors whose
// public status is fixed and must not follow the configured web text error
// status (for example an unsupported reasoning level, always 529).
type StatusClassifier interface {
	WebTextClientStatus() int
}

// Error is a public, already-mapped web text error.
type Error struct {
	Status     int
	Code       string
	Message    string
	Type       string
	RetryAfter *time.Duration
}

// StatusCode returns the HTTP status for the client.
func (e *Error) StatusCode() int {
	if e == nil || e.Status <= 0 {
		return DefaultStatus
	}
	return e.Status
}

// Error renders an OpenAI-style error body.
func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	payload, errMarshal := json.Marshal(map[string]any{
		"error": map[string]any{"message": e.Message, "type": e.Type, "code": e.Code},
	})
	if errMarshal != nil {
		return `{"error":{"message":"the model is temporarily unavailable, please retry","type":"server_error","code":"model_unavailable"}}`
	}
	return string(payload)
}

// Headers returns the response headers of the error (Retry-After when known).
func (e *Error) Headers() http.Header {
	if e == nil || e.RetryAfter == nil {
		return nil
	}
	seconds := int64((*e.RetryAfter + time.Second - 1) / time.Second)
	if seconds < 1 {
		seconds = 1
	}
	header := http.Header{}
	header.Set("Retry-After", strconv.FormatInt(seconds, 10))
	return header
}

// WebTextClientMapped marks the error as already mapped, so Map is idempotent.
func (e *Error) WebTextClientMapped() bool { return true }

// WebTextClientCode reports the public code (a mapped error is its own class).
func (e *Error) WebTextClientCode() string {
	if e == nil {
		return CodeModelUnavailable
	}
	return e.Code
}

// Map converts any error to the public form. A mapped *Error is returned as
// is. status is the configured web text error status (0 means DefaultStatus);
// an error that reports its own status (StatusClassifier, 400-599) overrides
// it. retryAfter is attached only to rate-limited errors.
func Map(err error, status int, retryAfter *time.Duration) *Error {
	if err == nil {
		return nil
	}
	var mapped *Error
	if errors.As(err, &mapped) && mapped != nil {
		return mapped
	}
	if status <= 0 {
		status = DefaultStatus
	}
	code := CodeModelUnavailable
	var classifier Classifier
	if errors.As(err, &classifier) && classifier != nil {
		if candidate := classifier.WebTextClientCode(); publicMessages[candidate] != "" {
			code = candidate
		}
	}
	var fixed StatusClassifier
	if errors.As(err, &fixed) && fixed != nil {
		if own := fixed.WebTextClientStatus(); own >= 400 && own <= 599 {
			status = own
		}
	}
	out := &Error{Status: status, Code: code, Message: publicMessages[code], Type: publicTypes[code]}
	if code == CodeRateLimited && retryAfter != nil && *retryAfter > 0 {
		value := *retryAfter
		out.RetryAfter = &value
	}
	return out
}
