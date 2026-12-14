package webtext

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	log "github.com/sirupsen/logrus"
)

const (
	claudeAdaptiveMax      = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeAdaptiveUltra    = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"ultra"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEffortUltra      = `{"model":"gpt-6-web","max_tokens":1024,"output_config":{"effort":"ultra"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEffortMax        = `{"model":"gpt-6-web","max_tokens":1024,"output_config":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEffortHigh       = `{"model":"gpt-6-web","max_tokens":1024,"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Say hello"}]}`
	chatReasoningMax       = `{"model":"gpt-6-web","reasoning":{"effort":"max"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeAdaptiveHigh     = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"adaptive"},"output_config":{"effort":"high"},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeBudget           = `{"model":"gpt-6-web","max_tokens":40000,"thinking":{"type":"enabled","budget_tokens":31999},"messages":[{"role":"user","content":"Say hello"}]}`
	claudeEnabledOnly      = `{"model":"gpt-6-web","max_tokens":1024,"thinking":{"type":"enabled"},"messages":[{"role":"user","content":"Say hello"}]}`
	responsesMax           = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"max"}}`
	responsesUltra         = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"ultra"}}`
	responsesHigh          = `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"high"}}`
	chatMax                = `{"model":"gpt-6-web","reasoning_effort":"max","messages":[{"role":"user","content":"Say hello"}]}`
	chatXHigh              = `{"model":"gpt-6-web","reasoning_effort":"xhigh","messages":[{"role":"user","content":"Say hello"}]}`
	geminiMax              = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinkingConfig":{"thinkingLevel":"max"}}}`
	geminiDirectUltra      = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinkingLevel":"ultra"}}`
	geminiDirectSnakeUltra = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinking_level":"ultra","thinkingConfig":{"thinkingLevel":"high"}}}`
	geminiDirectMax        = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinkingLevel":"max"}}`
	geminiDirectSnake      = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinking_level":"max","thinkingConfig":{"thinkingLevel":"high"}}}`
	geminiDirectHigh       = `{"contents":[{"role":"user","parts":[{"text":"Say hello"}]}],"generationConfig":{"thinkingLevel":"high"}}`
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
		{"claude adaptive max", testAlias, formatClaude, claudeAdaptiveMax, false, ""},
		{"claude adaptive high", testAlias, formatClaude, claudeAdaptiveHigh, false, ""},
		{"claude adaptive ultra", testAlias, formatClaude, claudeAdaptiveUltra, true, "ultra"},
		{"claude effort ultra without thinking", testAlias, formatClaude, claudeEffortUltra, true, "ultra"},
		{"claude effort max without thinking", testAlias, formatClaude, claudeEffortMax, false, ""},
		{"claude effort high without thinking", testAlias, formatClaude, claudeEffortHigh, false, ""},
		{"chat reasoning object max", testAlias, formatOpenAI, chatReasoningMax, false, ""},
		{"suffix high overrides claude effort max", testAlias + "(high)", formatClaude, claudeEffortMax, false, ""},
		{"claude budget", testAlias, formatClaude, claudeBudget, false, ""},
		{"claude enabled without budget is auto", testAlias, formatClaude, claudeEnabledOnly, false, ""},
		{"responses max", testAlias, formatResponses, responsesMax, false, ""},
		{"responses ultra", testAlias, formatResponses, responsesUltra, true, "ultra"},
		{"responses high", testAlias, formatResponses, responsesHigh, false, ""},
		{"chat max", testAlias, formatOpenAI, chatMax, false, ""},
		{"chat xhigh", testAlias, formatOpenAI, chatXHigh, false, ""},
		{"gemini max", testAlias, formatGemini, geminiMax, false, ""},
		{"gemini direct max", testAlias, formatGemini, geminiDirectMax, false, ""},
		{"gemini direct snake max over nested high", testAlias, formatGemini, geminiDirectSnake, false, ""},
		{"gemini direct high", testAlias, formatGemini, geminiDirectHigh, false, ""},
		{"no level", testAlias, formatResponses, responsesHello, false, ""},
		{"suffix max overrides a supported body", testAlias + "(max)", formatResponses, responsesHigh, false, ""},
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
	if _, err := h.execute(t, sdktranslator.FormatClaude, claudeAdaptiveUltra); err == nil {
		t.Fatal("execute accepted ultra")
	} else if code, status := gwCode(t, err); code != CodeUnsupportedReasoning || status != 529 {
		t.Fatalf("execute error %s/%d", code, status)
	}
	if _, err := h.execute(t, sdktranslator.FormatClaude, claudeEffortUltra); err == nil {
		t.Fatal("execute accepted output_config.effort ultra without thinking")
	} else if code, status := gwCode(t, err); code != CodeUnsupportedReasoning || status != 529 {
		t.Fatalf("execute error %s/%d", code, status)
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatClaude, claudeEffortUltra); err == nil {
		t.Fatal("stream accepted output_config.effort ultra without thinking")
	} else if code, _ := gwCode(t, err); code != CodeUnsupportedReasoning {
		t.Fatalf("stream error %s", code)
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesUltra); err == nil {
		t.Fatal("stream accepted ultra")
	} else if code, _ := gwCode(t, err); code != CodeUnsupportedReasoning {
		t.Fatalf("stream error %s", code)
	}
	for _, body := range []string{geminiDirectUltra, geminiDirectSnakeUltra} {
		if _, err := h.execute(t, sdktranslator.FormatGemini, body); err == nil {
			t.Fatal("execute accepted a direct generationConfig level ultra")
		} else if code, status := gwCode(t, err); code != CodeUnsupportedReasoning || status != 529 {
			t.Fatalf("gemini execute error %s/%d", code, status)
		}
		if _, err, _ := h.stream(t, sdktranslator.FormatGemini, body); err == nil {
			t.Fatal("stream accepted a direct generationConfig level ultra")
		} else if code, _ := gwCode(t, err); code != CodeUnsupportedReasoning {
			t.Fatalf("gemini stream error %s", code)
		}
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
	h, m := reasoningManager(t)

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
	}{{false, claudeAdaptiveUltra}, {true, claudeAdaptiveUltra}, {false, claudeEffortUltra}, {true, claudeEffortUltra}} {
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

// reasoningManager builds a real Manager over the web text executor with
// web-text error-status 503 and one registered codex auth.
func reasoningManager(t *testing.T) (*harness, *cliproxyauth.Manager) {
	t.Helper()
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
	return h, m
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

// A rejected level is client text: it never reaches a log line (the
// Manager's Warn line logs the internal error) nor the client body, however
// long; a short plain level name may still be named in the internal error.
func TestUnsupportedReasoningLevelNeverLogged(t *testing.T) {
	const marker = "PRIVATE_MARKER"
	level := marker + strings.Repeat("x", 4096)
	h, m := reasoningManager(t)
	buf := captureProductionLog(t)
	log.SetLevel(log.DebugLevel)
	bodyLevel := `{"model":"gpt-6-web","input":"Say hello","reasoning":{"effort":"` + level + `"}}`
	// The level comes from the request body, then from the model suffix.
	runs := []struct {
		model, body string
		stream      bool
	}{
		{testAlias, bodyLevel, false},
		{testAlias, bodyLevel, true},
		{testAlias + "(" + level + ")", responsesHello, false},
		{testAlias + "(" + level + ")", responsesHello, true},
	}
	for _, run := range runs {
		stream, body := run.stream, run.body
		req := cliproxyexecutor.Request{Model: run.model, Payload: []byte(body), Format: sdktranslator.FormatOpenAIResponse}
		opts := cliproxyexecutor.Options{Stream: stream, SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: []byte(body)}
		var err error
		if stream {
			var result *cliproxyexecutor.StreamResult
			result, err = m.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
			if err == nil && result != nil {
				for chunk := range result.Chunks {
					if chunk.Err != nil {
						err = chunk.Err
					}
				}
			}
		} else {
			_, err = m.Execute(context.Background(), []string{"codex"}, req, opts)
		}
		var public *webtextclient.Error
		if !errors.As(err, &public) || public.StatusCode() != 529 || public.Code != webtextclient.CodeInvalidRequest {
			t.Fatalf("stream=%v: error = %T %v", stream, err, err)
		}
		if strings.Contains(err.Error(), marker) || strings.Contains(public.Error(), marker) {
			t.Fatalf("stream=%v: client body carries the level: %s", stream, public.Error())
		}
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream conversation posts = %d", h.web.calls())
	}
	if !strings.Contains(buf.String(), "web text request failed") {
		t.Fatalf("Warn line not captured:\n%s", buf.String())
	}
	if strings.Contains(buf.String(), marker) {
		t.Fatalf("log carries the client level:\n%s", buf.String())
	}
	if gw := NewUnsupportedReasoning("max"); !strings.Contains(gw.Message, `"max"`) {
		t.Fatalf("plain level name dropped: %v", gw)
	}
	if gw := NewUnsupportedReasoning("Max Effort"); strings.Contains(gw.Error(), "Max Effort") {
		t.Fatalf("non-plain level echoed: %v", gw)
	}
}
