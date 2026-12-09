package webtext

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// defaultHourlyCapRecover is the recovery estimate used when no quota hook is
// registered or the hook does not know the window of an account.
const defaultHourlyCapRecover = 60 * time.Minute

// Ticket is one reserved message slot of an upstream account. Exactly one of
// Commit (the conversation request was accepted) or Release (any other exit)
// is called.
type Ticket interface {
	Commit(now time.Time)
	Release()
}

// QuotaHook is the per-account hourly message accounting registered by the
// web text quota service.
type QuotaHook interface {
	// Reserve takes one message slot of the upstream account of auth. It
	// returns ErrReservationFull when the account has no room left.
	Reserve(auth *cliproxyauth.Auth, now time.Time) (Ticket, error)
	// EstimateRecover returns when the hourly window of the account ends.
	EstimateRecover(accountKey string, now time.Time) time.Time
	// OnHourlyCap counts one real upstream hourly cap 429, applies the
	// account cooldown and starts the init correction. It returns the
	// cooldown end it applied.
	OnHourlyCap(accountKey string, now time.Time) time.Time
	// OnStreamLimit counts one in-stream usage limit separately from the
	// 429s, applies the account cooldown with Source stream_limit and starts
	// the init correction. It returns the cooldown end it applied.
	OnStreamLimit(accountKey string, now time.Time) time.Time
}

// ErrReservationFull reports that the account has no hourly quota left.
var ErrReservationFull = errors.New("web text account has no hourly quota left")

var quotaHookState struct {
	mu   sync.RWMutex
	hook QuotaHook
}

// SetQuotaHook registers the quota hook; nil unregisters it.
func SetQuotaHook(h QuotaHook) {
	quotaHookState.mu.Lock()
	quotaHookState.hook = h
	quotaHookState.mu.Unlock()
}

func currentQuotaHook() QuotaHook {
	quotaHookState.mu.RLock()
	defer quotaHookState.mu.RUnlock()
	return quotaHookState.hook
}

type noopTicket struct{}

func (noopTicket) Commit(time.Time) {}
func (noopTicket) Release()         {}

// reserveQuota takes a message slot through the registered hook. Without a
// hook the reservation always succeeds.
func reserveQuota(auth *cliproxyauth.Auth, now time.Time) (Ticket, error) {
	hook := currentQuotaHook()
	if hook == nil {
		return noopTicket{}, nil
	}
	ticket, errReserve := hook.Reserve(auth, now)
	if errReserve != nil {
		return nil, errReserve
	}
	if ticket == nil {
		return noopTicket{}, nil
	}
	return ticket, nil
}

// applyHourlyCap reports one upstream hourly cap of accountKey to the hook
// and returns the recovery time and whether the hook applied the cooldown.
func applyHourlyCap(accountKey string, now time.Time) (time.Time, bool) {
	hook := currentQuotaHook()
	if hook == nil {
		return now.Add(defaultHourlyCapRecover), false
	}
	until := hook.OnHourlyCap(accountKey, now)
	if !until.After(now) {
		until = hook.EstimateRecover(accountKey, now)
	}
	if !until.After(now) {
		until = now.Add(defaultHourlyCapRecover)
	}
	return until, true
}

// applyStreamLimit applies the cooldown of an in-stream usage limit of
// accountKey at once: through the hook when one is registered, otherwise
// through the Manager running the request (or the shared cap table). It
// returns the recovery time and whether the cooldown was applied for good,
// so the conductor fallback does not need to apply it again.
func applyStreamLimit(ctx context.Context, accountKey string, now time.Time) (time.Time, bool) {
	if hook := currentQuotaHook(); hook != nil {
		until := hook.OnStreamLimit(accountKey, now)
		if !until.After(now) {
			until = hook.EstimateRecover(accountKey, now)
		}
		if !until.After(now) {
			until = now.Add(defaultHourlyCapRecover)
		}
		return until, true
	}
	until := now.Add(defaultHourlyCapRecover)
	applied, viaManager := cliproxyauth.ApplyCodexWebTextStreamLimit(ctx, accountKey, until)
	if effective := applied.EffectiveUntil(); effective.After(until) {
		until = effective
	}
	return until, viaManager
}

// HourlyCapError reports that upstream refused the message because the
// account reached its hourly message limit. It is retryable on another
// account and carries the account key captured when the request was sent.
type HourlyCapError struct {
	AccountKey string
	ResetAt    time.Time
	// Applied is true when the quota hook already applied the cooldown and
	// counted the 429.
	Applied bool
	// Source is the cap source: "" (an HTTP 429 hourly cap) or
	// cliproxyauth.WebTextCapSourceStreamLimit (an in-stream usage limit).
	Source string
}

func (e *HourlyCapError) Error() string {
	if e != nil && e.Source == cliproxyauth.WebTextCapSourceStreamLimit {
		// The internal code stays usage_limit: the repeated-limit metric of
		// the failure log counts it (spec §6).
		out, errMarshal := json.Marshal(map[string]any{"error": map[string]any{
			"message": "the web text account reached its usage limit; try again later",
			"type":    "rate_limit_error",
			"code":    UsageLimitCode,
		}})
		if errMarshal == nil {
			return string(out)
		}
	}
	payload := map[string]any{
		"error": map[string]any{
			"message": "the web text account reached its hourly message limit; try again later",
			"type":    "rate_limit_error",
			"code":    "rate_limit_exceeded",
		},
	}
	out, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return `{"error":{"message":"web text hourly message limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`
	}
	return string(out)
}

// StatusCode returns 429.
func (e *HourlyCapError) StatusCode() int { return http.StatusTooManyRequests }

// QuotaDetail exposes the recovery time with the web text hourly cap reason.
func (e *HourlyCapError) QuotaDetail() (cliproxyexecutor.QuotaDetail, bool) {
	if e == nil {
		return cliproxyexecutor.QuotaDetail{}, false
	}
	return cliproxyexecutor.QuotaDetail{ResetAt: e.ResetAt, ReasonCode: cliproxyauth.WebTextHourlyCapReason}, true
}

// RetryAfter returns the time left until ResetAt (nil when unknown).
func (e *HourlyCapError) RetryAfter() *time.Duration {
	if e == nil || e.ResetAt.IsZero() {
		return nil
	}
	d := e.ResetAt.Sub(nowFunc())
	if d < time.Second {
		d = time.Second
	}
	return &d
}

// WebTextCapAccountKey implements cliproxyauth.WebTextCapSignal.
func (e *HourlyCapError) WebTextCapAccountKey() string {
	if e == nil {
		return ""
	}
	return e.AccountKey
}

// WebTextCapResetAt implements cliproxyauth.WebTextCapSignal.
func (e *HourlyCapError) WebTextCapResetAt() time.Time {
	if e == nil {
		return time.Time{}
	}
	return e.ResetAt
}

// WebTextCapApplied implements cliproxyauth.WebTextCapSignal.
func (e *HourlyCapError) WebTextCapApplied() bool { return e != nil && e.Applied }

// WebTextCapSource implements cliproxyauth.WebTextCapSourceSignal.
func (e *HourlyCapError) WebTextCapSource() string {
	if e == nil || e.Source == "" {
		return cliproxyauth.WebTextCapSource429
	}
	return e.Source
}

var _ cliproxyauth.WebTextCapSignal = (*HourlyCapError)(nil)

// registeredConfig is the configuration of the latest executor built by New;
// FetchInit uses it to resolve the proxy of a credential.
var registeredConfig atomic.Pointer[config.Config]

// FetchInit runs the read-only conversation init call for auth through the
// registered web image executor and parses its quota state.
func FetchInit(ctx context.Context, auth *cliproxyauth.Auth) (webimage.InitInfo, error) {
	state.mu.Lock()
	img := state.img
	state.mu.Unlock()
	if img == nil {
		return webimage.InitInfo{}, errors.New("web text transport is not configured")
	}
	if auth == nil {
		return webimage.InitInfo{}, errors.New("web text init: no auth")
	}
	data, errFetch := img.FetchConversationInit(ctx, CredentialsFor(registeredConfig.Load(), auth))
	if errFetch != nil {
		return webimage.InitInfo{}, errFetch
	}
	return webimage.ParseConversationInit(data)
}
