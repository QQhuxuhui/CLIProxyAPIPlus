package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// A Codex OAuth credential may carry a second grant, issued by Sign in with ChatGPT (SIWC), in
// its "siwc" section. This file owns that partition. The outer OAuth state keeps its meaning
// everywhere else in this package.

const (
	// ErrorCodeSIWCPartition marks failures of the SIWC partition of a Codex credential. They
	// never count against the outer credential.
	ErrorCodeSIWCPartition = "siwc_partition"

	siwcRefreshLead        = 5 * time.Minute
	siwcMinRefreshInterval = time.Minute
	siwcFailedCheckDelay   = 30 * time.Second
	siwcRefreshConcurrency = 4
)

// CodexSIWCState describes the SIWC partition of a Codex credential.
type CodexSIWCState string

const (
	CodexSIWCUnbound    CodexSIWCState = "unbound"
	CodexSIWCOff        CodexSIWCState = "off"
	CodexSIWCValid      CodexSIWCState = "valid"
	CodexSIWCRefreshDue CodexSIWCState = "refresh_due"
	CodexSIWCInvalid    CodexSIWCState = "invalid"
)

// codexSIWCMarkers is runtime-only failure state. Each marker names the token it belongs to, so a
// replaced token is never held back by the failure of its predecessor.
type codexSIWCMarkers struct {
	rejectedAccess  string
	rejectedRefresh string
	backoffToken    string
	backoffUntil    time.Time
	// notBefore delays only the background loop, after a check that failed without a marker.
	notBefore time.Time
	// replacedAccount is the account the file still holds after an outer refresh returned another
	// one, until that result is saved. Every later snapshot carries it, so whichever save comes
	// first may replace the file. replaceSeq identifies the refresh: persist honours it once.
	replacedAccount string
	replaceSeq      uint64
}

var codexAccountReplaceSeq atomic.Uint64

// CodexSIWCRefresher is implemented by executors that can refresh the SIWC grant of a credential
// over the credential's own outbound route.
type CodexSIWCRefresher interface {
	RefreshCodexSIWC(ctx context.Context, auth *Auth, refreshToken, clientID, deviceID string) (*codex.CodexSIWCTokenData, error)
}

// CodexSIWCPartitionError reports that a request could not use the SIWC partition. Status 401
// means the upstream rejected the access token; other values are local decisions.
type CodexSIWCPartitionError struct {
	Status int
	Err    error
}

func (e *CodexSIWCPartitionError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return "SIWC credential is unavailable"
}

func (e *CodexSIWCPartitionError) Unwrap() error   { return e.Err }
func (e *CodexSIWCPartitionError) StatusCode() int { return e.Status }

func newSIWCUnavailableError(format string, args ...any) error {
	return &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: fmt.Errorf(format, args...)}
}

func siwcPartitionError(err error) (*CodexSIWCPartitionError, bool) {
	var partitionErr *CodexSIWCPartitionError
	ok := errors.As(err, &partitionErr)
	return partitionErr, ok && partitionErr != nil
}

func isSIWCPartitionResult(err *Error) bool {
	return err != nil && err.Code == ErrorCodeSIWCPartition
}

// codexSIWCSection returns the SIWC section of a Codex OAuth credential. Callers must not modify
// the map: auth clones share it.
func codexSIWCSection(auth *Auth) map[string]any {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return nil
	}
	section, _ := auth.Metadata[codex.SIWCKey].(map[string]any)
	return section
}

func siwcString(section map[string]any, key string) string {
	value, _ := section[key].(string)
	return strings.TrimSpace(value)
}

// IsCodexUseSIWC reports whether a Codex OAuth credential is switched to its SIWC partition.
func IsCodexUseSIWC(auth *Auth) bool {
	if auth == nil {
		return false
	}
	// Checked first: almost no credential has the key.
	raw, ok := auth.Metadata[codex.UseSIWCKey]
	if !ok || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() != AuthKindOAuth {
		return false
	}
	enabled, _ := parseBoolAny(raw)
	return enabled
}

// codexSIWCActive reports whether the partition is in use and may therefore be refreshed.
func codexSIWCActive(auth *Auth) bool {
	return auth != nil && !auth.Disabled && auth.Status != StatusDisabled && IsCodexUseSIWC(auth)
}

// CodexSIWCBound reports whether the credential has a SIWC section.
func CodexSIWCBound(auth *Auth) bool { return len(codexSIWCSection(auth)) > 0 }

// CodexSIWCToken returns the SIWC access token of the credential.
func CodexSIWCToken(auth *Auth) string { return siwcString(codexSIWCSection(auth), "access_token") }

// CodexSIWCExpiry returns the real expiry of the SIWC access token.
func CodexSIWCExpiry(auth *Auth) (time.Time, bool) {
	section := codexSIWCSection(auth)
	if expiry, ok := lookupMetadataTime(section, "expires_at"); ok && !expiry.IsZero() {
		return expiry, true
	}
	return parseJWTExp(siwcString(section, "access_token"))
}

// CodexSIWCUsable reports whether the partition has an access token that can be sent now,
// whatever the use_siwc switch says.
func CodexSIWCUsable(auth *Auth, now time.Time) bool {
	token := CodexSIWCToken(auth)
	if token == "" || token == auth.siwc.rejectedAccess {
		return false
	}
	expiry, ok := CodexSIWCExpiry(auth)
	return ok && expiry.After(now)
}

// CodexSIWCRefreshable reports whether the partition has a grant that may still be refreshed.
func CodexSIWCRefreshable(auth *Auth) bool {
	section := codexSIWCSection(auth)
	refreshToken := siwcString(section, "refresh_token")
	return refreshToken != "" && refreshToken != auth.siwc.rejectedRefresh && siwcString(section, "client_id") != ""
}

// CodexSIWCStateOf evaluates the partition without any I/O.
func CodexSIWCStateOf(auth *Auth, now time.Time) CodexSIWCState {
	switch {
	case !CodexSIWCBound(auth):
		return CodexSIWCUnbound
	case !IsCodexUseSIWC(auth):
		return CodexSIWCOff
	case CodexSIWCUsable(auth, now):
		return CodexSIWCValid
	case CodexSIWCRefreshable(auth):
		return CodexSIWCRefreshDue
	default:
		return CodexSIWCInvalid
	}
}

// siwcRefreshAllowedAt returns the earliest time a refresh may be sent: the renewal window set by
// the server and the backoff after a failure.
func siwcRefreshAllowedAt(auth *Auth) time.Time {
	section := codexSIWCSection(auth)
	allowed, _ := lookupMetadataTime(section, "earliest_refresh_at")
	if auth.siwc.backoffToken != "" && auth.siwc.backoffToken == siwcString(section, "refresh_token") && auth.siwc.backoffUntil.After(allowed) {
		allowed = auth.siwc.backoffUntil
	}
	return allowed
}

// codexSIWCSelectable reports whether a SIWC request may be given this credential.
func codexSIWCSelectable(auth *Auth, now time.Time) bool {
	if CodexSIWCUsable(auth, now) {
		return true
	}
	return CodexSIWCRefreshable(auth) && !siwcRefreshAllowedAt(auth).After(now)
}

var codexClientUserAgentMarkers = []string{
	"codex-desktop", "codex desktop", "codex-rs", "codex_cli_rs", "codex-tui", "codex_exec", "codex-acp", "codex_acp",
}

// IsCodexClientUserAgent reports whether userAgent identifies a native Codex client.
func IsCodexClientUserAgent(userAgent string) bool {
	userAgent = strings.ToLower(userAgent)
	for _, marker := range codexClientUserAgentMarkers {
		if strings.Contains(userAgent, marker) {
			return true
		}
	}
	return false
}

func requestUserAgent(ctx context.Context, headers http.Header) string {
	if userAgent := headers.Get("User-Agent"); userAgent != "" {
		return userAgent
	}
	for key, values := range headers {
		if strings.EqualFold(key, "User-Agent") && len(values) > 0 {
			return values[0]
		}
	}
	if ctx != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			return ginCtx.Request.Header.Get("User-Agent")
		}
	}
	return ""
}

// codexRequestMayUseSIWC is the credential-independent half of UseCodexSIWCForRequest. Native
// Codex clients, the Images API and the web line always use the outer OAuth token.
func codexRequestMayUseSIWC(ctx context.Context, opts cliproxyexecutor.Options, models ...string) bool {
	if strings.EqualFold(strings.TrimSpace(opts.SourceFormat.String()), "openai-image") {
		return false
	}
	requested, _ := opts.Metadata[cliproxyexecutor.RequestedModelMetadataKey].(string)
	for _, model := range append(models, requested, authSelectionModelFromOptions(opts, "")) {
		if model != "" && codexWebLineModelKey(model) {
			return false
		}
	}
	return !IsCodexClientUserAgent(requestUserAgent(ctx, opts.Headers))
}

// UseCodexSIWCForRequest decides whether a request is sent with the SIWC partition of auth.
// Selection, pre-request refresh and executors all use this decision. models are the upstream
// models known to the caller.
func UseCodexSIWCForRequest(ctx context.Context, auth *Auth, opts cliproxyexecutor.Options, models ...string) bool {
	return IsCodexUseSIWC(auth) && codexRequestMayUseSIWC(ctx, opts, models...)
}

// CodexSIWCEligible reports, without I/O, whether a SIWC grant can be bound to auth.
func (m *Manager) CodexSIWCEligible(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() != AuthKindOAuth ||
		auth.AuthSourceKind() != AuthSourceFile || IsConfigAPIKeyAuth(auth) || IsPluginVirtualAuth(auth) || strings.EqualFold(authAttribute(auth, "runtime_only"), "true") {
		return false
	}
	cfg := m.runtimeConfigSnapshot()
	return cfg != nil && !cfg.Home.Enabled && codex.ValidateSIWCTarget(auth.Metadata) == nil
}

// CodexSIWCPath resolves the credential file of auth for SIWC operations.
func (m *Manager) CodexSIWCPath(auth *Auth) (string, error) {
	if !m.CodexSIWCEligible(auth) {
		return "", fmt.Errorf("%w: not a file-backed Codex OAuth credential", codex.ErrSIWCTarget)
	}
	cfg := m.runtimeConfigSnapshot()
	path := authAttribute(auth, AttributePath)
	if path == "" {
		path = authAttribute(auth, AttributeSource)
	}
	resolved, errResolve := codex.ResolveSIWCPath(cfg.AuthDir, path)
	if errResolve != nil {
		return "", fmt.Errorf("%w: %v", codex.ErrSIWCTarget, errResolve)
	}
	return resolved, nil
}

// BindCodexSIWC stores a new SIWC grant in an existing credential and switches it on. The
// credential must still be the registration and account the authorization was started for. check, if
// set, runs under the file lock right before the write and can refuse the binding.
func (m *Manager) BindCodexSIWC(ctx context.Context, id string, epoch uint64, accountID string, tokenData *codex.CodexSIWCTokenData, check func() error) (*Auth, error) {
	if tokenData == nil {
		return nil, fmt.Errorf("bind SIWC: no token data")
	}
	enable := true
	return m.commitCodexSIWC(ctx, id, epoch, codex.SIWCCommit{
		AccountID: accountID,
		Check: func(map[string]any) error {
			if check == nil {
				return nil
			}
			return check()
		},
		Section: func(map[string]any) map[string]any { return tokenData.ToMap() },
		Enable:  &enable,
	}, func(*codexSIWCMarkers, map[string]any) codexSIWCMarkers { return codexSIWCMarkers{} })
}

// SetCodexSIWCEnabled switches the SIWC partition on or off. The partition itself is kept.
func (m *Manager) SetCodexSIWCEnabled(ctx context.Context, id string, enabled bool) (*Auth, error) {
	auth, ok := m.GetByID(id)
	if !ok || auth == nil {
		return nil, fmt.Errorf("switch SIWC: %w", codex.ErrSIWCTarget)
	}
	return m.commitCodexSIWC(ctx, id, auth.RegistrationEpoch, codex.SIWCCommit{
		AccountID: codex.CredentialAccountID(auth.Metadata),
		Check: func(disk map[string]any) error {
			if !enabled {
				return nil
			}
			probe := auth.Clone()
			probe.Metadata[codex.SIWCKey] = disk[codex.SIWCKey]
			if !CodexSIWCUsable(probe, time.Now()) && !CodexSIWCRefreshable(probe) {
				return fmt.Errorf("switch SIWC on: %w", ErrCodexSIWCNotBound)
			}
			return nil
		},
		Enable: &enabled,
	}, nil)
}

// ErrCodexSIWCNotBound reports that a credential has no SIWC partition that could be used.
var ErrCodexSIWCNotBound = errors.New("credential has no usable SIWC binding; bind it first")

// commitCodexSIWC writes one partition change to the credential file and then publishes it.
// markers maps the current failure markers to the new ones; nil keeps them.
func (m *Manager) commitCodexSIWC(ctx context.Context, id string, epoch uint64, commit codex.SIWCCommit, markers func(current *codexSIWCMarkers, section map[string]any) codexSIWCMarkers) (*Auth, error) {
	auth, ok := m.GetByID(id)
	if !ok || auth == nil || auth.RegistrationEpoch != epoch {
		return nil, fmt.Errorf("SIWC commit: %w", codex.ErrSIWCTarget)
	}
	path, errPath := m.CodexSIWCPath(auth)
	if errPath != nil {
		return nil, errPath
	}
	check := commit.Check
	commit.Check = func(disk map[string]any) error {
		// Deletes take the same lock, and a re-registration changes the epoch.
		current, exists := m.GetByID(id)
		if !exists || current == nil || current.RegistrationEpoch != epoch || codex.DifferentAccounts(current.Metadata, disk) {
			return fmt.Errorf("SIWC commit: %w", codex.ErrSIWCTarget)
		}
		if check != nil {
			return check(disk)
		}
		return nil
	}
	var published *Auth
	commit.Publish = func(updated map[string]any) error {
		var errPublish error
		published, errPublish = m.publishCodexSIWC(ctx, id, epoch, updated, markers)
		return errPublish
	}
	if errCommit := codex.CommitSIWC(path, commit); errCommit != nil {
		return nil, errCommit
	}
	m.hook.OnAuthUpdated(ctx, published.Clone())
	return published, nil
}

// publishCodexSIWC installs the SIWC keys of a credential file in the runtime entry.
func (m *Manager) publishCodexSIWC(ctx context.Context, id string, epoch uint64, disk map[string]any, markers func(*codexSIWCMarkers, map[string]any) codexSIWCMarkers) (*Auth, error) {
	return m.mutateCodexSIWC(ctx, id, epoch, func(auth *Auth) {
		for _, key := range []string{codex.SIWCKey, codex.UseSIWCKey} {
			if value, ok := disk[key]; ok {
				auth.Metadata[key] = value
			} else {
				delete(auth.Metadata, key)
			}
		}
		if markers != nil {
			auth.siwc = markers(&auth.siwc, codexSIWCSection(auth))
		}
	})
}

// mutateCodexSIWC replaces the runtime entry with a changed clone and informs the selection and
// refresh structures. Nothing is persisted here.
func (m *Manager) mutateCodexSIWC(ctx context.Context, id string, epoch uint64, mutate func(*Auth)) (*Auth, error) {
	guard, errLock := m.lockAuth(context.WithoutCancel(nonNilContext(ctx)), id)
	if errLock != nil {
		return nil, errLock
	}
	current := guard.auths[id]
	if current == nil || (epoch != 0 && current.RegistrationEpoch != epoch) {
		guard.unlock()
		return nil, fmt.Errorf("SIWC update: %w", codex.ErrSIWCTarget)
	}
	updated := current.Clone()
	if updated.Metadata == nil {
		updated.Metadata = make(map[string]any)
	}
	mutate(updated)
	updated.Generation++
	updated.UpdatedAt = time.Now()
	guard.auths[id] = updated
	pooled := guard.pool != nil
	if pooled {
		guard.pool.markDirtyLocked(id)
	}
	snapshot := updated.Clone()
	guard.unlock()
	if !pooled && m.scheduler != nil {
		m.scheduler.upsertAuth(snapshot.Clone())
	}
	m.queueRefreshReschedule(id)
	return snapshot, nil
}

// rejectCodexSIWCToken records that the upstream answered 401 to a SIWC access token.
func (m *Manager) rejectCodexSIWCToken(ctx context.Context, auth *Auth) {
	token := CodexSIWCToken(auth)
	if token == "" {
		return
	}
	if current, ok := m.GetByID(auth.ID); !ok || CodexSIWCToken(current) != token || current.siwc.rejectedAccess == token {
		return
	}
	if _, errMark := m.mutateCodexSIWC(ctx, auth.ID, auth.RegistrationEpoch, func(current *Auth) {
		if CodexSIWCToken(current) == token {
			current.siwc.rejectedAccess = token
		}
	}); errMark != nil {
		log.Debugf("mark rejected SIWC token of %s: %v", auth.ID, errMark)
	}
}

type siwcRefreshTrigger int

const (
	// siwcRefreshScheduled renews a token that is unusable or close to its expiry.
	siwcRefreshScheduled siwcRefreshTrigger = iota
	// siwcRefreshNeeded renews a token only when it cannot be used: before a request, or after
	// the upstream rejected it.
	siwcRefreshNeeded
)

func siwcRefreshDue(auth *Auth, trigger siwcRefreshTrigger, now time.Time) bool {
	if !CodexSIWCUsable(auth, now) {
		return true
	}
	if trigger == siwcRefreshNeeded {
		return false
	}
	return !siwcEarlyRefreshAt(auth).After(now)
}

// siwcEarlyRefreshAt returns when a token that still works is renewed ahead of its expiry. The
// last refresh sets a lower bound, so a short lifetime cannot cause continuous refreshes. It is
// stored with the grant and therefore also holds for a token renewed by another process.
func siwcEarlyRefreshAt(auth *Auth) time.Time {
	expiry, _ := CodexSIWCExpiry(auth)
	early := expiry.Add(-siwcRefreshLead)
	if last, ok := lookupMetadataTime(codexSIWCSection(auth), "last_refresh"); ok && last.Add(siwcMinRefreshInterval).After(early) {
		early = last.Add(siwcMinRefreshInterval)
	}
	return early
}

// refreshCodexSIWC refreshes the SIWC grant of one credential and returns the current entry. It
// sends at most one token request, and none when another caller or process already renewed it.
func (m *Manager) refreshCodexSIWC(ctx context.Context, id string, trigger siwcRefreshTrigger) (*Auth, error) {
	ctx = nonNilContext(ctx)
	value, _ := m.siwcRefreshLocks.LoadOrStore(id, &sync.Mutex{})
	mu := value.(*sync.Mutex)
	mu.Lock()
	defer mu.Unlock()

	auth, ok := m.GetByID(id)
	if !ok || !codexSIWCActive(auth) {
		return nil, newSIWCUnavailableError("SIWC is off for this credential")
	}
	if !siwcRefreshDue(auth, trigger, time.Now()) {
		return auth, nil
	}
	refresher, ok := m.executorFor(executorKeyFromAuth(auth)).(CodexSIWCRefresher)
	if !ok {
		return nil, newSIWCUnavailableError("no executor can refresh the SIWC credential")
	}
	path, errPath := m.CodexSIWCPath(auth)
	if errPath != nil {
		return nil, &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: errPath}
	}
	lockCtx, cancelLock := context.WithTimeout(ctx, time.Minute)
	release, errLock := codex.AcquireSIWCRefreshLock(lockCtx, path)
	cancelLock()
	if errLock != nil {
		return nil, &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: errLock}
	}
	defer release()

	// Another process may have rotated the token, rebound the credential or switched it off.
	auth, errSync := m.syncCodexSIWCFromFile(ctx, auth, path)
	if errSync != nil {
		return nil, &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: errSync}
	}
	if !codexSIWCActive(auth) {
		return nil, newSIWCUnavailableError("SIWC is off for this credential")
	}
	now := time.Now()
	if !siwcRefreshDue(auth, trigger, now) {
		return auth, nil
	}
	if !CodexSIWCRefreshable(auth) {
		return nil, newSIWCUnavailableError("SIWC credential needs a new binding")
	}
	if allowed := siwcRefreshAllowedAt(auth); allowed.After(now) {
		return nil, newSIWCUnavailableError("SIWC credential cannot be refreshed before %s", allowed.Format(time.RFC3339))
	}

	section := codexSIWCSection(auth)
	refreshToken := siwcString(section, "refresh_token")
	refreshed, errRefresh := refresher.RefreshCodexSIWC(ctx, auth.Clone(), refreshToken, siwcString(section, "client_id"), siwcString(section, "device_id"))
	if errRefresh != nil {
		m.markSIWCRefreshFailure(ctx, auth, refreshToken, errRefresh)
		return nil, &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: fmt.Errorf("SIWC refresh failed: %w", errRefresh)}
	}
	saved, errCommit := m.commitCodexSIWC(ctx, id, auth.RegistrationEpoch, codex.SIWCCommit{
		AccountID: codex.CredentialAccountID(auth.Metadata),
		Check: func(disk map[string]any) error {
			current, _ := disk[codex.SIWCKey].(map[string]any)
			if siwcString(current, "refresh_token") != refreshToken {
				return fmt.Errorf("SIWC commit: the stored grant changed during the refresh")
			}
			return nil
		},
		Section: func(current map[string]any) map[string]any { return codex.MergeSIWCRefresh(current, refreshed) },
	}, func(*codexSIWCMarkers, map[string]any) codexSIWCMarkers { return codexSIWCMarkers{} })
	if errCommit != nil {
		log.Errorf("SIWC refresh of %s succeeded but could not be saved; a new binding may be needed: %v", id, errCommit)
		m.markSIWCRefreshFailure(ctx, auth, refreshToken, errCommit)
		return nil, &CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: errCommit}
	}
	log.Debugf("refreshed SIWC credential of %s", id)
	return saved, nil
}

func (m *Manager) markSIWCRefreshFailure(ctx context.Context, auth *Auth, refreshToken string, cause error) {
	terminal := codex.IsTerminalSIWCError(cause)
	if terminal {
		log.Warnf("SIWC credential of %s needs a new binding: %v", auth.ID, cause)
	}
	if _, errMark := m.mutateCodexSIWC(ctx, auth.ID, auth.RegistrationEpoch, func(current *Auth) {
		if siwcString(codexSIWCSection(current), "refresh_token") != refreshToken {
			return
		}
		if terminal {
			current.siwc.rejectedRefresh = refreshToken
			return
		}
		current.siwc.backoffToken = refreshToken
		current.siwc.backoffUntil = time.Now().Add(refreshFailureBackoff)
	}); errMark != nil {
		log.Debugf("mark failed SIWC refresh of %s: %v", auth.ID, errMark)
	}
}

// syncCodexSIWCFromFile publishes the partition found in the credential file when it differs from
// the runtime entry, and returns the entry to work with.
func (m *Manager) syncCodexSIWCFromFile(ctx context.Context, auth *Auth, path string) (*Auth, error) {
	var synced *Auth
	// Commits write and publish under the same lock, so nothing can change the file between the
	// read and the publication here.
	errSync := codex.WithAuthDirLock(filepath.Dir(path), func(locked bool) error {
		if !locked {
			return fmt.Errorf("cannot lock the credential directory")
		}
		disk, errRead := readCodexCredential(path)
		if errRead != nil {
			return fmt.Errorf("read credential file: %w", errRead)
		}
		current, ok := m.GetByID(auth.ID)
		if !ok || current == nil || current.RegistrationEpoch != auth.RegistrationEpoch || !codex.SameAccount(disk, current.Metadata) {
			return fmt.Errorf("SIWC refresh: %w", codex.ErrSIWCTarget)
		}
		if sameSIWCKeys(disk, current.Metadata) {
			synced = current
			return nil
		}
		var errPublish error
		synced, errPublish = m.publishCodexSIWC(ctx, auth.ID, auth.RegistrationEpoch, disk, nil)
		return errPublish
	})
	return synced, errSync
}

// readCodexCredential decodes a credential file with the types used by in-memory metadata.
func readCodexCredential(path string) (map[string]any, error) {
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		return nil, errRead
	}
	var metadata map[string]any
	if errDecode := json.Unmarshal(raw, &metadata); errDecode != nil || metadata == nil {
		return nil, fmt.Errorf("invalid credential JSON")
	}
	return metadata, nil
}

func sameSIWCKeys(a, b map[string]any) bool {
	for _, key := range []string{codex.SIWCKey, codex.UseSIWCKey} {
		left, inLeft := a[key]
		right, inRight := b[key]
		if inLeft != inRight || !reflect.DeepEqual(left, right) {
			return false
		}
	}
	return true
}

// reconcileCodexSIWCUpdate keeps snapshots taken before a SIWC change or an account replacement
// from being installed again. The credential file is the truth: it is read only when a snapshot
// disagrees with the runtime entry about the partition or the account.
func reconcileCodexSIWCUpdate(base, existing, incoming *Auth, mode updateAuthMode) error {
	incoming.siwc = existing.siwc
	if mode == updateModeRefresh && base != nil && codex.HasSIWC(base.Metadata) && codex.CredentialReplaced(existing.Metadata, base.Metadata) {
		// The credential was replaced while the refresh ran: its tokens belong to the old account.
		return fmt.Errorf("update auth %s: the credential now holds another account", incoming.ID)
	}
	if mode == updateModeReplace && codex.CredentialAccountID(existing.Metadata) != codex.CredentialAccountID(incoming.Metadata) {
		incoming.siwc = codexSIWCMarkers{}
	}
	if !strings.EqualFold(strings.TrimSpace(incoming.Provider), "codex") ||
		(!codex.HasSIWC(existing.Metadata) && !codex.HasSIWC(incoming.Metadata)) {
		return nil
	}
	path := authAttribute(existing, AttributePath)
	if path == "" {
		path = authAttribute(incoming, AttributePath)
	}
	accountChanged := codex.DifferentAccounts(existing.Metadata, incoming.Metadata)
	if mode != updateModeReplace {
		if mode != updateModeRefresh || path == "" {
			return nil
		}
		// The refreshed tokens belong to the account the refresh started from.
		if disk, errRead := readCodexCredential(path); errRead == nil && base != nil && codex.CredentialReplaced(disk, base.Metadata) {
			return fmt.Errorf("update auth %s: the credential file now holds another account", incoming.ID)
		}
		if accountChanged {
			log.Warnf("refresh of %s returned another account; its SIWC binding is dropped", incoming.ID)
			delete(incoming.Metadata, codex.SIWCKey)
			delete(incoming.Metadata, codex.UseSIWCKey)
			incoming.siwc = codexSIWCMarkers{replacedAccount: codex.CredentialAccountID(existing.Metadata), replaceSeq: codexAccountReplaceSeq.Add(1)}
		}
		return nil
	}
	if !accountChanged && sameSIWCKeys(existing.Metadata, incoming.Metadata) {
		return nil
	}
	if path == "" {
		return nil
	}
	disk, errRead := readCodexCredential(path)
	if errRead != nil {
		// No file to compare with: keep the partition the runtime already has.
		codex.PreserveSIWC(existing.Metadata, incoming.Metadata)
		return nil
	}
	if codex.CredentialReplaced(disk, incoming.Metadata) {
		return fmt.Errorf("update auth %s: the credential file now holds another account", incoming.ID)
	}
	codex.PreserveSIWC(disk, incoming.Metadata)
	return nil
}

// tryRefreshSIWCAfterUnauthorized is the SIWC side of tryRefreshAfterUnauthorized: it renews only
// the rejected partition, so the request can be retried once on the same credential.
func (m *Manager) tryRefreshSIWCAfterUnauthorized(ctx context.Context, auth *Auth, partitionErr *CodexSIWCPartitionError, alreadyTried bool) (*Auth, bool) {
	if partitionErr.Status != http.StatusUnauthorized {
		return auth, false
	}
	m.rejectCodexSIWCToken(ctx, auth)
	if alreadyTried || CheckCodexRetryAdmission(ctx) != nil {
		return auth, false
	}
	refreshed, errRefresh := m.refreshCodexSIWC(ctx, auth.ID, siwcRefreshNeeded)
	if errRefresh != nil {
		log.Debugf("SIWC refresh before fallback failed for %s: %v", auth.ID, errRefresh)
		return auth, false
	}
	if !codexSIWCActive(refreshed) {
		// Switched off during the refresh: a retry would silently use the outer token.
		return auth, false
	}
	return refreshed, CheckCodexRetryAdmission(ctx) == nil
}

// prepareCodexSIWC renews an unusable SIWC token before a request is sent with it.
func (m *Manager) prepareCodexSIWC(ctx context.Context, auth *Auth, opts cliproxyexecutor.Options, models []string) (*Auth, error) {
	if !UseCodexSIWCForRequest(ctx, auth, opts, models...) || CodexSIWCUsable(auth, time.Now()) {
		return auth, nil
	}
	refreshed, errRefresh := m.refreshCodexSIWC(ctx, auth.ID, siwcRefreshNeeded)
	if errRefresh != nil {
		return auth, errRefresh
	}
	if !codexSIWCActive(refreshed) {
		// This request was selected for SIWC and must not fall back to the outer token.
		return auth, newSIWCUnavailableError("SIWC was switched off for this credential")
	}
	return refreshed, nil
}

// nextCodexSIWCCheckAt returns when the background loop has to look at the partition again.
func nextCodexSIWCCheckAt(now time.Time, auth *Auth) (time.Time, bool) {
	if !codexSIWCActive(auth) || !CodexSIWCRefreshable(auth) {
		return time.Time{}, false
	}
	next := now
	if CodexSIWCUsable(auth, now) {
		next = siwcEarlyRefreshAt(auth)
	}
	if allowed := siwcRefreshAllowedAt(auth); allowed.After(next) {
		next = allowed
	}
	if auth.siwc.notBefore.After(next) {
		next = auth.siwc.notBefore
	}
	if next.Before(now) {
		next = now
	}
	return next, true
}

// refreshScheduledSIWC runs one background refresh. Failures that set no marker of their own,
// such as a busy lock, delay the next check so the loop cannot spin.
func (m *Manager) refreshScheduledSIWC(ctx context.Context, id string) {
	if _, errRefresh := m.refreshCodexSIWC(ctx, id, siwcRefreshScheduled); errRefresh != nil {
		log.Debugf("scheduled SIWC refresh of %s: %v", id, errRefresh)
		_, _ = m.mutateCodexSIWC(ctx, id, 0, func(current *Auth) {
			current.siwc.notBefore = time.Now().Add(siwcFailedCheckDelay)
		})
	}
}
