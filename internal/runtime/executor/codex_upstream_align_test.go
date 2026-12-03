package executor

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// alignCapture is one upstream request: an HTTP POST, or a websocket handshake with the frames
// sent over that connection.
type alignCapture struct {
	websocket bool
	headers   http.Header
	bodies    [][]byte
}

type alignUpstream struct {
	server *httptest.Server
	mu     sync.Mutex
	caps   []*alignCapture
}

const alignDeltaFrame = `{"type":"response.output_text.delta","item_id":"msg-1","output_index":0,"content_index":0,"delta":"OK"}`

const alignCompletedFrame = `{"type":"response.completed","response":{"id":"resp-1","object":"response","status":"completed","model":"gpt-5.6-luna","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`

func newAlignUpstream(t *testing.T) *alignUpstream {
	t.Helper()
	up := &alignUpstream{}
	upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
	up.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		capture := &alignCapture{websocket: websocket.IsWebSocketUpgrade(r), headers: r.Header.Clone()}
		up.mu.Lock()
		up.caps = append(up.caps, capture)
		up.mu.Unlock()
		if !capture.websocket {
			body, _ := io.ReadAll(r.Body)
			up.mu.Lock()
			capture.bodies = append(capture.bodies, body)
			up.mu.Unlock()
			if strings.HasSuffix(r.URL.Path, "/compact") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"resp_1","object":"response.compaction","usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`))
				return
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + alignDeltaFrame + "\n\ndata: " + alignCompletedFrame + "\n\n"))
			return
		}
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			t.Errorf("upgrade websocket: %v", errUpgrade)
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, payload, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			up.mu.Lock()
			capture.bodies = append(capture.bodies, bytes.Clone(payload))
			up.mu.Unlock()
			if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(alignCompletedFrame)); errWrite != nil {
				return
			}
		}
	}))
	t.Cleanup(up.server.Close)
	return up
}

func (u *alignUpstream) captures() []alignCapture {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]alignCapture, 0, len(u.caps))
	for _, c := range u.caps {
		out = append(out, alignCapture{websocket: c.websocket, headers: c.headers, bodies: append([][]byte(nil), c.bodies...)})
	}
	return out
}

// only returns the single captured request, failing when the count differs.
func (u *alignUpstream) only(t *testing.T) alignCapture {
	t.Helper()
	caps := u.captures()
	if len(caps) != 1 || len(caps[0].bodies) != 1 {
		t.Fatalf("captured %d upstream requests, want exactly one with one body: %+v", len(caps), caps)
	}
	return caps[0]
}

func alignOAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{
		ID:         "align-oauth.json",
		Provider:   "codex",
		Attributes: map[string]string{"base_url": baseURL},
		Metadata:   map[string]any{"access_token": "oauth-token", "account_id": "acct-align"},
	}
}

func alignAPIKey(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "align-apikey", Provider: "codex", Attributes: map[string]string{"base_url": baseURL, "api_key": "sk-align"}}
}

func alignConfig() *config.Config {
	return &config.Config{SDKConfig: config.SDKConfig{DisableImageGeneration: config.DisableImageGenerationAll}}
}

func alignParallel(body []byte) string {
	value := gjson.GetBytes(body, "parallel_tool_calls")
	if !value.Exists() {
		return "absent"
	}
	return value.Raw
}

func alignHeader(h http.Header, name string) string {
	var values []string
	for key, vals := range h {
		if strings.EqualFold(key, name) {
			values = append(values, vals...)
		}
	}
	return strings.Join(values, "|")
}

func drainAlignStream(t *testing.T, result *cliproxyexecutor.StreamResult) {
	t.Helper()
	timeout := time.After(5 * time.Second)
	for {
		select {
		case chunk, ok := <-result.Chunks:
			if !ok {
				return
			}
			if chunk.Err != nil {
				t.Fatalf("stream error: %v", chunk.Err)
			}
		case <-timeout:
			t.Fatal("timed out waiting for stream")
		}
	}
}

const (
	alignToolsFalse      = `{"model":"gpt-5.6-luna","stream":true,"input":[{"type":"message","role":"user","content":"hi"}],"tools":[{"type":"function","name":"lookup","parameters":{"type":"object","properties":{}}}],"parallel_tool_calls":false}`
	alignEmptyToolsFalse = `{"model":"gpt-5.6-luna","stream":true,"input":[{"type":"message","role":"user","content":"hi"}],"tools":[],"parallel_tool_calls":false}`
	alignChatToolsFalse  = `{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}],"parallel_tool_calls":false}`
	alignChatToolsNone   = `{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}]}`
	alignChatToolsNull   = `{"model":"gpt-5.6-luna","stream":true,"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"lookup","parameters":{"type":"object","properties":{}}}}],"parallel_tool_calls":null}`
	alignClaudeNoTools   = `{"model":"gpt-5.6-luna","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

func TestCodexAlignHTTPStreamOAuth(t *testing.T) {
	cases := []struct {
		name    string
		from    string
		payload string
		want    string
	}{
		{"responses tools false", "openai-response", alignToolsFalse, "false"},
		{"responses empty tools false kept for oauth", "openai-response", alignEmptyToolsFalse, "false"},
		{"chat tools false", "openai", alignChatToolsFalse, "false"},
		{"chat tools absent", "openai", alignChatToolsNone, "absent"},
		{"chat tools null", "openai", alignChatToolsNull, "absent"},
		{"claude no tools kept for oauth", "claude", alignClaudeNoTools, "true"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newAlignUpstream(t)
			headers := http.Header{}
			headers.Set("X-Codex-Routing-Hint", "model=evil")
			result, err := NewCodexExecutor(alignConfig()).ExecuteStream(context.Background(), alignOAuth(up.server.URL), cliproxyexecutor.Request{
				Model:   "gpt-5.6-luna",
				Payload: []byte(tc.payload),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(tc.from), Stream: true, Headers: headers})
			if err != nil {
				t.Fatalf("ExecuteStream error: %v", err)
			}
			drainAlignStream(t, result)
			got := up.only(t)
			if got.websocket {
				t.Fatal("expected an HTTP upstream request")
			}
			if state := alignParallel(got.bodies[0]); state != tc.want {
				t.Fatalf("parallel_tool_calls = %s, want %s; body=%s", state, tc.want, got.bodies[0])
			}
			if tc.from == "claude" && helps.CodexRequestBodyHasTools(got.bodies[0]) {
				t.Fatalf("claude case precondition: upstream body must have no tools: %s", got.bodies[0])
			}
			if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "remote_compaction_v2" {
				t.Fatalf("beta = %q", beta)
			}
			if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "model=gpt-5.6-luna" {
				t.Fatalf("hint = %q", hint)
			}
		})
	}
}

func TestCodexAlignHTTPCompactOAuth(t *testing.T) {
	up := newAlignUpstream(t)
	_, err := NewCodexExecutor(alignConfig()).Execute(context.Background(), alignOAuth(up.server.URL), cliproxyexecutor.Request{
		Model:   "gpt-5.6-luna",
		Payload: []byte(`{"model":"gpt-5.6-luna","input":[{"type":"message","role":"user","content":"history"},{"type":"compaction_trigger"}]}`),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Alt: "responses/compact", Headers: http.Header{"X-Codex-Beta-Features": {"foo"}}})
	if err != nil {
		t.Fatalf("Execute error: %v", err)
	}
	got := up.only(t)
	if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "foo,remote_compaction_v2" {
		t.Fatalf("beta = %q", beta)
	}
	if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "model=gpt-5.6-luna" {
		t.Fatalf("hint = %q", hint)
	}
}

func TestCodexAlignHTTPAPIKey(t *testing.T) {
	cases := []struct {
		name    string
		payload string
		want    string
	}{
		{"empty tools dropped", alignEmptyToolsFalse, "absent"},
		{"additional tools kept", `{"model":"gpt-5.6-luna","input":[{"type":"additional_tools","role":"developer","tools":[{"type":"custom","name":"exec"}]},{"type":"message","role":"user","content":"hi"}],"parallel_tool_calls":false}`, "false"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := newAlignUpstream(t)
			headers := http.Header{}
			headers.Set("X-Codex-Routing-Hint", "model=evil")
			_, err := NewCodexExecutor(alignConfig()).Execute(context.Background(), alignAPIKey(up.server.URL), cliproxyexecutor.Request{
				Model:   "gpt-5.6-luna",
				Payload: []byte(tc.payload),
			}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-response"), Headers: headers})
			if err != nil {
				t.Fatalf("Execute error: %v", err)
			}
			got := up.only(t)
			if state := alignParallel(got.bodies[0]); state != tc.want {
				t.Fatalf("parallel_tool_calls = %s, want %s; body=%s", state, tc.want, got.bodies[0])
			}
			if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "" {
				t.Fatalf("api key beta = %q, want none", beta)
			}
			if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "" {
				t.Fatalf("api key hint = %q, want none", hint)
			}
		})
	}
}

func TestCodexAlignBridgeOAuth(t *testing.T) {
	up := newAlignUpstream(t)
	cfg := alignConfig()
	cfg.Codex.HTTPWebsocketBridge = config.CodexHTTPWebsocketBridgeConfig{Enable: true, Percent: 100}
	result, err := NewCodexAutoExecutor(cfg).ExecuteStream(logging.WithRequestID(context.Background(), "align-bridge-1"), alignOAuth(up.server.URL), cliproxyexecutor.Request{
		Model:   "gpt-5.6-luna",
		Payload: []byte(alignEmptyToolsFalse),
	}, cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Stream: true})
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	drainAlignStream(t, result)
	got := up.only(t)
	if !got.websocket {
		t.Fatal("expected a bridged websocket request")
	}
	if state := alignParallel(got.bodies[0]); state != "false" {
		t.Fatalf("parallel_tool_calls = %s; frame=%s", state, got.bodies[0])
	}
	if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "remote_compaction_v2" {
		t.Fatalf("beta = %q", beta)
	}
	if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "model=gpt-5.6-luna" {
		t.Fatalf("hint = %q", hint)
	}
}

func runAlignNativeWebsocket(t *testing.T, exec *CodexWebsocketsExecutor, auth *cliproxyauth.Auth, from, payload, sessionID string, headers http.Header) {
	t.Helper()
	opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(from), ResponseFormat: sdktranslator.FromString(from), Stream: true, Headers: headers}
	if sessionID != "" {
		opts.Metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: sessionID}
	}
	result, err := exec.ExecuteStream(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{
		Model:   "gpt-5.6-luna",
		Payload: []byte(payload),
	}, opts)
	if err != nil {
		t.Fatalf("ExecuteStream error: %v", err)
	}
	drainAlignStream(t, result)
}

func TestCodexAlignNativeWebsocketOAuth(t *testing.T) {
	up := newAlignUpstream(t)
	runAlignNativeWebsocket(t, NewCodexWebsocketsExecutor(alignConfig()), alignOAuth(up.server.URL), "openai-response", alignEmptyToolsFalse, "", http.Header{"X-Codex-Routing-Hint": {"model=evil"}})
	got := up.only(t)
	if !got.websocket {
		t.Fatal("expected a websocket request")
	}
	if state := alignParallel(got.bodies[0]); state != "false" {
		t.Fatalf("parallel_tool_calls = %s; frame=%s", state, got.bodies[0])
	}
	if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "remote_compaction_v2" {
		t.Fatalf("beta = %q", beta)
	}
	if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "model=gpt-5.6-luna" {
		t.Fatalf("hint = %q", hint)
	}
}

func TestCodexAlignNativeWebsocketAPIKeyClaudeNoTools(t *testing.T) {
	up := newAlignUpstream(t)
	runAlignNativeWebsocket(t, NewCodexWebsocketsExecutor(alignConfig()), alignAPIKey(up.server.URL), "claude", alignClaudeNoTools, "", nil)
	got := up.only(t)
	if state := alignParallel(got.bodies[0]); state != "absent" {
		t.Fatalf("api key websocket without tools must drop parallel_tool_calls, got %s; frame=%s", state, got.bodies[0])
	}
	if hint := alignHeader(got.headers, "X-Codex-Routing-Hint"); hint != "" {
		t.Fatalf("api key hint = %q, want none", hint)
	}
}

// A reused native websocket keeps the headers of its first handshake (D8): a later compaction
// round on the same connection sends no new handshake, while a connection opened by a
// compaction round advertises remote_compaction_v2 next to the client's own features.
func TestCodexAlignNativeWebsocketHandshakeOnly(t *testing.T) {
	up := newAlignUpstream(t)
	exec := NewCodexWebsocketsExecutor(alignConfig())
	t.Cleanup(func() { exec.CloseExecutionSession(cliproxyauth.CloseAllExecutionSessionsID) })
	auth := alignOAuth(up.server.URL)
	clientBeta := http.Header{"X-Codex-Beta-Features": {"foo"}}
	compaction := `{"model":"gpt-5.6-luna","stream":true,"input":[{"type":"message","role":"user","content":"history"},{"type":"compaction_trigger"}]}`
	plain := `{"model":"gpt-5.6-luna","stream":true,"input":[{"type":"message","role":"user","content":"hi"}]}`

	runAlignNativeWebsocket(t, exec, auth, "openai-response", plain, "align-reuse", clientBeta)
	runAlignNativeWebsocket(t, exec, auth, "openai-response", compaction, "align-reuse", clientBeta)
	caps := up.captures()
	if len(caps) != 1 || len(caps[0].bodies) != 2 {
		t.Fatalf("reused session: %d handshakes, want 1 carrying 2 frames: %+v", len(caps), caps)
	}
	if beta := alignHeader(caps[0].headers, "X-Codex-Beta-Features"); beta != "foo" {
		t.Fatalf("first handshake beta = %q, want foo", beta)
	}

	runAlignNativeWebsocket(t, exec, auth, "openai-response", compaction, "align-fresh", clientBeta)
	caps = up.captures()
	if len(caps) != 2 {
		t.Fatalf("fresh session: %d handshakes, want 2", len(caps))
	}
	if beta := alignHeader(caps[1].headers, "X-Codex-Beta-Features"); beta != "foo,remote_compaction_v2" {
		t.Fatalf("compaction handshake beta = %q", beta)
	}
}

func TestCodexAlignProbeOAuth(t *testing.T) {
	up := newAlignUpstream(t)
	if _, err := NewCodexExecutor(nil).ProbeFastSession(context.Background(), alignOAuth(up.server.URL), "gpt-6-luna", "probe-1"); err != nil {
		t.Fatalf("ProbeFastSession error: %v", err)
	}
	got := up.only(t)
	if beta := alignHeader(got.headers, "X-Codex-Beta-Features"); beta != "remote_compaction_v2" {
		t.Fatalf("beta = %q", beta)
	}
	if hint, model := alignHeader(got.headers, "X-Codex-Routing-Hint"), gjson.GetBytes(got.bodies[0], "model").String(); hint != "model="+model || model != "gpt-6-luna" {
		t.Fatalf("hint = %q, body model = %q", hint, model)
	}
}

// Meta and xAI translate through the same codex target format; their translation must keep
// the translator's own value, while the Codex executor restores the client's.
func TestCodexAlignTranslatorUnchangedForSharedTargets(t *testing.T) {
	for _, from := range []sdktranslator.Format{sdktranslator.FormatOpenAI, sdktranslator.FormatOpenAIResponse} {
		payload := []byte(alignChatToolsFalse)
		if from == sdktranslator.FormatOpenAIResponse {
			payload = []byte(alignToolsFalse)
		}
		shared := sdktranslator.TranslateRequest(from, sdktranslator.FormatCodex, "gpt-5.6-luna", payload, true)
		if state := alignParallel(shared); state != "true" {
			t.Fatalf("%s: shared codex translation parallel_tool_calls = %s, want true (unchanged)", from, state)
		}
		_, codexBody := translateCodexRequestPair(from, sdktranslator.FormatCodex, "gpt-5.6-luna", payload, payload, true)
		if state := alignParallel(codexBody); state != "false" {
			t.Fatalf("%s: codex executor translation parallel_tool_calls = %s, want false", from, state)
		}
	}
}
