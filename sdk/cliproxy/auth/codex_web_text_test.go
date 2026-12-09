package auth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

const webTextTestAlias = "web-a"

func useCodexWebTextModels(t *testing.T, names ...string) {
	t.Helper()
	SetCodexWebTextModels(names)
	t.Cleanup(func() { SetCodexWebTextModels(nil) })
}

func TestIsCodexWebTextModel(t *testing.T) {
	useCodexWebTextModels(t, "Web-A", " web-b(high) ", "")
	cases := []struct {
		name string
		want bool
	}{
		{"web-a", true},
		{"WEB-A", true},
		{"web-a(high)", true},
		{"web-a(8192)", true},
		{" web-a ", true},
		{"web-b", true},
		{"web-b(low)", true},
		{"team/web-a", false},
		{"web-a-mini", false},
		{"web", false},
		{"", false},
		{"gpt-image-web", false},
	}
	for _, tc := range cases {
		if got := IsCodexWebTextModel(tc.name); got != tc.want {
			t.Errorf("IsCodexWebTextModel(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}

	SetCodexWebTextModels(nil)
	if IsCodexWebTextModel("web-a") {
		t.Fatal("cleared set still matches")
	}
}

func TestCodexWebLineModelKey(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	cases := []struct {
		name string
		want bool
	}{
		{internalconfig.DefaultWebImageModel, true},
		{"web-a(high)", true},
		{"team/web-a", false},
		{quotaTextModel, false},
	}
	for _, tc := range cases {
		if got := codexWebLineModelKey(tc.name); got != tc.want {
			t.Errorf("codexWebLineModelKey(%q) = %v, want %v", tc.name, got, tc.want)
		}
	}
	if !isCodexWebLineSelection([]string{"codex"}, "web-a") || isCodexWebLineSelection([]string{"claude"}, "web-a") {
		t.Fatal("web-text selection ignores the provider list")
	}
}

func TestCodexTextQuotaDoesNotBlockWebText(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	for _, withWebState := range []bool{false, true} {
		m, id := newQuotaDomainManager(t, "codex", nil)
		if withWebState {
			quotaMark(m, context.Background(), "codex", id, webTextTestAlias, nil, false, 0)
		}
		quotaTextExhausted(m, "codex", id, time.Hour)
		if !quotaBlocked(t, m, id, quotaTextModel) {
			t.Fatalf("withWebState=%v: text model not blocked by text quota", withWebState)
		}
		if quotaBlocked(t, m, id, webTextTestAlias) || quotaBlocked(t, m, id, "web-a(high)") {
			t.Fatalf("withWebState=%v: web-text alias blocked by text quota", withWebState)
		}
		if !quotaBlocked(t, m, id, "team/web-a") {
			t.Fatalf("withWebState=%v: prefixed name inherited the web-line exemption", withWebState)
		}
		if state := quotaAuth(t, m, id).ModelStates[webTextTestAlias]; withWebState && (state == nil || state.Unavailable || state.Quota.Exceeded) {
			t.Fatalf("withWebState=%v: text quota propagated to the web-text state: %+v", withWebState, state)
		}
	}
}

func TestCodexWebTextLeavesRateCap(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	capConfig := internalconfig.RequestRateCapConfig{Enabled: true, FailFast: true, InitialPerMinute: 1, MinPerMinute: 1, MaxPerMinute: 5}
	cases := []struct {
		model  string
		exempt bool
	}{
		{webTextTestAlias, true},
		{"WEB-A(high)", true},
		{"team/web-a", false},
		{quotaTextModel, false},
	}
	for _, tc := range cases {
		ctx := withCodexWebLineRateExemption(context.Background(), []string{"codex"}, tc.model)
		if got := rateCapSkipped(ctx); got != tc.exempt {
			t.Fatalf("rate exemption for %q = %v, want %v", tc.model, got, tc.exempt)
		}
	}

	m, id := newQuotaDomainManager(t, "codex", nil)
	m.SetConfig(&internalconfig.Config{ProviderRequestRateCap: map[string]internalconfig.RequestRateCapConfig{"codex": capConfig}})
	auth := quotaAuth(t, m, id)
	m.rateCap.start(id)
	if _, err := m.beginRateAttempt(context.Background(), auth); !isPoolCapacityError(err) {
		t.Fatalf("text attempt at the limit: want 529, got %v", err)
	}
	webCtx := withCodexWebLineRateExemption(context.Background(), []string{"codex"}, webTextTestAlias)
	ctx, err := m.beginRateAttempt(webCtx, auth)
	if err != nil {
		t.Fatalf("web-text attempt was capped: %v", err)
	}
	if _, counted := ctx.Value(rateAttemptContextKey{}).(*rateAttemptRef); counted {
		t.Fatal("web-text attempt was counted")
	}
}

// localTerminalTestError mimics webtext.GatewayError.
type localTerminalTestError struct {
	status int
}

func (e localTerminalTestError) Error() string {
	return `{"error":{"message":"empty response","type":"invalid_request_error","code":"empty_response"}}`
}
func (e localTerminalTestError) StatusCode() int       { return e.status }
func (e localTerminalTestError) IsRequestScoped() bool { return true }
func (e localTerminalTestError) IsLocalTerminal() bool { return true }

// localTerminalExecutor returns errByAuth for the configured auths, either
// synchronously or inside the stream, and succeeds for the others.
type localTerminalExecutor struct {
	mu             sync.Mutex
	calls          []string
	refreshes      int
	errByAuth      map[string]error
	streamCommit   bool // stream: emit a payload first, then the error chunk
	streamBoostrap bool // stream: emit the error as the first chunk
}

func (e *localTerminalExecutor) Identifier() string { return "codex" }

func (e *localTerminalExecutor) record(auth *Auth) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, auth.ID)
	return e.errByAuth[auth.ID]
}

func (e *localTerminalExecutor) Calls() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.calls...)
}

func (e *localTerminalExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.record(auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *localTerminalExecutor) ExecuteStream(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	err := e.record(auth)
	ch := make(chan cliproxyexecutor.StreamChunk, 2)
	switch {
	case err != nil && e.streamCommit:
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
		ch <- cliproxyexecutor.StreamChunk{Err: err}
	case err != nil && e.streamBoostrap:
		ch <- cliproxyexecutor.StreamChunk{Err: err}
	case err != nil:
		return nil, err
	default:
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte(auth.ID)}
	}
	close(ch)
	return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
}

func (e *localTerminalExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.mu.Lock()
	e.refreshes++
	e.mu.Unlock()
	return auth, nil
}

func (e *localTerminalExecutor) CountTokens(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if err := e.record(auth); err != nil {
		return cliproxyexecutor.Response{}, err
	}
	return cliproxyexecutor.Response{Payload: []byte(auth.ID)}, nil
}

func (e *localTerminalExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// newLocalTerminalManager registers two codex OAuth auths serving the web-text
// alias, each carrying a continue-and-cooldown request-scoped rule that would
// match the local-terminal error if rules were applied to it.
func newLocalTerminalManager(t *testing.T, executor *localTerminalExecutor, failErr error) (*Manager, []string, *resultCaptureHook) {
	t.Helper()
	hook := &resultCaptureHook{}
	m := NewManager(nil, nil, hook)
	m.SetRetryConfig(0, 0, 8)
	m.RegisterExecutor(executor)
	base := uuid.NewString()
	reg := registry.GetGlobalRegistry()
	ids := []string{base + "-a", base + "-b"}
	executor.errByAuth = map[string]error{}
	for _, id := range ids {
		rules := []internalconfig.RequestScopedErrorRule{{
			Status: statusCodeFromError(failErr),
			Match:  []string{"empty_response"},
			Action: RequestScopedActionContinueAndCooldown,
		}}
		auth := &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{
			"type":                  "codex",
			"refresh_token":         "rt",
			"request_scoped_errors": rules,
		}}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: webTextTestAlias}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", id, errRegister)
		}
		executor.errByAuth[id] = failErr
	}
	return m, ids, hook
}

func assertAuthUntouched(t *testing.T, m *Manager, hook *resultCaptureHook, ids []string) {
	t.Helper()
	for _, id := range ids {
		auth, ok := m.GetByID(id)
		if !ok {
			t.Fatalf("auth %s missing", id)
		}
		if auth.Success != 0 || auth.Failed != 0 || auth.AuthFailures != 0 {
			t.Fatalf("auth %s counters changed: success=%d failed=%d authFailures=%d", id, auth.Success, auth.Failed, auth.AuthFailures)
		}
		if auth.Status != StatusActive || auth.Unavailable || auth.Quota.Exceeded || auth.LastError != nil {
			t.Fatalf("auth %s state changed: status=%v unavailable=%v quota=%+v lastErr=%v", id, auth.Status, auth.Unavailable, auth.Quota, auth.LastError)
		}
		if len(auth.ModelStates) != 0 {
			t.Fatalf("auth %s model state changed: %+v", id, auth.ModelStates)
		}
		if blocked, _, _ := isAuthBlockedForModel(auth, webTextTestAlias, time.Now()); blocked {
			t.Fatalf("auth %s is cooling after a local-terminal error", id)
		}
	}
	if results := hook.Results(); len(results) != 0 {
		t.Fatalf("local-terminal error reported %d results to hooks", len(results))
	}
}

func TestLocalTerminalErrorIsNotRecorded(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	for _, status := range []int{529, http.StatusUnauthorized} {
		failErr := localTerminalTestError{status: status}
		cases := []struct {
			name string
			run  func(m *Manager) error
			exec *localTerminalExecutor
		}{
			{"execute", func(m *Manager) error {
				_, err := m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
				return err
			}, &localTerminalExecutor{}},
			{"count", func(m *Manager) error {
				_, err := m.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
				return err
			}, &localTerminalExecutor{}},
			{"stream-sync", func(m *Manager) error {
				_, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
				return err
			}, &localTerminalExecutor{}},
			{"stream-bootstrap", func(m *Manager) error {
				result, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
				if err != nil {
					return err
				}
				// Some paths surface a pre-commit error inside the stream.
				var streamErr error
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
					}
				}
				return streamErr
			}, &localTerminalExecutor{streamBoostrap: true}},
			{"stream-committed", func(m *Manager) error {
				result, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
				if err != nil {
					t.Fatalf("committed stream returned a sync error: %v", err)
				}
				var payloads int
				var streamErr error
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						streamErr = chunk.Err
						continue
					}
					payloads++
				}
				if payloads != 1 {
					t.Fatalf("committed stream payloads = %d, want 1", payloads)
				}
				return streamErr
			}, &localTerminalExecutor{streamCommit: true}},
		}
		for _, tc := range cases {
			t.Run(fmt.Sprintf("%d/%s", status, tc.name), func(t *testing.T) {
				m, ids, hook := newLocalTerminalManager(t, tc.exec, failErr)
				err := tc.run(m)
				// A synchronous error leaves Execute in its public form; an
				// in-stream error is mapped later by the handler.
				var got localTerminalTestError
				var public *webtextclient.Error
				switch {
				case errors.As(err, &public):
					if public.Code != webtextclient.CodeModelUnavailable || public.StatusCode() != webtextclient.DefaultStatus {
						t.Fatalf("public error = %+v, want model_unavailable/%d", public, webtextclient.DefaultStatus)
					}
				case !errors.As(err, &got) || got.status != status:
					t.Fatalf("error = %v, want the local-terminal error with status %d", err, status)
				}
				if calls := tc.exec.Calls(); len(calls) != 1 {
					t.Fatalf("executor calls = %v, want exactly one auth", calls)
				}
				if tc.exec.refreshes != 0 {
					t.Fatalf("local-terminal 401 triggered %d credential refreshes", tc.exec.refreshes)
				}
				assertAuthUntouched(t, m, hook, ids)
			})
		}
	}
}

func TestLocalTerminalSkipsRequestScopedRulesAndMarkResult(t *testing.T) {
	err := localTerminalTestError{status: 529}
	auth := &Auth{ID: "lt", Provider: "codex", Metadata: map[string]any{
		"request_scoped_errors": []internalconfig.RequestScopedErrorRule{{Status: 529, Match: []string{"empty_response"}, Action: RequestScopedActionContinueAndCooldown}},
	}}
	if _, ok := matchRequestScopedErrorAction(auth, err, nil); ok {
		t.Fatal("request-scoped rule matched a local-terminal error")
	}
	if _, ok := matchRequestScopedErrorAction(auth, errors.New("plain empty_response"), nil); ok {
		t.Fatal("status-less error unexpectedly matched")
	}
	resultErr := resultErrorFromError(err)
	if !resultErr.IsLocalTerminal() || resultErr.HTTPStatus != 529 || !resultErr.IsRequestScoped() {
		t.Fatalf("result error = %+v, want local-terminal with status 529", resultErr)
	}

	m, id := newQuotaDomainManager(t, "codex", nil)
	m.MarkResult(context.Background(), Result{AuthID: id, Provider: "codex", Model: webTextTestAlias, Error: resultErr})
	got := quotaAuth(t, m, id)
	if got.Failed != 0 || len(got.ModelStates) != 0 || got.LastError != nil {
		t.Fatalf("MarkResult recorded a local-terminal result: failed=%d states=%+v lastErr=%v", got.Failed, got.ModelStates, got.LastError)
	}
}

func TestExecuteStream_BusyAccountRotatesToIdleWithoutPenalty(t *testing.T) {
	executor := &localTerminalExecutor{}
	m, ids, _ := newLocalTerminalManager(t, executor, busyCapacityTestError{})
	// Only the first auth (sorted) is busy; the second succeeds.
	executor.errByAuth[ids[1]] = nil

	result, err := m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream error = %v, want success via the idle account", err)
	}
	var served string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("stream error: %v", chunk.Err)
		}
		served += string(chunk.Payload)
	}
	if served != ids[1] {
		t.Fatalf("served by %q, want idle account %q", served, ids[1])
	}
	calls := executor.Calls()
	if len(calls) != 2 || calls[0] != ids[0] || calls[1] != ids[1] {
		t.Fatalf("stream calls = %v, want [busy, idle]", calls)
	}
	busy, _ := m.GetByID(ids[0])
	if busy.Failed != 0 || busy.Status != StatusActive || len(busy.ModelStates) != 0 {
		t.Fatalf("busy account penalised: failed=%d status=%v states=%+v", busy.Failed, busy.Status, busy.ModelStates)
	}
	if blocked, _, _ := isAuthBlockedForModel(busy, webTextTestAlias, time.Now()); blocked {
		t.Fatal("busy account is cooling")
	}
}
