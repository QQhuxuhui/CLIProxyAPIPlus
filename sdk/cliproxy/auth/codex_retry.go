package auth

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/clienterror"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	exec "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

const (
	defaultCodexRetryAccounts = 6
	defaultCodexRetryWindow   = 20 * time.Second
	maxCodexRetryAccounts     = 30
	maxCodexRetryWindow       = 120 * time.Second
)

// codexRetryLimits is published as one immutable value, so a request never mixes
// two config versions. WithCodexRetryBudget runs in handlers that have no Manager,
// and each logical request snapshots the value once.
type codexRetryLimits struct {
	accounts int
	window   time.Duration
}

var codexRetryLimitsValue atomic.Pointer[codexRetryLimits]

// setCodexRetryBudgetLimits publishes the limits; non-positive values mean default.
func setCodexRetryBudgetLimits(accounts, windowSeconds int) {
	limits := &codexRetryLimits{accounts: defaultCodexRetryAccounts, window: defaultCodexRetryWindow}
	if accounts > 0 {
		limits.accounts = min(accounts, maxCodexRetryAccounts)
	}
	if windowSeconds > 0 {
		limits.window = min(time.Duration(windowSeconds)*time.Second, maxCodexRetryWindow)
	}
	codexRetryLimitsValue.Store(limits)
}

func currentCodexRetryBudgetLimits() (int, time.Duration) {
	if limits := codexRetryLimitsValue.Load(); limits != nil {
		return limits.accounts, limits.window
	}
	return defaultCodexRetryAccounts, defaultCodexRetryWindow
}

type codexRetryKey struct{}
type codexRetryBudget struct {
	upstreamCalls      atomic.Uint64
	maxAccounts        int
	admittedDispatches int
	mu                 sync.Mutex
	now                func() time.Time
	deadline           time.Time
	attempted          map[string]struct{}
	failures           int
	overloads          int
	otherFailures      int
	quota              bool
	last               error
	quotaError         error
	lastProvider       string
	// busy holds credentials that were locally busy (web text line): they do
	// not count toward the account budget but stay excluded for the request.
	busy map[string]struct{}
}

// codexEgressRetryKey carries a request-scoped flag recording that an earlier attempt failed
// in a way an alternative outbound route may avoid. It is kept apart from the retry budget
// because codexRequestContext masks the budget when codex.retry-budget is disabled.
type codexEgressRetryKey struct{}

// WithCodexRetryBudget establishes one soft budget for a logical request. It is
// idempotent so handler retries and websocket replays share the original budget.
// It never installs a context deadline or interrupts an established stream.
func WithCodexRetryBudget(ctx context.Context, parents ...context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx = withCodexEgressRetryFlag(ctx, parents...)
	if codexBudget(ctx) != nil {
		return ctx
	}
	for _, parent := range parents {
		if b := codexBudget(parent); b != nil {
			return context.WithValue(ctx, codexRetryKey{}, b)
		}
	}
	accounts, window := currentCodexRetryBudgetLimits()
	return context.WithValue(ctx, codexRetryKey{}, &codexRetryBudget{now: time.Now, maxAccounts: accounts, deadline: time.Now().Add(window), attempted: make(map[string]struct{})})
}
func withCodexEgressRetryFlag(ctx context.Context, parents ...context.Context) context.Context {
	if codexEgressRetryFlag(ctx) != nil {
		return ctx
	}
	for _, parent := range parents {
		if flag := codexEgressRetryFlag(parent); flag != nil {
			return context.WithValue(ctx, codexEgressRetryKey{}, flag)
		}
	}
	return context.WithValue(ctx, codexEgressRetryKey{}, new(atomic.Bool))
}
func codexEgressRetryFlag(ctx context.Context) *atomic.Bool {
	if ctx == nil {
		return nil
	}
	flag, _ := ctx.Value(codexEgressRetryKey{}).(*atomic.Bool)
	return flag
}
func codexBudget(ctx context.Context) *codexRetryBudget {
	if ctx == nil {
		return nil
	}
	b, _ := ctx.Value(codexRetryKey{}).(*codexRetryBudget)
	return b
}
func (b *codexRetryBudget) accountLimit() int {
	if b.maxAccounts > 0 {
		return b.maxAccounts
	}
	return defaultCodexRetryAccounts
}
func (b *codexRetryBudget) remaining() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.deadline.Sub(b.now())
}
func (b *codexRetryBudget) count() int { b.mu.Lock(); defer b.mu.Unlock(); return len(b.attempted) }
func (b *codexRetryBudget) exclusions() map[string]struct{} {
	out := make(map[string]struct{})
	if b == nil {
		return out
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for id := range b.attempted {
		out[id] = struct{}{}
	}
	for id := range b.busy {
		out[id] = struct{}{}
	}
	return out
}

// releaseBusy returns the claim of a credential that turned out locally busy
// (nothing was sent upstream) and keeps it excluded for the rest of the request.
func (b *codexRetryBudget) releaseBusy(id string) {
	if b == nil || id == "" {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	delete(b.attempted, id)
	if b.busy == nil {
		b.busy = make(map[string]struct{})
	}
	b.busy[id] = struct{}{}
}
func (b *codexRetryBudget) claim(id string) bool { return b.claimWindow(id, false) }

// claimWindow claims id; ignoreWindow lifts the time window (not the account
// limit) for a request under the web-text fallback exemption.
func (b *codexRetryBudget) claimWindow(id string, ignoreWindow bool) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if (len(b.attempted) > 0 && !ignoreWindow && !b.now().Before(b.deadline)) || len(b.attempted) >= b.accountLimit() {
		return false
	}
	if _, seen := b.attempted[id]; seen {
		return false
	}
	b.attempted[id] = struct{}{}
	return true
}

var errCodexRetryBudget = errors.New("codex request retry budget exhausted")

// codexRetryWindowExempt reports whether the soft time window of the Codex
// retry budget is lifted for ctx: a web-text logical request in the ACTION
// fallback must reach another account to send its reminder even after a long
// first turn (spec §4.3, confirmed by the retry window experiments). It stays
// bounded by the account limit, maxRetryCredentials and the net send budget.
func codexRetryWindowExempt(ctx context.Context) bool {
	return exec.WebTextActionFallback(ctx)
}

// codexRetryWindowOpen reports whether ctx may still start another account
// attempt as far as the time window is concerned.
func codexRetryWindowOpen(ctx context.Context, b *codexRetryBudget) bool {
	return b.count() == 0 || b.remaining() > 0 || codexRetryWindowExempt(ctx)
}

func claimCodexRetry(ctx context.Context, provider, id string) error {
	if provider != "codex" {
		return nil
	}
	if b := codexBudget(ctx); b != nil && !b.claimWindow(id, codexRetryWindowExempt(ctx)) {
		return errCodexRetryBudget
	}
	return nil
}
func codexOnly(providers []string) bool { return len(providers) == 1 && providers[0] == "codex" }

// codexFailureClass checks structured quota information before broad status
// classification: legacy bootstrap failures may wrap rate_limit_error as 503.
func codexFailureClass(err error) string {
	if err == nil || isPoolCapacityError(err) || errors.Is(err, errCodexRetryBudget) {
		return ""
	}
	var resultErr *Error
	if errors.As(err, &resultErr) && resultErr.Code == "codex_upstream_overload" {
		return "overload"
	}
	status := statusCodeFromError(err)
	body := clienterror.ClassificationError(err).Error()
	var original interface{ CodexFailureInfo() (int, string, string) }
	if errors.As(err, &original) {
		if code, raw, source := original.CodexFailureInfo(); source != "" {
			status, body = code, raw
		}
	}
	if i := strings.IndexByte(body, '{'); i >= 0 {
		body = body[i:]
	}
	typ := strings.ToLower(gjson.Get(body, "error.type").String())
	code := strings.ToLower(gjson.Get(body, "error.code").String())
	if typ == "" {
		typ = strings.ToLower(gjson.Get(body, "type").String())
	}
	if code == "" {
		code = strings.ToLower(gjson.Get(body, "code").String())
	}
	if code == "" && resultErr != nil {
		code = strings.ToLower(resultErr.Code)
	}
	lower := strings.ToLower(body)
	if status == 429 || typ == "rate_limit_error" || code == "rate_limit_exceeded" || typ == "usage_limit_reached" || code == "usage_limit_reached" {
		return "quota"
	}
	if code == "model_at_capacity" || code == "model_is_at_capacity" || typ == "model_at_capacity" || typ == "model_is_at_capacity" {
		return "capacity"
	}

	if isRequestInvalidError(err) || isRequestStopError(err) || isRequestTerminatedError(err) {
		return "other"
	}
	if status == 503 || status == 529 || typ == "service_unavailable_error" || code == "server_is_overloaded" || ((typ == "server_error" || code == "server_error") && strings.Contains(lower, "you can retry your request")) {
		return "overload"
	}
	if isTransientTransportError(err) || isTransientTransportResultError(resultErrorWithoutClassification(err)) {
		return "transport"
	}
	return "other"
}

// Keep transport classification independent of resultErrorFromError.
func resultErrorWithoutClassification(err error) *Error {
	if err == nil {
		return nil
	}
	var e *Error
	if errors.As(err, &e) {
		return e
	}
	return &Error{Message: err.Error(), HTTPStatus: statusCodeFromError(err)}
}
func (b *codexRetryBudget) observe(err error) {
	if b == nil || err == nil || errors.Is(err, errCodexRetryBudget) || isPoolCapacityError(err) {
		return
	}
	class := codexFailureClass(err)
	b.mu.Lock()
	defer b.mu.Unlock()
	b.failures++
	b.last = err
	switch class {
	case "overload":
		b.overloads++
	case "quota":
		b.quota = true
		b.quotaError = err
	case "transport":
	default:
		b.otherFailures++
	}
}

type codexRetryFinalError struct {
	status int
	kind   string
	cause  error
	delay  time.Duration
}

func (e *codexRetryFinalError) Error() string {
	if e.kind == "upstream_pool_busy" {
		return `{"error":{"type":"upstream_pool_busy","code":"upstream_pool_busy","message":"Codex upstream capacity is temporarily exhausted"}}`
	}
	return e.cause.Error()
}
func (e *codexRetryFinalError) StatusCode() int            { return e.status }
func (e *codexRetryFinalError) Unwrap() error              { return e.cause }
func (e *codexRetryFinalError) RetryAfter() *time.Duration { return &e.delay }
func (e *codexRetryFinalError) Headers() http.Header {
	seconds := max(1, int((e.delay+time.Second-1)/time.Second))
	return http.Header{"Retry-After": {strconv.Itoa(seconds)}}
}
func (m *Manager) codexFinalError(b *codexRetryBudget, model string, fallback error) error {
	if isRequestInvalidError(fallback) || isRequestStopError(fallback) || isRequestTerminatedError(fallback) {
		return fallback
	}
	// Scoped to the concurrency reason: RPM rejections keep the quota and overload precedence.
	if isConcurrencyCapacityError(fallback) {
		return fallback
	}
	b.mu.Lock()
	quota, overloads, other, last, quotaErr := b.quota, b.overloads, b.otherFailures, b.last, b.quotaError
	b.mu.Unlock()
	if overloads > 0 && !quota && other == 0 {
		return &codexRetryFinalError{status: 529, kind: "upstream_pool_busy", cause: last, delay: time.Second}
	}
	if quota {
		now := time.Now()
		var earliest time.Time
		attempted := b.exclusions()
		// Web-text aliases take their deadline from the account-keyed cap table,
		// which also covers pooled credentials outside m.auths.
		if IsCodexWebTextModel(model) {
			earliest = m.webTextCapEarliestForAuthIDs(attempted, now)
		}
		if !earliest.IsZero() {
			attempted = nil
		}
		m.mu.RLock()
		for id := range attempted {
			if a := m.auths[id]; a != nil {
				_, _, next := isAuthBlockedForModel(a, m.selectionModelForAuth(a, model), now)
				if next.After(now) && (earliest.IsZero() || next.Before(earliest)) {
					earliest = next
				}
			}
		}
		m.mu.RUnlock()
		return &codexRetryFinalError{status: 429, cause: quotaErr, delay: max(time.Second, earliest.Sub(now))}
	}
	if isPoolCapacityError(fallback) {
		return fallback
	}
	if last != nil {
		return last
	}
	return fallback
}

// codexRetryWait considers only credentials not yet attempted by this request.
// A non-positive maxWait retains the existing no-wait configuration semantics.
func (m *Manager) codexRetryWait(ctx context.Context, model string, opts exec.Options, maxWait time.Duration) (time.Duration, bool) {
	b := codexBudget(ctx)
	if b == nil {
		return 0, false
	}
	excluded := b.exclusions()
	now := time.Now()
	var earliest time.Time
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	m.mu.RLock()
	defer m.mu.RUnlock()
	requireWeight := rateCapRequiresPositiveWeight(m.selector)
	sawFull := false
	for id, a := range m.auths {
		if a == nil || a.Provider != "codex" || a.Disabled || a.Status == StatusDisabled || !eligibility.allows(a) || (pinned != "" && id != pinned) {
			continue
		}
		if requireWeight && authWeight(a) <= 0 {
			continue
		}
		if _, seen := excluded[id]; seen {
			continue
		}
		if !m.authSupportsRouteModel(registry.GetGlobalRegistry(), a, model) {
			continue
		}
		blocked, _, next := isAuthBlockedForModel(a, m.selectionModelForAuth(a, model), now)
		if !blocked {
			// A healthy but full account cannot serve a retry; waiting zero would spin.
			if m.accountConcurrencyFull(ctx, a) {
				sawFull = true
				continue
			}
			return 0, true
		}
		if next.After(now) && (earliest.IsZero() || next.Before(earliest)) {
			earliest = next
		}
	}
	if sawFull || earliest.IsZero() {
		return 0, false
	}
	wait := earliest.Sub(now)
	if maxWait <= 0 || wait > maxWait || wait >= b.remaining() {
		return 0, false
	}
	return wait, true
}
func runCodexRetry[T any](m *Manager, ctx context.Context, model string, opts exec.Options, run func(context.Context) (T, error)) (T, error) {
	ctx = WithCodexRetryBudget(ctx)
	b := codexBudget(ctx)
	var zero T
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	_, maxRetryCredentials, maxWait := m.retrySettings()
	var last error
	for b.count() < codexRetryAccountLimit(ctx, b, maxRetryCredentials) && codexRetryWindowOpen(ctx, b) {
		if err := ctx.Err(); err != nil {
			return zero, err
		}
		before := b.count()
		value, err := run(ctx)
		if err == nil {
			return value, nil
		}
		err = unwrapExecutionBoundaryError(err)
		if b.count() > before && !errors.Is(err, errCodexRetryBudget) && !isPoolCapacityError(err) {
			b.mu.Lock()
			if b.last != nil {
				b.last = err
				if codexFailureClass(err) == "quota" {
					b.quotaError = err
				}
			}
			b.mu.Unlock()
		}
		err = m.poolCapacityAfterExecutionFailure(ctx, []string{"codex"}, model, opts, err)
		if last == nil || b.count() > before || isPoolCapacityError(err) {
			last = err
		}
		if ctx.Err() != nil {
			return zero, ctx.Err()
		}
		if isRequestInvalidError(err) || isRequestStopError(err) || isRequestTerminatedError(err) {
			noteWebTextRetryStop(ctx, "request_terminal")
			return zero, err
		}
		if errors.Is(err, errCodexRetryBudget) {
			noteWebTextRetryStop(ctx, codexRetryStopReason(ctx, b, maxRetryCredentials, "codex_retry_claim"))
			break
		}
		if isPoolCapacityError(err) {
			noteWebTextRetryStop(ctx, "pool_capacity")
			break
		}
		if b.count() > before {
			noteWebTextRetryStop(ctx, codexRetryStopReason(ctx, b, maxRetryCredentials, ""))
			continue
		}
		if wait, ok := m.codexRetryWait(ctx, model, opts, maxWait); ok {
			// No jitter: the soft admission budget must not be extended by waiting.
			timer := time.NewTimer(wait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return zero, ctx.Err()
			case <-timer.C:
			}
			continue
		}
		noteWebTextRetryStop(ctx, "no_untried_candidate")
		break
	}
	if err := ctx.Err(); err != nil {
		return zero, err
	}
	if last == nil {
		last = &Error{Code: "auth_not_found", Message: "no untried Codex credential available"}
	}
	return zero, m.codexFinalError(b, model, last)
}

// codexRetryStopReason names the retry-loop condition that ends account
// switching (observability, spec §4.3): the account limit, the time window,
// or fallback when neither applies.
func codexRetryStopReason(ctx context.Context, b *codexRetryBudget, maxRetryCredentials int, fallback string) string {
	switch {
	case b.count() >= codexRetryAccountLimit(ctx, b, maxRetryCredentials):
		return "codex_retry_accounts"
	case !codexRetryWindowOpen(ctx, b):
		return "codex_retry_window"
	default:
		return fallback
	}
}

// codexRetryAccountLimit is the account limit of the retry loop. A request
// switching accounts past the time window under the web-text fallback
// exemption is additionally bounded by maxRetryCredentials.
func codexRetryAccountLimit(ctx context.Context, b *codexRetryBudget, maxRetryCredentials int) int {
	limit := b.accountLimit()
	if maxRetryCredentials > 0 && b.remaining() <= 0 && codexRetryWindowExempt(ctx) {
		limit = min(limit, maxRetryCredentials)
	}
	return limit
}

// CheckCodexRetryAdmission gates a new send, never the lifetime of an in-flight send.
func CheckCodexRetryAdmission(ctx context.Context) error {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if b := codexBudget(ctx); b != nil && b.remaining() <= 0 && !codexRetryWindowExempt(ctx) {
		return errCodexRetryBudget
	}
	return nil
}

// isLocalWebTextBusy reports whether err is a web-text account_busy rejection
// that never reached upstream (spec §4.6).
func isLocalWebTextBusy(provider, model string, err error) bool {
	return provider == "codex" && IsCodexWebTextModel(model) && isAccountBusyError(err) && !hasUpstreamExecutionAttempt(err)
}

// releaseLocalWebTextBusy undoes the retry accounting of a locally busy
// web-text account: its Codex RetryBudget claim is released while the account
// stays excluded for this request. It reports whether err was such a rejection;
// callers then also drop the account from their maxRetryCredentials count.
func (m *Manager) releaseLocalWebTextBusy(ctx context.Context, provider, model, authID string, err error) bool {
	if !isLocalWebTextBusy(provider, model, err) {
		return false
	}
	if !m.HomeEnabled() {
		codexBudget(ctx).releaseBusy(authID)
	}
	return true
}

// webTextBusyExhaustedError is returned when a web-text request runs out of
// candidates and its last failure was a local account_busy rejection.
func webTextBusyExhaustedError() error {
	return newPoolCapacityError(time.Second)
}

func (m *Manager) claimLocalCodexRetry(ctx context.Context, provider, id string) error {
	if m.HomeEnabled() {
		return nil
	}
	return claimCodexRetry(ctx, provider, id)
}

// executionResultError observes the original error before the public auth.Error
// representation drops transport-specific methods. Error retains its SDK layout.
func (m *Manager) executionResultError(ctx context.Context, provider string, err error) *Error {
	result := resultErrorFromError(err)
	if isSIWCPartitionResult(result) {
		// Neither an overload nor a quota signal of the outer credential.
		return result
	}
	if result.IsLocalTerminal() {
		// CPA's own rejections are neither upstream overloads nor egress failures.
		return result
	}
	if b := codexBudget(ctx); b != nil {
		b.mu.Lock()
		b.lastProvider = provider
		b.mu.Unlock()
	}
	if provider == "codex" && codexEgressRetryable(err) {
		if flag := codexEgressRetryFlag(ctx); flag != nil {
			flag.Store(true)
		}
	}
	if provider != "codex" || err == nil || !m.codexRetryEnabled() {
		return result
	}
	codexBudget(ctx).observe(err)
	switch codexFailureClass(err) {
	case "overload":
		result.Code = "codex_upstream_overload"
	case "quota":
		result.HTTPStatus = http.StatusTooManyRequests
	}
	return result
}

// codexEgressRetryable reports whether a failed attempt is one an alternative outbound route
// may avoid: upstream overloads, upstream 5xx server errors and transport failures. Account
// limits, quota and CPA's own capacity errors are excluded.
func codexEgressRetryable(err error) bool {
	switch codexFailureClass(err) {
	case "overload", "transport":
		return true
	case "other":
		status := statusCodeFromError(err)
		if status >= 500 && status != 529 {
			return true
		}
		return strings.Contains(strings.ToLower(err.Error()), `"server_error"`)
	}
	return false
}

// CodexEgressRetryPending reports whether an earlier attempt of the request carried by ctx
// failed in a way the Codex egress pool may avoid.
func CodexEgressRetryPending(ctx context.Context) bool {
	flag := codexEgressRetryFlag(ctx)
	return flag != nil && flag.Load()
}

func (m *Manager) codexRequestContext(ctx context.Context, providers []string) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	if hasCodexProvider(providers) {
		// An executor without a quota hook applies an in-stream usage limit
		// through this Manager at once (spec §4.1).
		ctx = withWebTextCapManager(ctx, m)
	}
	if !m.codexRetryEnabled() {
		return exec.WithCodexGenerationObserver(context.WithValue(ctx, codexRetryKey{}, (*codexRetryBudget)(nil)), nil)
	}
	for _, p := range providers {
		if strings.EqualFold(strings.TrimSpace(p), "codex") {
			ctx = WithCodexRetryBudget(ctx)
			b := codexBudget(ctx)
			return exec.WithCodexGenerationObserver(ctx, func() { exec.ObserveCodexLogicalCall(b.upstreamCalls.Add(1)) })
		}
	}
	return ctx
}
func (m *Manager) finalizeMixedCodexRetry(ctx context.Context, providers []string, model string, err error) error {
	if err == nil || codexOnly(providers) {
		return err
	}
	b := codexBudget(ctx)
	if b == nil {
		return err
	}
	b.mu.Lock()
	provider, last := b.lastProvider, b.last
	b.mu.Unlock()
	if provider != "codex" || last == nil {
		return err
	}
	if errors.Is(err, last) || errors.Is(err, errCodexRetryBudget) || isPoolCapacityError(err) {
		return m.codexFinalError(b, model, err)
	}
	return err
}
func (m *Manager) codexRetryOverride(ctx context.Context, opts exec.Options, model string, maxWait time.Duration) (time.Duration, bool, bool) {
	b := codexBudget(ctx)
	if b == nil {
		return 0, false, false
	}
	b.mu.Lock()
	lastProvider := b.lastProvider
	b.mu.Unlock()
	if lastProvider != "codex" {
		return 0, false, false
	}
	if b.count() >= b.accountLimit() || b.remaining() <= 0 {
		return 0, false, true
	}
	wait, ok := m.codexRetryWait(ctx, model, opts, maxWait)
	return wait, ok, true
}
func (m *Manager) codexUsesRequestBudget(ctx context.Context, id string) bool {
	if codexBudget(ctx) == nil || m.HomeEnabled() {
		return false
	}
	// Pooled and side Codex auths live outside m.auths; resolve them through the
	// owner index so the pooled hot path never takes the manager lock.
	if m.codexPools.Load() != nil && m.poolOwnsAuth(id) {
		return true
	}
	m.mu.RLock()
	defer m.mu.RUnlock()
	a := m.auths[id]
	return a != nil && a.Provider == "codex"
}

// codexRetryEnabled is read on each logical request so rollback needs no restart.
func (m *Manager) codexRetryEnabled() bool {
	cfg := m.runtimeConfigSnapshot()
	return cfg.Codex.RetryBudget.Enable && !m.HomeEnabled()
}

func codexFinalHeaders(err error, fallback http.Header) http.Header {
	var final *codexRetryFinalError
	if !errors.As(err, &final) {
		return fallback
	}
	headers := fallback.Clone()
	if headers == nil {
		headers = make(http.Header)
	}
	for k, v := range final.Headers() {
		headers[k] = v
	}
	return headers
}

func codexEligibleProviders(ctx context.Context, providers []string) []string {
	b := codexBudget(ctx)
	if b == nil || (b.count() < b.accountLimit() && codexRetryWindowOpen(ctx, b)) {
		return providers
	}
	others := make([]string, 0, len(providers))
	for _, p := range providers {
		if p != "codex" {
			others = append(others, p)
		}
	}
	return others
}

// admitCodexDispatch counts sends separately from accounts: aliases on the first
// account are retries too. Only the first dispatch may start after the soft deadline.
func admitCodexDispatch(ctx context.Context) error {
	if ctx != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	if b := codexBudget(ctx); b != nil {
		b.mu.Lock()
		defer b.mu.Unlock()
		if b.admittedDispatches > 0 && !b.now().Before(b.deadline) && !codexRetryWindowExempt(ctx) {
			return errCodexRetryBudget
		}
		b.admittedDispatches++
	}
	return nil
}
