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
)

// codexMaxOutputPayloadCases covers payload default/override rules against a
// client output budget restored by the executor.
func codexMaxOutputPayloadCases() []struct {
	name    string
	from    string
	payload string
	rules   config.PayloadConfig
	want    int64
} {
	models := []config.PayloadModelRule{{Name: "gpt-5.5"}}
	def := config.PayloadConfig{Default: []config.PayloadRule{{Models: models, Params: map[string]any{"max_output_tokens": 4096}}}}
	defRaw := config.PayloadConfig{DefaultRaw: []config.PayloadRule{{Models: models, Params: map[string]any{"max_output_tokens": "4096"}}}}
	override := config.PayloadConfig{Override: []config.PayloadRule{{Models: models, Params: map[string]any{"max_output_tokens": 2}}}}
	chat := `{"model":"gpt-5.5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`
	chatNone := `{"model":"gpt-5.5","messages":[{"role":"user","content":"hi"}]}`
	responses := `{"model":"gpt-5.5","max_output_tokens":16,"input":"hi"}`
	responsesNone := `{"model":"gpt-5.5","input":"hi"}`
	return []struct {
		name    string
		from    string
		payload string
		rules   config.PayloadConfig
		want    int64
	}{
		{"chat client value beats default", "openai", chat, def, 16},
		{"chat client value beats default-raw", "openai", chat, defRaw, 16},
		{"chat omitted uses default", "openai", chatNone, def, 4096},
		{"chat override wins", "openai", chat, override, 2},
		{"responses client value beats default", "openai-response", responses, def, 16},
		{"responses client value beats default-raw", "openai-response", responses, defRaw, 16},
		{"responses omitted uses default", "openai-response", responsesNone, def, 4096},
		{"responses override wins", "openai-response", responses, override, 2},
	}
}

func TestCodexExecutorMaxOutputTokensVsPayloadDefaultHTTP(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range codexMaxOutputPayloadCases() {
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

				executor := NewCodexExecutor(&config.Config{Payload: tc.rules})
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

func TestCodexWebsocketsMaxOutputTokensVsPayloadDefault(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range codexMaxOutputPayloadCases() {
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

				executor := NewCodexWebsocketsExecutor(&config.Config{Payload: tc.rules})
				auth := &cliproxyauth.Auth{ID: "codex-max-output-payload", Attributes: map[string]string{"base_url": server.URL, "api_key": "test"}}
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
