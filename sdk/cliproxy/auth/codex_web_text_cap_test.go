package auth

import (
	"context"
	"errors"
	"math"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

const webTextCapAliasB = "web-b"

// capTestError mimics webtext.HourlyCapError without importing package webtext.
type capTestError struct {
	key     string
	resetAt time.Time
	applied bool
}

func (e *capTestError) Error() string {
	return `{"error":{"message":"web text hourly message limit reached","type":"rate_limit_error","code":"rate_limit_exceeded"}}`
}
func (e *capTestError) StatusCode() int { return http.StatusTooManyRequests }
func (e *capTestError) QuotaDetail() (cliproxyexecutor.QuotaDetail, bool) {
	return cliproxyexecutor.QuotaDetail{ResetAt: e.resetAt, ReasonCode: WebTextHourlyCapReason}, true
}
func (e *capTestError) RetryAfter() *time.Duration {
	d := time.Until(e.resetAt)
	return &d
}
func (e *capTestError) WebTextCapAccountKey() string { return e.key }
func (e *capTestError) WebTextCapResetAt() time.Time { return e.resetAt }
func (e *capTestError) WebTextCapApplied() bool      { return e.applied }

var _ WebTextCapSignal = (*capTestError)(nil)

// capExecutor fails with a web-text cap error for accounts listed in resetByKey
// and succeeds otherwise. With hook set it applies the cap itself, like the
// webtext quota hook, and reports it as applied.
type capExecutor struct {
	mu         sync.Mutex
	m          *Manager
	hook       bool
	resetByKey map[string]time.Time
	calls      []string
	// source, when set, is the cap source of the returned signal and of the
	// cap the executor applies with hook (default 429).
	source string
}

func (e *capExecutor) Identifier() string { return "codex" }

func (e *capExecutor) run(ctx context.Context, auth *Auth) error {
	key := CodexWebTextAccountKey(auth)
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	resetAt, capped := e.resetByKey[key]
	source := e.source
	e.mu.Unlock()
	if !capped {
		return nil
	}
	if source == "" {
		source = WebTextCapSource429
	}
	if e.hook {
		e.m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: resetAt, Source: source})
	}
	if source == WebTextCapSourceStreamLimit {
		return &streamLimitTestError{capTestError{key: key, resetAt: resetAt, applied: e.hook}}
	}
	return &capTestError{key: key, resetAt: resetAt, applied: e.hook}
}

// streamLimitTestError mimics webtext.HourlyCapError of an in-stream usage
// limit (Source stream_limit).
type streamLimitTestError struct{ capTestError }

func (e *streamLimitTestError) WebTextCapSource() string { return WebTextCapSourceStreamLimit }

func (e *capExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *capExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.run(ctx, auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *capExecutor) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if err := e.run(ctx, auth); err != nil {
		return nil, err
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *capExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) { return auth, nil }

func (e *capExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return e.Execute(ctx, auth, req, opts)
}

func (e *capExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type capFixture struct {
	m    *Manager
	e    *capExecutor
	base string
}

type capFixtureOptions struct {
	pooled      bool
	retryBudget bool
	maxCreds    int
	hook        bool
	// singlePool keeps pooled candidates in one ID-sorted pool for tests
	// that depend on the pick order.
	singlePool bool
}

func setupWebTextCapTest(t *testing.T) {
	t.Helper()
	useCodexWebTextModels(t, webTextTestAlias, webTextCapAliasB)
	ClearWebTextCapsForTest()
	SetWebTextCapObserver(nil)
	t.Cleanup(func() {
		ClearWebTextCapsForTest()
		SetWebTextCapObserver(nil)
	})
}

func newCapFixture(t *testing.T, o capFixtureOptions) *capFixture {
	t.Helper()
	setupWebTextCapTest(t)
	m := NewManager(nil, &FillFirstSelector{}, nil)
	if o.pooled {
		count := 2
		if o.singlePool {
			count = 1
		}
		m.initializeCodexPools(count)
	}
	m.SetConfig(&internalconfig.Config{Codex: internalconfig.CodexConfig{RetryBudget: internalconfig.CodexRetryBudgetConfig{Enable: o.retryBudget}}})
	maxCreds := o.maxCreds
	if maxCreds == 0 {
		maxCreds = 8
	}
	m.SetRetryConfig(0, 0, maxCreds)
	e := &capExecutor{m: m, hook: o.hook, resetByKey: map[string]time.Time{}}
	m.RegisterExecutor(e)
	return &capFixture{m: m, e: e, base: uuid.NewString()}
}

// add registers a codex OAuth credential of account (key suffix) serving models.
func (f *capFixture) add(t *testing.T, suffix, account string, models ...string) string {
	t.Helper()
	id := f.base + "-" + suffix
	a := oauthCodex(id)
	a.Metadata["account_id"] = f.base + "-acct-" + account
	infos := make([]*registry.ModelInfo, 0, len(models))
	for _, model := range models {
		infos = append(infos, &registry.ModelInfo{ID: model})
	}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(id, "codex", infos)
	t.Cleanup(func() { reg.UnregisterClient(id) })
	if _, err := f.m.Register(context.Background(), a); err != nil {
		t.Fatalf("register %s: %v", id, err)
	}
	f.m.RefreshSchedulerEntry(id)
	return id
}

func (f *capFixture) key(account string) string { return f.base + "-acct-" + account }

func (f *capFixture) capOnSend(account string, resetAt time.Time) {
	f.e.mu.Lock()
	f.e.resetByKey[f.key(account)] = resetAt
	f.e.mu.Unlock()
}

func (f *capFixture) capNow(t *testing.T, account string, until time.Time) {
	t.Helper()
	if _, ok := f.m.ApplyCodexWebTextCap(context.Background(), f.key(account), WebTextCapUpdate{Until: until, Source: WebTextCapSource429}); !ok {
		t.Fatalf("cap %s not applied", account)
	}
}

func execWebText(m *Manager, model string, opts cliproxyexecutor.Options) error {
	_, err := m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
	return err
}

func streamWebText(m *Manager, model string, opts cliproxyexecutor.Options) error {
	result, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: model}, opts)
	if err != nil {
		return err
	}
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	return streamErr
}

// requireCapCooldown asserts a model cooldown error whose Retry-After matches want.
func requireCapCooldown(t *testing.T, err error, want time.Time) {
	t.Helper()
	// The internal all-capped cooldown leaves Execute as the public
	// rate_limited error with the configured status and its Retry-After.
	var public *webtextclient.Error
	if !errors.As(err, &public) || public.Code != webtextclient.CodeRateLimited {
		t.Fatalf("error = %T %v, want the public rate_limited error", err, err)
	}
	if statusCodeFromError(err) != webtextclient.DefaultStatus {
		t.Fatalf("status = %d, want %d", statusCodeFromError(err), webtextclient.DefaultStatus)
	}
	header := SafeResponseHeaders(err).Get("Retry-After")
	got, errAtoi := strconv.Atoi(header)
	if errAtoi != nil {
		t.Fatalf("Retry-After = %q", header)
	}
	expected := int(math.Ceil(time.Until(want).Seconds()))
	if got < expected-2 || got > expected+1 {
		t.Fatalf("Retry-After = %d, want about %d", got, expected)
	}
}

func authByID(t *testing.T, m *Manager, id string) *Auth {
	t.Helper()
	a, ok := m.GetByID(id)
	if !ok {
		t.Fatalf("auth %s missing", id)
	}
	return a
}

func TestWebTextCapBlocksOnlyWebTextAliasesOfTheAccount(t *testing.T) {
	setupWebTextCapTest(t)
	now := time.Now()
	acct := "acct-" + uuid.NewString()
	a1 := &Auth{ID: "a1", Provider: "codex", Metadata: map[string]any{"account_id": acct}}
	a2 := &Auth{ID: "a2", Provider: "codex", Metadata: map[string]any{"account_id": " " + acct + " "}}
	other := &Auth{ID: "other", Provider: "codex", Metadata: map[string]any{"account_id": "acct-other"}}
	nonCodex := &Auth{ID: "claude", Provider: "claude", Metadata: map[string]any{"account_id": acct}}
	if CodexWebTextAccountKey(a2) != acct || CodexWebTextAccountKey(&Auth{ID: "x"}) != "x" {
		t.Fatal("account key does not follow account_id / auth ID")
	}
	until := now.Add(40 * time.Minute)
	m := NewManager(nil, nil, nil)
	m.ApplyCodexWebTextCap(context.Background(), acct, WebTextCapUpdate{Until: until, Source: WebTextCapSource429})

	for _, a := range []*Auth{a1, a2} {
		for _, model := range []string{webTextTestAlias, webTextCapAliasB, "WEB-A(high)"} {
			blocked, reason, next := isAuthBlockedForModel(a, model, now)
			if !blocked || reason != blockReasonCooldown || !next.Equal(until) {
				t.Fatalf("%s/%s = %v %v %v, want cooldown until %v", a.ID, model, blocked, reason, next, until)
			}
		}
		for _, model := range []string{internalconfig.DefaultWebImageModel, quotaTextModel, ""} {
			if blocked, _, _ := isAuthBlockedForModel(a, model, now); blocked {
				t.Fatalf("%s/%q blocked by the web-text cap", a.ID, model)
			}
		}
		if blocked, _, _ := isAuthBlockedForModel(a, webTextTestAlias, until.Add(time.Second)); blocked {
			t.Fatalf("%s still blocked after the cap ended", a.ID)
		}
		if blocked, _, _ := isAuthBlockedForModelIgnoringWebTextCap(a, webTextTestAlias, now); blocked {
			t.Fatalf("%s blocked when ignoring the cap", a.ID)
		}
	}
	if blocked, _, _ := isAuthBlockedForModel(other, webTextTestAlias, now); blocked {
		t.Fatal("other account blocked")
	}
	if blocked, _, _ := isAuthBlockedForModel(nonCodex, webTextTestAlias, now); blocked {
		t.Fatal("non-codex credential blocked")
	}
	if !CodexWebLineAuthUsable(&Auth{ID: "img", Provider: "codex", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}, Metadata: map[string]any{"account_id": acct}}, internalconfig.DefaultWebImageModel, now) {
		t.Fatal("web image line lost the capped account")
	}
}

func TestApplyCodexWebTextCapRules(t *testing.T) {
	setupWebTextCapTest(t)
	now := time.Now()
	m := NewManager(nil, nil, nil)
	ctx := context.Background()
	key := "rules-" + uuid.NewString()
	var observed []WebTextCap
	SetWebTextCapObserver(func(k string, c WebTextCap) {
		if k == key {
			// Called outside the table lock: reading it again must not deadlock.
			_, _ = WebTextCapFor(k)
			observed = append(observed, c)
		}
	})

	if WebTextCapVersion(key) != 0 {
		t.Fatal("new key has a version")
	}
	// Non-future 429/local/scan updates are ignored and never clear.
	for _, source := range []string{WebTextCapSource429, WebTextCapSourceLocal} {
		if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(-time.Minute), Source: source}); ok {
			t.Fatalf("%s with a past Until was accepted", source)
		}
	}
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: "bogus"}); ok {
		t.Fatal("unknown source accepted")
	}
	if _, ok := WebTextCapFor(key); ok {
		t.Fatal("ignored updates created an entry")
	}

	c1, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(2 * time.Hour), Source: WebTextCapSource429})
	if !ok || c1.Version == 0 || c1.Source != WebTextCapSource429 {
		t.Fatalf("first 429 = %+v %v", c1, ok)
	}
	// Extend only: an earlier 429/local Until keeps the later cap and version.
	c, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSourceLocal})
	if !ok || !c.Until.Equal(c1.Until) || c.Version != c1.Version || c.Source != WebTextCapSource429 {
		t.Fatalf("shorter local = %+v, want unchanged %+v", c, c1)
	}
	c2, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(3 * time.Hour), Source: WebTextCapSourceLocal})
	if c2.Version <= c1.Version || c2.Source != WebTextCapSourceLocal {
		t.Fatalf("longer local = %+v", c2)
	}
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(-time.Minute), Source: WebTextCapSource429}); ok {
		t.Fatal("past 429 accepted")
	}
	if got, _ := WebTextCapFor(key); !got.Until.Equal(c2.Until) {
		t.Fatal("past 429 changed the cap")
	}

	// init requires a version check, may shorten and keeps the version.
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Minute), Source: WebTextCapSourceInit}); ok {
		t.Fatal("init without version check accepted")
	}
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c1.Version}); ok {
		t.Fatal("init with a stale version accepted")
	}
	c3, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(20 * time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c2.Version})
	if !ok || c3.Version != c2.Version || !c3.Until.Equal(now.Add(20*time.Minute)) || c3.Source != WebTextCapSourceInit {
		t.Fatalf("shortening init = %+v %v", c3, ok)
	}
	c4, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(90 * time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c3.Version})
	if c4.Version != c3.Version || !c4.Until.Equal(now.Add(90*time.Minute)) {
		t.Fatalf("extending init = %+v", c4)
	}

	// scan requires a version check and writes a new version on a match.
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSourceScan}); ok {
		t.Fatal("scan without version check accepted")
	}
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSourceScan, CheckVersion: true, ExpectVersion: 0}); ok {
		t.Fatal("scan expecting no entry accepted on an existing entry")
	}
	c5, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSourceScan, CheckVersion: true, ExpectVersion: c4.Version})
	if !ok || c5.Version <= c4.Version || c5.Source != WebTextCapSourceScan {
		t.Fatalf("scan = %+v %v", c5, ok)
	}
	if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Source: WebTextCapSourceScan, CheckVersion: true, ExpectVersion: c5.Version}); ok {
		t.Fatal("scan with a zero Until accepted")
	}

	// A matching init that reports "not blocked" clears; the entry survives.
	c6, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c5.Version})
	if !ok || !c6.Until.IsZero() || c6.Version <= c5.Version {
		t.Fatalf("clearing init = %+v %v", c6, ok)
	}
	if got, exists := WebTextCapFor(key); !exists || got.Version != c6.Version || WebTextCapVersion(key) != c6.Version {
		t.Fatal("cleared entry was deleted")
	}

	// Observer saw every change, and only changes.
	want := []uint64{c1.Version, c2.Version, c3.Version, c4.Version, c5.Version, c6.Version}
	if len(observed) != len(want) {
		t.Fatalf("observer calls = %d (%+v), want %d", len(observed), observed, len(want))
	}
	for i, v := range want {
		if observed[i].Version != v {
			t.Fatalf("observer[%d] version = %d, want %d", i, observed[i].Version, v)
		}
	}
	if caps := m.CodexWebTextCaps(); caps[key].Version != c6.Version {
		t.Fatalf("CodexWebTextCaps = %+v", caps)
	}
	if n := m.PruneCodexWebTextCaps(time.Now().Add(time.Hour)); n == 0 || WebTextCapVersion(key) != 0 {
		t.Fatal("prune kept a cleared entry")
	}
}

// TestWebTextCapVersionOrdering covers D31/D32: an old scan or init returning
// after newer events must not override them.
func TestWebTextCapVersionOrdering(t *testing.T) {
	setupWebTextCapTest(t)
	m := NewManager(nil, nil, nil)
	ctx := context.Background()
	now := time.Now()

	t.Run("old scan after init clear", func(t *testing.T) {
		key := "order-scan-" + uuid.NewString()
		v0 := WebTextCapVersion(key) // scan starts with no entry
		c429, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSource429})
		if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: c429.Version}); !ok {
			t.Fatal("init clear rejected")
		}
		if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(time.Hour), Source: WebTextCapSourceScan, CheckVersion: true, ExpectVersion: v0}); ok {
			t.Fatal("old scan re-capped a cleared account")
		}
		if got, _ := WebTextCapFor(key); !got.Until.IsZero() {
			t.Fatalf("cap = %+v, want cleared", got)
		}
	})

	t.Run("init returns after a newer 429", func(t *testing.T) {
		key := "order-late-" + uuid.NewString()
		v1, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(60 * time.Minute), Source: WebTextCapSource429})
		v2, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(70 * time.Minute), Source: WebTextCapSource429})
		if _, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(10 * time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: v1.Version}); ok {
			t.Fatal("stale init accepted")
		}
		got, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(30 * time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: v2.Version})
		if !ok || !got.Until.Equal(now.Add(30*time.Minute)) {
			t.Fatalf("follow-up init = %+v %v", got, ok)
		}
	})

	t.Run("init returns before the next 429", func(t *testing.T) {
		key := "order-early-" + uuid.NewString()
		v1, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(60 * time.Minute), Source: WebTextCapSource429})
		corrected, ok := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(20 * time.Minute), Source: WebTextCapSourceInit, CheckVersion: true, ExpectVersion: v1.Version})
		if !ok || corrected.Version != v1.Version {
			t.Fatalf("init = %+v %v", corrected, ok)
		}
		next, _ := m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: now.Add(25 * time.Minute), Source: WebTextCapSource429})
		if next.Version <= v1.Version || !next.Until.Equal(now.Add(25*time.Minute)) {
			t.Fatalf("later 429 = %+v", next)
		}
	})
}

func TestRestoreCodexWebTextCaps(t *testing.T) {
	setupWebTextCapTest(t)
	m := NewManager(nil, nil, nil)
	now := time.Now()
	calls := 0
	SetWebTextCapObserver(func(string, WebTextCap) { calls++ })
	at := now.Add(-10 * time.Minute).UTC()
	future := "restore-future-" + uuid.NewString()
	past := "restore-past-" + uuid.NewString()
	m.RestoreCodexWebTextCaps(map[string]WebTextCap{
		future: {Until: now.Add(30 * time.Minute), Source: WebTextCapSourceInit, At: at, Version: 99},
		past:   {Until: now.Add(-time.Minute), Source: WebTextCapSource429, At: at},
	})
	got, ok := WebTextCapFor(future)
	if !ok || got.Source != WebTextCapSourceInit || !got.At.Equal(at) || got.Version == 0 || got.Version == 99 {
		t.Fatalf("restored = %+v %v", got, ok)
	}
	if _, ok := WebTextCapFor(past); ok {
		t.Fatal("expired cap restored")
	}
	if calls != 0 {
		t.Fatalf("restore called the observer %d times", calls)
	}
	if blocked, _, _ := isAuthBlockedForModel(&Auth{ID: future, Provider: "codex"}, webTextTestAlias, now); !blocked {
		t.Fatal("restored cap does not block")
	}
}

// TestWebTextCapSchedulerFollowsAccount covers scheduler refresh on change,
// credentials registered or reloaded while capped, and clearing.
func TestWebTextCapSchedulerFollowsAccount(t *testing.T) {
	for _, pooled := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "pool"}[pooled], func(t *testing.T) {
			f := newCapFixture(t, capFixtureOptions{pooled: pooled, singlePool: true})
			a1 := f.add(t, "a1", "a", webTextTestAlias, internalconfig.DefaultWebImageModel)
			ctx := context.Background()
			if got, err := f.m.SelectAuth(ctx, "codex", webTextTestAlias, cliproxyexecutor.Options{}); err != nil || got.ID != a1 {
				t.Fatalf("before cap: %v %v", got, err)
			}
			f.capNow(t, "a", time.Now().Add(time.Hour))
			if got, err := f.m.SelectAuth(ctx, "codex", webTextTestAlias, cliproxyexecutor.Options{}); err == nil {
				t.Fatalf("capped account selected: %s", got.ID)
			}
			if got, err := f.m.SelectAuth(ctx, "codex", internalconfig.DefaultWebImageModel, cliproxyexecutor.Options{}); err != nil || got.ID != a1 {
				t.Fatalf("web image lost the capped account: %v %v", got, err)
			}
			// A new credential of the capped account and a reload stay capped.
			f.add(t, "a2", "a", webTextTestAlias)
			reloaded := authByID(t, f.m, a1)
			reloaded.Label = "reloaded"
			if _, err := f.m.Update(ctx, reloaded); err != nil {
				t.Fatal(err)
			}
			f.m.RefreshSchedulerEntry(a1)
			if got, err := f.m.SelectAuth(ctx, "codex", webTextTestAlias, cliproxyexecutor.Options{}); err == nil {
				t.Fatalf("capped account selected after reload/registration: %s", got.ID)
			}
			b := f.add(t, "b", "b", webTextTestAlias)
			if got, err := f.m.SelectAuth(ctx, "codex", webTextTestAlias, cliproxyexecutor.Options{}); err != nil || got.ID != b {
				t.Fatalf("healthy account not selected: %v %v", got, err)
			}
			if _, ok := f.m.ClearCodexWebTextCap(f.key("a")); !ok {
				t.Fatal("clear failed")
			}
			if got, err := f.m.SelectAuth(ctx, "codex", webTextTestAlias, cliproxyexecutor.Options{}); err != nil || got.ID != a1 {
				t.Fatalf("cleared account not selected: %v %v", got, err)
			}
		})
	}
}

// TestWebTextCapResultSkipsModelBackoff covers the MarkResult path: the cap
// signal cools every credential of the account for every web-text alias, the
// sibling credential is skipped, and no per-model state or LastError is written.
func TestWebTextCapResultSkipsModelBackoff(t *testing.T) {
	for _, hook := range []bool{false, true} {
		for _, pooled := range []bool{false, true} {
			name := map[bool]string{false: "fallback", true: "hook"}[hook] + "/" + map[bool]string{false: "legacy", true: "pool"}[pooled]
			t.Run(name, func(t *testing.T) {
				f := newCapFixture(t, capFixtureOptions{pooled: pooled, hook: hook})
				a1 := f.add(t, "a1", "a", webTextTestAlias, webTextCapAliasB, internalconfig.DefaultWebImageModel, quotaTextModel)
				a2 := f.add(t, "a2", "a", webTextTestAlias, webTextCapAliasB)
				b := f.add(t, "b", "b", webTextTestAlias)
				resetAt := time.Now().Add(45 * time.Minute)
				f.capOnSend("a", resetAt)
				if err := execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}); err != nil {
					t.Fatalf("execute: %v", err)
				}
				// Pools do not order credentials, so either sibling may go first;
				// the other one must be skipped once the account is capped.
				calls := f.e.Calls()
				if len(calls) != 2 || (calls[0] != a1 && calls[0] != a2) || calls[1] != b {
					t.Fatalf("calls = %v, want one of [%s %s] then %s", calls, a1, a2, b)
				}
				got, ok := WebTextCapFor(f.key("a"))
				if !ok || !got.Until.Equal(resetAt) || got.Source != WebTextCapSource429 {
					t.Fatalf("cap = %+v %v", got, ok)
				}
				now := time.Now()
				for _, id := range []string{a1, a2} {
					a := authByID(t, f.m, id)
					for _, model := range []string{webTextTestAlias, webTextCapAliasB} {
						if blocked, _, _ := isAuthBlockedForModel(a, model, now); !blocked {
							t.Fatalf("%s/%s not capped", id, model)
						}
					}
				}
				first := authByID(t, f.m, calls[0])
				if first.LastError != nil || first.Quota.Exceeded || first.Failed != 1 {
					t.Fatalf("auth state touched: lastErr=%v quota=%+v failed=%d", first.LastError, first.Quota, first.Failed)
				}
				for model, state := range first.ModelStates {
					if state != nil && (state.Unavailable || state.Quota.Exceeded || !state.NextRetryAfter.IsZero()) {
						t.Fatalf("per-model backoff written for %s: %+v", model, state)
					}
				}
				for _, model := range []string{internalconfig.DefaultWebImageModel, quotaTextModel} {
					if blocked, _, _ := isAuthBlockedForModel(first, model, now); blocked {
						t.Fatalf("%s blocked by the web-text cap", model)
					}
				}
			})
		}
	}
}

func TestWebTextCapSignalOnNonWebTextModelIsOrdinary(t *testing.T) {
	setupWebTextCapTest(t)
	m, id := newQuotaDomainManager(t, "codex", map[string]any{"account_id": "img-" + uuid.NewString()})
	key := CodexWebTextAccountKey(authByID(t, m, id))
	result := Result{AuthID: id, Provider: "codex", Model: internalconfig.DefaultWebImageModel, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit"}}
	fillQuotaHints(&result, &capTestError{key: key, resetAt: time.Now().Add(time.Hour)})
	m.MarkResult(context.Background(), result)
	if _, ok := WebTextCapFor(key); ok {
		t.Fatal("web image result applied a web-text cap")
	}
	if state := authByID(t, m, id).ModelStates[internalconfig.DefaultWebImageModel]; state == nil || !state.Quota.Exceeded {
		t.Fatalf("web image 429 lost its ordinary cooldown: %+v", state)
	}

	// A QuotaDetail reason alone (no signal) still skips per-model backoff.
	detail := cliproxyexecutor.QuotaDetail{ReasonCode: WebTextHourlyCapReason, ResetAt: time.Now().Add(time.Hour)}
	m.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: webTextTestAlias, QuotaDetail: &detail, Error: &Error{HTTPStatus: http.StatusTooManyRequests, Message: "limit"}})
	if state := authByID(t, m, id).ModelStates[webTextTestAlias]; state != nil && state.Quota.Exceeded {
		t.Fatalf("reason code alone wrote per-model backoff: %+v", state)
	}
}

// TestWebTextFinalErrorMapping covers spec D21/D35 for Execute and ExecuteStream.
func TestWebTextFinalErrorMapping(t *testing.T) {
	runners := map[string]func(*Manager, string, cliproxyexecutor.Options) error{"execute": execWebText, "stream": streamWebText}
	for runnerName, run := range runners {
		for _, pooled := range []bool{false, true} {
			for _, budget := range []bool{false, true} {
				name := runnerName + "/" + map[bool]string{false: "legacy", true: "pool"}[pooled] + "/" + map[bool]string{false: "nobudget", true: "budget"}[budget]
				t.Run(name+"/exhausted", func(t *testing.T) {
					f := newCapFixture(t, capFixtureOptions{pooled: pooled, retryBudget: budget})
					f.add(t, "a", "a", webTextTestAlias)
					f.add(t, "b", "b", webTextTestAlias)
					earliest := time.Now().Add(30 * time.Minute)
					f.capOnSend("a", time.Now().Add(50*time.Minute))
					f.capOnSend("b", earliest)
					err := run(f.m, webTextTestAlias, cliproxyexecutor.Options{})
					requireCapCooldown(t, err, earliest)
					if calls := f.e.Calls(); len(calls) != 2 {
						t.Fatalf("calls = %v, want both accounts once", calls)
					}
				})
				t.Run(name+"/capped-from-start", func(t *testing.T) {
					f := newCapFixture(t, capFixtureOptions{pooled: pooled, retryBudget: budget})
					f.add(t, "a", "a", webTextTestAlias)
					f.add(t, "b", "b", webTextTestAlias)
					earliest := time.Now().Add(10 * time.Minute)
					f.capNow(t, "a", earliest)
					f.capNow(t, "b", time.Now().Add(40*time.Minute))
					err := run(f.m, webTextTestAlias, cliproxyexecutor.Options{})
					requireCapCooldown(t, err, earliest)
					if calls := f.e.Calls(); len(calls) != 0 {
						t.Fatalf("calls = %v, want none", calls)
					}
				})
			}
		}
	}
}

func TestWebTextFinalErrorMappingCount(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{})
	f.add(t, "a", "a", webTextTestAlias)
	until := time.Now().Add(20 * time.Minute)
	f.capNow(t, "a", until)
	_, err := f.m.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
	requireCapCooldown(t, err, until)
}

// TestWebTextFinalErrorSingleCredentialRetry covers retry budget off with
// maxRetryCredentials=1: mapping only when no untried healthy account remains.
func TestWebTextFinalErrorSingleCredentialRetry(t *testing.T) {
	for _, pooled := range []bool{false, true} {
		t.Run(map[bool]string{false: "legacy", true: "pool"}[pooled], func(t *testing.T) {
			t.Run("only account just capped", func(t *testing.T) {
				f := newCapFixture(t, capFixtureOptions{pooled: pooled, maxCreds: 1})
				f.add(t, "a", "a", webTextTestAlias)
				resetAt := time.Now().Add(35 * time.Minute)
				f.capOnSend("a", resetAt)
				requireCapCooldown(t, execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}), resetAt)
			})
			t.Run("untried healthy account remains", func(t *testing.T) {
				f := newCapFixture(t, capFixtureOptions{pooled: pooled, maxCreds: 1, singlePool: true})
				a := f.add(t, "a", "a", webTextTestAlias)
				f.add(t, "b", "b", webTextTestAlias)
				f.capOnSend("a", time.Now().Add(35*time.Minute))
				// Internally the original cap error is kept (no all-capped
				// cooldown); publicly the retries ran out while a healthy
				// candidate remains, so it is model_unavailable (spec D6).
				err := execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{})
				var public *webtextclient.Error
				if !errors.As(err, &public) || public.Code != webtextclient.CodeModelUnavailable || public.RetryAfter != nil {
					t.Fatalf("error = %T %v, want the public model_unavailable error", err, err)
				}
				if calls := f.e.Calls(); len(calls) != 1 || calls[0] != a {
					t.Fatalf("calls = %v", calls)
				}
			})
		})
	}
}

// TestWebTextFinalErrorCandidateSet: the candidate set is the request's real
// selection set (pinned auth, model support), ignoring only the cap.
func TestWebTextFinalErrorCandidateSet(t *testing.T) {
	t.Run("pinned capped auth", func(t *testing.T) {
		f := newCapFixture(t, capFixtureOptions{})
		a := f.add(t, "a", "a", webTextTestAlias)
		f.add(t, "b", "b", webTextTestAlias)
		until := time.Now().Add(25 * time.Minute)
		f.capNow(t, "a", until)
		opts := cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.PinnedAuthMetadataKey: a}}
		requireCapCooldown(t, execWebText(f.m, webTextTestAlias, opts), until)
	})
	t.Run("healthy account serving another alias only", func(t *testing.T) {
		f := newCapFixture(t, capFixtureOptions{})
		f.add(t, "a", "a", webTextTestAlias)
		f.add(t, "c", "c", webTextCapAliasB)
		until := time.Now().Add(15 * time.Minute)
		f.capNow(t, "a", until)
		requireCapCooldown(t, execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}), until)
	})
	t.Run("routable uncapped account keeps the original error", func(t *testing.T) {
		f := newCapFixture(t, capFixtureOptions{maxCreds: 1})
		f.add(t, "a", "a", webTextTestAlias)
		f.add(t, "b", "b", webTextTestAlias)
		f.capNow(t, "a", time.Now().Add(15*time.Minute))
		if err := execWebText(f.m, webTextTestAlias, cliproxyexecutor.Options{}); err != nil {
			t.Fatalf("healthy account not used: %v", err)
		}
		if got, _ := f.m.webTextCandidatesAllCapped(context.Background(), []string{"codex"}, webTextTestAlias, cliproxyexecutor.Options{}, time.Now()); !got.IsZero() {
			t.Fatal("candidate set ignored the healthy account")
		}
	})
	t.Run("non web-text model is never mapped", func(t *testing.T) {
		f := newCapFixture(t, capFixtureOptions{})
		f.add(t, "a", "a", webTextTestAlias)
		f.capNow(t, "a", time.Now().Add(15*time.Minute))
		orig := &Error{Code: "auth_not_found", Message: "no auth available"}
		if got := f.m.webTextFinalError(context.Background(), []string{"codex"}, internalconfig.DefaultWebImageModel, cliproxyexecutor.Options{}, orig); got != orig {
			t.Fatalf("web image error mapped: %v", got)
		}
	})
}

// TestCodexFinalErrorUsesWebTextCapTable: pooled credentials live outside
// m.auths, so the web-text deadline must come from the cap table.
func TestCodexFinalErrorUsesWebTextCapTable(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{pooled: true, retryBudget: true})
	a := f.add(t, "a", "a", webTextTestAlias)
	until := time.Now().Add(33 * time.Minute)
	f.capNow(t, "a", until)
	b := &codexRetryBudget{now: time.Now, deadline: time.Now().Add(time.Minute), attempted: map[string]struct{}{a: {}}, quota: true, quotaError: &capTestError{key: f.key("a"), resetAt: until}}
	err := f.m.codexFinalError(b, webTextTestAlias, errors.New("fallback"))
	var final *codexRetryFinalError
	if !errors.As(err, &final) {
		t.Fatalf("error = %T %v", err, err)
	}
	if diff := final.delay - time.Until(until); diff > 2*time.Second || diff < -2*time.Second {
		t.Fatalf("delay = %v, want about %v", final.delay, time.Until(until))
	}
}

func TestCodexWebTextCredentials(t *testing.T) {
	f := newCapFixture(t, capFixtureOptions{pooled: true})
	ok := f.add(t, "ok", "a", webTextTestAlias, webTextCapAliasB, internalconfig.DefaultWebImageModel)
	none := f.add(t, "none", "n", internalconfig.DefaultWebImageModel)
	revoked := oauthCodex(f.base + "-revoked")
	revoked.Metadata["account_id"] = f.key("r")
	revoked.CredentialRevoked = true
	expired := oauthCodex(f.base + "-expired")
	expired.Metadata["expired"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
	apiKey := &Auth{ID: f.base + "-apikey", Provider: "codex", Attributes: map[string]string{AttributeAPIKey: "k"}}
	other := &Auth{ID: f.base + "-claude", Provider: "claude", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	for _, a := range []*Auth{revoked, expired, apiKey, other} {
		registry.GetGlobalRegistry().RegisterClient(a.ID, a.Provider, []*registry.ModelInfo{{ID: webTextTestAlias}})
		id := a.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(id) })
		if _, err := f.m.Register(context.Background(), a); err != nil {
			t.Fatal(err)
		}
	}
	f.capNow(t, "a", time.Now().Add(time.Hour))

	byID := map[string]CodexWebTextCredential{}
	for _, c := range f.m.CodexWebTextCredentials() {
		byID[c.ID] = c
	}
	if _, listed := byID[apiKey.ID]; listed {
		t.Fatal("API-key credential listed")
	}
	if _, listed := byID[other.ID]; listed {
		t.Fatal("non-codex credential listed")
	}
	c := byID[ok]
	if c.AccountKey != f.key("a") || c.WebTextAliases != 2 || !c.Usable || c.Invalid || c.Disabled || c.TokenExpired || len(c.Fingerprint) != 16 {
		t.Fatalf("healthy capped credential = %+v (usable must ignore the cap)", c)
	}
	if c.Name == "" {
		t.Fatal("empty name")
	}
	if c := byID[none]; c.WebTextAliases != 0 || c.Usable {
		t.Fatalf("credential without aliases = %+v", c)
	}
	if c := byID[revoked.ID]; !c.Invalid || c.Usable {
		t.Fatalf("revoked credential = %+v", c)
	}
	if c := byID[expired.ID]; !c.TokenExpired || c.Usable {
		t.Fatalf("expired credential = %+v", c)
	}
	if !f.m.WebTextLineActive() {
		t.Fatal("line inactive with aliases published")
	}
	SetCodexWebTextModels(nil)
	if f.m.WebTextLineActive() {
		t.Fatal("line active without aliases")
	}
}

func TestCodexWebTextCredentialsSkippedWhenLineOff(t *testing.T) {
	SetCodexWebTextModels(nil)
	m := NewManager(nil, nil, nil)
	if got := m.CodexWebTextCredentials(); got != nil {
		t.Fatalf("expected no credentials with the web text line off, got %d", len(got))
	}
}
