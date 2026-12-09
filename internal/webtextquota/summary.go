package webtextquota

import (
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// Account statuses in display priority order (D23).
const (
	StatusCapped     = "capped"
	StatusAvailable  = "available"
	StatusDisabled   = "disabled"
	StatusInvalid    = "invalid"
	StatusIneligible = "ineligible"
)

const (
	defaultPageSize = 50
	maxPageSize     = 200
)

var statusOrder = map[string]int{StatusCapped: 0, StatusAvailable: 1, StatusDisabled: 2, StatusInvalid: 3, StatusIneligible: 4}

// ValidStatusFilter reports whether status is an accepted Rows filter.
func ValidStatusFilter(status string) bool {
	if status == "" || status == "all" {
		return true
	}
	_, ok := statusOrder[status]
	return ok
}

// PageParams normalizes paging: page from 1, size default 50, at most 200.
func PageParams(page, size int) (int, int) {
	if page < 1 {
		page = 1
	}
	if size <= 0 {
		size = defaultPageSize
	}
	if size > maxPageSize {
		size = maxPageSize
	}
	return page, size
}

// Point is one minute of pool usage.
type Point struct {
	Minute    time.Time `json:"minute"`
	Sent      int       `json:"sent"`
	Capped429 int       `json:"capped429"`
	// StreamLimit counts in-stream usage limits (not part of Capped429).
	StreamLimit int `json:"stream_limit"`
}

// ScanStatus reports scan progress.
type ScanStatus struct {
	Running    bool       `json:"running"`
	StartedAt  *time.Time `json:"started_at"`
	FinishedAt *time.Time `json:"finished_at"`
	Queued     int        `json:"queued"`
	Succeeded  int        `json:"succeeded"`
	Failed     int        `json:"failed"`
	LastError  string     `json:"last_error"`
}

// Summary is the pool view of the "Web 线" quota section.
type Summary struct {
	LineActive        bool       `json:"line_active"`
	Cap               int        `json:"cap"`
	Total             int        `json:"total"`
	Available         int        `json:"available"`
	Capped            int        `json:"capped"`
	Invalid           int        `json:"invalid"`
	Disabled          int        `json:"disabled"`
	Ineligible        int        `json:"ineligible"`
	EarliestRecover   *time.Time `json:"earliest_recover"`
	MessagesLeft      *int       `json:"messages_left"`
	SentLastHour      int        `json:"sent_last_hour"`
	Capped429LastHour int        `json:"capped429_last_hour"`
	// StreamLimitLastHour counts in-stream usage limits of the last hour.
	StreamLimitLastHour int `json:"stream_limit_last_hour"`
	// CapacityTotal is the hourly capacity of the accounts that have at least
	// one eligible credential (ignoring the hourly cap) × cap; nil when the cap
	// is 0 (unlimited).
	CapacityTotal *int `json:"capacity_total"`
	// CapacityUsed is the estimated consumption of the same accounts this
	// hour: Σ min(count, cap), a capped account counting as cap. With cap 0 it
	// is the pool's sends in the last hour.
	CapacityUsed int        `json:"capacity_used"`
	Trend        []Point    `json:"trend"`
	Scan         ScanStatus `json:"scan"`
	Settings     Settings   `json:"settings"`
	GeneratedAt  time.Time  `json:"generated_at"`
}

// Row is one upstream account.
type Row struct {
	KeyHash            string     `json:"key_hash"`
	Name               string     `json:"name"`
	Credentials        int        `json:"credentials"`
	Status             string     `json:"status"`
	Used               int        `json:"used"`
	Cap                int        `json:"cap"`
	WindowStart        *time.Time `json:"window_start"`
	CappedUntil        *time.Time `json:"capped_until"`
	CapSource          string     `json:"cap_source"`
	Last429At          *time.Time `json:"last_429_at"`
	Count429           int        `json:"count_429"`
	LastStreamLimitAt  *time.Time `json:"last_stream_limit_at"`
	CountStreamLimit   int        `json:"count_stream_limit"`
	LastScanAt         *time.Time `json:"last_scan_at"`
	ImageGenRemaining  *int       `json:"image_gen_remaining"`
	ImageGenResetAfter *time.Time `json:"image_gen_reset_after"`

	cappedUntil time.Time
	left        int
	// anyEligible is set when at least one credential is eligible ignoring
	// the hourly cap; such accounts form the capacity set (D16).
	anyEligible bool
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	u := t.UTC()
	return &u
}

// KeyHash returns the short public hash of an account key.
func KeyHash(key string) string {
	digest := sha256.Sum256([]byte(key))
	return hex.EncodeToString(digest[:4])
}

// eligible reports a credential that can serve web-text now, ignoring the
// hourly cap itself (D23).
func (c *Credential) eligible(line bool) bool {
	live := c.live
	return line && c.present && !live.Disabled && !live.Invalid && !c.ScanDenied && !live.TokenExpired && live.WebTextAliases > 0 && live.Usable
}

// Summary returns the current pool summary.
func (s *Service) Summary() Summary {
	summary, _ := s.report()
	return summary
}

// Rows returns one page of accounts matching status (all when empty), sorted
// by status, cap end and name, plus the filtered total.
func (s *Service) Rows(status string, page, size int) ([]Row, int) {
	_, rows := s.report()
	return pageRows(rows, status, page, size)
}

// Report returns the summary and one page of rows from the same snapshot.
func (s *Service) Report(status string, page, size int) (Summary, []Row, int) {
	summary, rows := s.report()
	pageItems, total := pageRows(rows, status, page, size)
	return summary, pageItems, total
}

func pageRows(rows []Row, status string, page, size int) ([]Row, int) {
	page, size = PageParams(page, size)
	filtered := make([]Row, 0, len(rows))
	for _, row := range rows {
		if status == "" || status == "all" || row.Status == status {
			filtered = append(filtered, row)
		}
	}
	start := (page - 1) * size
	if start >= len(filtered) {
		return []Row{}, len(filtered)
	}
	end := min(start+size, len(filtered))
	return filtered[start:end], len(filtered)
}

// report builds the summary and all rows, deduplicated by account key.
func (s *Service) report() (Summary, []Row) {
	now := s.now()
	limit := s.effectiveCap()
	var (
		creds []coreauth.CodexWebTextCredential
		caps  map[string]coreauth.WebTextCap
		line  bool
	)
	manager := s.currentManager()
	if manager != nil {
		creds = manager.CodexWebTextCredentials()
		caps = manager.CodexWebTextCaps()
		line = manager.WebTextLineActive()
	}

	s.mu.Lock()
	if manager != nil {
		s.syncCredentialsLocked(creds, now)
	}
	groups := map[string][]*Credential{}
	for _, cred := range s.creds {
		if cred.present && cred.AccountKey != "" {
			groups[cred.AccountKey] = append(groups[cred.AccountKey], cred)
		}
	}
	rows := make([]Row, 0, len(groups))
	for key, members := range groups {
		rows = append(rows, s.buildRowLocked(key, members, caps[key], line, limit, now))
	}
	sent, capped, streamLimit := s.history.lastHour(now)
	summary := Summary{
		LineActive:          line,
		Cap:                 limit,
		SentLastHour:        sent,
		Capped429LastHour:   capped,
		StreamLimitLastHour: streamLimit,
		Trend:               s.history.points(now),
		Settings:            s.settings,
		GeneratedAt:         now.UTC(),
		Scan: ScanStatus{
			Running:    s.scan.running,
			StartedAt:  timePtr(s.scan.startedAt),
			FinishedAt: timePtr(s.scan.finishedAt),
			Queued:     s.scan.queued,
			Succeeded:  s.scan.succeeded,
			Failed:     s.scan.failed,
			LastError:  s.scan.lastError,
		},
	}
	s.mu.Unlock()

	left := 0
	capacityAccounts, capacityUsed := 0, 0
	var earliest time.Time
	for _, row := range rows {
		summary.Total++
		if row.anyEligible {
			capacityAccounts++
			if row.Status == StatusCapped {
				capacityUsed += limit
			} else {
				capacityUsed += min(row.Used, limit)
			}
		}
		switch row.Status {
		case StatusCapped:
			summary.Capped++
			if earliest.IsZero() || row.cappedUntil.Before(earliest) {
				earliest = row.cappedUntil
			}
		case StatusAvailable:
			summary.Available++
			left += row.left
		case StatusDisabled:
			summary.Disabled++
		case StatusInvalid:
			summary.Invalid++
		default:
			summary.Ineligible++
		}
	}
	summary.EarliestRecover = timePtr(earliest)
	if limit > 0 {
		summary.MessagesLeft = &left
		total := capacityAccounts * limit
		summary.CapacityTotal = &total
		summary.CapacityUsed = capacityUsed
	} else {
		summary.CapacityUsed = summary.SentLastHour
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if statusOrder[a.Status] != statusOrder[b.Status] {
			return statusOrder[a.Status] < statusOrder[b.Status]
		}
		if !a.cappedUntil.Equal(b.cappedUntil) {
			if a.cappedUntil.IsZero() || b.cappedUntil.IsZero() {
				return b.cappedUntil.IsZero()
			}
			return a.cappedUntil.Before(b.cappedUntil)
		}
		if a.Name != b.Name {
			return a.Name < b.Name
		}
		return a.KeyHash < b.KeyHash
	})
	return summary, rows
}

func (s *Service) buildRowLocked(key string, members []*Credential, c coreauth.WebTextCap, line bool, limit int, now time.Time) Row {
	sort.Slice(members, func(i, j int) bool {
		if members[i].Name != members[j].Name {
			return members[i].Name < members[j].Name
		}
		return members[i].ID < members[j].ID
	})
	row := Row{KeyHash: KeyHash(key), Name: members[0].Name, Credentials: len(members), Cap: limit}
	if row.Name == "" {
		row.Name = members[0].ID
	}
	var lastScan time.Time
	anyEligible, allDisabled, anyInvalid := false, true, false
	for _, cred := range members {
		if cred.ScanAt.After(lastScan) {
			lastScan = cred.ScanAt
		}
		anyEligible = anyEligible || cred.eligible(line)
		allDisabled = allDisabled && cred.live.Disabled
		anyInvalid = anyInvalid || cred.live.Invalid || cred.ScanDenied
	}
	row.LastScanAt = timePtr(lastScan)

	used, reserved := 0, 0
	if account := s.accounts[key]; account != nil {
		if end := account.windowEnd(); end.After(now) {
			used = account.Count
			row.WindowStart = timePtr(account.WindowStart)
		}
		reserved = account.Reserved
		row.Count429 = account.Count429
		row.Last429At = timePtr(account.Last429At)
		row.CountStreamLimit = account.CountStreamLimit
		row.LastStreamLimitAt = timePtr(account.LastStreamLimitAt)
		if account.ImageGenRemaining != nil {
			remaining := *account.ImageGenRemaining
			row.ImageGenRemaining = &remaining
			row.ImageGenResetAfter = timePtr(account.ImageGenResetAfter)
		}
	}
	row.Used = used
	row.left = max(0, limit-used-reserved)
	row.anyEligible = anyEligible

	switch {
	case c.EffectiveUntil().After(now):
		row.Status = StatusCapped
		row.cappedUntil = c.EffectiveUntil()
		row.CappedUntil = timePtr(row.cappedUntil)
		row.CapSource = c.Source
	case anyEligible:
		row.Status = StatusAvailable
	case allDisabled:
		row.Status = StatusDisabled
	case anyInvalid:
		row.Status = StatusInvalid
	default:
		row.Status = StatusIneligible
	}
	return row
}
