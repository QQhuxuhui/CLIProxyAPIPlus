package auth

import (
	"context"
	"errors"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// webTextSendBudgetMax is the per-logical-request budget of upstream
// conversation sends of a codex web-text request (spec D14).
const webTextSendBudgetMax = 2

// withWebTextSendBudget attaches the send budget of one logical request when
// it is routed to a codex web-text alias and ctx carries none yet. It is
// created outside the account retry loop so every per-account attempt shares
// it; a budget created by the handler (or an earlier Manager call of the same
// logical request) is reused.
func withWebTextSendBudget(ctx context.Context, providers []string, model string) context.Context {
	if !hasCodexProvider(providers) || !IsCodexWebTextModel(model) || cliproxyexecutor.HasWebTextSendBudget(ctx) {
		return ctx
	}
	return cliproxyexecutor.WithWebTextSendBudget(ctx, webTextSendBudgetMax)
}

// withWebTextLogicalRequest attaches the logical request state (send budget,
// fallback mark, protocol pin, live metrics) of a codex web-text request
// unless the handler already created it (spec D7). owned reports whether
// this call created it: the Manager then settles it once at its outermost
// exit (SDK direct entry).
func withWebTextLogicalRequest(ctx context.Context, providers []string, model string) (_ context.Context, owned bool) {
	if !hasCodexProvider(providers) || !IsCodexWebTextModel(model) {
		return ctx, false
	}
	return cliproxyexecutor.EnsureWebTextLogicalRequest(ctx, model, webTextSendBudgetMax)
}

// WithWebTextLogicalRequest creates the logical request state of a web-text
// request in the handler once the web route is decided, before the first
// selection (spec D7). The caller owns it when created is true and settles it
// with cliproxyexecutor.SettleWebTextLogicalRequest.
func WithWebTextLogicalRequest(ctx context.Context, model string) (_ context.Context, created bool) {
	return cliproxyexecutor.EnsureWebTextLogicalRequest(ctx, model, webTextSendBudgetMax)
}

// webTextRateLimitedError classifies a conductor-level capacity error (pool
// capacity, all accounts busy, all accounts capped) as rate limited.
type webTextRateLimitedError struct{ cause error }

func (e webTextRateLimitedError) Error() string             { return e.cause.Error() }
func (e webTextRateLimitedError) Unwrap() error             { return e.cause }
func (e webTextRateLimitedError) WebTextClientCode() string { return webtextclient.CodeRateLimited }

// webTextErrorStatus returns the configured web-text error status.
func (m *Manager) webTextErrorStatus() int {
	if cfg := m.runtimeConfigSnapshot(); cfg != nil && cfg.WebText.ErrorStatus >= 400 && cfg.WebText.ErrorStatus <= 599 {
		return cfg.WebText.ErrorStatus
	}
	return webtextclient.DefaultStatus
}

// webTextPublicError converts the final error of a codex web-text request to
// the public, source-neutral error. It runs once per request at the outermost
// exit of Execute/ExecuteStream/ExecuteCount, after every bookkeeping step, so
// internal decisions keep seeing the original error (spec D15). An error that
// classifies itself as a web text error is mapped even when model is not (or
// no longer, or not yet) a web-text alias, e.g. web_text_config_changed raised
// while a reload publishes the executor alias set before this table.
func (m *Manager) webTextPublicError(ctx context.Context, providers []string, model string, err error) error {
	if m == nil || err == nil || !hasCodexProvider(providers) || !WebTextPublicMappable(err) {
		return err
	}
	if !IsCodexWebTextModel(model) && !IsWebTextError(err) {
		return err
	}
	mapped := PublicWebTextError(err, m.webTextErrorStatus())
	if mapped != err {
		logEntryWithRequestID(ctx).Warnf("web text request failed (model=%s): %v", webTextLogModel(model), err)
	}
	return mapped
}

// webTextLogModelMax caps the logged base model name.
const webTextLogModelMax = 64

// webTextLogSuffix matches a model suffix that may be logged as it is.
var webTextLogSuffix = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)

// webTextLogModel returns the client model name in a form safe to log: the
// base model (suffix stripped, restricted to plain characters and capped) and
// the suffix only when it is a short plain token, otherwise "other". The
// model name is client text, so it is never logged verbatim.
func webTextLogModel(model string) string {
	parsed := thinking.ParseSuffix(model)
	base := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9',
			r == '-', r == '_', r == '.', r == '/', r == ':':
			return r
		}
		return '_'
	}, parsed.ModelName)
	if len(base) > webTextLogModelMax {
		base = base[:webTextLogModelMax]
	}
	if !parsed.HasSuffix {
		return base
	}
	suffix := "other"
	if webTextLogSuffix.MatchString(parsed.RawSuffix) {
		suffix = parsed.RawSuffix
	}
	return base + "(" + suffix + ")"
}

// IsWebTextError reports whether err (or an error it wraps) identifies itself
// as a web text line error by carrying a public web text class.
func IsWebTextError(err error) bool {
	var classifier webtextclient.Classifier
	return err != nil && errors.As(err, &classifier) && classifier != nil
}

// WebTextPublicMappable reports whether err may be replaced by a public
// web-text error. Cancellation and plugin-terminated requests keep their form.
func WebTextPublicMappable(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	var terminated *cliproxyexecutor.RequestTerminatedError
	return !errors.As(err, &terminated) || terminated == nil
}

// PublicWebTextError maps err to the public web-text error with the given
// status (the configured web-text error status). Conductor capacity errors map
// to rate_limited with their Retry-After; other errors use their own class.
// Mapping is idempotent.
func PublicWebTextError(err error, status int) *webtextclient.Error {
	if err == nil {
		return nil
	}
	var mapped *webtextclient.Error
	if errors.As(err, &mapped) && mapped != nil {
		return mapped
	}
	classified := err
	if webTextRateLimited(err) {
		classified = webTextRateLimitedError{cause: err}
	}
	return webtextclient.Map(classified, status, webTextRetryAfter(err))
}

func webTextRateLimited(err error) bool {
	var unavailable *webTextCapUnavailableError
	if errors.As(err, &unavailable) && unavailable != nil {
		return false
	}
	if isPoolCapacityError(err) || isAccountBusyError(err) {
		return true
	}
	var cooldown *modelCooldownError
	if errors.As(err, &cooldown) && cooldown != nil {
		return true
	}
	var homeBusy *HomeConcurrencyBusyError
	if errors.As(err, &homeBusy) && homeBusy != nil {
		return true
	}
	var signal WebTextCapSignal
	if errors.As(err, &signal) && signal != nil {
		return true
	}
	var final *codexRetryFinalError
	return errors.As(err, &final) && final != nil && final.status == 429
}

// webTextRetryAfter returns the earliest known recovery delay carried by err.
func webTextRetryAfter(err error) *time.Duration {
	var timed interface{ RetryAfter() *time.Duration }
	if errors.As(err, &timed) && timed != nil {
		if d := timed.RetryAfter(); d != nil && *d > 0 {
			value := *d
			return &value
		}
	}
	if value := strings.TrimSpace(SafeResponseHeaders(err).Get("Retry-After")); value != "" {
		if seconds, errParse := strconv.Atoi(value); errParse == nil && seconds > 0 {
			d := time.Duration(seconds) * time.Second
			return &d
		}
	}
	var signal WebTextCapSignal
	if errors.As(err, &signal) && signal != nil {
		if reset := signal.WebTextCapResetAt(); !reset.IsZero() {
			if d := time.Until(reset); d > 0 {
				return &d
			}
		}
	}
	return nil
}
