package executor

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const codexMaxOutputCompleted = "data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"status\":\"completed\",\"output\":[],\"usage\":{\"input_tokens\":0,\"output_tokens\":0,\"total_tokens\":0}}}\n\n"

func codexMaxOutputCases() []struct {
	name    string
	from    string
	payload string
	want    int64
} {
	return []struct {
		name    string
		from    string
		payload string
		want    int64
	}{
		{"chat max_tokens", "openai", `{"model":"gpt-5.5","max_tokens":300,"messages":[{"role":"user","content":"hi"}]}`, 300},
		{"chat max_completion_tokens", "openai", `{"model":"gpt-5.5","max_tokens":300,"max_completion_tokens":700,"messages":[{"role":"user","content":"hi"}]}`, 700},
		{"responses", "openai-response", `{"model":"gpt-5.5","max_output_tokens":900,"input":"hi"}`, 900},
		{"claude unchanged", "claude", `{"model":"gpt-5.5","max_tokens":300,"messages":[{"role":"user","content":"hi"}]}`, 0},
	}
}

func assertCodexMaxOutputTokens(t *testing.T, body []byte, want int64) {
	t.Helper()
	got := gjson.GetBytes(body, "max_output_tokens")
	if want == 0 {
		if got.Exists() {
			t.Fatalf("upstream max_output_tokens = %s, want absent", got.Raw)
		}
		return
	}
	if got.Int() != want {
		t.Fatalf("upstream max_output_tokens = %s, want %d; body=%s", got.Raw, want, body)
	}
}

func TestCodexExecutorRestoresMaxOutputTokensHTTP(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range codexMaxOutputCases() {
			name := tc.name
			if stream {
				name = "stream/" + name
			}
			t.Run(name, func(t *testing.T) {
				var gotBody []byte
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					gotBody, _ = io.ReadAll(r.Body)
					w.Header().Set("Content-Type", "text/event-stream")
					_, _ = w.Write([]byte(codexMaxOutputCompleted))
				}))
				defer server.Close()

				executor := NewCodexExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{Provider: "codex", Attributes: map[string]string{"api_key": "test", "base_url": server.URL}}
				req := cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(tc.payload)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(tc.from), OriginalRequest: []byte(tc.payload), Stream: stream}
				if stream {
					result, err := executor.ExecuteStream(context.Background(), auth, req, opts)
					if err != nil {
						t.Fatalf("ExecuteStream() error = %v", err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				} else if _, err := executor.Execute(context.Background(), auth, req, opts); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				assertCodexMaxOutputTokens(t, gotBody, tc.want)
			})
		}
	}
}

func TestCodexWebsocketsExecutorRestoresMaxOutputTokens(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range codexMaxOutputCases() {
			name := tc.name
			if stream {
				name = "stream/" + name
			}
			t.Run(name, func(t *testing.T) {
				upgrader := websocket.Upgrader{CheckOrigin: func(*http.Request) bool { return true }}
				captured := make(chan []byte, 1)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					conn, errUpgrade := upgrader.Upgrade(w, r, nil)
					if errUpgrade != nil {
						t.Errorf("upgrade websocket: %v", errUpgrade)
						return
					}
					defer func() { _ = conn.Close() }()
					_, payload, errRead := conn.ReadMessage()
					if errRead != nil {
						return
					}
					captured <- append([]byte(nil), payload...)
					completed := []byte(`{"type":"response.completed","response":{"id":"resp_1","object":"response","status":"completed","output":[]}}`)
					_ = conn.WriteMessage(websocket.TextMessage, completed)
				}))
				t.Cleanup(server.Close)

				executor := NewCodexWebsocketsExecutor(&config.Config{})
				auth := &cliproxyauth.Auth{ID: "codex-max-output", Attributes: map[string]string{"base_url": server.URL, "api_key": "test"}}
				req := cliproxyexecutor.Request{Model: "gpt-5.5", Payload: []byte(tc.payload)}
				opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString(tc.from), OriginalRequest: []byte(tc.payload), Stream: stream}
				ctx := codexSpawnAgentTestContext()
				if stream {
					result, err := executor.ExecuteStream(ctx, auth, req, opts)
					if err != nil {
						t.Fatalf("ExecuteStream() error = %v", err)
					}
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							t.Fatalf("stream chunk error = %v", chunk.Err)
						}
					}
				} else if _, err := executor.Execute(ctx, auth, req, opts); err != nil {
					t.Fatalf("Execute() error = %v", err)
				}
				assertCodexMaxOutputTokens(t, <-captured, tc.want)
			})
		}
	}
}
