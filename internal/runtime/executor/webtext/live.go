package webtext

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

// liveSeriesMinutes is the length of the per-minute series (spec §4.6).
const liveSeriesMinutes = 60

// liveNow is the clock of the live metrics; tests replace it.
var liveNow = time.Now

// liveBucket holds the counters of one wall-clock minute.
type liveBucket struct {
	minute   int64 // unix minute; a bucket of another minute is stale
	requests int64
	sends    int64
	errors   int64
}

// live holds the live metrics of the web text line: in-flight logical
// requests and a ring of per-minute counters (the current minute plus the
// last liveSeriesMinutes complete minutes). Every update is O(1).
var live = struct {
	inflight atomic.Int64
	mu       sync.Mutex
	buckets  [liveSeriesMinutes + 1]liveBucket
}{}

func init() {
	cliproxyexecutor.SetWebTextLiveHooks(&cliproxyexecutor.WebTextLiveHooks{
		Start:  liveStart,
		Send:   liveSend,
		Settle: liveSettle,
	})
}

// liveAdd adds the deltas to the bucket of the current minute.
func liveAdd(requests, sends, errors int64) {
	minute := liveNow().Unix() / 60
	live.mu.Lock()
	b := &live.buckets[minute%int64(len(live.buckets))]
	if b.minute != minute {
		*b = liveBucket{minute: minute}
	}
	b.requests += requests
	b.sends += sends
	b.errors += errors
	live.mu.Unlock()
}

// liveStart counts a new logical request (handler decided the web route, or
// the SDK direct entry created the state).
func liveStart() {
	live.inflight.Add(1)
	liveAdd(1, 0, 0)
}

// liveSend counts one upstream conversation POST (rejected ones included).
func liveSend() { liveAdd(0, 1, 0) }

// liveSettle ends a logical request: in-flight drops by one, a final failure
// is counted, and the per-request observability line is logged (§4.3).
func liveSettle(ctx context.Context, summary cliproxyexecutor.WebTextLogicalSummary) {
	if live.inflight.Add(-1) < 0 {
		live.inflight.Store(0)
	}
	if summary.Failed {
		liveAdd(0, 0, 1)
	}
	logLogicalRequest(ctx, summary)
}

// logLogicalRequest writes one line per web-text logical request.
func logLogicalRequest(ctx context.Context, s cliproxyexecutor.WebTextLogicalSummary) {
	outcome := "ok"
	switch {
	case s.Canceled:
		outcome = "canceled"
	case s.Failed:
		outcome = "failed"
	}
	attempts := make([]string, 0, len(s.Attempts))
	for _, a := range s.Attempts {
		attempts = append(attempts, fmt.Sprintf("%s/%s/%s", a.AccountKey, a.Stage, a.Result))
	}
	stop := s.StopReason
	if stop == "" {
		stop = "-"
	}
	fields := log.Fields{
		"request_id": logging.GetRequestID(ctx),
		"model":      s.Model,
		"outcome":    outcome,
		"attempts":   "[" + strings.Join(attempts, " ") + "]",
		"sends":      s.Sends,
		"fallback":   s.Fallback,
		"stop":       stop,
		"duration":   s.Duration.Round(time.Millisecond).String(),
	}
	if s.Failed && s.Err != nil {
		fields["error"] = truncateLogError(s.Err.Error())
	}
	log.WithFields(fields).Info("web text logical request")
}

func truncateLogError(msg string) string {
	const limit = 300
	if len(msg) > limit {
		return msg[:limit] + "..."
	}
	return msg
}

// LiveSeriesPoint is one minute of the live series.
type LiveSeriesPoint struct {
	// Minute is the unix time (seconds) of the minute start.
	Minute   int64 `json:"minute"`
	Requests int64 `json:"requests"`
	Sends    int64 `json:"sends"`
	Errors   int64 `json:"errors"`
}

// LiveSnapshot is the live state of the web text line (spec §4.6).
type LiveSnapshot struct {
	InflightRequests         int64             `json:"inflight_requests"`
	InflightAccounts         int               `json:"inflight_accounts"`
	InflightCredentials      int               `json:"inflight_credentials"`
	MaxConcurrencyPerAccount int               `json:"max_concurrency_per_account"`
	RPMRequests              int64             `json:"rpm_requests"`
	RPMSends                 int64             `json:"rpm_sends"`
	RPMErrors                int64             `json:"rpm_errors"`
	Series                   []LiveSeriesPoint `json:"series"`
}

// liveSnapshot returns the live state; the rpm values are those of the last
// complete minute and the series lists the last liveSeriesMinutes complete
// minutes, oldest first.
func liveSnapshot(maxConcurrency int) LiveSnapshot {
	if maxConcurrency < 1 {
		maxConcurrency = config.DefaultWebTextMaxConcurrencyPerAccount
	}
	accounts, credentials := inflightSlots()
	snap := LiveSnapshot{
		InflightRequests:         max(live.inflight.Load(), 0),
		InflightAccounts:         accounts,
		InflightCredentials:      credentials,
		MaxConcurrencyPerAccount: maxConcurrency,
		Series:                   make([]LiveSeriesPoint, 0, liveSeriesMinutes),
	}
	current := liveNow().Unix() / 60
	live.mu.Lock()
	for minute := current - liveSeriesMinutes; minute < current; minute++ {
		point := LiveSeriesPoint{Minute: minute * 60}
		if b := live.buckets[minute%int64(len(live.buckets))]; b.minute == minute {
			point.Requests, point.Sends, point.Errors = b.requests, b.sends, b.errors
		}
		snap.Series = append(snap.Series, point)
	}
	live.mu.Unlock()
	last := snap.Series[len(snap.Series)-1]
	snap.RPMRequests, snap.RPMSends, snap.RPMErrors = last.Requests, last.Sends, last.Errors
	return snap
}
