package auth

import (
	"context"
	"errors"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// useWebTextCapClock pins the cap table clock to *now for the test.
func useWebTextCapClock(t *testing.T, now *time.Time) {
	t.Helper()
	previous := webTextCapNow
	webTextCapNow = func() time.Time { return *now }
	t.Cleanup(func() { webTextCapNow = previous })
}

func applyCap(t *testing.T, m *Manager, key string, u WebTextCapUpdate) (WebTextCap, bool) {
	t.Helper()
	return m.ApplyCodexWebTextCap(context.Background(), key, u)
}

// TestWebTextStreamHoldSurvivesEmptyInit covers spec §4.1 (D3): a stream
// limit sets the hold, a valid init resets_after shortens it, an empty init
// inside the hold is ignored and not accepted, with and without a 429 in
// between; the effective end is max(Until, StreamHoldUntil).
func TestWebTextStreamHoldSurvivesEmptyInit(t *testing.T) {
	for _, with429 := range []bool{false, true} {
		name := map[bool]string{false: "plain", true: "with 429 in between"}[with429]
		t.Run(name, func(t *testing.T) {
			f := newCapFixture(t, capFixtureOptions{})
			a := f.add(t, "a", "a", webTextTestAlias)
			key := f.key("a")
			now := time.Now()
			useWebTextCapClock(t, &now)

			limitUntil := now.Add(60 * time.Minute)
			c, ok := applyCap(t, f.m, key, WebTextCapUpdate{Until: limitUntil, Source: WebTextCapSourceStreamLimit})
			if !ok || c.Source != WebTextCapSourceStreamLimit || !c.Until.Equal(limitUntil) || !c.StreamHoldUntil.Equal(limitUntil) {
				t.Fatalf("stream limit = %+v accepted=%v", c, ok)
			}

			// Valid init correction: Until and the hold move to resets_after.
			resets := now.Add(20 * time.Minute)
			c, ok = applyCap(t, f.m, key, WebTextCapUpdate{Until: resets, Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c.Version})
			if !ok || !c.Until.Equal(resets) || !c.StreamHoldUntil.Equal(resets) || !c.EffectiveUntil().Equal(resets) {
				t.Fatalf("valid init = %+v accepted=%v", c, ok)
			}
			want := resets
			if with429 {
				later := now.Add(45 * time.Minute)
				c, ok = applyCap(t, f.m, key, WebTextCapUpdate{Until: later, Source: WebTextCapSource429})
				if !ok || c.Source != WebTextCapSource429 || !c.StreamHoldUntil.Equal(resets) || !c.EffectiveUntil().Equal(later) {
					t.Fatalf("429 dropped the hold: %+v", c)
				}
				want = later
			}

			// Empty init (not blocked) inside the hold: ignored, not accepted.
			before := c
			c, ok = applyCap(t, f.m, key, WebTextCapUpdate{Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c.Version})
			if ok || c != before {
				t.Fatalf("empty init during the hold = %+v accepted=%v, want ignored", c, ok)
			}
			if blocked, _, next := isAuthBlockedForModel(authByID(t, f.m, a), webTextTestAlias, now); !blocked || !next.Equal(want) {
				t.Fatalf("selection: blocked=%v next=%v, want blocked until %v", blocked, next, want)
			}

			// Once the hold is over an empty init clears as before.
			now = want.Add(time.Second)
			c, ok = applyCap(t, f.m, key, WebTextCapUpdate{Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c.Version})
			if !ok || !c.EffectiveUntil().IsZero() {
				t.Fatalf("empty init after the hold = %+v accepted=%v, want cleared", c, ok)
			}
		})
	}
}

// TestWebTextStreamHoldKeptByOtherSources: 429, local and a shorter stream
// limit never drop or shorten the hold; only a valid init/scan shortens it.
func TestWebTextStreamHoldKeptByOtherSources(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{})
	f.add(t, "a", "a", webTextTestAlias)
	key := f.key("a")
	now := time.Now()
	useWebTextCapClock(t, &now)
	hold := now.Add(50 * time.Minute)
	applyCap(t, f.m, key, WebTextCapUpdate{Until: hold, Source: WebTextCapSourceStreamLimit})
	for _, u := range []WebTextCapUpdate{
		{Until: now.Add(10 * time.Minute), Source: WebTextCapSourceLocal},
		{Until: now.Add(70 * time.Minute), Source: WebTextCapSource429},
		{Until: now.Add(5 * time.Minute), Source: WebTextCapSourceStreamLimit},
	} {
		c, _ := applyCap(t, f.m, key, u)
		if !c.StreamHoldUntil.Equal(hold) {
			t.Fatalf("%s update changed the hold: %+v", u.Source, c)
		}
	}
	// A later stream limit extends the hold.
	later := now.Add(90 * time.Minute)
	if c, _ := applyCap(t, f.m, key, WebTextCapUpdate{Until: later, Source: WebTextCapSourceStreamLimit}); !c.StreamHoldUntil.Equal(later) {
		t.Fatalf("later stream limit did not extend the hold: %+v", c)
	}
	// A valid scan shortens it.
	scanUntil := now.Add(15 * time.Minute)
	c, _ := WebTextCapFor(key)
	if c, ok := applyCap(t, f.m, key, WebTextCapUpdate{Until: scanUntil, Source: WebTextCapSourceScan, CheckVersion: true, ExpectVersion: c.Version}); !ok || !c.StreamHoldUntil.Equal(scanUntil) {
		t.Fatalf("scan = %+v accepted=%v", c, ok)
	}
}

// TestWebTextStreamHoldRestore: the hold is restored from persisted state and
// keeps the empty init out after a restart.
func TestWebTextStreamHoldRestore(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{})
	f.add(t, "a", "a", webTextTestAlias)
	key := f.key("a")
	now := time.Now()
	useWebTextCapClock(t, &now)
	hold := now.Add(30 * time.Minute)
	f.m.RestoreCodexWebTextCaps(map[string]WebTextCap{key: {Until: now.Add(-time.Minute), StreamHoldUntil: hold, Source: WebTextCapSourceStreamLimit, At: now}})
	c, ok := WebTextCapFor(key)
	if !ok || !c.StreamHoldUntil.Equal(hold) || !c.EffectiveUntil().Equal(hold) {
		t.Fatalf("restored = %+v", c)
	}
	if _, accepted := applyCap(t, f.m, key, WebTextCapUpdate{Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c.Version}); accepted {
		t.Fatal("empty init accepted during a restored hold")
	}
}

// TestWebTextStreamLimitFallbackWithoutHook covers the no-hook path: the
// conductor fallback writes the signal's source (stream_limit, with its
// hold) instead of a fixed 429, and selection then excludes every credential
// of the account.
func TestWebTextStreamLimitFallbackWithoutHook(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{})
	a1 := f.add(t, "a1", "a", webTextTestAlias)
	a2 := f.add(t, "a2", "a", webTextTestAlias)
	b := f.add(t, "b", "b", webTextTestAlias)
	f.e.source = WebTextCapSourceStreamLimit
	resetAt := time.Now().Add(40 * time.Minute)
	f.capOnSend("a", resetAt)

	if err := execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("first request: %v", err)
	}
	if calls := f.e.Calls(); len(calls) != 2 || calls[0] != a1 || calls[1] != b {
		t.Fatalf("calls = %v, want [a1 b]", calls)
	}
	c, ok := WebTextCapFor(f.key("a"))
	if !ok || c.Source != WebTextCapSourceStreamLimit || !c.StreamHoldUntil.Equal(resetAt) {
		t.Fatalf("fallback cap = %+v, want stream_limit with its hold", c)
	}
	for i := 0; i < 3; i++ {
		if err := execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	for _, call := range f.e.Calls()[2:] {
		if call == a1 || call == a2 {
			t.Fatalf("capped account picked again: calls = %v", f.e.Calls())
		}
	}
}

// streamLimitApplyingExecutor applies the stream limit through the context,
// like the web text executor without a quota hook, and then fails the
// attempt with a cancellation (the client went away on the limit frame).
type streamLimitApplyingExecutor struct {
	capExecutor
	viaManager bool
	until      time.Time
}

func (e *streamLimitApplyingExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	_, e.viaManager = ApplyCodexWebTextStreamLimit(ctx, CodexWebTextAccountKey(auth), e.until)
	return cliproxyexecutor.Response{}, context.Canceled
}

// TestApplyCodexWebTextStreamLimitUsesRequestManager: the Manager running a
// codex request is reachable from the executor context, so the cap applies
// (and refreshes selection) even when the attempt ends with a cancellation.
func TestApplyCodexWebTextStreamLimitUsesRequestManager(t *testing.T) {
	setupWebTextCapTest(t)
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetConfig(&internalconfig.Config{})
	e := &streamLimitApplyingExecutor{until: time.Now().Add(time.Hour)}
	m.RegisterExecutor(e)
	f := &capFixture{m: m, e: &e.capExecutor, base: "sl-" + time.Now().Format("150405.000000000")}
	a := f.add(t, "a", "a", webTextTestAlias)
	_ = execWebText(m, webTextTestAlias, cliproxyexecutor.Options{})
	if !e.viaManager {
		t.Fatal("executor context carries no Manager")
	}
	c, _ := WebTextCapFor(f.key("a"))
	if c.Source != WebTextCapSourceStreamLimit || !c.StreamHoldUntil.Equal(e.until) {
		t.Fatalf("cap = %+v", c)
	}
	if blocked, _, _ := isAuthBlockedForModel(authByID(t, m, a), webTextTestAlias, time.Now()); !blocked {
		t.Fatal("account still selectable after the stream limit")
	}

	// Without a Manager in the context the shared table is still updated.
	key := "no-manager-" + f.base
	if _, via := ApplyCodexWebTextStreamLimit(context.Background(), key, e.until); via {
		t.Fatal("reported a Manager without one")
	}
	if c, ok := WebTextCapFor(key); !ok || !c.StreamHoldUntil.Equal(e.until) {
		t.Fatalf("table not updated without a Manager: %+v", c)
	}
}

// TestWebTextAccountLimitPublicClass covers spec §4.1 D6 for the pre-commit
// account-limit branch plus the unchanged pool-concurrency case.
func TestWebTextAccountLimitPublicClass(t *testing.T) {
	for _, stream := range []bool{false, true} {
		run := execWebText
		if stream {
			run = streamWebText
		}
		mode := map[bool]string{false: "execute", true: "stream"}[stream]

		t.Run(mode+"/retry budget exhausted with a healthy candidate", func(t *testing.T) {
			f := newCapFixture(t, capFixtureOptions{retryBudget: true})
			f.m.SetConfig(&internalconfig.Config{Codex: internalconfig.CodexConfig{RetryBudget: internalconfig.CodexRetryBudgetConfig{Enable: true, MaxAccounts: 1}}})
			t.Cleanup(func() { setCodexRetryBudgetLimits(0, 0) })
			a := f.add(t, "a", "a", webTextTestAlias)
			f.add(t, "b", "b", webTextTestAlias)
			f.e.source = WebTextCapSourceStreamLimit
			f.capOnSend("a", time.Now().Add(30*time.Minute))
			err := run(f.m, webTextTestAlias, cliproxyexecutor.Options{})
			var public *webtextclient.Error
			if !errors.As(err, &public) || public.Code != webtextclient.CodeModelUnavailable || public.RetryAfter != nil {
				t.Fatalf("error = %T %v, want model_unavailable without Retry-After", err, err)
			}
			if calls := f.e.Calls(); len(calls) != 1 || calls[0] != a {
				t.Fatalf("calls = %v, want only the limited account", calls)
			}
		})

		t.Run(mode+"/every candidate capped", func(t *testing.T) {
			f := newCapFixture(t, capFixtureOptions{retryBudget: true})
			f.add(t, "a", "a", webTextTestAlias)
			f.add(t, "b", "b", webTextTestAlias)
			f.e.source = WebTextCapSourceStreamLimit
			earliest := time.Now().Add(20 * time.Minute)
			f.capOnSend("a", time.Now().Add(50*time.Minute))
			f.capOnSend("b", earliest)
			requireCapCooldown(t, run(f.m, webTextTestAlias, cliproxyexecutor.Options{}), earliest)
		})

		t.Run(mode+"/every candidate busy", func(t *testing.T) {
			useCodexWebTextModels(t, webTextTestAlias)
			executor := &localTerminalExecutor{}
			m, ids, _ := newWebTextBusyManager(t, executor, 2, true, 2)
			executor.errByAuth = map[string]error{ids[0]: busyCapacityTestError{}, ids[1]: busyCapacityTestError{}}
			_, err := runWebTextRequest(m, stream)
			if retryAfter := requirePublicWebTextError(t, err, webtextclient.CodeRateLimited, webtextclient.DefaultStatus); retryAfter != "1" {
				t.Fatalf("Retry-After = %q, want 1", retryAfter)
			}
		})
	}
}
