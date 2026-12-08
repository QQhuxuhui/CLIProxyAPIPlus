package webimage

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var (
	ErrInvalidChallenge = errors.New("invalid Sentinel proof-of-work challenge")
	ErrPoWExhausted     = errors.New("Sentinel proof-of-work attempts exhausted")
)

const (
	ErrorKindAuth       = "auth"
	ErrorKindChallenge  = "challenge"
	ErrorKindRateLimit  = "rate_limit"
	ErrorKindModeration = "moderation"
	ErrorKindProtocol   = "protocol"
	ErrorKindTimeout    = "timeout"
	ErrorKindOversize   = "oversize"
	ErrorKindUpstream   = "upstream"
)

// StatusError carries a scrubbed failure classification for the Codex bridge.
type StatusError struct {
	Status int
	Kind   string
	Stage  string
	Msg    string
	// RetryAfterDelay carries the upstream backoff hint (Retry-After header or
	// a configured quota cooldown) so the conductor can schedule the cooldown.
	RetryAfterDelay time.Duration
	Scoped          bool
	// Busy marks a per-account concurrency-limit signal: the credential is
	// healthy but already at its slot limit, so the conductor should rotate to
	// another credential without penalising this one.
	Busy bool
	// RequestSent marks a failure after the request was handed to the HTTP
	// transport (connection drop, read failure), as opposed to failures
	// before anything was sent (session, request construction).
	RequestSent bool
}

// RequestSent reports whether err is a StatusError raised after its request
// was handed to the HTTP transport.
func RequestSent(err error) bool {
	var statusErr *StatusError
	return errors.As(err, &statusErr) && statusErr != nil && statusErr.RequestSent
}

func (e *StatusError) Error() string {
	if e == nil {
		return "web image request failed"
	}
	if e.Msg != "" {
		return e.Msg
	}
	if e.Stage != "" {
		return fmt.Sprintf("web image %s failed", e.Stage)
	}
	return "web image request failed"
}

func (e *StatusError) StatusCode() int {
	if e == nil || e.Status <= 0 {
		return http.StatusBadGateway
	}
	return e.Status
}

// RequestScoped reports whether this failure is unrelated to credential health.
func (e *StatusError) IsRequestScoped() bool {
	return e != nil && e.Scoped
}

// AccountBusy reports whether this failure is a per-account concurrency-limit
// signal. The credential is healthy but busy, so the conductor should rotate to
// another credential without penalising this one.
func (e *StatusError) AccountBusy() bool {
	return e != nil && e.Busy
}

// RetryAfter exposes the backoff hint to the conductor cooldown scheduler.
func (e *StatusError) RetryAfter() *time.Duration {
	if e == nil || e.RetryAfterDelay <= 0 {
		return nil
	}
	delay := e.RetryAfterDelay
	return &delay
}

func preserveContextError(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	return nil
}
