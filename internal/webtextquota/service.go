// Package webtextquota tracks the hourly message quota of codex web-text
// accounts: per-account fixed-window counting with reservations, the cooldown
// persistence of the auth package cap table, init corrections after a real
// upstream 429, optional init scans, per-minute history and the pool summary.
package webtextquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

const (
	// DirName holds service state inside the auth dir. Its files deliberately do
	// not end in .json, so credential loaders never read them.
	DirName = ".web-text-quota"

	settingsFile = "settings.conf"
	accountsFile = "accounts.dat"
	historyFile  = "history.jsonl"

	tickInterval = time.Minute
	// window is the fixed upstream message window (D17).
	window = time.Hour
	// deniedRecheck is how long a credential refused by a scan (401) waits
	// before it is probed again.
	deniedRecheck = 6 * time.Hour
	// probeTimeout bounds one read-only init probe (scan or correction).
	probeTimeout = 30 * time.Second
	// capPruneAge is how long a cleared or expired cap entry stays in the
	// auth package table.
	capPruneAge = 2 * time.Hour
	// staleCredentialAge drops scan metadata of credentials gone that long.
	staleCredentialAge = 24 * time.Hour
)

// ErrScanBusy reports that a scan is already running.
var ErrScanBusy = errors.New("scan already running")

// errClosed reports work requested after Shutdown.
var errClosed = errors.New("web text quota service is shut down")

// Settings are runtime options kept outside config.yaml so a change never
// triggers a configuration reload (D9).
type Settings struct {
	ScanEnabled         bool `json:"scan_enabled"`
	ScanConcurrency     int  `json:"scan_concurrency"`
	ScanIntervalMinutes int  `json:"scan_interval_minutes"`
}

// DefaultSettings returns the initial options; scanning starts disabled.
func DefaultSettings() Settings {
	return Settings{ScanConcurrency: 3, ScanIntervalMinutes: 30}
}

// Validate rejects values outside the supported ranges.
func (s Settings) Validate() error {
	switch {
	case s.ScanConcurrency < 1 || s.ScanConcurrency > 20:
		return errors.New("scan_concurrency must be between 1 and 20")
	case s.ScanIntervalMinutes < 5 || s.ScanIntervalMinutes > 1440:
		return errors.New("scan_interval_minutes must be between 5 and 1440")
	}
	return nil
}

// Manager supplies live auth state and the cap table. Implemented by
// *coreauth.Manager.
type Manager interface {
	ApplyCodexWebTextCap(ctx context.Context, key string, u coreauth.WebTextCapUpdate) (coreauth.WebTextCap, bool)
	RestoreCodexWebTextCaps(map[string]coreauth.WebTextCap)
	CodexWebTextCaps() map[string]coreauth.WebTextCap
	CodexWebTextCredentials() []coreauth.CodexWebTextCredential
	WebTextLineActive() bool
	PruneCodexWebTextCaps(cutoff time.Time) int
}

// ProbeResult is the outcome of one init probe. AccountKey and Fingerprint
// describe the credential material actually used.
type ProbeResult struct {
	Info        webimage.InitInfo
	AccountKey  string
	Fingerprint string
	Status      int
}

// ProbeFunc runs the read-only conversation init call for one credential.
type ProbeFunc func(ctx context.Context, authID string) (ProbeResult, error)

// Account is the quota record of one upstream account (D22). It is kept
// independently of credential membership until its cap and window expire.
//
// Count is the number of messages in the window starting at WindowStart.
// Commits lists the times of the local commits inside that window (at most
// the hourly budget, newest kept). Count may exceed len(Commits): the excess
// is a synthetic floor set when the window was aligned to a blocked upstream
// window (messages sent elsewhere count too) or loaded from a file written
// before Commits existed. An init clear drops that floor together with the
// commits older than the init response (see clearWindowBefore).
type Account struct {
	Key         string      `json:"key"`
	WindowStart time.Time   `json:"window_start,omitzero"`
	Count       int         `json:"count,omitempty"`
	Commits     []time.Time `json:"commits,omitempty"`
	Count429    int         `json:"count_429,omitempty"`
	Last429At   time.Time   `json:"last_429_at,omitzero"`
	// CountStreamLimit and LastStreamLimitAt track in-stream usage limits;
	// they are not part of Count429.
	CountStreamLimit   int       `json:"count_stream_limit,omitempty"`
	LastStreamLimitAt  time.Time `json:"last_stream_limit_at,omitzero"`
	ImageGenRemaining  *int      `json:"image_gen_remaining,omitempty"`
	ImageGenResetAfter time.Time `json:"image_gen_reset_after,omitzero"`
	ImageGenAt         time.Time `json:"image_gen_at,omitzero"`
	Cap                *CapState `json:"cap,omitempty"`

	// Reserved counts in-flight reservations; never persisted.
	Reserved int `json:"-"`
}

// CapState is the persisted copy of an auth package cap entry.
type CapState struct {
	Until time.Time `json:"until,omitzero"`
	// StreamHoldUntil is the in-stream usage limit protection period.
	StreamHoldUntil time.Time `json:"stream_hold_until,omitzero"`
	Source          string    `json:"source,omitempty"`
	At              time.Time `json:"at,omitzero"`
}

// capStateOf is the persisted copy of an auth package cap entry.
func capStateOf(c coreauth.WebTextCap) CapState {
	return CapState{Until: c.Until, StreamHoldUntil: c.StreamHoldUntil, Source: c.Source, At: c.At}
}

// effectiveUntil is max(Until, StreamHoldUntil).
func (c *CapState) effectiveUntil() time.Time {
	if c == nil {
		return time.Time{}
	}
	return c.cap().EffectiveUntil()
}

func (c *CapState) cap() coreauth.WebTextCap {
	return coreauth.WebTextCap{Until: c.Until, StreamHoldUntil: c.StreamHoldUntil, Source: c.Source, At: c.At}
}

// windowEnd returns the end of the account's current window, zero when none.
func (a *Account) windowEnd() time.Time {
	if a.WindowStart.IsZero() {
		return time.Time{}
	}
	return a.WindowStart.Add(window)
}

// expireWindow drops a window whose hour has passed (D17).
func (a *Account) expireWindow(now time.Time) bool {
	if a.WindowStart.IsZero() || now.Before(a.windowEnd()) {
		return false
	}
	a.WindowStart = time.Time{}
	a.Count = 0
	a.Commits = nil
	return true
}

// addCommit records one local commit at now in the window, keeping at most
// limit commit times.
func (a *Account) addCommit(now time.Time, limit int) {
	if a.WindowStart.IsZero() {
		a.WindowStart = now.UTC()
		a.Count = 0
		a.Commits = nil
	}
	a.Count++
	a.Commits = append(a.Commits, now.UTC())
	if extra := len(a.Commits) - limit; extra > 0 {
		a.Commits = append([]time.Time(nil), a.Commits[extra:]...)
	}
}

// clearWindowBefore applies an init "not blocked" answer taken at cutoff: it
// drops the commits older than cutoff and the synthetic floor, then rebuilds
// WindowStart and Count from the remaining commits.
func (a *Account) clearWindowBefore(cutoff time.Time) {
	kept := a.Commits[:0]
	for _, at := range a.Commits {
		if !at.Before(cutoff) {
			kept = append(kept, at)
		}
	}
	a.Commits = kept
	a.Count = len(kept)
	a.WindowStart = time.Time{}
	if len(kept) == 0 {
		a.Commits = nil
		return
	}
	a.WindowStart = kept[0]
	for _, at := range kept[1:] {
		if at.Before(a.WindowStart) {
			a.WindowStart = at
		}
	}
}

// Credential is the service's view of one codex credential: live state
// rebuilt every tick plus merged scan metadata.
type Credential struct {
	ID           string    `json:"id"`
	Name         string    `json:"name,omitempty"`
	AccountKey   string    `json:"account_key,omitempty"`
	Fingerprint  string    `json:"fingerprint,omitempty"`
	ScanAt       time.Time `json:"scan_at,omitzero"`
	ScanDenied   bool      `json:"scan_denied,omitempty"`
	ScanDeniedAt time.Time `json:"scan_denied_at,omitzero"`
	// GoneAt is when the credential disappeared from the manager.
	GoneAt time.Time `json:"gone_at,omitzero"`

	live    coreauth.CodexWebTextCredential
	present bool
}

type persistedState struct {
	Accounts    []*Account    `json:"accounts"`
	Credentials []*Credential `json:"credentials,omitempty"`
}

type scanState struct {
	running    bool
	startedAt  time.Time
	finishedAt time.Time
	queued     int
	succeeded  int
	failed     int
	lastError  string
}

type correction struct {
	running bool
	pending uint64
	done    uint64
}

// Service implements webtext.QuotaHook and aggregates the pool view.
type Service struct {
	dir     string
	manager func() Manager
	probe   ProbeFunc
	cap     func() int
	now     func() time.Time

	// ioMu serializes file writes; it is always taken before mu.
	ioMu sync.Mutex

	mu          sync.Mutex
	settings    Settings
	accounts    map[string]*Account
	creds       map[string]*Credential
	history     *history
	dirty       bool
	scan        scanState
	corrections map[string]*correction
	// clearPending counts init clears in progress per account (see applyInit).
	clearPending map[string]int
	restored     bool
	// stopped is set by Shutdown before its final flush. Afterwards late
	// commits of tickets issued earlier write their state synchronously.
	stopped bool

	scanBusy atomic.Bool
	wake     chan struct{}

	// lifeMu guards closing and every wg.Add, so Shutdown never races an Add.
	lifeMu      sync.Mutex
	closing     bool
	stopCh      chan struct{}
	loopDone    chan struct{}
	wg          sync.WaitGroup
	probeCtx    context.Context
	probeCancel context.CancelFunc
}

var _ webtext.QuotaHook = (*Service)(nil)

// New loads persisted state from dir and tolerates missing or damaged files.
func New(dir string, manager func() Manager, probe ProbeFunc, capFn func() int) *Service {
	if capFn == nil {
		capFn = func() int { return 0 }
	}
	probeCtx, probeCancel := context.WithCancel(context.Background())
	s := &Service{
		dir:          dir,
		manager:      manager,
		probe:        probe,
		cap:          capFn,
		now:          time.Now,
		settings:     DefaultSettings(),
		accounts:     map[string]*Account{},
		creds:        map[string]*Credential{},
		history:      newHistory(),
		corrections:  map[string]*correction{},
		clearPending: map[string]int{},
		wake:         make(chan struct{}, 1),
		stopCh:       make(chan struct{}),
		probeCtx:     probeCtx,
		probeCancel:  probeCancel,
	}
	if errMkdir := os.MkdirAll(dir, 0o700); errMkdir != nil {
		log.WithError(errMkdir).Warn("web text quota: create state directory failed")
	}
	s.load()
	return s
}

func (s *Service) load() {
	if data, errRead := os.ReadFile(filepath.Join(s.dir, settingsFile)); errRead == nil {
		loaded := DefaultSettings()
		if errParse := json.Unmarshal(data, &loaded); errParse == nil && loaded.Validate() == nil {
			s.settings = loaded
		} else {
			log.Warn("web text quota: ignoring invalid settings file")
		}
	}
	if data, errRead := os.ReadFile(filepath.Join(s.dir, accountsFile)); errRead == nil {
		var state persistedState
		if errParse := json.Unmarshal(data, &state); errParse != nil {
			log.WithError(errParse).Warn("web text quota: ignoring damaged account data")
		} else {
			for _, account := range state.Accounts {
				if account == nil || account.Key == "" {
					continue
				}
				account.Reserved = 0
				s.accounts[account.Key] = account
			}
			for _, cred := range state.Credentials {
				if cred == nil || cred.ID == "" {
					continue
				}
				s.creds[cred.ID] = cred
			}
		}
	}
	loaded, errHistory := loadHistory(filepath.Join(s.dir, historyFile), s.now())
	if errHistory != nil {
		log.WithError(errHistory).Warn("web text quota: history partially loaded")
	}
	s.history = loaded
	s.history.lastCompact = s.now()
}

func (s *Service) currentManager() Manager {
	if s.manager == nil {
		return nil
	}
	return s.manager()
}

// effectiveCap returns the configured hourly budget; 0 disables local counting.
func (s *Service) effectiveCap() int {
	return max(0, s.cap())
}

// Start restores persisted caps, registers the quota hook and cap observer and
// ticks every minute until ctx ends or Shutdown is called.
func (s *Service) Start(ctx context.Context) {
	s.activate()
	s.lifeMu.Lock()
	if s.closing {
		s.lifeMu.Unlock()
		return
	}
	done := make(chan struct{})
	s.loopDone = done
	s.lifeMu.Unlock()
	go func() {
		defer close(done)
		ticker := time.NewTicker(tickInterval)
		defer ticker.Stop()
		s.tick()
		for {
			select {
			case <-ctx.Done():
				s.flush()
				return
			case <-s.stopCh:
				return
			case <-ticker.C:
				s.tick()
			case <-s.wake:
				if s.Settings().ScanEnabled {
					_, _ = s.startScan(false)
				}
			}
		}
	}()
}

// activate restores caps and registers the hook and observer.
func (s *Service) activate() {
	s.restore()
	coreauth.SetWebTextCapObserver(s.onCapChanged)
	webtext.SetQuotaHook(s)
}

// restore loads persisted future caps into the auth package without events
// (D29). It runs once, as soon as a manager is available.
func (s *Service) restore() {
	manager := s.currentManager()
	if manager == nil {
		return
	}
	now := s.now()
	s.mu.Lock()
	if s.restored {
		s.mu.Unlock()
		return
	}
	s.restored = true
	caps := map[string]coreauth.WebTextCap{}
	for key, account := range s.accounts {
		if account.Cap != nil && account.Cap.effectiveUntil().After(now) {
			caps[key] = account.Cap.cap()
		}
	}
	s.mu.Unlock()
	if len(caps) > 0 {
		manager.RestoreCodexWebTextCaps(caps)
	}
}

// Shutdown stops ticks and new scans, waits for in-flight scans and init
// corrections, then writes account data and history synchronously (D36).
func (s *Service) Shutdown(ctx context.Context) error {
	s.lifeMu.Lock()
	if s.closing {
		s.lifeMu.Unlock()
		return nil
	}
	s.closing = true
	close(s.stopCh)
	loopDone := s.loopDone
	s.lifeMu.Unlock()

	var errWait error
	if loopDone != nil {
		select {
		case <-loopDone:
		case <-ctx.Done():
			errWait = ctx.Err()
		}
	}
	idle := make(chan struct{})
	go func() {
		s.wg.Wait()
		close(idle)
	}()
	select {
	case <-idle:
	case <-ctx.Done():
		errWait = ctx.Err()
		// Out of time: abort the probes; their results are dropped.
		s.probeCancel()
	}
	webtext.SetQuotaHook(nil)
	coreauth.SetWebTextCapObserver(nil)
	// Enter stopped mode before the final flush: a commit that updated memory
	// earlier is part of the flush, a later one persists itself.
	s.mu.Lock()
	s.stopped = true
	s.mu.Unlock()
	s.flush()
	s.probeCancel()
	return errWait
}

// persistIfStopped writes the state of a change made after Shutdown, when no
// tick or observer will do it anymore (best effort; failures are logged by
// the writers). It mirrors the current cap of key first because the cap
// observer is no longer registered.
func (s *Service) persistIfStopped(key string) {
	s.mu.Lock()
	stopped := s.stopped
	s.mu.Unlock()
	if !stopped {
		return
	}
	if key != "" {
		if c, ok := coreauth.WebTextCapFor(key); ok {
			next := capStateOf(c)
			s.mu.Lock()
			if account := s.accounts[key]; account != nil && (account.Cap == nil || *account.Cap != next) {
				account.Cap = &next
				s.dirty = true
			}
			s.mu.Unlock()
		}
	}
	s.flush()
}

func (s *Service) isClosing() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	return s.closing
}

// track registers one background task unless the service is shutting down.
func (s *Service) track() bool {
	s.lifeMu.Lock()
	defer s.lifeMu.Unlock()
	if s.closing {
		return false
	}
	s.wg.Add(1)
	return true
}

// ConfigChanged re-checks accounts against the current hourly budget (D25).
func (s *Service) ConfigChanged() {
	s.enforceCaps(s.now())
}

// enforceCaps applies a local cap to every account whose committed count in
// a valid window reached the current budget (D25, D34).
func (s *Service) enforceCaps(now time.Time) {
	limit := s.effectiveCap()
	if limit <= 0 {
		return
	}
	manager := s.currentManager()
	if manager == nil {
		return
	}
	type due struct {
		key   string
		until time.Time
	}
	var pending []due
	s.mu.Lock()
	for key, account := range s.accounts {
		account.expireWindow(now)
		if !account.WindowStart.IsZero() && account.Count >= limit && s.clearPending[key] == 0 {
			pending = append(pending, due{key: key, until: account.windowEnd()})
		}
	}
	s.mu.Unlock()
	for _, item := range pending {
		s.applyLocal(manager, item.key, item.until, now)
	}
}

// applyLocal applies a local cap unless an equal or later cap is in place.
// Callers must not hold s.mu.
func (s *Service) applyLocal(manager Manager, key string, until, now time.Time) {
	if manager == nil || !until.After(now) {
		return
	}
	if current, ok := coreauth.WebTextCapFor(key); ok && !current.EffectiveUntil().Before(until) {
		return
	}
	manager.ApplyCodexWebTextCap(context.Background(), key, coreauth.WebTextCapUpdate{Until: until, Source: coreauth.WebTextCapSourceLocal})
}

// onCapChanged is the auth package observer: it records the cap and persists
// account data immediately.
func (s *Service) onCapChanged(key string, c coreauth.WebTextCap) {
	s.mu.Lock()
	account := s.accountLocked(key)
	next := capStateOf(c)
	account.Cap = &next
	s.dirty = true
	s.mu.Unlock()
	s.saveAccounts()
}

func (s *Service) accountLocked(key string) *Account {
	account := s.accounts[key]
	if account == nil {
		account = &Account{Key: key}
		s.accounts[key] = account
	}
	return account
}

// tick rebuilds membership, enforces caps, prunes, flushes, and starts a
// scheduled scan when enabled.
func (s *Service) tick() {
	manager := s.currentManager()
	if manager == nil {
		return
	}
	s.restore()
	now := s.now()
	creds := manager.CodexWebTextCredentials()
	caps := manager.CodexWebTextCaps()
	s.mu.Lock()
	s.syncCredentialsLocked(creds, now)
	s.syncCapsLocked(caps, now)
	s.pruneLocked(caps, now)
	s.mu.Unlock()
	s.enforceCaps(now)
	manager.PruneCodexWebTextCaps(now.Add(-capPruneAge))
	s.flush()
	if s.Settings().ScanEnabled {
		_, _ = s.startScan(false)
	}
}

// syncCredentialsLocked merges live credentials with stored scan metadata by
// credential ID. A changed access token clears ScanDenied (D33).
func (s *Service) syncCredentialsLocked(live []coreauth.CodexWebTextCredential, now time.Time) {
	seen := make(map[string]struct{}, len(live))
	for _, item := range live {
		seen[item.ID] = struct{}{}
		cred := s.creds[item.ID]
		if cred == nil {
			cred = &Credential{ID: item.ID, Fingerprint: item.Fingerprint}
			s.creds[item.ID] = cred
			s.dirty = true
		}
		if cred.Fingerprint != item.Fingerprint {
			cred.Fingerprint = item.Fingerprint
			if cred.ScanDenied {
				cred.ScanDenied = false
				cred.ScanDeniedAt = time.Time{}
			}
			s.dirty = true
		}
		if cred.Name != item.Name || cred.AccountKey != item.AccountKey || !cred.GoneAt.IsZero() {
			s.dirty = true
		}
		cred.Name = item.Name
		cred.AccountKey = item.AccountKey
		cred.GoneAt = time.Time{}
		cred.live = item
		cred.present = true
	}
	for id, cred := range s.creds {
		if _, ok := seen[id]; ok {
			continue
		}
		if cred.present || cred.GoneAt.IsZero() {
			cred.GoneAt = now
			s.dirty = true
		}
		cred.present = false
		cred.live = coreauth.CodexWebTextCredential{}
		if now.Sub(cred.GoneAt) >= staleCredentialAge {
			delete(s.creds, id)
			s.dirty = true
		}
	}
}

// syncCapsLocked mirrors the authoritative cap table into account records so
// active caps are persisted even when they were set without an observer.
func (s *Service) syncCapsLocked(caps map[string]coreauth.WebTextCap, now time.Time) {
	for key, c := range caps {
		account := s.accounts[key]
		if account == nil {
			if !c.EffectiveUntil().After(now) {
				continue
			}
			account = s.accountLocked(key)
		}
		next := capStateOf(c)
		if account.Cap == nil || *account.Cap != next {
			account.Cap = &next
			s.dirty = true
		}
	}
}

// pruneLocked expires windows and drops account records that have no present
// credential, no reservation, no valid window and no future cap (D22).
func (s *Service) pruneLocked(caps map[string]coreauth.WebTextCap, now time.Time) {
	present := map[string]struct{}{}
	for _, cred := range s.creds {
		if cred.present {
			present[cred.AccountKey] = struct{}{}
		}
	}
	for key, account := range s.accounts {
		if account.expireWindow(now) {
			s.dirty = true
		}
		if _, ok := present[key]; ok || account.Reserved > 0 || !account.WindowStart.IsZero() {
			continue
		}
		if c, ok := caps[key]; ok && c.EffectiveUntil().After(now) {
			continue
		}
		delete(s.accounts, key)
		s.dirty = true
	}
}

// flush writes dirty account data and history buckets.
func (s *Service) flush() {
	s.saveAccounts()
	s.flushHistory()
}

// saveAccounts writes accounts.dat when the data changed.
func (s *Service) saveAccounts() {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	state := persistedState{Accounts: make([]*Account, 0, len(s.accounts)), Credentials: make([]*Credential, 0, len(s.creds))}
	for _, account := range s.accounts {
		copied := *account
		if account.Cap != nil {
			capCopy := *account.Cap
			copied.Cap = &capCopy
		}
		if account.ImageGenRemaining != nil {
			remaining := *account.ImageGenRemaining
			copied.ImageGenRemaining = &remaining
		}
		state.Accounts = append(state.Accounts, &copied)
	}
	for _, cred := range s.creds {
		copied := *cred
		state.Credentials = append(state.Credentials, &copied)
	}
	s.dirty = false
	s.mu.Unlock()

	data, errMarshal := json.Marshal(state)
	if errMarshal == nil {
		errMarshal = writeFileAtomic(filepath.Join(s.dir, accountsFile), data)
	}
	if errMarshal != nil {
		log.WithError(errMarshal).Warn("web text quota: save account data failed")
		s.mu.Lock()
		s.dirty = true
		s.mu.Unlock()
	}
}

// flushHistory appends changed minute buckets and compacts once a day.
func (s *Service) flushHistory() {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()
	now := s.now()
	path := filepath.Join(s.dir, historyFile)
	s.mu.Lock()
	s.history.trim(now)
	compact := now.Sub(s.history.lastCompact) >= historyCompactAt
	var items []bucket
	if compact {
		items = s.history.all()
		s.history.lastCompact = now
	} else {
		items = s.history.takeDirty()
	}
	s.history.clearDirty()
	s.mu.Unlock()
	var errWrite error
	switch {
	case compact:
		errWrite = rewriteHistory(path, items)
	case len(items) > 0:
		errWrite = appendHistory(path, items)
	}
	if errWrite != nil {
		log.WithError(errWrite).Warn("web text quota: write history failed")
	}
}

// Settings returns the current options.
func (s *Service) Settings() Settings {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.settings
}

// UpdateSettings persists new options and applies them immediately.
func (s *Service) UpdateSettings(next Settings) error {
	if errValidate := next.Validate(); errValidate != nil {
		return errValidate
	}
	data, errMarshal := json.MarshalIndent(next, "", "  ")
	if errMarshal != nil {
		return fmt.Errorf("marshal settings: %w", errMarshal)
	}
	s.ioMu.Lock()
	errWrite := writeFileAtomic(filepath.Join(s.dir, settingsFile), data)
	s.ioMu.Unlock()
	if errWrite != nil {
		return errWrite
	}
	s.mu.Lock()
	s.settings = next
	s.mu.Unlock()
	if next.ScanEnabled {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
	return nil
}

func writeFileAtomic(path string, data []byte) error {
	temp, errCreate := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if errCreate != nil {
		return fmt.Errorf("create temp file: %w", errCreate)
	}
	name := temp.Name()
	_, errWrite := temp.Write(data)
	errClose := temp.Close()
	if errWrite != nil || errClose != nil {
		_ = os.Remove(name)
		return fmt.Errorf("write %s: %w", filepath.Base(path), errors.Join(errWrite, errClose))
	}
	if errRename := os.Rename(name, path); errRename != nil {
		_ = os.Remove(name)
		return fmt.Errorf("replace %s: %w", filepath.Base(path), errRename)
	}
	return nil
}
