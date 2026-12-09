package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// windowClock is a controllable clock for the Codex retry budget.
type windowClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *windowClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *windowClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// revokedTestError is the upstream 401 token_revoked of a web conversation open.
type revokedTestError struct{}

func (revokedTestError) Error() string {
	return `web conversation bootstrap returned status 401 (token_revoked): {"error":{"code":"token_revoked","message":"token revoked"}}`
}
func (revokedTestError) StatusCode() int { return http.StatusUnauthorized }

// overloadTestError is a retryable upstream failure of a web conversation.
type overloadTestError struct{}

func (overloadTestError) Error() string {
	return `web conversation conversation returned status 502 (stream_error)`
}
func (overloadTestError) StatusCode() int { return http.StatusBadGateway }

// windowStep is the behaviour of one executor call on an account.
type windowStep func(ctx context.Context) error

// windowExecutor runs the scripted step of each account and records calls.
type windowExecutor struct {
	mu    sync.Mutex
	steps map[string]windowStep
	calls []string
}

func (e *windowExecutor) Identifier() string { return "codex" }

func (e *windowExecutor) run(ctx context.Context, auth *Auth) error {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	step := e.steps[auth.ID]
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if step == nil {
		return nil
	}
	return step(ctx)
}

func (e *windowExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *windowExecutor) Execute(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.run(ctx, auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *windowExecutor) ExecuteStream(ctx context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	if err := e.run(ctx, auth); err != nil {
		return nil, err
	}
	ch := make(chan cliproxyexecutor.StreamChunk, 1)
	ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *windowExecutor) Refresh(_ context.Context, _ *Auth) (*Auth, error) {
	return nil, errors.New("refresh_token_reused")
}

func (e *windowExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *windowExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type windowFixture struct {
	m     *Manager
	e     *windowExecutor
	ids   []string
	clock *windowClock
}

// newWindowFixture builds a real Manager with CPA1's Codex settings
// (codex.retry-budget.enable and codex.pools.enable true, Home off) and three
// OAuth accounts A, B, C serving the web-text alias.
func newWindowFixture(t *testing.T, maxRetryCredentials int) *windowFixture {
	t.Helper()
	useCodexWebTextModels(t, webTextTestAlias)
	ClearWebTextCapsForTest()
	t.Cleanup(ClearWebTextCapsForTest)
	m := NewManager(nil, &FillFirstSelector{}, nil)
	m.SetConfig(&internalconfig.Config{Codex: internalconfig.CodexConfig{
		RetryBudget: internalconfig.CodexRetryBudgetConfig{Enable: true},
		Pools:       internalconfig.CodexPoolsConfig{Enable: true},
	}})
	m.SetRetryConfig(0, 0, maxRetryCredentials)
	e := &windowExecutor{steps: map[string]windowStep{}}
	m.RegisterExecutor(e)
	base := uuid.NewString()
	reg := registry.GetGlobalRegistry()
	var ids []string
	for _, suffix := range []string{"a", "b", "c"} {
		id := base + "-" + suffix
		a := &Auth{ID: id, Provider: "codex", Status: StatusActive, Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}, Metadata: map[string]any{
			"type": "codex", "access_token": "t-" + suffix, "refresh_token": "rt-" + suffix, "account_id": base + "-acct-" + suffix,
		}}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: webTextTestAlias}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatalf("register %s: %v", id, err)
		}
		m.RefreshSchedulerEntry(id)
		ids = append(ids, id)
	}
	return &windowFixture{m: m, e: e, ids: ids, clock: &windowClock{now: time.Now()}}
}

// budgetContext is the handler's Codex retry budget (default 20 s window)
// running on the fixture clock.
func (f *windowFixture) budgetContext() context.Context {
	accounts, window := currentCodexRetryBudgetLimits()
	return context.WithValue(context.Background(), codexRetryKey{}, &codexRetryBudget{
		now: f.clock.Now, maxAccounts: accounts, deadline: f.clock.Now().Add(window), attempted: make(map[string]struct{}),
	})
}

// captureLogical records the settled logical request summaries.
func captureLogical(t *testing.T) func() []cliproxyexecutor.WebTextLogicalSummary {
	t.Helper()
	var mu sync.Mutex
	var got []cliproxyexecutor.WebTextLogicalSummary
	cliproxyexecutor.SetWebTextLiveHooks(&cliproxyexecutor.WebTextLiveHooks{Settle: func(_ context.Context, s cliproxyexecutor.WebTextLogicalSummary) {
		mu.Lock()
		got = append(got, s)
		mu.Unlock()
	}})
	t.Cleanup(func() { cliproxyexecutor.SetWebTextLiveHooks(nil) })
	return func() []cliproxyexecutor.WebTextLogicalSummary {
		mu.Lock()
		defer mu.Unlock()
		return append([]cliproxyexecutor.WebTextLogicalSummary(nil), got...)
	}
}

func (f *windowFixture) run(t *testing.T, stream bool) error {
	t.Helper()
	ctx := f.budgetContext()
	req := cliproxyexecutor.Request{Model: webTextTestAlias}
	if !stream {
		_, err := f.m.Execute(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
		return err
	}
	result, err := f.m.ExecuteStream(ctx, []string{"codex"}, req, cliproxyexecutor.Options{})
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

// Experiment (i), spec §4.3: one executor call on A runs a long first turn
// (> 20 s), enters the ACTION fallback and its reminder open fails with
// 401 token_revoked. Experiment (ii): A spends 19 s and fails retryably after
// entering the fallback; B's reminder open returns 401 token_revoked fast.
// Before the fix both stopped in the Codex retry time window branch
// (stop=codex_retry_window: (i) never reached B, (ii) never reached C).
// With the fallback exemption the request switches and the next account
// receives the reminder.
func TestWebTextRetryWindowExperiments(t *testing.T) {
	type experiment struct {
		name      string
		setup     func(f *windowFixture)
		wantCalls int
		wantStage []string
	}
	experiments := []experiment{
		{name: "i_long_first_turn_then_reminder_401", setup: func(f *windowFixture) {
			f.e.steps[f.ids[0]] = func(ctx context.Context) error {
				f.clock.Advance(25 * time.Second)
				cliproxyexecutor.MarkWebTextActionFallback(ctx)
				return revokedTestError{}
			}
		}, wantCalls: 2, wantStage: []string{"first+reminder/401 token_revoked", "reminder/ok"}},
		{name: "ii_long_earlier_attempt_then_fast_401", setup: func(f *windowFixture) {
			f.e.steps[f.ids[0]] = func(ctx context.Context) error {
				f.clock.Advance(19 * time.Second)
				cliproxyexecutor.MarkWebTextActionFallback(ctx)
				return overloadTestError{}
			}
			f.e.steps[f.ids[1]] = func(ctx context.Context) error {
				f.clock.Advance(2 * time.Second)
				return revokedTestError{}
			}
		}, wantCalls: 3, wantStage: []string{"first+reminder/502 stream_error", "reminder/401 token_revoked", "reminder/ok"}},
	}
	for _, exp := range experiments {
		for _, stream := range []bool{false, true} {
			f := newWindowFixture(t, 8)
			summaries := captureLogical(t)
			exp.setup(f)
			err := f.run(t, stream)
			got := summaries()
			if len(got) != 1 {
				t.Fatalf("%s stream=%v: settled %d times", exp.name, stream, len(got))
			}
			t.Logf("%s stream=%v: calls=%d err=%v attempts=%+v stop=%q", exp.name, stream, len(f.e.Calls()), err, got[0].Attempts, got[0].StopReason)
			if err != nil {
				t.Fatalf("%s stream=%v: err = %v, want success on the next account", exp.name, stream, err)
			}
			if calls := f.e.Calls(); len(calls) != exp.wantCalls {
				t.Fatalf("%s stream=%v: calls = %v, want %d", exp.name, stream, calls, exp.wantCalls)
			}
			var stages []string
			for _, a := range got[0].Attempts {
				stages = append(stages, a.Stage+"/"+a.Result)
			}
			if strings.Join(stages, ",") != strings.Join(exp.wantStage, ",") {
				t.Fatalf("%s stream=%v: attempts = %v, want %v", exp.name, stream, stages, exp.wantStage)
			}
			if got[0].Failed {
				t.Fatalf("%s stream=%v: settled as failed", exp.name, stream)
			}
		}
	}
}

// Without the ACTION fallback mark the time window still ends the request.
func TestWebTextRetryWindowWithoutFallbackUnchanged(t *testing.T) {
	f := newWindowFixture(t, 8)
	summaries := captureLogical(t)
	f.e.steps[f.ids[0]] = func(ctx context.Context) error {
		f.clock.Advance(25 * time.Second)
		return overloadTestError{}
	}
	if err := f.run(t, false); err == nil {
		t.Fatal("expected a failure")
	}
	if calls := f.e.Calls(); len(calls) != 1 {
		t.Fatalf("calls = %v, want only A", calls)
	}
	if got := summaries(); len(got) != 1 || got[0].StopReason != "codex_retry_window" || !got[0].Failed {
		t.Fatalf("summary = %+v, want failed with stop codex_retry_window", got)
	}
}

// The exemption stays bounded by maxRetryCredentials.
func TestWebTextRetryWindowExemptionBoundedByMaxRetryCredentials(t *testing.T) {
	f := newWindowFixture(t, 2)
	summaries := captureLogical(t)
	f.e.steps[f.ids[0]] = func(ctx context.Context) error {
		f.clock.Advance(25 * time.Second)
		cliproxyexecutor.MarkWebTextActionFallback(ctx)
		return revokedTestError{}
	}
	f.e.steps[f.ids[1]] = func(context.Context) error { return revokedTestError{} }
	if err := f.run(t, false); err == nil {
		t.Fatal("expected a failure")
	}
	if calls := f.e.Calls(); len(calls) != 2 {
		t.Fatalf("calls = %v, want A and B only", calls)
	}
	if got := summaries(); len(got) != 1 || got[0].StopReason != "codex_retry_accounts" {
		t.Fatalf("summary = %+v, want stop codex_retry_accounts", got)
	}
}
