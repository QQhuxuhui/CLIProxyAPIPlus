package webtext

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const (
	claudeAdaptiveMax  = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEffortMax    = `{"model":"gpt-6-web","max_tokens":1024,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEffortHigh   = `{"model":"gpt-6-web","max_tokens":1024,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Say hello"}]}`
	chatReasoningMax   = `{"model":"gpt-6-web","reasoning":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeAdaptiveHigh = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeBudget       = `{"model":"gpt-6-web","max_tokens":40000,"thinking":{"type":"enabled","budget_tokens":31999},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEnabledOnly  = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"Say hello"}]}`
	responsesMax       = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"max"}}`
	responsesUltra     = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"ultra"}}`
	responsesHigh      = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"high"}}`
	chatMax            = `{"model":"gpt-6-web","reasoning_effort":"max","messages":[{"role":"user","content":"Say hello"}]}`
	chatXHigh          = `{"model":"gpt-6-web","reasoning_effort":"xhigh","messages":[{"role":"user","content":"Say hello"}]}`
	geminiMax          = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"max"}}}`
)

func TestValidateReasoningLevels(t *testing.T) {
	cases := []struct {
		name    string
		model   string
		source  string
		body    string
		reject  bool
		rejects string
	}{
		{"claude adaptive max", testAlias, formatClaude, claudeAdaptiveMax, true, "max"},
		{"claude adaptive high", testAlias, formatClaude, claudeAdaptiveHigh, false, ""},
		{"claude effort max without thinking", testAlias, formatClaude, claudeEffortMax, true, "max"},
		{"claude effort high without thinking", testAlias, formatClaude, claudeEffortHigh, false, ""},
		{"chat reasoning object max", testAlias, formatOpenAI, chatReasoningMax, true, "max"},
		{"suffix high overrides claude effort max", testAlias + "(high)", formatClaude, claudeEffortMax, false, ""},
		{"claude budget", testAlias, formatClaude, claudeBudget, false, ""},
		{"claude enabled without budget is auto", testAlias, formatClaude, claudeEnabledOnly, false, ""},
		{"responses max", testAlias, formatResponses, responsesMax, true, "max"},
		{"responses ultra", testAlias, formatResponses, responsesUltra, true, "ultra"},
		{"responses high", testAlias, formatResponses, responsesHigh, false, ""},
		{"chat max", testAlias, formatOpenAI, chatMax, true, "max"},
		{"chat xhigh", testAlias, formatOpenAI, chatXHigh, false, ""},
		{"gemini max", testAlias, formatGemini, geminiMax, true, "max"},
		{"no level", testAlias, formatResponses, responsesHello, false, ""},
		{"suffix max overrides a supported body", testAlias + "(max)", formatResponses, responsesHigh, true, "max"},
		{"supported suffix overrides an unsupported body", testAlias + "(high)", formatResponses, responsesMax, false, ""},
		{"suffix ultra", testAlias + "(ultra)", formatResponses, responsesHello, true, "ultra"},
		{"suffix none", testAlias + "(none)", formatResponses, responsesHello, false, ""},
		{"suffix budget", testAlias + "(8192)", formatResponses, responsesHello, false, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := validateReasoning(tc.model, tc.source, []byte(tc.body))
			if !tc.reject {
				if err != nil {
					t.Fatalf("rejected: %v", err)
				}
				return
			}
			var gw *GatewayError
			if !errors.As(err, &gw) || gw.Code != CodeUnsupportedReasoning || gw.StatusCode() != 529 || !gw.IsLocalTerminal() || !gw.IsRequestScoped() {
				t.Fatalf("error = %v", err)
			}
			public := webtextclient.Map(err, 503, nil)
			if public.StatusCode() != 529 || public.Code != webtextclient.CodeInvalidRequest {
				t.Fatalf("public = %+v", public)
			}
		})
	}
}

// An unsupported level fails in the executor before any upstream request,
// for both entry points; a supported one is answered.
func TestExecutorRejectsUnsupportedReasoningWithoutUpstream(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	if _, err := h.execute(t, sdktranslator.FormatClaude, claudeAdaptiveMax); err == nil {
		t.Fatal("execute accepted max")
	} else if code, status := gwCode(t, err); code != CodeUnsupportedReasoning || status != 529 {
		t.Fatalf("execute error %s/%d", code, status)
	}
	if _, err := h.execute(t, sdktranslator.FormatClaude, claudeEffortMax); err == nil {
		t.Fatal("execute accepted output_config.effort max without thinking")
	} else if code, status := gwCode(t, err); code != CodeUnsupportedReasoning || status != 529 {
		t.Fatalf("execute error %s/%d", code, status)
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatClaude, claudeEffortMax); err == nil {
		t.Fatal("stream accepted output_config.effort max without thinking")
	} else if code, _ := gwCode(t, err); code != CodeUnsupportedReasoning {
		t.Fatalf("stream error %s", code)
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesMax); err == nil {
		t.Fatal("stream accepted max")
	} else if code, _ := gwCode(t, err); code != CodeUnsupportedReasoning {
		t.Fatalf("stream error %s", code)
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream conversation posts = %d", h.web.calls())
	}
	if _, err := h.execute(t, sdktranslator.FormatClaude, claudeAdaptiveHigh); err != nil {
		t.Fatalf("supported level rejected: %v", err)
	}
}

// Through the Manager, with web-text error-status 503, an unsupported level
// leaves as the public invalid_request with the fixed status 529, streaming
// and not, and nothing is sent upstream.
func TestManagerUnsupportedReasoningFixed529(t *testing.T) {
	wt := webTextConfig(defaultCandidate())
	wt.ErrorStatus = 503
	h := newHarness(t, wt)
	cliproxyauth.SetCodexWebTextModels([]string{testAlias})
	cliproxyauth.ClearWebTextCapsForTest()
	t.Cleanup(func() {
		cliproxyauth.SetCodexWebTextModels(nil)
		cliproxyauth.ClearWebTextCapsForTest()
	})
	m := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	m.SetConfig(h.cfg)
	m.SetRetryConfig(0, 0, 8)
	m.RegisterExecutor(managerExecutor{h.exec})
	auth := &cliproxyauth.Auth{ID: "reasoning-auth-1", Provider: "codex", Status: cliproxyauth.StatusActive,
		Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth},
		Metadata:   map[string]any{"type": "codex", "access_token": "oauth-token", "account_id": "acc-reasoning"}}
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: testAlias}})
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	if _, err := m.Register(context.Background(), auth); err != nil {
		t.Fatalf("register: %v", err)
	}
	m.RefreshSchedulerEntry(auth.ID)

	check := func(t *testing.T, err error) {
		t.Helper()
		var public *webtextclient.Error
		if !errors.As(err, &public) || public.StatusCode() != 529 || public.Code != webtextclient.CodeInvalidRequest {
			t.Fatalf("error = %T %v", err, err)
		}
	}
	for _, c := range []struct {
		stream bool
		body   string
	}{{false, claudeAdaptiveMax}, {true, claudeAdaptiveMax}, {false, claudeEffortMax}, {true, claudeEffortMax}} {
		stream := c.stream
		req := cliproxyexecutor.Request{Model: testAlias, Payload: []byte(c.body), Format: sdktranslator.FormatClaude}
		opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: sdktranslator.FormatClaude, OriginalRequest: []byte(c.body)}
		if stream {
			result, err := m.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
			if err == nil && result != nil {
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						err = chunk.Err
					}
				}
			}
			check(t, err)
			continue
		}
		_, err := m.Execute(context.Background(), []string{"codex"}, req, opts)
		check(t, err)
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream conversation posts = %d", h.web.calls())
	}
	// The same route answers a supported level (the executor was reached).
	req := cliproxyexecutor.Request{Model: testAlias, Payload: []byte(claudeAdaptiveHigh), Format: sdktranslator.FormatClaude}
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatClaude, OriginalRequest: []byte(claudeAdaptiveHigh)}
	if _, err := m.Execute(context.Background(), []string{"codex"}, req, opts); err != nil || h.web.calls() != 1 {
		t.Fatalf("supported level: err %v, posts %d", err, h.web.calls())
	}
}

// managerExecutor adapts the web text executor to the Manager's provider
// executor interface (the service dispatches to it through the codex
// executor in production).
type managerExecutor struct{ *Executor }

func (managerExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (managerExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not supported")
}
