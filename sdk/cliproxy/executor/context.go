package executor

import (
	"context"
	"sync/atomic"
)

type downstreamWebsocketContextKey struct{}
type requireUpstreamWebsocketContextKey struct{}
type upstreamAttemptTrackerContextKey struct{}

type upstreamAttemptTracker struct {
	attempted atomic.Bool
}

// WithDownstreamWebsocket marks the current request as coming from a downstream websocket connection.
func WithDownstreamWebsocket(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, downstreamWebsocketContextKey{}, true)
}

// DownstreamWebsocket reports whether the current request originates from a downstream websocket connection.
func DownstreamWebsocket(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	raw := ctx.Value(downstreamWebsocketContextKey{})
	enabled, ok := raw.(bool)
	return ok && enabled
}

// WithRequiredUpstreamWebsocket marks a request whose incremental context is valid only on the current upstream websocket.
func WithRequiredUpstreamWebsocket(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, requireUpstreamWebsocketContextKey{}, true)
}

// RequiredUpstreamWebsocket reports whether falling back to an HTTP upstream would lose request context.
func RequiredUpstreamWebsocket(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	raw := ctx.Value(requireUpstreamWebsocketContextKey{})
	enabled, ok := raw.(bool)
	return ok && enabled
}

// WithUpstreamAttemptTracker installs a fresh tracker for one provider execution attempt.
func WithUpstreamAttemptTracker(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, upstreamAttemptTrackerContextKey{}, &upstreamAttemptTracker{})
}

// MarkUpstreamAttempt records that the provider execution reached an upstream transport boundary.
func MarkUpstreamAttempt(ctx context.Context) {
	if ctx == nil {
		return
	}
	tracker, ok := ctx.Value(upstreamAttemptTrackerContextKey{}).(*upstreamAttemptTracker)
	if !ok || tracker == nil {
		return
	}
	tracker.attempted.Store(true)
}

// UpstreamAttempted reports whether the tracked provider execution reached an upstream transport boundary.
func UpstreamAttempted(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	tracker, ok := ctx.Value(upstreamAttemptTrackerContextKey{}).(*upstreamAttemptTracker)
	return ok && tracker != nil && tracker.attempted.Load()
}

type upstreamRequestRetryObserverKey struct{}

// WithUpstreamRequestRetryObserver records additional sends hidden within an executor call.
func WithUpstreamRequestRetryObserver(ctx context.Context, observer func()) context.Context {
	return context.WithValue(ctx, upstreamRequestRetryObserverKey{}, observer)
}

// ObserveUpstreamRequestRetry is called immediately before resending a generation request.
func ObserveUpstreamRequestRetry(ctx context.Context) {
	if ctx == nil {
		return
	}
	if observe, ok := ctx.Value(upstreamRequestRetryObserverKey{}).(func()); ok && observe != nil {
		observe()
	}
}

type webTextRoutingContextKey struct{}

// WithWebTextRouting records the handler's web-text routing decision for the
// request: routedAsWebText is true when the handler routed it to the web text
// line (request log switched to metadata only), false when it routed it as a
// normal request.
func WithWebTextRouting(ctx context.Context, routedAsWebText bool) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, webTextRoutingContextKey{}, routedAsWebText)
}

// WebTextRouting returns the handler's web-text routing decision and whether one
// was recorded. Callers that did not go through the HTTP handlers record none.
func WebTextRouting(ctx context.Context) (routedAsWebText bool, decided bool) {
	if ctx == nil {
		return false, false
	}
	routedAsWebText, decided = ctx.Value(webTextRoutingContextKey{}).(bool)
	return routedAsWebText, decided
}
