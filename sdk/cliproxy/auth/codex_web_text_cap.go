package auth

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// WebTextHourlyCapReason is the QuotaDetail reason code of the codex web-text
// "messages per hour" limit.
const WebTextHourlyCapReason = "WEB_TEXT_HOURLY_CAP"

// Sources of a web-text hourly cap.
const (
	WebTextCapSource429   = "429"
	WebTextCapSourceLocal = "local"
	WebTextCapSourceInit  = "init"
	WebTextCapSourceScan  = "scan"
	// WebTextCapSourceStreamLimit is the in-stream account usage limit
	// ("你已达到限额") reported inside a conversation stream.
	WebTextCapSourceStreamLimit = "stream_limit"
)

// WebTextCap is the hourly web-text cap state of one upstream codex account.
type WebTextCap struct {
	// Until is the end of the cap; zero means cleared.
	Until time.Time
	// StreamHoldUntil is the protection period of an in-stream usage limit.
	// It is set or extended by stream_limit updates, only shortened by a valid
	// init/scan resets_after, kept across updates of other sources, and an
	// empty init (not blocked) is ignored while it lasts.
	StreamHoldUntil time.Time
	// Source is "429", "local", "init", "scan" or "stream_limit".
	Source string
	// At is when the state last changed.
	At time.Time
	// Version is globally monotonic and starts at 1. A cleared entry is kept
	// with a new version so "changed since" checks stay comparable.
	Version uint64
}

// EffectiveUntil is the end of the cap as seen by selection:
// max(Until, StreamHoldUntil).
func (c WebTextCap) EffectiveUntil() time.Time {
	if c.StreamHoldUntil.After(c.Until) {
		return c.StreamHoldUntil
	}
	return c.Until
}

// WebTextCapUpdate is one request to change the cap of an account.
type WebTextCapUpdate struct {
	Until  time.Time
	Source string
	// CheckVersion requires the current version to equal ExpectVersion; an
	// expectation of 0 means "no entry when the caller started".
	CheckVersion  bool
	ExpectVersion uint64
}

// WebTextCapSignal is implemented by errors that report the web-text hourly
// cap of an upstream account (webtext.HourlyCapError).
type WebTextCapSignal interface {
	WebTextCapAccountKey() string
	WebTextCapResetAt() time.Time
	// WebTextCapApplied reports that the quota hook already applied and counted
	// the cap, so the conductor must not apply it again.
	WebTextCapApplied() bool
}

// WebTextCapSourceSignal is optionally implemented by a WebTextCapSignal to
// name the cap source the conductor fallback writes (default "429").
type WebTextCapSourceSignal interface {
	WebTextCapSource() string
}

// webTextCapHint carries a WebTextCapSignal from an executor error into a Result.
type webTextCapHint struct {
	key     string
	resetAt time.Time
	applied bool
	source  string
}

func webTextCapHintFromError(err error) *webTextCapHint {
	if err == nil {
		return nil
	}
	var signal WebTextCapSignal
	if !errors.As(err, &signal) || signal == nil {
		return nil
	}
	hint := &webTextCapHint{key: strings.TrimSpace(signal.WebTextCapAccountKey()), resetAt: signal.WebTextCapResetAt(), applied: signal.WebTextCapApplied(), source: WebTextCapSource429}
	var sourced WebTextCapSourceSignal
	if errors.As(err, &sourced) && sourced != nil && sourced.WebTextCapSource() == WebTextCapSourceStreamLimit {
		hint.source = WebTextCapSourceStreamLimit
	}
	return hint
}

// webTextCapManagerKey carries the Manager running a codex request, so an
// executor without a quota hook can apply a stream limit at once.
type webTextCapManagerKey struct{}

func withWebTextCapManager(ctx context.Context, m *Manager) context.Context {
	if m == nil {
		return ctx
	}
	return context.WithValue(nonNilContext(ctx), webTextCapManagerKey{}, m)
}

// ApplyCodexWebTextStreamLimit applies an in-stream usage limit of the
// account key until the given time through the Manager running the request
// of ctx. Without one the shared cap table is updated directly (pooled
// credentials see it at pick time). It reports whether a Manager applied it.
func ApplyCodexWebTextStreamLimit(ctx context.Context, key string, until time.Time) (WebTextCap, bool) {
	var m *Manager
	if ctx != nil {
		m, _ = ctx.Value(webTextCapManagerKey{}).(*Manager)
	}
	c, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: until, Source: WebTextCapSourceStreamLimit})
	return c, m != nil
}

// webTextCapTable is the authoritative cap state keyed by upstream account.
// It lives outside Manager locks: reads on the selection hot path take only
// the read lock, and an empty table is detected without any lock.
type webTextCapTable struct {
	mu      sync.RWMutex
	entries map[string]WebTextCap
	version uint64
	// size mirrors len(entries) so the hot path can skip the lock entirely.
	size atomic.Int64
}

var webTextCaps = &webTextCapTable{entries: make(map[string]WebTextCap)}

// webTextCapNow is the clock of cap updates; tests replace it.
var webTextCapNow = time.Now

var webTextCapObserver atomic.Pointer[func(string, WebTextCap)]

// SetWebTextCapObserver registers the function called after every cap change
// (not on startup restore). It is called outside all locks; nil unregisters.
func SetWebTextCapObserver(fn func(key string, cap WebTextCap)) {
	if fn == nil {
		webTextCapObserver.Store(nil)
		return
	}
	webTextCapObserver.Store(&fn)
}

func notifyWebTextCapObserver(key string, cap WebTextCap) {
	if fn := webTextCapObserver.Load(); fn != nil && *fn != nil {
		(*fn)(key, cap)
	}
}

// ClearWebTextCapsForTest resets the package cap table.
func ClearWebTextCapsForTest() {
	webTextCaps.mu.Lock()
	webTextCaps.entries = make(map[string]WebTextCap)
	webTextCaps.version = 0
	webTextCaps.size.Store(0)
	webTextCaps.mu.Unlock()
}

// CodexWebTextAccountKey returns the upstream account identity of a codex
// credential: Metadata["account_id"] (trimmed) or the auth ID.
func CodexWebTextAccountKey(a *Auth) string {
	return codexSpeedAccountKey(a)
}

// WebTextCapVersion returns the version of the cap entry for key, 0 when none.
func WebTextCapVersion(key string) uint64 {
	c, _ := WebTextCapFor(key)
	return c.Version
}

// WebTextCapFor returns the cap entry for key.
func WebTextCapFor(key string) (WebTextCap, bool) {
	key = strings.TrimSpace(key)
	if key == "" || webTextCaps.size.Load() == 0 {
		return WebTextCap{}, false
	}
	webTextCaps.mu.RLock()
	c, ok := webTextCaps.entries[key]
	webTextCaps.mu.RUnlock()
	return c, ok
}

// webTextCapUntil returns the cap end of the account of auth when it is a
// codex credential, zero otherwise.
func webTextCapUntil(auth *Auth) time.Time {
	if webTextCaps.size.Load() == 0 || !isCodexAuth(auth) {
		return time.Time{}
	}
	c, _ := WebTextCapFor(CodexWebTextAccountKey(auth))
	return c.EffectiveUntil()
}

// webTextCapBlocks reports the active hourly cap of auth for model: only codex
// web-text aliases are affected, never web-image or codex text models.
func webTextCapBlocks(auth *Auth, model string, now time.Time) (time.Time, bool) {
	if webTextCaps.size.Load() == 0 || !isCodexAuth(auth) || !IsCodexWebTextModel(model) {
		return time.Time{}, false
	}
	until := webTextCapUntil(auth)
	if until.After(now) {
		return until, true
	}
	return time.Time{}, false
}

func (t *webTextCapTable) nextVersionLocked() uint64 {
	t.version++
	return t.version
}

func (t *webTextCapTable) storeLocked(key string, c WebTextCap) {
	t.entries[key] = c
	t.size.Store(int64(len(t.entries)))
}

// ApplyCodexWebTextCap is the single update entry of the cap table. It returns
// the resulting entry and whether the update was accepted (not discarded by a
// version mismatch, a missing version check, a non-future Until or an active
// stream hold):
//   - init (requires CheckVersion): overwrites Until, shorter or longer, keeping
//     the version; an Until not in the future clears the cap with a new version,
//     except while a stream hold lasts: then it is ignored and not accepted;
//   - scan (requires CheckVersion): writes on a version match with a new version;
//   - 429 / local: extend only (a later existing Until is kept), new version;
//   - stream_limit: extends Until like 429 and sets or extends the stream hold.
//
// A valid init/scan Until shortens the stream hold to it; other updates keep
// the hold. Non-future 429/local/scan/stream_limit updates are ignored. On a
// change the scheduler is refreshed for every credential of the account and
// the observer is called. A nil Manager updates the table without refresh.
func (m *Manager) ApplyCodexWebTextCap(ctx context.Context, key string, u WebTextCapUpdate) (WebTextCap, bool) {
	_ = ctx
	key = strings.TrimSpace(key)
	if key == "" {
		return WebTextCap{}, false
	}
	now := webTextCapNow()
	t := webTextCaps
	t.mu.Lock()
	cur, exists := t.entries[key]
	if u.CheckVersion && cur.Version != u.ExpectVersion {
		t.mu.Unlock()
		return cur, false
	}
	holdActive := cur.StreamHoldUntil.After(now)
	// shortenedHold is the hold after a valid upstream reset time.
	shortenedHold := func(until time.Time) time.Time {
		if cur.StreamHoldUntil.After(until) {
			return until
		}
		return cur.StreamHoldUntil
	}
	next := cur
	changed := false
	switch u.Source {
	case WebTextCapSourceInit:
		if !u.CheckVersion {
			t.mu.Unlock()
			return cur, false
		}
		if u.Until.After(now) {
			hold := shortenedHold(u.Until)
			if !exists || !cur.Until.Equal(u.Until) || cur.Source != WebTextCapSourceInit || !hold.Equal(cur.StreamHoldUntil) {
				next = WebTextCap{Until: u.Until, StreamHoldUntil: hold, Source: WebTextCapSourceInit, At: now, Version: cur.Version}
				if !exists {
					next.Version = t.nextVersionLocked()
				}
				changed = true
			}
		} else if holdActive {
			// An empty init cannot lift an in-stream usage limit.
			t.mu.Unlock()
			return cur, false
		} else if exists && !cur.EffectiveUntil().IsZero() {
			next = WebTextCap{Source: WebTextCapSourceInit, At: now, Version: t.nextVersionLocked()}
			changed = true
		}
	case WebTextCapSourceScan:
		if !u.CheckVersion || !u.Until.After(now) {
			t.mu.Unlock()
			return cur, false
		}
		next = WebTextCap{Until: u.Until, StreamHoldUntil: shortenedHold(u.Until), Source: WebTextCapSourceScan, At: now, Version: t.nextVersionLocked()}
		changed = true
	case WebTextCapSource429, WebTextCapSourceLocal, WebTextCapSourceStreamLimit:
		if !u.Until.After(now) {
			t.mu.Unlock()
			return cur, false
		}
		if !exists || !cur.Until.After(u.Until) {
			next.Until = u.Until
			next.Source = u.Source
			changed = true
		}
		if u.Source == WebTextCapSourceStreamLimit && u.Until.After(cur.StreamHoldUntil) {
			next.StreamHoldUntil = u.Until
			changed = true
		}
		if changed {
			next.At = now
			next.Version = t.nextVersionLocked()
		}
	default:
		t.mu.Unlock()
		return cur, false
	}
	if changed {
		t.storeLocked(key, next)
	}
	t.mu.Unlock()
	if changed {
		m.refreshWebTextCapAuths(key)
		notifyWebTextCapObserver(key, next)
	}
	return next, true
}

// ClearCodexWebTextCap clears the cap of key (tests and manual release).
func (m *Manager) ClearCodexWebTextCap(key string) (WebTextCap, bool) {
	key = strings.TrimSpace(key)
	if key == "" {
		return WebTextCap{}, false
	}
	t := webTextCaps
	t.mu.Lock()
	cur, exists := t.entries[key]
	if !exists || cur.EffectiveUntil().IsZero() {
		t.mu.Unlock()
		return cur, false
	}
	next := WebTextCap{Source: cur.Source, At: webTextCapNow(), Version: t.nextVersionLocked()}
	t.storeLocked(key, next)
	t.mu.Unlock()
	m.refreshWebTextCapAuths(key)
	notifyWebTextCapObserver(key, next)
	return next, true
}

// PruneCodexWebTextCaps deletes entries whose cap ended (or was cleared) and
// that have not changed since before cutoff. It returns the number removed.
func (m *Manager) PruneCodexWebTextCaps(cutoff time.Time) int {
	t := webTextCaps
	t.mu.Lock()
	defer t.mu.Unlock()
	removed := 0
	for key, c := range t.entries {
		end := c.At
		if until := c.EffectiveUntil(); until.After(end) {
			end = until
		}
		if end.Before(cutoff) {
			delete(t.entries, key)
			removed++
		}
	}
	t.size.Store(int64(len(t.entries)))
	return removed
}

// RestoreCodexWebTextCaps loads persisted caps at startup. Only caps still in
// the future are loaded; Source and At are kept and new versions assigned. No
// observer is called and nothing is counted.
func (m *Manager) RestoreCodexWebTextCaps(caps map[string]WebTextCap) {
	now := webTextCapNow()
	t := webTextCaps
	var keys []string
	t.mu.Lock()
	for key, c := range caps {
		key = strings.TrimSpace(key)
		if key == "" || !c.EffectiveUntil().After(now) {
			continue
		}
		if cur, ok := t.entries[key]; ok && !cur.EffectiveUntil().Before(c.EffectiveUntil()) {
			continue
		}
		hold := c.StreamHoldUntil
		if !hold.After(now) {
			hold = time.Time{}
		}
		t.storeLocked(key, WebTextCap{Until: c.Until, StreamHoldUntil: hold, Source: c.Source, At: c.At, Version: t.nextVersionLocked()})
		keys = append(keys, key)
	}
	t.mu.Unlock()
	for _, key := range keys {
		m.refreshWebTextCapAuths(key)
	}
}

// CodexWebTextCaps returns a copy of the cap table.
func (m *Manager) CodexWebTextCaps() map[string]WebTextCap {
	t := webTextCaps
	t.mu.RLock()
	defer t.mu.RUnlock()
	out := make(map[string]WebTextCap, len(t.entries))
	for key, c := range t.entries {
		out[key] = c
	}
	return out
}

// refreshWebTextCapAuths re-evaluates scheduler entries of every legacy-stored
// credential of the account. Pooled codex credentials are evaluated live at
// pick time and need no refresh. m.mu is released before the scheduler lock.
func (m *Manager) refreshWebTextCapAuths(key string) {
	if m == nil || m.scheduler == nil {
		return
	}
	var snapshots []*Auth
	m.mu.RLock()
	for _, a := range m.auths {
		if a != nil && isCodexAuth(a) && CodexWebTextAccountKey(a) == key {
			snapshots = append(snapshots, a.Clone())
		}
	}
	m.mu.RUnlock()
	for _, snapshot := range snapshots {
		m.scheduler.upsertAuth(snapshot)
	}
}

// CodexWebTextCredential describes one codex OAuth credential for the web-text
// quota service.
type CodexWebTextCredential struct {
	ID, Name, AccountKey            string
	Disabled, Invalid, TokenExpired bool
	// Fingerprint is the hex of the first 8 bytes of sha256(access token).
	Fingerprint string
	// WebTextAliases counts the credential's registered web-text aliases.
	WebTextAliases int
	// Usable reports that at least one of those aliases is schedulable,
	// ignoring the hourly cap itself.
	Usable bool
}

// CodexWebTextCredentials lists codex OAuth credentials without cloning them.
func (m *Manager) CodexWebTextCredentials() []CodexWebTextCredential {
	// With the web text line off no credential can serve it: skip the walk,
	// which holds the manager and pool locks while it reads every codex auth.
	if m == nil || !HasCodexWebTextModels() {
		return nil
	}
	now := time.Now()
	var out []CodexWebTextCredential
	m.forEachCodexAuthLocked(func(a *Auth) {
		if a.AuthKind() != AuthKindOAuth {
			return
		}
		out = append(out, describeCodexWebTextCredential(a, now))
	})
	return out
}

func describeCodexWebTextCredential(a *Auth, now time.Time) CodexWebTextCredential {
	cred := CodexWebTextCredential{
		ID:         a.ID,
		Name:       codexWebTextCredentialName(a),
		AccountKey: CodexWebTextAccountKey(a),
		Disabled:   a.Disabled || a.Status == StatusDisabled,
		Invalid:    a.CredentialRevoked || hasUnauthorizedAuthFailure(a),
	}
	if exp, ok := a.AccessTokenExpirationTime(); ok && !exp.IsZero() && !exp.After(now) {
		cred.TokenExpired = true
	}
	if digest := AccessTokenSHA256(a); len(digest) >= 16 {
		cred.Fingerprint = digest[:16]
	}
	for _, model := range registry.GetGlobalRegistry().GetModelsForClient(a.ID) {
		if model == nil || !IsCodexWebTextModel(model.ID) {
			continue
		}
		cred.WebTextAliases++
		if !cred.Usable {
			blocked, _, _ := isAuthBlockedForModelIgnoringWebTextCap(a, model.ID, now)
			cred.Usable = !blocked
		}
	}
	return cred
}

func codexWebTextCredentialName(a *Auth) string {
	if name := strings.TrimSpace(a.FileName); name != "" {
		return filepath.Base(name)
	}
	if label := strings.TrimSpace(a.Label); label != "" {
		return label
	}
	return a.ID
}

// WebTextLineActive reports whether any web-text alias is effective.
func (m *Manager) WebTextLineActive() bool {
	return HasCodexWebTextModels()
}

// forEachCodexAuthLocked calls fn for every live codex auth while holding the
// lock of the storage that owns it. fn must not take Manager or pool locks.
// m.mu and pool locks are never held at the same time.
func (m *Manager) forEachCodexAuthLocked(fn func(*Auth)) {
	m.forEachAuthLocked(func(a *Auth) {
		if isCodexAuth(a) {
			fn(a)
		}
	})
}

func (m *Manager) forEachAuthLocked(fn func(*Auth)) {
	m.mu.RLock()
	for _, a := range m.auths {
		if a != nil {
			fn(a)
		}
	}
	m.mu.RUnlock()
	pools := m.codexPools.Load()
	if pools == nil {
		return
	}
	table := pools.table.Load()
	for _, p := range append(append([]*codexAccountPool{}, table.pools...), pools.side) {
		p.lock()
		for _, a := range p.auths {
			if a != nil {
				fn(a)
			}
		}
		p.mu.Unlock()
	}
}

// webTextFinalMappable reports whether a final error may be replaced by the
// all-capped cooldown error: a web-text cap error or a selection/cooldown failure.
func webTextFinalMappable(err error) bool {
	if err == nil {
		return false
	}
	var signal WebTextCapSignal
	if errors.As(err, &signal) {
		return true
	}
	var cooldown *modelCooldownError
	if errors.As(err, &cooldown) {
		return true
	}
	var resultErr *Error
	if errors.As(err, &resultErr) && resultErr != nil {
		switch resultErr.Code {
		case "auth_not_found", "auth_unavailable":
			return true
		}
	}
	return false
}

// webTextFinalError maps the final error of a codex web-text request to a
// model cooldown error (429 + Retry-After) when every credential of the
// request's real candidate set is under the hourly cap (spec D21/D35).
func (m *Manager) webTextFinalError(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, err error) error {
	if m == nil || err == nil || !hasCodexProvider(providers) || !IsCodexWebTextModel(model) || !webTextFinalMappable(err) {
		return err
	}
	if ctx != nil && ctx.Err() != nil {
		return err
	}
	now := time.Now()
	earliest, ok := m.webTextCandidatesAllCapped(ctx, providers, model, opts, now)
	if !ok {
		// D6: the request ended on an account limit before anything was
		// committed (the retry budget ran out) while a healthy candidate is
		// left: the line is not rate limited, the model was unavailable.
		var signal WebTextCapSignal
		var unavailable *webTextCapUnavailableError
		if errors.As(err, &signal) && signal != nil && !errors.As(err, &unavailable) {
			return &webTextCapUnavailableError{cause: err}
		}
		return err
	}
	return newModelCooldownError(model, "codex", earliest.Sub(now))
}

// webTextCapUnavailableError marks a final account-limit error of a codex
// web-text request that still had a healthy candidate (spec D6): it is
// public model_unavailable instead of rate_limited.
type webTextCapUnavailableError struct{ cause error }

func (e *webTextCapUnavailableError) Error() string { return e.cause.Error() }
func (e *webTextCapUnavailableError) Unwrap() error { return e.cause }
func (e *webTextCapUnavailableError) WebTextClientCode() string {
	return webtextclient.CodeModelUnavailable
}

// webTextCandidatesAllCapped builds the request's candidate set with the
// selection filters (providers, model support, pinned auth, request
// eligibility, weight) and reports whether it is non-empty and every member is
// under the hourly cap. Credentials that are permanently unusable regardless of
// the cap (revoked, expired, disabled model) are not candidates; any other
// candidate without a cap keeps the original error.
func (m *Manager) webTextCandidatesAllCapped(ctx context.Context, providers []string, model string, opts cliproxyexecutor.Options, now time.Time) (time.Time, bool) {
	wanted := make(map[string]struct{}, len(providers))
	for _, p := range providers {
		if p = strings.ToLower(strings.TrimSpace(p)); p != "" {
			wanted[p] = struct{}{}
		}
	}
	eligibility := authSelectionEligibilityForRequest(ctx, opts)
	pinned := pinnedAuthIDFromMetadata(opts.Metadata)
	requireWeight := rateCapRequiresPositiveWeight(m.Selector())
	reg := registry.GetGlobalRegistry()
	var earliest time.Time
	candidates := 0
	uncapped := false
	m.forEachAuthLocked(func(a *Auth) {
		if uncapped {
			return
		}
		if _, ok := wanted[strings.ToLower(strings.TrimSpace(a.Provider))]; !ok {
			return
		}
		if a.Disabled || a.Status == StatusDisabled || !eligibility.allows(a) || (pinned != "" && a.ID != pinned) {
			return
		}
		if requireWeight && authWeight(a) <= 0 {
			return
		}
		if !m.authSupportsRouteModel(reg, a, model) {
			return
		}
		selectionModel := m.selectionModelForAuth(a, model)
		if until, capped := webTextCapBlocks(a, selectionModel, now); capped {
			blocked, _, next := isAuthBlockedForModelIgnoringWebTextCap(a, selectionModel, now)
			if blocked && next.IsZero() {
				return
			}
			candidates++
			if earliest.IsZero() || until.Before(earliest) {
				earliest = until
			}
			return
		}
		blocked, _, next := isAuthBlockedForModelIgnoringWebTextCap(a, selectionModel, now)
		if blocked && next.IsZero() {
			return
		}
		uncapped = true
	})
	if uncapped || candidates == 0 || earliest.IsZero() {
		return time.Time{}, false
	}
	return earliest, true
}

// webTextCapEarliestForAuthIDs returns the earliest cap end among the accounts
// of the given credentials, zero when none is capped.
func (m *Manager) webTextCapEarliestForAuthIDs(ids map[string]struct{}, now time.Time) time.Time {
	var earliest time.Time
	for id := range ids {
		a, ok := m.GetByID(id)
		if !ok {
			continue
		}
		if until := webTextCapUntil(a); until.After(now) && (earliest.IsZero() || until.Before(earliest)) {
			earliest = until
		}
	}
	return earliest
}
