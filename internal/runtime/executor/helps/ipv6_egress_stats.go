package helps

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
)

// IPv6 egress groups: credentials bound to their own IPv6 source address, and the rest.
const (
	IPv6EgressGroupBound   = "v6"
	IPv6EgressGroupUnbound = "v4"

	// IPv6EgressLineCodex is the Codex inference line, IPv6EgressLineWeb the web image/text line.
	IPv6EgressLineCodex = "codex"
	IPv6EgressLineWeb   = "web"

	ipv6EgressHistoryMinutes  = 24 * 60
	ipv6EgressBucketSamples   = 48
	ipv6EgressAccountRotation = 6 * time.Hour
	// ipv6EgressDistributionMinAttempts is the least attempts an account needs to enter the
	// per-account success distribution.
	ipv6EgressDistributionMinAttempts = 30
)

var (
	ipv6EgressGroups = []string{IPv6EgressGroupBound, IPv6EgressGroupUnbound}
	ipv6EgressLines  = []string{IPv6EgressLineCodex, IPv6EgressLineWeb}
)

// IPv6EgressClassifier places one attempt: its line and its group. An empty group means the
// attempt is outside the comparison (feature off, other provider).
type IPv6EgressClassifier func(record usage.Record) (line, group string)

// IPv6EgressStats compares attempts of credentials with their own IPv6 source address against
// the others. It is a usage plugin and keeps 24 hours in memory.
type IPv6EgressStats struct {
	classifier atomic.Pointer[IPv6EgressClassifier]

	mu       sync.Mutex
	now      func() time.Time
	started  time.Time
	series   map[string]*[ipv6EgressHistoryMinutes]ipv6EgressBucket
	accounts map[string]map[string]*ipv6EgressAccount
	rotated  time.Time
}

type ipv6EgressBucket struct {
	minute      int64
	attempts    int
	success     int
	overload    int
	authFail    int
	rateLimited int
	other       int
	ttft        []time.Duration
}

type ipv6EgressAccount struct {
	lastSeen    time.Time
	invalidated time.Time
	// Codex-line attempts of the current and the previous rotation window.
	ok, fail, prevOK, prevFail int
}

// IPv6EgressGroupStats summarizes one group over the requested window.
type IPv6EgressGroupStats struct {
	Attempts       int   `json:"attempts"`
	Success        int   `json:"success"`
	Overload       int   `json:"overload"`
	AuthFail       int   `json:"auth_fail"`
	RateLimited    int   `json:"rate_limited"`
	Other          int   `json:"other"`
	TTFTP50MS      int64 `json:"ttft_p50_ms"`
	ActiveAccounts int   `json:"active_accounts"`
}

// IPv6EgressPoint is one time step of one line.
type IPv6EgressPoint struct {
	Time   time.Time                       `json:"time"`
	Groups map[string]IPv6EgressGroupStats `json:"groups"`
}

// IPv6EgressLineStats holds the totals and the history of one line.
type IPv6EgressLineStats struct {
	Line   string                          `json:"line"`
	Groups map[string]IPv6EgressGroupStats `json:"groups"`
	Points []IPv6EgressPoint               `json:"points"`
}

// IPv6EgressSnapshot is the management view of the comparison.
type IPv6EgressSnapshot struct {
	Since         time.Time             `json:"since"`
	WindowMinutes int                   `json:"window_minutes"`
	StepMinutes   int                   `json:"step_minutes"`
	Lines         []IPv6EgressLineStats `json:"lines"`
	// Distribution counts Codex-line accounts by success rate decile (0-9%, 10-19%, ...).
	Distribution            map[string][]int `json:"distribution"`
	DistributionMinAttempts int              `json:"distribution_min_attempts"`
	// InvalidatedAccounts counts accounts that returned 401 in the last 24 hours, SeenAccounts
	// all accounts with an attempt in that time.
	InvalidatedAccounts map[string]int `json:"invalidated_accounts"`
	SeenAccounts        map[string]int `json:"seen_accounts"`
}

var (
	ipv6EgressStatsOnce sync.Once
	ipv6EgressStats     *IPv6EgressStats
)

// IPv6EgressStatistics returns the process-wide comparison, registered as a usage plugin.
func IPv6EgressStatistics() *IPv6EgressStats {
	ipv6EgressStatsOnce.Do(func() {
		ipv6EgressStats = newIPv6EgressStats(time.Now)
		usage.RegisterPlugin(ipv6EgressStats)
	})
	return ipv6EgressStats
}

func newIPv6EgressStats(now func() time.Time) *IPv6EgressStats {
	return &IPv6EgressStats{
		now:      now,
		started:  now(),
		rotated:  now(),
		series:   make(map[string]*[ipv6EgressHistoryMinutes]ipv6EgressBucket),
		accounts: map[string]map[string]*ipv6EgressAccount{IPv6EgressGroupBound: {}, IPv6EgressGroupUnbound: {}},
	}
}

// SetClassifier installs the function that places attempts.
func (s *IPv6EgressStats) SetClassifier(classifier IPv6EgressClassifier) {
	if s == nil || classifier == nil {
		return
	}
	s.classifier.Store(&classifier)
}

// HandleUsage implements usage.Plugin.
func (s *IPv6EgressStats) HandleUsage(_ context.Context, record usage.Record) {
	if s == nil || record.AdditionalModel || !usage.GenerateEnabled(record.Generate) || record.AuthID == "" {
		return
	}
	classifier := s.classifier.Load()
	if classifier == nil {
		return
	}
	line, group := (*classifier)(record)
	if group != IPv6EgressGroupBound && group != IPv6EgressGroupUnbound {
		return
	}
	if line != IPv6EgressLineWeb {
		line = IPv6EgressLineCodex
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	s.rotateLocked(now)
	b := s.bucketLocked(line, group, now)
	account := s.accounts[group][record.AuthID]
	if account == nil {
		// A credential moves group when the percent changes; keep one entry per credential.
		for _, other := range s.accounts {
			delete(other, record.AuthID)
		}
		account = &ipv6EgressAccount{}
		s.accounts[group][record.AuthID] = account
	}
	account.lastSeen = now
	b.attempts++
	switch {
	case !record.Failed:
		b.success++
		if record.TTFT > 0 && len(b.ttft) < ipv6EgressBucketSamples {
			b.ttft = append(b.ttft, record.TTFT)
		}
	case record.Fail.StatusCode == 401:
		b.authFail++
		account.invalidated = now
	case record.Fail.StatusCode == 429:
		b.rateLimited++
	case record.Fail.StatusCode == 529 || codexEgressIsOverload(record.Fail):
		b.overload++
	default:
		b.other++
	}
	if line == IPv6EgressLineCodex {
		if record.Failed {
			account.fail++
		} else {
			account.ok++
		}
	}
}

func (s *IPv6EgressStats) bucketLocked(line, group string, now time.Time) *ipv6EgressBucket {
	key := line + "/" + group
	ring := s.series[key]
	if ring == nil {
		ring = new([ipv6EgressHistoryMinutes]ipv6EgressBucket)
		s.series[key] = ring
	}
	minute := now.Unix() / 60
	b := &ring[minute%ipv6EgressHistoryMinutes]
	if b.minute != minute {
		*b = ipv6EgressBucket{minute: minute}
	}
	return b
}

// rotateLocked ages the per-account counters and forgets accounts idle for a day.
func (s *IPv6EgressStats) rotateLocked(now time.Time) {
	if now.Sub(s.rotated) < ipv6EgressAccountRotation {
		return
	}
	s.rotated = now
	for _, accounts := range s.accounts {
		for id, account := range accounts {
			if now.Sub(account.lastSeen) > 24*time.Hour {
				delete(accounts, id)
				continue
			}
			account.prevOK, account.prevFail = account.ok, account.fail
			account.ok, account.fail = 0, 0
		}
	}
}

// Snapshot summarizes the last windowMinutes (clamped to 5 minutes .. 24 hours).
func (s *IPv6EgressStats) Snapshot(windowMinutes int) IPv6EgressSnapshot {
	windowMinutes = min(max(windowMinutes, 5), ipv6EgressHistoryMinutes)
	step := 1
	switch {
	case windowMinutes > 6*60:
		step = 15
	case windowMinutes > 60:
		step = 5
	}
	out := IPv6EgressSnapshot{
		WindowMinutes:           windowMinutes,
		StepMinutes:             step,
		Distribution:            make(map[string][]int, 2),
		DistributionMinAttempts: ipv6EgressDistributionMinAttempts,
		InvalidatedAccounts:     make(map[string]int, 2),
		SeenAccounts:            make(map[string]int, 2),
	}
	if s == nil {
		return out
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out.Since = s.started
	lastMinute := now.Unix() / 60
	firstMinute := lastMinute - int64(windowMinutes) + 1
	// Align steps so a point covers whole step-minute blocks.
	firstStep := firstMinute / int64(step)
	lastStep := lastMinute / int64(step)
	windowStart := time.Unix(firstMinute*60, 0)

	for _, line := range ipv6EgressLines {
		lineStats := IPv6EgressLineStats{Line: line, Groups: make(map[string]IPv6EgressGroupStats, 2)}
		points := make([]IPv6EgressPoint, 0, lastStep-firstStep+1)
		for st := firstStep; st <= lastStep; st++ {
			points = append(points, IPv6EgressPoint{Time: time.Unix(st*int64(step)*60, 0), Groups: make(map[string]IPv6EgressGroupStats, 2)})
		}
		for _, group := range ipv6EgressGroups {
			ring := s.series[line+"/"+group]
			var total ipv6EgressBucket
			stepBuckets := make([]ipv6EgressBucket, len(points))
			if ring != nil {
				for minute := firstMinute; minute <= lastMinute; minute++ {
					b := &ring[minute%ipv6EgressHistoryMinutes]
					if b.minute != minute {
						continue
					}
					ipv6EgressAdd(&total, b)
					ipv6EgressAdd(&stepBuckets[minute/int64(step)-firstStep], b)
				}
			}
			summary := ipv6EgressSummarize(total)
			for _, account := range s.accounts[group] {
				if !account.lastSeen.Before(windowStart) {
					summary.ActiveAccounts++
				}
			}
			lineStats.Groups[group] = summary
			for i := range points {
				points[i].Groups[group] = ipv6EgressSummarize(stepBuckets[i])
			}
		}
		// Active accounts are tracked per group, not per line; report them on the Codex line.
		if line != IPv6EgressLineCodex {
			for group, summary := range lineStats.Groups {
				summary.ActiveAccounts = 0
				lineStats.Groups[group] = summary
			}
		}
		lineStats.Points = points
		out.Lines = append(out.Lines, lineStats)
	}

	dayAgo := now.Add(-24 * time.Hour)
	for _, group := range ipv6EgressGroups {
		deciles := make([]int, 10)
		for _, account := range s.accounts[group] {
			if account.lastSeen.After(dayAgo) {
				out.SeenAccounts[group]++
			}
			if account.invalidated.After(dayAgo) {
				out.InvalidatedAccounts[group]++
			}
			ok, total := account.ok+account.prevOK, account.ok+account.prevOK+account.fail+account.prevFail
			if total >= ipv6EgressDistributionMinAttempts {
				deciles[min(9, 10*ok/total)]++
			}
		}
		out.Distribution[group] = deciles
	}
	return out
}

func ipv6EgressAdd(dst, src *ipv6EgressBucket) {
	dst.attempts += src.attempts
	dst.success += src.success
	dst.overload += src.overload
	dst.authFail += src.authFail
	dst.rateLimited += src.rateLimited
	dst.other += src.other
	dst.ttft = append(dst.ttft, src.ttft...)
}

func ipv6EgressSummarize(b ipv6EgressBucket) IPv6EgressGroupStats {
	out := IPv6EgressGroupStats{
		Attempts: b.attempts, Success: b.success, Overload: b.overload,
		AuthFail: b.authFail, RateLimited: b.rateLimited, Other: b.other,
	}
	if len(b.ttft) > 0 {
		samples := slices.Clone(b.ttft)
		slices.Sort(samples)
		out.TTFTP50MS = samples[len(samples)/2].Milliseconds()
	}
	return out
}

// IPv6EgressClassify places an attempt for the comparison under cfg: web-line models go to the
// web line, and the group follows the credential's IPv6 egress selection. Credentials with
// their own proxy_url are not told apart here; they are counted by the selection alone.
func IPv6EgressClassify(cfg *config.Config, provider, authID, model, alias string) (line, group string) {
	if cfg == nil || authID == "" {
		return "", ""
	}
	_, percent, _, ok := cfg.IPv6EgressFor(provider)
	if !ok {
		return "", ""
	}
	line = IPv6EgressLineCodex
	isWeb := func(name string) bool {
		return name != "" && (strings.EqualFold(name, model) || strings.EqualFold(name, alias))
	}
	if slices.ContainsFunc(cfg.WebImageModels, isWeb) ||
		slices.ContainsFunc(cfg.WebText.Models, func(m config.WebTextModel) bool { return isWeb(m.Alias) }) {
		line = IPv6EgressLineWeb
	}
	if proxyutil.Bind6Selected(percent, authID) {
		return line, IPv6EgressGroupBound
	}
	return line, IPv6EgressGroupUnbound
}
