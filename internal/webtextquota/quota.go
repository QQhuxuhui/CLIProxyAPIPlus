package webtextquota

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// ticket is one reserved message slot; Commit or Release takes effect once.
type ticket struct {
	s        *Service
	key      string
	reserved bool
	done     atomic.Bool
}

// Commit counts the accepted message (D17) and records it in the sent bucket
// even when local counting is off (D26).
func (t *ticket) Commit(now time.Time) {
	if t == nil || !t.done.CompareAndSwap(false, true) {
		return
	}
	t.s.commit(t.key, t.reserved, now)
}

// Release frees the reservation of a message that was not accepted.
func (t *ticket) Release() {
	if t == nil || !t.done.CompareAndSwap(false, true) || !t.reserved {
		return
	}
	s := t.s
	s.mu.Lock()
	if account := s.accounts[t.key]; account != nil && account.Reserved > 0 {
		account.Reserved--
	}
	s.mu.Unlock()
}

// Reserve takes one message slot of the account of auth (D19). With local
// counting off it always succeeds without a window (D34).
func (s *Service) Reserve(auth *coreauth.Auth, now time.Time) (webtext.Ticket, error) {
	key := coreauth.CodexWebTextAccountKey(auth)
	if key == "" {
		return &ticket{s: s}, nil
	}
	limit := s.effectiveCap()
	if limit <= 0 {
		return &ticket{s: s, key: key}, nil
	}
	s.mu.Lock()
	account := s.accountLocked(key)
	if account.expireWindow(now) {
		s.dirty = true
	}
	if !account.WindowStart.IsZero() && account.Count >= limit {
		// The budget may have been lowered by a reload (D25). While an init
		// clear is pending the window may be stale; applyInit re-checks.
		until := account.windowEnd()
		pending := s.clearPending[key] > 0
		s.mu.Unlock()
		if !pending {
			s.applyLocal(s.currentManager(), key, until, now)
		}
		return nil, webtext.ErrReservationFull
	}
	if account.Count+account.Reserved >= limit {
		s.mu.Unlock()
		return nil, webtext.ErrReservationFull
	}
	account.Reserved++
	s.mu.Unlock()
	return &ticket{s: s, key: key, reserved: true}, nil
}

func (s *Service) commit(key string, reserved bool, now time.Time) {
	limit := s.effectiveCap()
	var capUntil time.Time
	s.mu.Lock()
	s.history.add(now, 1, 0)
	if key != "" {
		account := s.accountLocked(key)
		if reserved && account.Reserved > 0 {
			account.Reserved--
		}
		if limit > 0 {
			account.expireWindow(now)
			account.addCommit(now, limit)
			// While an init clear is pending the window may be the stale one
			// the clear is about to drop; applyInit re-checks afterwards.
			if account.Count >= limit && s.clearPending[key] == 0 {
				capUntil = account.windowEnd()
			}
		}
		s.dirty = true
	}
	s.mu.Unlock()
	if !capUntil.IsZero() {
		s.applyLocal(s.currentManager(), key, capUntil, now)
	}
	s.persistIfStopped(key)
}

// EstimateRecover returns the end of the account's window when known and in
// the future, otherwise now+60m.
func (s *Service) EstimateRecover(accountKey string, now time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if account := s.accounts[accountKey]; account != nil {
		if end := account.windowEnd(); end.After(now) {
			return end
		}
	}
	return now.Add(window)
}

// OnHourlyCap is the single counting entry of a real upstream hourly cap 429
// (D20, D30): it counts it, applies the cap with Source 429 and starts the
// per-account init correction (D31).
func (s *Service) OnHourlyCap(accountKey string, now time.Time) time.Time {
	until := s.EstimateRecover(accountKey, now)
	if accountKey == "" {
		return until
	}
	s.mu.Lock()
	account := s.accountLocked(accountKey)
	account.Count429++
	account.Last429At = now.UTC()
	s.history.add(now, 0, 1)
	s.dirty = true
	s.mu.Unlock()
	manager := s.currentManager()
	if manager == nil {
		s.persistIfStopped(accountKey)
		return until
	}
	applied, _ := manager.ApplyCodexWebTextCap(context.Background(), accountKey, coreauth.WebTextCapUpdate{Until: until, Source: coreauth.WebTextCapSource429})
	s.requestCorrection(accountKey)
	s.persistIfStopped(accountKey)
	if applied.Until.After(until) {
		return applied.Until
	}
	return until
}

// OnStreamLimit is the single counting entry of an in-stream usage limit
// (spec §4.1): it counts it apart from the 429s, applies the cap with Source
// stream_limit (which also sets the stream hold, so an empty init cannot lift
// it) and starts the init correction. The estimate is the end of the current
// window when known and in the future, otherwise now+60m.
func (s *Service) OnStreamLimit(accountKey string, now time.Time) time.Time {
	until := s.EstimateRecover(accountKey, now)
	if accountKey == "" {
		return until
	}
	s.mu.Lock()
	account := s.accountLocked(accountKey)
	account.CountStreamLimit++
	account.LastStreamLimitAt = now.UTC()
	s.history.addStreamLimit(now)
	s.dirty = true
	s.mu.Unlock()
	manager := s.currentManager()
	if manager == nil {
		s.persistIfStopped(accountKey)
		return until
	}
	applied, _ := manager.ApplyCodexWebTextCap(context.Background(), accountKey, coreauth.WebTextCapUpdate{Until: until, Source: coreauth.WebTextCapSourceStreamLimit})
	s.requestCorrection(accountKey)
	s.persistIfStopped(accountKey)
	if effective := applied.EffectiveUntil(); effective.After(until) {
		return effective
	}
	return until
}

// requestCorrection merges init corrections per account: one in flight, a
// later request only raises the pending version, and a finished correction
// is followed by one more for the latest version when it changed (D31).
func (s *Service) requestCorrection(key string) {
	if s.probe == nil {
		return
	}
	version := coreauth.WebTextCapVersion(key)
	s.mu.Lock()
	c := s.corrections[key]
	if c == nil {
		c = &correction{}
		s.corrections[key] = c
	}
	if version > c.pending {
		c.pending = version
	}
	if c.running {
		s.mu.Unlock()
		return
	}
	if !s.track() {
		s.mu.Unlock()
		return
	}
	c.running = true
	s.mu.Unlock()
	go s.runCorrection(key, c)
}

func (s *Service) runCorrection(key string, c *correction) {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		version := c.pending
		s.mu.Unlock()
		s.correctOnce(key, version)
		s.mu.Lock()
		c.done = version
		if c.pending != version && !s.isClosing() {
			s.mu.Unlock()
			continue
		}
		c.running = false
		delete(s.corrections, key)
		s.mu.Unlock()
		return
	}
}

// correctOnce probes init with a current credential of the account and
// applies the result under the version taken when the correction was asked.
func (s *Service) correctOnce(key string, version uint64) {
	manager := s.currentManager()
	if manager == nil {
		return
	}
	credID := s.correctionCredential(manager, key)
	if credID == "" {
		log.Debug("web text quota: no usable credential for init correction")
		return
	}
	ctx, cancel := context.WithTimeout(s.probeCtx, probeTimeout)
	result, errProbe := s.probe(ctx, credID)
	cancel()
	now := s.now()
	if result.AccountKey != "" && result.AccountKey != key {
		log.Debug("web text quota: init correction credential moved to another account, result dropped")
		return
	}
	s.recordImageGen(key, result.Info, errProbe, now)
	if errProbe != nil {
		log.WithError(errProbe).Debug("web text quota: init correction failed, keeping the cap")
		return
	}
	s.applyInit(manager, key, result.Info, version, now)
}

// correctionCredential picks a current credential whose account key matches.
func (s *Service) correctionCredential(manager Manager, key string) string {
	denied := s.deniedCredentials()
	fallback := ""
	for _, cred := range manager.CodexWebTextCredentials() {
		if cred.AccountKey != key || cred.Disabled || cred.Invalid || cred.TokenExpired {
			continue
		}
		if _, isDenied := denied[cred.ID+"|"+cred.Fingerprint]; isDenied {
			if fallback == "" {
				fallback = cred.ID
			}
			continue
		}
		return cred.ID
	}
	return fallback
}

func (s *Service) deniedCredentials() map[string]struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]struct{}{}
	for id, cred := range s.creds {
		if cred.ScanDenied {
			out[id+"|"+cred.Fingerprint] = struct{}{}
		}
	}
	return out
}

// applyInit applies a version-checked init result: a valid block sets the cap
// and aligns the window; an explicit empty block list clears both (D28). now
// is when the probe returned: the clear only drops commits older than that,
// so a message committed after the cap was lifted (even before this function
// resets the window) is kept, and the consistent state is written at once.
func (s *Service) applyInit(manager Manager, key string, info webimage.InitInfo, version uint64, now time.Time) {
	update := coreauth.WebTextCapUpdate{Source: coreauth.WebTextCapSourceInit, CheckVersion: true, ExpectVersion: version}
	if info.SendBlocked {
		if info.SendResetsAfter.IsZero() {
			return
		}
		update.Until = info.SendResetsAfter
	}
	if info.SendBlocked {
		if _, accepted := manager.ApplyCodexWebTextCap(context.Background(), key, update); accepted {
			s.alignWindow(key, info.SendResetsAfter, now)
		}
		return
	}
	// A clear lifts the cap before the stale window is reset. Mark it pending
	// so a commit landing in between counts but does not cap the account from
	// the old window; the D25 check runs once the window is consistent.
	s.mu.Lock()
	s.clearPending[key]++
	s.mu.Unlock()
	_, accepted := manager.ApplyCodexWebTextCap(context.Background(), key, update)
	limit := s.effectiveCap()
	var capUntil time.Time
	s.mu.Lock()
	account := s.accounts[key]
	if accepted && account != nil {
		account.clearWindowBefore(now)
		s.dirty = true
	}
	if s.clearPending[key]--; s.clearPending[key] <= 0 {
		delete(s.clearPending, key)
	}
	if account != nil && limit > 0 && !account.WindowStart.IsZero() && account.Count >= limit {
		capUntil = account.windowEnd()
	}
	s.mu.Unlock()
	if accepted && account != nil {
		s.saveAccounts()
	}
	if !capUntil.IsZero() {
		s.applyLocal(manager, key, capUntil, s.now())
	}
}

// alignWindow makes the upstream window authoritative: it started an hour
// before resets_after and is full (messages sent elsewhere count too).
func (s *Service) alignWindow(key string, resetsAfter, now time.Time) {
	if !resetsAfter.After(now) {
		return
	}
	limit := s.effectiveCap()
	s.mu.Lock()
	account := s.accountLocked(key)
	account.WindowStart = resetsAfter.Add(-window).UTC()
	// Count gets a synthetic floor (see Account); commits before the aligned
	// window start are no longer part of it.
	kept := account.Commits[:0]
	for _, at := range account.Commits {
		if !at.Before(account.WindowStart) {
			kept = append(kept, at)
		}
	}
	account.Commits = kept
	account.Count = max(account.Count, limit, len(kept))
	s.dirty = true
	s.mu.Unlock()
}

// recordImageGen stores the image_gen remaining reported by an init probe,
// also from a partial response.
func (s *Service) recordImageGen(key string, info webimage.InitInfo, errProbe error, now time.Time) {
	if key == "" || info.ImageGenRemaining == nil {
		return
	}
	if errProbe != nil && !errors.Is(errProbe, webimage.ErrInitPartial) {
		return
	}
	remaining := *info.ImageGenRemaining
	s.mu.Lock()
	account := s.accountLocked(key)
	account.ImageGenRemaining = &remaining
	account.ImageGenResetAfter = info.ImageGenResetAfter.UTC()
	account.ImageGenAt = now.UTC()
	s.dirty = true
	s.mu.Unlock()
}
