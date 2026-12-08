package webtext

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// disableFirstCandidate drives the first candidate to the disabled state with explicit not-found results.
func disableFirstCandidate(t *testing.T, alias string) {
	t.Helper()
	for i := 0; i < candidateFailureThreshold; i++ {
		sel, errResolve := resolve(alias)
		if errResolve != nil {
			t.Fatalf("resolve: %v", errResolve)
		}
		sel.finish(resultNotFound, "")
	}
}

func candidateRow(t *testing.T, model string) CandidateStatus {
	t.Helper()
	for _, a := range Snapshot().Aliases {
		for _, c := range a.Candidates {
			if c.Model == model {
				return c
			}
		}
	}
	t.Fatalf("candidate %s not in snapshot", model)
	return CandidateStatus{}
}

func TestRestoreCandidateReplacesDisabledState(t *testing.T) {
	resetForTest(t)
	cfg := webTextConfig(config.WebTextCandidate{Model: "m-one"}, config.WebTextCandidate{Model: "m-two"})
	SetEffectiveAliases(cfg, []string{testAlias})
	disableFirstCandidate(t, testAlias)
	if row := candidateRow(t, "m-one"); row.Available {
		t.Fatal("m-one must be disabled before restore")
	}

	// An in-flight selection still holds the old state.
	state.mu.Lock()
	old := state.aliases[aliasKey(testAlias)].states["m-one"]
	state.mu.Unlock()
	inflight := &selection{alias: testAlias, candidate: config.WebTextCandidate{Model: "m-one"}, st: old}

	if errRestore := RestoreCandidate(testAlias, "M-ONE"); errRestore != nil {
		t.Fatalf("RestoreCandidate: %v", errRestore)
	}
	row := candidateRow(t, "m-one")
	if !row.Available || row.ConsecutiveFailures != 0 {
		t.Fatalf("restored row = %+v, want available without failures", row)
	}
	// The stale selection reports more failures; the restored state is untouched.
	inflight.finish(resultNotFound, "")
	for i := 0; i < candidateFailureThreshold; i++ {
		stale := &selection{alias: testAlias, candidate: config.WebTextCandidate{Model: "m-one"}, st: old}
		stale.finish(resultNotFound, "")
	}
	if row = candidateRow(t, "m-one"); !row.Available || row.ConsecutiveFailures != 0 {
		t.Fatalf("restored row after stale results = %+v", row)
	}
	sel, errResolve := resolve(testAlias)
	if errResolve != nil || sel.candidate.Model != "m-one" || sel.probe {
		t.Fatalf("resolve after restore = %+v, %v; want regular m-one", sel, errResolve)
	}
	sel.finish(resultNotSent, "")
}

func TestRestoreAvailableCandidateKeepsFailures(t *testing.T) {
	resetForTest(t)
	SetEffectiveAliases(webTextConfig(config.WebTextCandidate{Model: "m-one"}), []string{testAlias})
	sel, _ := resolve(testAlias)
	sel.finish(resultNotFound, "")
	if errRestore := RestoreCandidate(testAlias, "m-one"); errRestore != nil {
		t.Fatalf("RestoreCandidate: %v", errRestore)
	}
	if row := candidateRow(t, "m-one"); !row.Available || row.ConsecutiveFailures != 1 {
		t.Fatalf("row = %+v, want available with 1 failure kept", row)
	}
}

func TestRestoreCandidateNotFound(t *testing.T) {
	clock := resetForTest(t)
	SetEffectiveAliases(webTextConfig(config.WebTextCandidate{Model: "m-one"}, config.WebTextCandidate{Model: "gpt-*_gate_*"}), []string{testAlias})
	if errRestore := RestoreCandidate("missing", "m-one"); !errors.Is(errRestore, ErrAliasNotFound) {
		t.Fatalf("unknown alias err = %v", errRestore)
	}
	if errRestore := RestoreCandidate(testAlias, "m-other"); !errors.Is(errRestore, ErrCandidateNotFound) {
		t.Fatalf("unknown candidate err = %v", errRestore)
	}
	// An unmatched wildcard row (not_discovered) is not a concrete candidate.
	if errRestore := RestoreCandidate(testAlias, "gpt-*_gate_*"); !errors.Is(errRestore, ErrCandidateNotFound) {
		t.Fatalf("wildcard row err = %v", errRestore)
	}
	// A discovered expansion is a concrete candidate.
	state.mu.Lock()
	state.catalog["gpt-x_gate_12"] = catalogEntry{lastSeen: clock.Now()}
	state.mu.Unlock()
	if errRestore := RestoreCandidate(testAlias+"(high)", "GPT-X_gate_12"); errRestore != nil {
		t.Fatalf("expanded candidate err = %v", errRestore)
	}
}

func TestSnapshotControlFields(t *testing.T) {
	resetForTest(t)
	t.Cleanup(func() {
		SetDroppedAliases(nil)
		SetDiscoveryState(DiscoveryState{})
		SetAppliedConfigETag("")
	})
	SetDroppedAliases(map[string]string{"zeta": "image-only model name", "alpha": "codex native model"})
	finished := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	SetDiscoveryState(DiscoveryState{LoopRunning: true, State: DiscoveryStateQueued, CurrentRound: 4, LatestRound: 4,
		Recent: []DiscoveryRound{{Round: 3, Outcome: DiscoveryOutcomeCancelled, FinishedAt: finished}}})
	SetAppliedConfigETag("abc")

	snap := Snapshot()
	if snap.BootID == "" || snap.BootID != BootID() || len(snap.BootID) != 32 {
		t.Fatalf("boot id = %q", snap.BootID)
	}
	if snap.AppliedConfigETag != "abc" {
		t.Fatalf("applied etag = %q", snap.AppliedConfigETag)
	}
	if len(snap.DroppedAliases) != 2 || snap.DroppedAliases[0].Alias != "alpha" || snap.DroppedAliases[1].Alias != "zeta" {
		t.Fatalf("dropped = %+v, want sorted alpha, zeta", snap.DroppedAliases)
	}
	if !snap.Discovery.LoopRunning || snap.Discovery.CurrentRound != 4 || len(snap.Discovery.Recent) != 1 {
		t.Fatalf("discovery = %+v", snap.Discovery)
	}

	SetDroppedAliases(nil)
	SetDiscoveryState(DiscoveryState{})
	raw, errMarshal := json.Marshal(Snapshot())
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	var decoded map[string]any
	if errUnmarshal := json.Unmarshal(raw, &decoded); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if dropped, ok := decoded["dropped_aliases"].([]any); !ok || len(dropped) != 0 {
		t.Fatalf("dropped_aliases = %v, want []", decoded["dropped_aliases"])
	}
	discovery, _ := decoded["discovery"].(map[string]any)
	if discovery["state"] != DiscoveryStateIdle {
		t.Fatalf("discovery.state = %v, want idle", discovery["state"])
	}
	if recent, ok := discovery["recent"].([]any); !ok || len(recent) != 0 {
		t.Fatalf("discovery.recent = %v, want []", discovery["recent"])
	}
	if _, ok := discovery["latest_round"]; !ok {
		t.Fatal("discovery.latest_round missing")
	}
}

type fakeControl struct{}

func (fakeControl) ValidateAliases(*config.Config) map[string]string { return nil }
func (fakeControl) TriggerDiscovery() (uint64, bool)                 { return 1, true }

func TestSetControl(t *testing.T) {
	t.Cleanup(func() { SetControl(nil) })
	SetControl(fakeControl{})
	if CurrentControl() == nil {
		t.Fatal("control not registered")
	}
	SetControl(nil)
	if CurrentControl() != nil {
		t.Fatal("control not cleared")
	}
}
