package auth

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

var webTextBannedWords = []string{"web", "网页", "chatgpt", "conversation", "browser"}

func assertWebTextNeutral(t *testing.T, texts ...string) {
	t.Helper()
	for _, text := range texts {
		lower := strings.ToLower(text)
		for _, word := range webTextBannedWords {
			if strings.Contains(lower, word) {
				t.Fatalf("public error %q contains %q", text, word)
			}
		}
	}
}

// requirePublicWebTextError asserts the public form of a web-text error and
// returns its Retry-After header value.
func requirePublicWebTextError(t *testing.T, err error, code string, status int) string {
	t.Helper()
	var public *webtextclient.Error
	if !errors.As(err, &public) || public == nil {
		t.Fatalf("error = %T %v, want a public web-text error", err, err)
	}
	if public.Code != code || public.StatusCode() != status || statusCodeFromError(err) != status {
		t.Fatalf("public error = %+v (status %d), want %s/%d", public, statusCodeFromError(err), code, status)
	}
	headers := SafeResponseHeaders(err)
	var headerText []string
	for key, values := range headers {
		headerText = append(headerText, key+": "+strings.Join(values, ","))
	}
	assertWebTextNeutral(t, err.Error(), strings.Join(headerText, "\n"))
	return headers.Get("Retry-After")
}

// leakyWebTextError mimics an internal web-text error whose text names its source.
type leakyWebTextError struct {
	status int
	code   string
}

func (e leakyWebTextError) Error() string {
	return `{"error":{"message":"web conversation returned status 401 from chatgpt browser 网页","type":"server_error","code":"web_upstream"}}`
}
func (e leakyWebTextError) StatusCode() int           { return e.status }
func (e leakyWebTextError) WebTextClientCode() string { return e.code }

// sendBudgetExecutor records, per call, the send budget seen by the executor
// and returns errByAuth for the configured auths.
type sendBudgetExecutor struct {
	localTerminalExecutor
	mu       sync.Mutex
	takes    []bool
	usedSeen []int
}

func (e *sendBudgetExecutor) take(ctx context.Context) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.usedSeen = append(e.usedSeen, cliproxyexecutor.WebTextSendsUsed(ctx))
	e.takes = append(e.takes, cliproxyexecutor.TakeWebTextSend(ctx))
}

func (e *sendBudgetExecutor) Execute(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.take(ctx)
	return e.localTerminalExecutor.Execute(ctx, auth, req, opts)
}

func (e *sendBudgetExecutor) ExecuteStream(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	e.take(ctx)
	return e.localTerminalExecutor.ExecuteStream(ctx, auth, req, opts)
}

func (e *sendBudgetExecutor) CountTokens(ctx context.Context, auth *Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	e.take(ctx)
	return e.localTerminalExecutor.CountTokens(ctx, auth, req, opts)
}

// newWebTextBusyManager registers n codex auths serving the web-text alias in
// sorted order, so round-robin probes them as ids[0], ids[1], ...
func newWebTextBusyManager(t *testing.T, executor ProviderExecutor, n int, retryBudget bool, maxCreds int) (*Manager, []string, *resultCaptureHook) {
	t.Helper()
	hook := &resultCaptureHook{}
	m := NewManager(nil, nil, hook)
	cfg := &internalconfig.Config{}
	if retryBudget {
		cfg.Codex.RetryBudget = internalconfig.CodexRetryBudgetConfig{Enable: true, MaxAccounts: maxCreds}
		t.Cleanup(func() { setCodexRetryBudgetLimits(0, 0) })
	}
	m.SetConfig(cfg)
	m.SetRetryConfig(0, 0, maxCreds)
	m.RegisterExecutor(executor)
	base := uuid.NewString()
	reg := registry.GetGlobalRegistry()
	ids := make([]string, 0, n)
	for i := range n {
		id := base + "-" + string(rune('a'+i))
		auth := &Auth{ID: id, Provider: "codex", Status: StatusActive, Metadata: map[string]any{"type": "codex", "refresh_token": "rt"}}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: webTextTestAlias}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := m.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", id, errRegister)
		}
		ids = append(ids, id)
	}
	return m, ids, hook
}

func runWebTextRequest(m *Manager, stream bool) (string, error) {
	req := cliproxyexecutor.Request{Model: webTextTestAlias}
	if !stream {
		resp, err := m.Execute(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
		return string(resp.Payload), err
	}
	result, err := m.ExecuteStream(context.Background(), []string{"codex"}, req, cliproxyexecutor.Options{})
	if err != nil {
		return "", err
	}
	var served string
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			return served, chunk.Err
		}
		served += string(chunk.Payload)
	}
	return served, nil
}

// TestWebTextLocalBusyDoesNotConsumeRetryBudget covers spec §4.6: a local
// account_busy rejection consumes neither maxRetryCredentials nor the Codex
// RetryBudget, and running out of candidates returns the pool capacity error.
func TestWebTextLocalBusyDoesNotConsumeRetryBudget(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	for _, stream := range []bool{false, true} {
		for _, budget := range []bool{false, true} {
			name := map[bool]string{false: "nonstream", true: "stream"}[stream] + "/" + map[bool]string{false: "nobudget", true: "budget"}[budget]
			t.Run(name+"/first busy, second idle, budget one", func(t *testing.T) {
				executor := &localTerminalExecutor{}
				m, ids, hook := newWebTextBusyManager(t, executor, 2, budget, 1)
				executor.errByAuth = map[string]error{ids[0]: busyCapacityTestError{}}
				served, err := runWebTextRequest(m, stream)
				if err != nil {
					t.Fatalf("request failed: %v", err)
				}
				if served != ids[1] {
					t.Fatalf("served by %q, want the idle account %q", served, ids[1])
				}
				if calls := executor.Calls(); len(calls) != 2 || calls[0] != ids[0] || calls[1] != ids[1] {
					t.Fatalf("calls = %v, want [busy, idle]", calls)
				}
				for _, result := range hook.Results() {
					if result.AuthID == ids[0] {
						t.Fatalf("busy account recorded a result: %+v", result)
					}
				}
			})
			t.Run(name+"/all busy", func(t *testing.T) {
				executor := &localTerminalExecutor{}
				m, ids, _ := newWebTextBusyManager(t, executor, 3, budget, 1)
				executor.errByAuth = map[string]error{ids[0]: busyCapacityTestError{}, ids[1]: busyCapacityTestError{}, ids[2]: busyCapacityTestError{}}
				_, err := runWebTextRequest(m, stream)
				if retryAfter := requirePublicWebTextError(t, err, webtextclient.CodeRateLimited, webtextclient.DefaultStatus); retryAfter != "1" {
					t.Fatalf("Retry-After = %q, want 1", retryAfter)
				}
				if calls := executor.Calls(); len(calls) != 3 {
					t.Fatalf("calls = %v, want every account probed once", calls)
				}
				for _, id := range ids {
					a, _ := m.GetByID(id)
					if a.Failed != 0 || len(a.ModelStates) != 0 {
						t.Fatalf("busy account %s penalised: failed=%d states=%+v", id, a.Failed, a.ModelStates)
					}
				}
			})
		}
	}
}

// TestWebTextBusyLastReturnsPoolCapacity: when candidates run out and the last
// failure was a local busy rejection, the pool capacity error wins over an
// earlier upstream failure.
func TestWebTextBusyLastReturnsPoolCapacity(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	for _, stream := range []bool{false, true} {
		for _, budget := range []bool{false, true} {
			name := map[bool]string{false: "nonstream", true: "stream"}[stream] + "/" + map[bool]string{false: "nobudget", true: "budget"}[budget]
			t.Run(name, func(t *testing.T) {
				executor := &localTerminalExecutor{}
				m, ids, _ := newWebTextBusyManager(t, executor, 3, budget, 8)
				executor.errByAuth = map[string]error{ids[0]: &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}, ids[1]: busyCapacityTestError{}, ids[2]: busyCapacityTestError{}}
				_, err := runWebTextRequest(m, stream)
				if retryAfter := requirePublicWebTextError(t, err, webtextclient.CodeRateLimited, webtextclient.DefaultStatus); retryAfter != "1" {
					t.Fatalf("Retry-After = %q, want 1", retryAfter)
				}
				if calls := executor.Calls(); len(calls) != 3 {
					t.Fatalf("calls = %v, want every account once", calls)
				}
			})
		}
	}
}

// TestWebTextPublicErrorAfterBookkeeping: the public error leaves Execute,
// ExecuteStream and ExecuteCount once, with the configured status, while the
// recorded account result still holds the original error.
func TestWebTextPublicErrorAfterBookkeeping(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	runners := map[string]func(*Manager) error{
		"execute": func(m *Manager) error { _, err := runWebTextRequest(m, false); return err },
		"stream":  func(m *Manager) error { _, err := runWebTextRequest(m, true); return err },
		"count": func(m *Manager) error {
			_, err := m.ExecuteCount(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: webTextTestAlias}, cliproxyexecutor.Options{})
			return err
		},
	}
	for name, run := range runners {
		t.Run(name, func(t *testing.T) {
			executor := &localTerminalExecutor{}
			m, ids, hook := newWebTextBusyManager(t, executor, 1, false, 1)
			m.SetConfig(&internalconfig.Config{WebText: internalconfig.WebTextConfig{ErrorStatus: 503}})
			executor.errByAuth = map[string]error{ids[0]: leakyWebTextError{status: http.StatusBadRequest, code: webtextclient.CodeContextLength}}
			err := run(m)
			requirePublicWebTextError(t, err, webtextclient.CodeContextLength, 503)
			if again := PublicWebTextError(err, 529); again != err {
				t.Fatal("mapping a mapped error must return it unchanged")
			}
			results := hook.Results()
			if len(results) != 1 || results[0].Error == nil || results[0].Error.HTTPStatus != http.StatusBadRequest || !strings.Contains(results[0].Error.Message, "chatgpt") {
				t.Fatalf("account result = %+v, want the original error", results)
			}
		})
	}
}

// TestWebTextConcurrencyFullStreamPublicError: a full pool is counted as one
// concurrency rejection before the public rate_limited error leaves.
func TestWebTextConcurrencyFullStreamPublicError(t *testing.T) {
	for _, budget := range []bool{false, true} {
		t.Run(map[bool]string{false: "nobudget", true: "budget"}[budget], func(t *testing.T) {
			f := enabledFixture(t, 2, 1, budget)
			useCodexWebTextModels(t, f.model)
			f.fill(t, f.ids...)
			_, err := f.m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: f.model}, cliproxyexecutor.Options{})
			if retryAfter := requirePublicWebTextError(t, err, webtextclient.CodeRateLimited, webtextclient.DefaultStatus); retryAfter != "1" {
				t.Fatalf("Retry-After = %q, want 1", retryAfter)
			}
			if f.rejections() != 1 {
				t.Fatalf("rejections = %d, want 1", f.rejections())
			}
		})
	}
}

// TestWebTextSendBudgetSharedAcrossAccounts covers D14: one budget of two
// sends per logical request, shared by every account attempt.
func TestWebTextSendBudgetSharedAcrossAccounts(t *testing.T) {
	useCodexWebTextModels(t, webTextTestAlias)
	for _, stream := range []bool{false, true} {
		t.Run(map[bool]string{false: "nonstream", true: "stream"}[stream], func(t *testing.T) {
			executor := &sendBudgetExecutor{}
			m, ids, _ := newWebTextBusyManager(t, executor, 3, false, 8)
			failure := &Error{HTTPStatus: http.StatusBadGateway, Message: "bad gateway"}
			executor.errByAuth = map[string]error{ids[0]: failure, ids[1]: failure}
			if _, err := runWebTextRequest(m, stream); err != nil {
				t.Fatalf("request failed: %v", err)
			}
			executor.mu.Lock()
			defer executor.mu.Unlock()
			if len(executor.takes) != 3 || !executor.takes[0] || !executor.takes[1] || executor.takes[2] {
				t.Fatalf("takes = %v, want [true true false]", executor.takes)
			}
			if len(executor.usedSeen) != 3 || executor.usedSeen[0] != 0 || executor.usedSeen[1] != 1 || executor.usedSeen[2] != 2 {
				t.Fatalf("used seen = %v, want [0 1 2]", executor.usedSeen)
			}
		})
	}
	t.Run("other models have no budget", func(t *testing.T) {
		ctx := withWebTextSendBudget(context.Background(), []string{"codex"}, "gpt-5")
		for range 3 {
			if !cliproxyexecutor.TakeWebTextSend(ctx) {
				t.Fatal("a non web-text request got a send budget")
			}
		}
	})
	t.Run("each logical request gets a fresh budget", func(t *testing.T) {
		executor := &sendBudgetExecutor{}
		m, _, _ := newWebTextBusyManager(t, executor, 1, false, 1)
		for range 3 {
			if _, err := runWebTextRequest(m, false); err != nil {
				t.Fatalf("request failed: %v", err)
			}
		}
		executor.mu.Lock()
		defer executor.mu.Unlock()
		for i, ok := range executor.takes {
			if !ok || executor.usedSeen[i] != 0 {
				t.Fatalf("request %d: take=%v used=%d, want a fresh budget", i, ok, executor.usedSeen[i])
			}
		}
	})
}

// The logged model keeps the base model and a plain short suffix only; any
// other suffix is "other" and the base is restricted and capped.
func TestWebTextLogModel(t *testing.T) {
	long := strings.Repeat("a", 200)
	cases := map[string]string{
		"gpt-6-web":                 "gpt-6-web",
		"gpt-6-web(high)":           "gpt-6-web(high)",
		"gpt-6-web(8192)":           "gpt-6-web(8192)",
		"gpt-6-web(PRIVATE_MARKER)": "gpt-6-web(other)",
		"gpt-6-web(x y)":            "gpt-6-web(other)",
		"gpt-6-web(" + long + ")":   "gpt-6-web(other)",
		"gpt\n6(high)":              "gpt_6(high)",
		long:                        long[:webTextLogModelMax],
	}
	for in, want := range cases {
		if got := webTextLogModel(in); got != want {
			t.Errorf("webTextLogModel(%q) = %q, want %q", in, got, want)
		}
	}
}
