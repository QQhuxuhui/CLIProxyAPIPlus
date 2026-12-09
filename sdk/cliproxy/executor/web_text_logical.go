package executor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// WebTextLogicalAttempt is one account attempt of a web-text logical request
// as seen by the conductor (one executor call on one credential).
type WebTextLogicalAttempt struct {
	// AccountKey is the upstream account key of the credential.
	AccountKey string
	// Stage is first, retry or reminder; "+reminder" marks an attempt that
	// entered the ACTION fallback itself (its reminder was sent or tried on
	// the same account).
	Stage string
	// Result is "ok" or the failure (status and code).
	Result string
}

// WebTextLogicalSummary describes a settled web-text logical request.
type WebTextLogicalSummary struct {
	Model      string
	Attempts   []WebTextLogicalAttempt
	Sends      int
	Fallback   bool
	StopReason string
	Failed     bool
	Canceled   bool
	Err        error
	Duration   time.Duration
}

// WebTextLiveHooks receives the lifecycle of web-text logical requests. The
// web text executor package registers it (package-level registration keeps
// the SDK free of an import of the executor).
type WebTextLiveHooks struct {
	// Start runs once when a logical request is created.
	Start func()
	// Send runs once per upstream conversation POST.
	Send func()
	// Settle runs once when the owner of the logical request ends it.
	Settle func(ctx context.Context, summary WebTextLogicalSummary)
}

var webTextLiveHooks atomic.Pointer[WebTextLiveHooks]

// SetWebTextLiveHooks registers the web-text live hooks (nil clears them).
func SetWebTextLiveHooks(hooks *WebTextLiveHooks) {
	webTextLiveHooks.Store(hooks)
}

type webTextLogicalKey struct{}

// webTextLogical is the per-logical-request state that is not part of the
// send budget: metrics bookkeeping, the attempt sequence and settlement.
type webTextLogical struct {
	model   string
	started time.Time
	settled atomic.Bool
	sends   atomic.Int64

	mu           sync.Mutex
	attempts     []WebTextLogicalAttempt
	fallbackSeen bool
	stopReason   string
}

// EnsureWebTextLogicalRequest attaches the state of one web-text logical
// request (send budget, ACTION fallback mark, tool-protocol pin, metrics) to
// ctx unless ctx already carries it. created reports whether this call
// created the state; the creator owns it and must settle it exactly once with
// SettleWebTextLogicalRequest. An existing send budget is kept.
func EnsureWebTextLogicalRequest(ctx context.Context, model string, maxSends int) (_ context.Context, created bool) {
	if ctx == nil {
		ctx = context.Background()
	}
	if webTextLogicalFrom(ctx) != nil {
		return ctx, false
	}
	if webTextSendBudgetFrom(ctx) == nil {
		ctx = WithWebTextSendBudget(ctx, maxSends)
	}
	state := &webTextLogical{model: strings.TrimSpace(model), started: time.Now()}
	ctx = context.WithValue(ctx, webTextLogicalKey{}, state)
	if hooks := webTextLiveHooks.Load(); hooks != nil && hooks.Start != nil {
		hooks.Start()
	}
	return ctx, true
}

// HasWebTextSendBudget reports whether ctx already carries a send budget.
func HasWebTextSendBudget(ctx context.Context) bool {
	return webTextSendBudgetFrom(ctx) != nil
}

// WebTextLogicalActive reports whether ctx carries a web-text logical request.
func WebTextLogicalActive(ctx context.Context) bool {
	return webTextLogicalFrom(ctx) != nil
}

// NoteWebTextConversationSend records one upstream conversation POST. The
// transport calls it right before the POST is handed to the HTTP client.
func NoteWebTextConversationSend(ctx context.Context) {
	if state := webTextLogicalFrom(ctx); state != nil {
		state.sends.Add(1)
	}
	if hooks := webTextLiveHooks.Load(); hooks != nil && hooks.Send != nil {
		hooks.Send()
	}
}

// NoteWebTextAttempt appends one account attempt to the logical request of
// ctx. The stage is derived from the attempt index and the ACTION fallback
// mark. It is a no-op without a logical request.
func NoteWebTextAttempt(ctx context.Context, accountKey, result string) {
	state := webTextLogicalFrom(ctx)
	if state == nil {
		return
	}
	fallback := WebTextActionFallback(ctx)
	state.mu.Lock()
	defer state.mu.Unlock()
	stage := "first"
	if len(state.attempts) > 0 {
		stage = "retry"
	}
	switch {
	case state.fallbackSeen:
		stage = "reminder"
	case fallback:
		stage += "+reminder"
	}
	state.fallbackSeen = fallback
	if len(state.attempts) < maxWebTextLogicalAttempts {
		state.attempts = append(state.attempts, WebTextLogicalAttempt{AccountKey: accountKey, Stage: stage, Result: result})
	}
}

// maxWebTextLogicalAttempts bounds the recorded attempt sequence.
const maxWebTextLogicalAttempts = 32

// NoteWebTextStopReason records why the conductor stopped switching accounts
// for the logical request of ctx (the last reason wins).
func NoteWebTextStopReason(ctx context.Context, reason string) {
	state := webTextLogicalFrom(ctx)
	if state == nil || reason == "" {
		return
	}
	state.mu.Lock()
	state.stopReason = reason
	state.mu.Unlock()
}

// SettleWebTextLogicalRequest ends the logical request of ctx once: err nil
// is a success, a context cancellation or deadline is a cancel, anything else
// a failure. Later calls are no-ops.
func SettleWebTextLogicalRequest(ctx context.Context, err error) {
	state := webTextLogicalFrom(ctx)
	if state == nil || !state.settled.CompareAndSwap(false, true) {
		return
	}
	canceled := err != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded))
	state.mu.Lock()
	summary := WebTextLogicalSummary{
		Model:      state.model,
		Attempts:   append([]WebTextLogicalAttempt(nil), state.attempts...),
		Sends:      int(state.sends.Load()),
		Fallback:   WebTextActionFallback(ctx),
		StopReason: state.stopReason,
		Failed:     err != nil && !canceled,
		Canceled:   canceled,
		Err:        err,
		Duration:   time.Since(state.started),
	}
	state.mu.Unlock()
	if hooks := webTextLiveHooks.Load(); hooks != nil && hooks.Settle != nil {
		hooks.Settle(ctx, summary)
	}
}

func webTextLogicalFrom(ctx context.Context) *webTextLogical {
	if ctx == nil {
		return nil
	}
	state, _ := ctx.Value(webTextLogicalKey{}).(*webTextLogical)
	return state
}
