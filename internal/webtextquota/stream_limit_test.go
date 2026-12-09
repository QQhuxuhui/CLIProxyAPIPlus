package webtextquota

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// TestStreamLimitCountedApartFrom429: an in-stream usage limit is counted in
// its own account fields and minute column, never in the 429 figures, and
// applies a stream_limit cap estimated at now+60m without a window.
func TestStreamLimitCountedApartFrom429(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	now := e.clk.Now()
	until := e.s.OnStreamLimit("acct", now)
	e.s.wg.Wait()
	if !until.Equal(now.Add(time.Hour)) {
		t.Fatalf("until = %v, want now+60m", until)
	}
	c := capOf("acct")
	if c.Source != coreauth.WebTextCapSourceStreamLimit || !c.Until.Equal(until) || !c.StreamHoldUntil.Equal(until) {
		t.Fatalf("cap = %+v", c)
	}
	if e.probe.count() < 1 {
		t.Fatal("no init correction")
	}
	got := e.account("acct")
	if got.CountStreamLimit != 1 || !got.LastStreamLimitAt.Equal(now) || got.Count429 != 0 || !got.Last429At.IsZero() {
		t.Fatalf("account = %+v", got)
	}
	summary := e.s.Summary()
	if summary.StreamLimitLastHour != 1 || summary.Capped429LastHour != 0 || summary.Capped != 1 {
		t.Fatalf("summary stream=%d 429=%d capped=%d", summary.StreamLimitLastHour, summary.Capped429LastHour, summary.Capped)
	}
	last := summary.Trend[len(summary.Trend)-1]
	if last.StreamLimit != 1 || last.Capped429 != 0 {
		t.Fatalf("trend point = %+v", last)
	}
	row := rowFor(t, e.s, "acct")
	if row.CountStreamLimit != 1 || row.LastStreamLimitAt == nil || row.Count429 != 0 || row.CapSource != coreauth.WebTextCapSourceStreamLimit || row.Status != StatusCapped {
		t.Fatalf("row = %+v", row)
	}
	raw, _ := json.Marshal(row)
	for _, field := range []string{`"count_stream_limit":1`, `"last_stream_limit_at":`} {
		if !strings.Contains(string(raw), field) {
			t.Fatalf("row JSON %s lacks %s", raw, field)
		}
	}
	rawSummary, _ := json.Marshal(summary)
	if !strings.Contains(string(rawSummary), `"stream_limit_last_hour":1`) || !strings.Contains(string(rawSummary), `"stream_limit":1`) {
		t.Fatalf("summary JSON lacks the stream limit fields")
	}
}

// TestStreamLimitEstimateUsesWindow: with a current window the cap ends when
// the window ends.
func TestStreamLimitEstimateUsesWindow(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	start := e.clk.Now()
	e.send(authFor("a1", "acct"), 3)
	e.clk.Advance(10 * time.Minute)
	if until := e.s.OnStreamLimit("acct", e.clk.Now()); !until.Equal(start.Add(time.Hour)) {
		t.Fatalf("until = %v, want the window end %v", until, start.Add(time.Hour))
	}
	e.s.wg.Wait()
}

// TestStreamLimitInitCorrection covers D3: stream limit -> valid init
// correction (shortens) -> empty init (ignored: the cap and the local window
// stay), with and without another 429 in between.
func TestStreamLimitInitCorrection(t *testing.T) {
	for _, with429 := range []bool{false, true} {
		t.Run(map[bool]string{false: "plain", true: "with 429"}[with429], func(t *testing.T) {
			e := newEnv(t, newFakeManager(cred("a1", "acct")))
			e.probe.gate = make(chan probeCall)
			t0 := e.clk.Now()
			e.s.OnStreamLimit("acct", t0)
			call := <-e.probe.gate
			resets := t0.Add(20 * time.Minute)
			call.reply <- initReply("acct", "fp-a1", blockedBody(resets))
			if with429 {
				// Wait until the first correction is applied before the 429.
				waitFor(t, func() bool { return capOf("acct").Source == coreauth.WebTextCapSourceInit })
				e.s.OnHourlyCap("acct", e.clk.Now())
			} else {
				waitFor(t, func() bool { return capOf("acct").Source == coreauth.WebTextCapSourceInit })
				e.s.requestCorrection("acct")
			}
			c := capOf("acct")
			if !c.StreamHoldUntil.Equal(resets) {
				t.Fatalf("valid init did not shorten the hold: %+v", c)
			}
			before := e.account("acct")
			if !before.WindowStart.Equal(resets.Add(-time.Hour)) {
				t.Fatalf("window not aligned: %+v", before)
			}
			call = <-e.probe.gate
			call.reply <- initReply("acct", "fp-a1", `{"blocked_features":[]}`)
			e.s.wg.Wait()
			after := capOf("acct")
			if !after.EffectiveUntil().Equal(resets) {
				t.Fatalf("empty init lifted the stream limit: %+v", after)
			}
			got := e.account("acct")
			if !got.WindowStart.Equal(before.WindowStart) || got.Count != before.Count {
				t.Fatalf("empty init cleared the local window: before %+v after %+v", before, got)
			}
			if row := rowFor(t, e.s, "acct"); row.Status != StatusCapped {
				t.Fatalf("row status = %s", row.Status)
			}
		})
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(time.Millisecond)
	}
}

// TestStreamHoldPersistedAndRestored: accounts.dat keeps the hold and the
// counts; after a restart the hold is restored and still blocks an empty init.
func TestStreamHoldPersistedAndRestored(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	t0 := e.clk.Now()
	until := e.s.OnStreamLimit("acct", t0)
	e.s.wg.Wait()
	e.reopen()
	c := capOf("acct")
	if c.Source != coreauth.WebTextCapSourceStreamLimit || !c.StreamHoldUntil.Equal(until) || !c.EffectiveUntil().Equal(until) {
		t.Fatalf("restored cap = %+v", c)
	}
	if got := e.account("acct"); got.CountStreamLimit != 1 || got.Cap == nil || !got.Cap.StreamHoldUntil.Equal(until) {
		t.Fatalf("restored account = %+v", got)
	}
	if summary := e.s.Summary(); summary.StreamLimitLastHour != 1 {
		t.Fatalf("restored history stream limit = %d", summary.StreamLimitLastHour)
	}
	if _, accepted := e.mgr.ApplyCodexWebTextCap(t.Context(), "acct", coreauth.WebTextCapUpdate{Source: coreauth.WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c.Version}); accepted {
		t.Fatal("empty init accepted after restart")
	}
}
