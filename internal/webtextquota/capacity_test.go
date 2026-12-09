package webtextquota

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func assertCapacity(t *testing.T, s *Service, wantUsed int, wantTotal int) Summary {
	t.Helper()
	summary := s.Summary()
	if summary.CapacityTotal == nil {
		t.Fatalf("capacity_total = nil, want %d", wantTotal)
	}
	if summary.CapacityUsed != wantUsed || *summary.CapacityTotal != wantTotal {
		t.Fatalf("capacity = %d / %d, want %d / %d", summary.CapacityUsed, *summary.CapacityTotal, wantUsed, wantTotal)
	}
	return summary
}

func TestCapacitySingleAccountJustCapped(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.send(authFor("a1", "acct"), 75)
	summary := assertCapacity(t, e.s, 75, 75)
	if summary.Capped != 1 || summary.Available != 0 {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestCapacityFullPool(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("b1", "acctB"), cred("c1", "acctC")))
	assertCapacity(t, e.s, 0, 225)
	for _, id := range []string{"a1", "b1", "c1"} {
		e.send(authFor(id, "acct"+strings.ToUpper(id[:1])), 75)
	}
	assertCapacity(t, e.s, 225, 225)
}

func TestCapacityEmptyPool(t *testing.T) {
	e := newEnv(t, newFakeManager())
	assertCapacity(t, e.s, 0, 0)
	data, errMarshal := json.Marshal(e.s.Summary())
	if errMarshal != nil || !strings.Contains(string(data), `"capacity_total":0`) || !strings.Contains(string(data), `"capacity_used":0`) {
		t.Fatalf("json = %s, %v", data, errMarshal)
	}
}

func TestCapacityCapZeroUsesSentLastHour(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	e.send(auth, 10)
	assertCapacity(t, e.s, 10, 75)
	e.capV.Store(0)
	e.s.ConfigChanged()
	e.send(auth, 5)
	summary := e.s.Summary()
	if summary.CapacityTotal != nil || summary.CapacityUsed != 15 || summary.SentLastHour != 15 {
		t.Fatalf("cap 0 capacity = %v / %d, sent %d", summary.CapacityTotal, summary.CapacityUsed, summary.SentLastHour)
	}
	data, _ := json.Marshal(summary)
	if !strings.Contains(string(data), `"capacity_total":null`) || !strings.Contains(string(data), `"capacity_used":15`) {
		t.Fatalf("json = %s", data)
	}
}

func TestCapacityUpstreamCalibration(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("b1", "acctB")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	e.send(authFor("a1", "acctA"), 10)
	e.send(authFor("b1", "acctB"), 5)
	// An upstream 429 on A: consumption elsewhere counts, A is at its cap.
	e.s.OnHourlyCap("acctA", e.clk.Now())
	e.s.wg.Wait()
	assertCapacity(t, e.s, 80, 150)

	// A scan that reports B blocked calibrates its count to the cap.
	resets := e.clk.Now().Add(20 * time.Minute)
	e.probe.fn = func(id string) (ProbeResult, error) {
		if id == "b1" {
			r := initReply("acctB", "fp-b1", blockedBody(resets))
			return r.result, r.err
		}
		return ProbeResult{}, errors.New("init down")
	}
	if _, err := e.s.Scan(t.Context()); err != nil {
		t.Fatal(err)
	}
	e.s.wg.Wait()
	if got := e.account("acctB"); got.Count != 75 {
		t.Fatalf("calibrated B = %+v", got)
	}
	assertCapacity(t, e.s, 150, 150)
}

func TestCapacityRestoredFromSnapshot(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("b1", "acctB")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	e.send(authFor("a1", "acctA"), 30)
	e.s.OnHourlyCap("acctB", e.clk.Now())
	e.s.wg.Wait()
	e.reopen()
	assertCapacity(t, e.s, 105, 150)
}

func TestCapacityCappedOnlyCredentialDisabled(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.send(authFor("a1", "acct"), 75)
	assertCapacity(t, e.s, 75, 75)
	disabled := cred("a1", "acct")
	disabled.Disabled = true
	e.mgr.set(disabled)
	summary := assertCapacity(t, e.s, 0, 0)
	// The cap still decides the displayed status.
	if summary.Capped != 1 {
		t.Fatalf("summary = %+v", summary)
	}
}

func TestCapacityCappedOtherCredentialStillValid(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct"), cred("a2", "acct")))
	e.send(authFor("a1", "acct"), 75)
	disabled := cred("a1", "acct")
	disabled.Disabled = true
	e.mgr.set(disabled, cred("a2", "acct"))
	assertCapacity(t, e.s, 75, 75)
	if _, ok := coreauth.WebTextCapFor("acct"); !ok {
		t.Fatal("account must stay capped")
	}
}
