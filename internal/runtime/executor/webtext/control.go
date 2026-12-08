package webtext

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// Control is implemented by the service and registered at startup so the
// management API can validate aliases and trigger discovery.
type Control interface {
	// ValidateAliases returns alias -> reason for aliases of cfg that could not
	// be published (conflicts, image-only names, thinking suffix). It runs the
	// alias computation directly, regardless of whether cfg activates the line
	// (enabled=false, keepalive conflict), so a saved config can always be
	// enabled later.
	ValidateAliases(cfg *config.Config) map[string]string
	// TriggerDiscovery wakes the discovery loop. ok=false when the loop is not
	// running (line inactive or service not started); round is the id of the
	// queued or running round (repeat calls before it starts return the same id).
	TriggerDiscovery() (round uint64, ok bool)
}

// Errors returned by RestoreCandidate.
var (
	ErrAliasNotFound     = errors.New("web-text alias not found")
	ErrCandidateNotFound = errors.New("web-text candidate not found")
)

// Discovery round states and outcomes reported in DiscoveryState.
const (
	DiscoveryStateIdle    = "idle"
	DiscoveryStateQueued  = "queued"
	DiscoveryStateRunning = "running"

	DiscoveryOutcomeSucceeded = "succeeded"
	DiscoveryOutcomeFailed    = "failed"
	DiscoveryOutcomeNoAuth    = "no_auth"
	DiscoveryOutcomeCancelled = "cancelled"

	// DiscoveryRecentLimit bounds DiscoveryState.Recent.
	DiscoveryRecentLimit = 16
)

// DiscoveryRound is the terminal result of one discovery round.
type DiscoveryRound struct {
	Round      uint64    `json:"round"`
	Outcome    string    `json:"outcome"`
	FinishedAt time.Time `json:"finished_at"`
}

// DiscoveryState is the discovery loop progress reported by the service.
type DiscoveryState struct {
	LoopRunning  bool             `json:"loop_running"`
	State        string           `json:"state"`
	CurrentRound uint64           `json:"current_round"`
	LatestRound  uint64           `json:"latest_round"`
	Recent       []DiscoveryRound `json:"recent"`
}

// DroppedAlias is a configured alias that could not be published.
type DroppedAlias struct {
	Alias  string `json:"alias"`
	Reason string `json:"reason"`
}

// controlState holds the management-facing state published by the service.
var controlState struct {
	mu          sync.Mutex
	control     Control
	dropped     []DroppedAlias
	discovery   DiscoveryState
	appliedETag string
}

// bootID is a random per-process identifier.
var bootID = newBootID()

func newBootID() string {
	var b [16]byte
	if _, errRead := rand.Read(b[:]); errRead != nil {
		return hex.EncodeToString([]byte(time.Now().Format(time.RFC3339Nano)))
	}
	return hex.EncodeToString(b[:])
}

// BootID returns the random identifier generated when the process started.
func BootID() string { return bootID }

// SetControl registers the service control; nil clears it.
func SetControl(c Control) {
	controlState.mu.Lock()
	controlState.control = c
	controlState.mu.Unlock()
}

// CurrentControl returns the registered service control (nil when none).
func CurrentControl() Control {
	controlState.mu.Lock()
	defer controlState.mu.Unlock()
	return controlState.control
}

// SetDroppedAliases publishes the aliases dropped from the published alias
// set and why (nil when none or when the line is inactive).
func SetDroppedAliases(dropped map[string]string) {
	out := make([]DroppedAlias, 0, len(dropped))
	for alias, reason := range dropped {
		out = append(out, DroppedAlias{Alias: alias, Reason: reason})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Alias < out[j].Alias })
	controlState.mu.Lock()
	controlState.dropped = out
	controlState.mu.Unlock()
}

// SetDiscoveryState publishes the discovery loop progress.
func SetDiscoveryState(d DiscoveryState) {
	d.Recent = append([]DiscoveryRound(nil), d.Recent...)
	if len(d.Recent) > DiscoveryRecentLimit {
		d.Recent = d.Recent[:DiscoveryRecentLimit]
	}
	if d.State == "" {
		d.State = DiscoveryStateIdle
	}
	controlState.mu.Lock()
	controlState.discovery = d
	controlState.mu.Unlock()
}

// SetAppliedConfigETag publishes the etag (config.WebTextConfigETag) of the
// web-text config whose application completed.
func SetAppliedConfigETag(etag string) {
	controlState.mu.Lock()
	controlState.appliedETag = etag
	controlState.mu.Unlock()
}

// fillControlSnapshot copies the management-facing state into snap.
func fillControlSnapshot(snap *StatusSnapshot) {
	controlState.mu.Lock()
	defer controlState.mu.Unlock()
	snap.BootID = bootID
	snap.AppliedConfigETag = controlState.appliedETag
	snap.DroppedAliases = append([]DroppedAlias{}, controlState.dropped...)
	snap.Discovery = controlState.discovery
	snap.Discovery.Recent = append([]DiscoveryRound{}, controlState.discovery.Recent...)
	if snap.Discovery.State == "" {
		snap.Discovery.State = DiscoveryStateIdle
	}
}

// RestoreCandidate re-enables the concrete candidate model of alias. Only a
// currently disabled candidate is changed: its state is replaced by a fresh
// object, so in-flight selections holding the old state cannot disable it
// again. Restoring an available candidate is a successful no-op. Unmatched
// wildcard rows are not concrete candidates.
func RestoreCandidate(alias, model string) error {
	key := aliasKey(alias)
	model = strings.TrimSpace(model)
	now := nowFunc()
	state.mu.Lock()
	defer state.mu.Unlock()
	a, ok := state.aliases[key]
	if !ok || key == "" {
		return ErrAliasNotFound
	}
	if model == "" {
		return ErrCandidateNotFound
	}
	for _, c := range state.expandLocked(a, now) {
		if !strings.EqualFold(c.cfg.Model, model) {
			continue
		}
		stateKey := strings.ToLower(c.cfg.Model)
		if st, exists := a.states[stateKey]; exists && st.disabled {
			a.states[stateKey] = &candState{}
		}
		return nil
	}
	return ErrCandidateNotFound
}
