package openai

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/tidwall/gjson"
)

// webTextWiringExecutor records what the handlers hand to a codex executor.
type webTextWiringExecutor struct {
	mu          sync.Mutex
	calls       int
	payloads    [][]byte
	clientBody  [][]byte
	streamCalls int
}

func (e *webTextWiringExecutor) Identifier() string { return "codex" }

func (e *webTextWiringExecutor) record(req coreexecutor.Request, opts coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.payloads = append(e.payloads, bytes.Clone(req.Payload))
	e.clientBody = append(e.clientBody, bytes.Clone(opts.ClientRequestBody))
}

func (e *webTextWiringExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return coreexecutor.Response{Payload: []byte(`{"id":"resp-1","output":[]}`)}, nil
}

func (e *webTextWiringExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(req, opts)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"type\":\"response.completed\",\"response\":{\"id\":\"resp-1\",\"output\":[]}}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *webTextWiringExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *webTextWiringExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return coreexecutor.Response{Payload: []byte("0")}, nil
}

func (e *webTextWiringExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *webTextWiringExecutor) snapshot() (int, [][]byte, [][]byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.payloads, e.clientBody
}

func newWebTextWiringHandler(t *testing.T, cfg *sdkconfig.SDKConfig) (*OpenAIResponsesAPIHandler, *webTextWiringExecutor) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	coreauth.SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })

	executor := &webTextWiringExecutor{}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{
		ID:         "web-text-wiring-auth",
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		ProxyURL:   "direct",
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth},
	}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("Register auth: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, []*registry.ModelInfo{{ID: "web-a"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	return NewOpenAIResponsesAPIHandler(handlers.NewBaseAPIHandlers(cfg, manager)), executor
}

func TestResponsesWebTextClientBodySnapshotPrecedesOrphanDelegation(t *testing.T) {
	for _, stream := range []bool{false, true} {
		name := "nonstream"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			handler, executor := newWebTextWiringHandler(t, &sdkconfig.SDKConfig{CodexOrphanDelegationCompatibility: true})
			router := gin.New()
			router.POST("/v1/responses", handler.Responses)

			streamJSON := "false"
			if stream {
				streamJSON = "true"
			}
			payload := `{"model":"web-a","stream":` + streamJSON + `,"input":[{"type":"function_call_output","name":"create_thread","namespace":"codex_app","output":"<codex_delegation>msg</codex_delegation>"},{"type":"message","role":"user","content":[{"type":"input_text","text":"continue"}]}]}`
			request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(payload))
			request.Header.Set("X-Openai-Subagent", "collab_spawn")
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, request)
			if recorder.Code != http.StatusOK {
				t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
			}
			calls, payloads, clientBodies := executor.snapshot()
			if calls != 1 {
				t.Fatalf("executor calls = %d, want 1", calls)
			}
			if got := gjson.GetBytes(payloads[0], "input.0.type").String(); got != "message" {
				t.Fatalf("orphan delegation did not rewrite the payload: %s", payloads[0])
			}
			if string(clientBodies[0]) != payload {
				t.Fatalf("client body snapshot = %s, want the original body", clientBodies[0])
			}
		})
	}
}

func TestResponsesNonWebTextModelHasNoClientBodySnapshot(t *testing.T) {
	handler, executor := newWebTextWiringHandler(t, &sdkconfig.SDKConfig{})
	registry.GetGlobalRegistry().RegisterClient("web-text-wiring-auth", "codex", []*registry.ModelInfo{{ID: "web-a"}, {ID: "plain-model"}})
	router := gin.New()
	router.POST("/v1/responses", handler.Responses)
	request := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(`{"model":"plain-model","input":"hi"}`))
	recorder := httptest.NewRecorder()
	router.ServeHTTP(recorder, request)
	if recorder.Code != http.StatusOK {
		t.Fatalf("status = %d; body=%s", recorder.Code, recorder.Body.String())
	}
	_, _, clientBodies := executor.snapshot()
	if len(clientBodies) != 1 || len(clientBodies[0]) != 0 {
		t.Fatalf("non web-text request carries a client body snapshot: %q", clientBodies)
	}
}

func TestResponsesWebsocketRejectsWebTextAliasBeforeWarmup(t *testing.T) {
	handlers.SetWebTextErrorStatus(503)
	t.Cleanup(func() { handlers.SetWebTextErrorStatus(0) })
	handler, executor := newWebTextWiringHandler(t, &sdkconfig.SDKConfig{})
	router := gin.New()
	router.GET("/v1/responses", handler.ResponsesWebsocket)
	server := httptest.NewServer(router)
	defer server.Close()

	conn, _, errDial := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http")+"/v1/responses", nil)
	if errDial != nil {
		t.Fatalf("dial websocket: %v", errDial)
	}
	defer func() { _ = conn.Close() }()

	request := `{"type":"response.create","model":"web-a","generate":false,"input":[{"type":"message","role":"user","content":"hi"}]}`
	if errWrite := conn.WriteMessage(websocket.TextMessage, []byte(request)); errWrite != nil {
		t.Fatalf("write: %v", errWrite)
	}
	_, frame, errRead := conn.ReadMessage()
	if errRead != nil {
		t.Fatalf("read: %v", errRead)
	}
	if got := gjson.GetBytes(frame, "type").String(); got != "error" {
		t.Fatalf("frame type = %q, want error; frame=%s", got, frame)
	}
	if got := gjson.GetBytes(frame, "status").Int(); got != 503 {
		t.Fatalf("frame status = %d, want 503; frame=%s", got, frame)
	}
	if got := gjson.GetBytes(frame, "error.code").String(); got != "unsupported_request" {
		t.Fatalf("frame error.code = %q, want unsupported_request; frame=%s", got, frame)
	}
	if got := gjson.GetBytes(frame, "error.message").String(); got != "this request is not supported by the selected model" {
		t.Fatalf("frame error.message = %q; frame=%s", got, frame)
	}
	lower := strings.ToLower(string(frame))
	for _, word := range []string{"web", "网页", "chatgpt", "conversation", "browser"} {
		if strings.Contains(lower, word) {
			t.Fatalf("websocket error frame contains %q: %s", word, frame)
		}
	}

	// No success events follow and the connection stays open for the next turn.
	_ = conn.SetReadDeadline(time.Now().Add(200 * time.Millisecond))
	if _, extra, errExtra := conn.ReadMessage(); errExtra == nil {
		t.Fatalf("unexpected extra frame: %s", extra)
	}
	if calls, _, _ := executor.snapshot(); calls != 0 {
		t.Fatalf("executor calls = %d, want 0", calls)
	}
}
