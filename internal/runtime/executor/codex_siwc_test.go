package executor

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	codexauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const siwcTestCompleted = `{"type":"response.completed","response":{"id":"r1","object":"response","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}}`

func siwcTestAuth(baseURL string) *cliproxyauth.Auth {
	return &cliproxyauth.Auth{ID: "siwc-" + baseURL, Provider: "codex", Attributes: map[string]string{"header:X-Custom": "yes"}, Metadata: map[string]any{
		"access_token": "outer-token", "account_id": "acct-1", "base_url": baseURL, "use_siwc": true,
		"siwc": map[string]any{"access_token": "siwc-token", "refresh_token": "siwc-r", "client_id": "c", "expires_at": time.Now().Add(time.Hour).Format(time.RFC3339)},
	}}
}

func siwcTestOptions(userAgent string) cliproxyexecutor.Options {
	return cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, Headers: http.Header{
		"User-Agent": {userAgent}, "Originator": {"client-originator"}, "X-Codex-Turn-State": {"state"}, "Chatgpt-Account-Id": {"client-account"}}}
}

type siwcCapture struct {
	header http.Header
	body   []byte
	path   string
}

func siwcTestServer(t *testing.T, status int, response string) (*httptest.Server, *atomic.Pointer[siwcCapture]) {
	t.Helper()
	captured := &atomic.Pointer[siwcCapture]{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		captured.Store(&siwcCapture{header: r.Header.Clone(), body: body, path: r.URL.Path})
		if status == http.StatusOK && !strings.HasSuffix(r.URL.Path, "/compact") {
			w.Header().Set("Content-Type", "text/event-stream")
		}
		w.WriteHeader(status)
		_, _ = io.WriteString(w, response)
	}))
	t.Cleanup(srv.Close)
	return srv, captured
}

const siwcTestPayload = `{"model":"gpt-6","stream":false,"instructions":"","temperature":0.5,"prompt_cache_key":"cache-1",` +
	`"include":["file_search_call.results","bogus"],"reasoning":{"effort":"low"},"input":[` +
	`{"type":"configuration_update","reasoning":{"effort":"high"}},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]}`

func assertSIWCRequest(t *testing.T, captured *siwcCapture) {
	t.Helper()
	for key, want := range map[string]string{
		"Authorization": "Bearer siwc-token", "User-Agent": codexSIWCUserAgent(nil), "X-Custom": "yes", "X-Client-Request-Id": "cache-1",
		"Originator": "", "Chatgpt-Account-Id": "", "X-Codex-Turn-State": "", "Version": "", "X-Codex-Beta-Features": "", "X-Codex-Routing-Hint": "", "Conversation_id": "",
	} {
		if got := headerValueCaseInsensitive(captured.header, key); got != want {
			t.Errorf("header %s = %q, want %q", key, got, want)
		}
	}
	if got := codexSessionHeaderValue(captured.header); got != "cache-1" {
		t.Errorf("session = %q", got)
	}
	body := gjson.ParseBytes(captured.body)
	if body.Get("reasoning.effort").String() != "high" || len(body.Get("input").Array()) != 1 || body.Get("temperature").Exists() || body.Get("instructions").Exists() {
		t.Errorf("body = %s", captured.body)
	}
}

func TestCodexSIWCHTTPRequest(t *testing.T) {
	srv, captured := siwcTestServer(t, http.StatusOK, "data: "+siwcTestCompleted+"\n\n")
	cfg := &config.Config{}
	cfg.Codex.HTTPWebsocketBridge = config.CodexHTTPWebsocketBridgeConfig{Enable: true, Percent: 100}
	executor := NewCodexAutoExecutor(cfg)
	req := cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}

	if _, err := executor.Execute(context.Background(), siwcTestAuth(srv.URL), req, siwcTestOptions("python")); err != nil {
		t.Fatal(err)
	}
	assertSIWCRequest(t, captured.Load())
	body := gjson.ParseBytes(captured.Load().body)
	if captured.Load().path != "/responses" || body.Get("store").Raw != "false" || body.Get("stream").Raw != "true" ||
		body.Get("include").Raw != `["reasoning.encrypted_content","file_search_call.results"]` || body.Get("tools").Exists() {
		t.Errorf("path = %s, body = %s", captured.Load().path, body.Raw)
	}

	// The bridge would turn this stream into a websocket handshake, which the server cannot serve.
	opts := siwcTestOptions("python")
	opts.Stream = true
	result, err := executor.ExecuteStream(context.Background(), siwcTestAuth(srv.URL), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
	}
	assertSIWCRequest(t, captured.Load())
}

func TestCodexSIWCCompactRequest(t *testing.T) {
	srv, captured := siwcTestServer(t, http.StatusOK, `{"id":"r1","object":"response.compaction","output":[],"usage":{"input_tokens":1,"output_tokens":1,"total_tokens":2}}`)
	opts := siwcTestOptions("python")
	opts.Alt = "responses/compact"
	if _, err := NewCodexAutoExecutor(&config.Config{}).Execute(context.Background(), siwcTestAuth(srv.URL), cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}, opts); err != nil {
		t.Fatal(err)
	}
	assertSIWCRequest(t, captured.Load())
	if body := gjson.ParseBytes(captured.Load().body); captured.Load().path != "/responses/compact" || body.Get("stream").Exists() || body.Get("store").Exists() {
		t.Errorf("path = %s, body = %s", captured.Load().path, body.Raw)
	}
}

func TestCodexSIWCNativeClientUsesOuterToken(t *testing.T) {
	srv, captured := siwcTestServer(t, http.StatusOK, "data: "+siwcTestCompleted+"\n\n")
	auth := siwcTestAuth("")
	auth.Attributes["base_url"] = srv.URL
	if _, err := NewCodexAutoExecutor(&config.Config{}).Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}, siwcTestOptions("codex_cli_rs/0.155.0")); err != nil {
		t.Fatal(err)
	}
	if got := captured.Load().header; got.Get("Authorization") != "Bearer outer-token" || got.Get("Chatgpt-Account-Id") != "acct-1" {
		t.Errorf("headers = %v", got)
	}
}

// The SIWC keys of a credential must not change its requests while the switch is off.
func TestCodexSIWCOffSendsTheSameRequest(t *testing.T) {
	srv, captured := siwcTestServer(t, http.StatusOK, "data: "+siwcTestCompleted+"\n\n")
	send := func(change func(*cliproxyauth.Auth)) *siwcCapture {
		auth := siwcTestAuth("")
		auth.Attributes["base_url"] = srv.URL
		change(auth)
		if _, err := NewCodexAutoExecutor(&config.Config{}).Execute(context.Background(), auth, cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}, siwcTestOptions("python")); err != nil {
			t.Fatal(err)
		}
		return captured.Load()
	}
	plain := send(func(a *cliproxyauth.Auth) { delete(a.Metadata, "siwc"); delete(a.Metadata, "use_siwc") })
	off := send(func(a *cliproxyauth.Auth) { a.Metadata["use_siwc"] = false })
	if string(plain.body) != string(off.body) || plain.path != off.path || len(plain.header) != len(off.header) {
		t.Errorf("plain = %v %s\noff = %v %s", plain.header, plain.body, off.header, off.body)
	}
	for key := range plain.header {
		if plain.header.Get(key) != off.header.Get(key) {
			t.Errorf("header %s = %q, want %q", key, off.header.Get(key), plain.header.Get(key))
		}
	}
}

func TestCodexSIWCCredentials(t *testing.T) {
	req := cliproxyexecutor.Request{Model: "gpt-6"}
	auth := siwcTestAuth("")
	token, baseURL, useSIWC, err := codexCredsForRequest(context.Background(), auth, req, cliproxyexecutor.Options{})
	if err != nil || token != "siwc-token" || baseURL != "https://api.openai.com/v1" || !useSIWC {
		t.Errorf("default: %q %q %v %v", token, baseURL, useSIWC, err)
	}
	auth.Metadata["base_url"] = "https://metadata.example/v1"
	if _, baseURL, _, _ = codexCredsForRequest(context.Background(), auth, req, cliproxyexecutor.Options{}); baseURL != "https://metadata.example/v1" {
		t.Errorf("metadata base URL: %q", baseURL)
	}
	if _, baseURL = codexCreds(auth); baseURL != "" {
		t.Errorf("the outer base URL changed to %q", baseURL)
	}
	auth.Attributes["base_url"] = "https://attribute.example/v1"
	if _, baseURL, _, _ = codexCredsForRequest(context.Background(), auth, req, cliproxyexecutor.Options{}); baseURL != "https://attribute.example/v1" {
		t.Errorf("attribute base URL: %q", baseURL)
	}
	auth.Metadata["siwc"].(map[string]any)["expires_at"] = time.Now().Add(-time.Minute).Format(time.RFC3339)
	var partitionErr *cliproxyauth.CodexSIWCPartitionError
	if _, _, _, err = codexCredsForRequest(context.Background(), auth, req, cliproxyexecutor.Options{}); !errors.As(err, &partitionErr) || partitionErr.Status == http.StatusUnauthorized {
		t.Errorf("expired token: err = %v", err)
	}
}

func TestCodexSIWCUnauthorizedIsPartitionError(t *testing.T) {
	srv, _ := siwcTestServer(t, http.StatusUnauthorized, `{"error":{"code":"token_revoked","message":"revoked"}}`)
	executor := NewCodexAutoExecutor(&config.Config{})
	req := cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}
	var partitionErr *cliproxyauth.CodexSIWCPartitionError
	_, err := executor.Execute(context.Background(), siwcTestAuth(srv.URL), req, siwcTestOptions("python"))
	if !errors.As(err, &partitionErr) || partitionErr.Status != http.StatusUnauthorized {
		t.Errorf("execute: err = %v", err)
	}
	if _, err = executor.ExecuteStream(context.Background(), siwcTestAuth(srv.URL), req, siwcTestOptions("python")); !errors.As(err, &partitionErr) {
		t.Errorf("stream: err = %v", err)
	}
	auth := siwcTestAuth("")
	auth.Attributes["base_url"] = srv.URL
	if _, err = executor.Execute(context.Background(), auth, req, siwcTestOptions("codex_cli_rs/1")); err == nil || errors.As(err, &partitionErr) {
		t.Errorf("outer request: err = %v", err)
	}

	// The same 401 may arrive inside a stream.
	chunks := make(chan cliproxyexecutor.StreamChunk, 1)
	chunks <- cliproxyexecutor.StreamChunk{Err: statusErr{code: http.StatusUnauthorized, msg: "x"}}
	close(chunks)
	wrapped := codexSIWCStream(context.Background(), &cliproxyexecutor.StreamResult{Chunks: chunks})
	if chunk := <-wrapped.Chunks; !errors.As(chunk.Err, &partitionErr) {
		t.Errorf("chunk: err = %v", chunk.Err)
	}
}

func TestCodexSIWCWebsocketRequest(t *testing.T) {
	captured := &atomic.Pointer[siwcCapture]{}
	var handshakes atomic.Int32
	upgrader := websocket.Upgrader{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		handshakes.Add(1)
		conn, errUpgrade := upgrader.Upgrade(w, r, nil)
		if errUpgrade != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		for {
			_, body, errRead := conn.ReadMessage()
			if errRead != nil {
				return
			}
			captured.Store(&siwcCapture{header: r.Header.Clone(), body: body})
			if conn.WriteMessage(websocket.TextMessage, []byte(siwcTestCompleted)) != nil {
				return
			}
		}
	}))
	defer srv.Close()
	executor := NewCodexAutoExecutor(&config.Config{})
	defer executor.CloseExecutionSession("session-1")
	auth := siwcTestAuth("")
	auth.Attributes["base_url"] = srv.URL
	auth.Attributes["websockets"] = "true"
	send := func(userAgent string) *siwcCapture {
		opts := siwcTestOptions(userAgent)
		opts.Metadata = map[string]any{cliproxyexecutor.ExecutionSessionMetadataKey: "session-1"}
		if _, err := executor.Execute(cliproxyexecutor.WithDownstreamWebsocket(context.Background()), auth, cliproxyexecutor.Request{Model: "gpt-6", Payload: []byte(siwcTestPayload)}, opts); err != nil {
			t.Fatal(err)
		}
		return captured.Load()
	}
	first := send("python")
	assertSIWCRequest(t, first)
	if body := gjson.ParseBytes(first.body); body.Get("type").String() != "response.create" || body.Get("stream").Exists() || body.Get("store").Raw != "false" {
		t.Errorf("body = %s", first.body)
	}
	if !strings.Contains(first.header.Get("OpenAI-Beta"), "responses_websockets=") {
		t.Errorf("OpenAI-Beta = %q", first.header.Get("OpenAI-Beta"))
	}
	send("python")
	if handshakes.Load() != 1 {
		t.Errorf("%d handshakes for one partition, want 1", handshakes.Load())
	}
	// Both partitions share this URL, but not the authenticated connection.
	if outer := send("codex_cli_rs/1"); handshakes.Load() != 2 || outer.header.Get("Authorization") != "Bearer outer-token" {
		t.Errorf("handshakes = %d, Authorization = %q", handshakes.Load(), outer.header.Get("Authorization"))
	}
}

func TestCodexSIWCRefreshUsesCredentialProxy(t *testing.T) {
	var proxied atomic.Int32
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxied.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"access_token":"a2","refresh_token":"r2","expires_in":3600}`)
	}))
	defer proxy.Close()
	defer codexauth.OverrideSIWCTokenEndpointURLForTest("http://token.invalid/oauth/token")()
	auth := siwcTestAuth("")
	auth.ProxyURL = proxy.URL
	data, err := NewCodexAutoExecutor(&config.Config{}).RefreshCodexSIWC(context.Background(), auth, "r1", "c", "")
	if err != nil || data.AccessToken != "a2" || proxied.Load() != 1 {
		t.Fatalf("data = %+v, err = %v, proxied = %d", data, err, proxied.Load())
	}
}
