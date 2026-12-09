package webtextquota

import (
	"context"
	"net/http"
	"sort"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// scanJob is one credential to probe, with the account and token material
// seen when it was queued.
type scanJob struct {
	credID      string
	accountKey  string
	fingerprint string
}

// Scan starts a manual scan that ignores the interval. It returns the number
// of queued credentials or ErrScanBusy.
func (s *Service) Scan(ctx context.Context) (int, error) {
	_ = ctx
	return s.startScan(true)
}

// startScan selects due credentials and probes them in the background.
// Manual and scheduled scans exclude each other.
func (s *Service) startScan(manual bool) (int, error) {
	if s.probe == nil {
		return 0, nil
	}
	if !s.scanBusy.CompareAndSwap(false, true) {
		return 0, ErrScanBusy
	}
	if !s.track() {
		s.scanBusy.Store(false)
		return 0, errClosed
	}
	manager := s.currentManager()
	if manager == nil {
		s.wg.Done()
		s.scanBusy.Store(false)
		return 0, nil
	}
	now := s.now()
	creds := manager.CodexWebTextCredentials()
	caps := manager.CodexWebTextCaps()
	line := manager.WebTextLineActive()
	s.mu.Lock()
	s.syncCredentialsLocked(creds, now)
	settings := s.settings
	var jobs []scanJob
	if line {
		jobs = s.scanCandidatesLocked(caps, settings, manual, now)
	}
	if len(jobs) == 0 {
		s.mu.Unlock()
		s.wg.Done()
		s.scanBusy.Store(false)
		return 0, nil
	}
	s.scan = scanState{running: true, startedAt: now, queued: len(jobs)}
	s.mu.Unlock()
	go func() {
		defer s.wg.Done()
		defer s.scanBusy.Store(false)
		s.runScan(jobs, settings.ScanConcurrency, manual)
	}()
	return len(jobs), nil
}

// scanCandidatesLocked applies the hard exclusions, the interval and the
// ScanDenied recheck, keeps one credential per account and orders accounts
// least recently scanned first (spec §4.4).
func (s *Service) scanCandidatesLocked(caps map[string]coreauth.WebTextCap, settings Settings, manual bool, now time.Time) []scanJob {
	interval := time.Duration(settings.ScanIntervalMinutes) * time.Minute
	type group struct {
		key      string
		lastScan time.Time
		creds    []*Credential
	}
	groups := map[string]*group{}
	for _, cred := range s.creds {
		if !cred.present || cred.AccountKey == "" {
			continue
		}
		item := groups[cred.AccountKey]
		if item == nil {
			item = &group{key: cred.AccountKey}
			groups[cred.AccountKey] = item
		}
		if cred.ScanAt.After(item.lastScan) {
			item.lastScan = cred.ScanAt
		}
		live := cred.live
		if live.Disabled || live.Invalid || live.TokenExpired || live.Fingerprint == "" {
			continue
		}
		if cred.ScanDenied && now.Sub(cred.ScanDeniedAt) < deniedRecheck {
			continue
		}
		item.creds = append(item.creds, cred)
	}
	picked := make([]*group, 0, len(groups))
	for key, item := range groups {
		if len(item.creds) == 0 {
			continue
		}
		if c, ok := caps[key]; ok && c.EffectiveUntil().After(now) {
			continue
		}
		if !manual && !item.lastScan.IsZero() && now.Sub(item.lastScan) < interval {
			continue
		}
		sort.Slice(item.creds, func(i, j int) bool {
			a, b := item.creds[i], item.creds[j]
			if a.ScanDenied != b.ScanDenied {
				return !a.ScanDenied
			}
			if !a.ScanAt.Equal(b.ScanAt) {
				return a.ScanAt.Before(b.ScanAt)
			}
			return a.ID < b.ID
		})
		picked = append(picked, item)
	}
	sort.Slice(picked, func(i, j int) bool {
		if !picked[i].lastScan.Equal(picked[j].lastScan) {
			return picked[i].lastScan.Before(picked[j].lastScan)
		}
		return picked[i].key < picked[j].key
	})
	jobs := make([]scanJob, 0, len(picked))
	for _, item := range picked {
		cred := item.creds[0]
		jobs = append(jobs, scanJob{credID: cred.ID, accountKey: item.key, fingerprint: cred.Fingerprint})
	}
	return jobs
}

func (s *Service) runScan(jobs []scanJob, concurrency int, manual bool) {
	concurrency = max(1, concurrency)
	feed := make(chan scanJob)
	var workers sync.WaitGroup
	for range concurrency {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for job := range feed {
				s.scanOne(job)
			}
		}()
	}
loop:
	for _, job := range jobs {
		if s.isClosing() {
			break
		}
		// Turning the switch off stops new scheduled probes straight away.
		if !manual && !s.Settings().ScanEnabled {
			break
		}
		select {
		case feed <- job:
		case <-s.stopCh:
			break loop
		}
	}
	close(feed)
	workers.Wait()
	s.mu.Lock()
	s.scan.running = false
	s.scan.queued = 0
	s.scan.finishedAt = s.now()
	s.mu.Unlock()
	s.saveAccounts()
}

// scanOne probes one credential. The cap version is read before the probe so
// a result older than a later 429 or init is discarded (D32); results belong
// to the account the probe actually used (D33).
func (s *Service) scanOne(job scanJob) {
	manager := s.currentManager()
	if manager == nil {
		return
	}
	startVersion := coreauth.WebTextCapVersion(job.accountKey)
	ctx, cancel := context.WithTimeout(s.probeCtx, probeTimeout)
	result, errProbe := s.probe(ctx, job.credID)
	cancel()
	now := s.now()
	actualKey := result.AccountKey
	if actualKey == "" {
		actualKey = job.accountKey
	}
	fingerprint := result.Fingerprint
	if fingerprint == "" {
		fingerprint = job.fingerprint
	}

	unauthorized := errProbe != nil && result.Status == http.StatusUnauthorized
	sameMaterial := false
	if unauthorized {
		sameMaterial = currentFingerprint(manager, job.credID) == fingerprint && fingerprint != ""
	}

	s.mu.Lock()
	if s.scan.queued > 0 {
		s.scan.queued--
	}
	cred := s.creds[job.credID]
	if cred == nil {
		cred = &Credential{ID: job.credID, AccountKey: actualKey, Fingerprint: fingerprint}
		s.creds[job.credID] = cred
	}
	cred.ScanAt = now
	s.dirty = true
	switch {
	case errProbe == nil:
		s.scan.succeeded++
		cred.ScanDenied = false
		cred.ScanDeniedAt = time.Time{}
	default:
		s.scan.failed++
		s.scan.lastError = errProbe.Error()
		// A late 401 of a replaced token says nothing about the new one.
		if unauthorized && sameMaterial {
			cred.ScanDenied = true
			cred.ScanDeniedAt = now
			cred.Fingerprint = fingerprint
		}
	}
	s.mu.Unlock()

	s.recordImageGen(actualKey, result.Info, errProbe, now)
	if errProbe != nil || actualKey != job.accountKey {
		return
	}
	s.applyScan(manager, actualKey, result.Info, startVersion, now)
}

// applyScan applies a valid send block found by a scan (D13).
func (s *Service) applyScan(manager Manager, key string, info webimage.InitInfo, version uint64, now time.Time) {
	if !info.SendBlocked || !info.SendResetsAfter.After(now) {
		return
	}
	update := coreauth.WebTextCapUpdate{Until: info.SendResetsAfter, Source: coreauth.WebTextCapSourceScan, CheckVersion: true, ExpectVersion: version}
	if _, accepted := manager.ApplyCodexWebTextCap(context.Background(), key, update); accepted {
		s.alignWindow(key, info.SendResetsAfter, now)
	}
}

func currentFingerprint(manager Manager, credID string) string {
	for _, cred := range manager.CodexWebTextCredentials() {
		if cred.ID == credID {
			return cred.Fingerprint
		}
	}
	return ""
}
