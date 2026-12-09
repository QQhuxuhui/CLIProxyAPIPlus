package claude

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/tidwall/gjson"
)

const claudeWebTextAlias = "pub-claude-alias"

type claudeWebTextInternalError struct {
	status int
	code   string
}

func (e claudeWebTextInternalError) Error() string {
	return `{"error":{"message":"web conversation rejected the image upload in chatgpt browser 网页","type":"invalid_request_error","code":"web_upstream"}}`
}
func (e claudeWebTextInternalError) StatusCode() int           { return e.status }
func (e claudeWebTextInternalError) WebTextClientCode() string { return e.code }

type claudeWebTextExecutor struct {
	err       error
	afterData bool
}

func (e *claudeWebTextExecutor) Identifier() string { return "codex" }

func (e *claudeWebTextExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.err
}

func (e *claudeWebTextExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	chunks := make(chan coreexecutor.StreamChunk, 2)
	if e.afterData {
		chunks <- coreexecutor.StreamChunk{Payload: []byte("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m1\",\"role\":\"assistant\",\"content\":[]}}\n\n")}
	}
	chunks <- coreexecutor.StreamChunk{Err: e.err}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *claudeWebTextExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *claudeWebTextExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.err
}

func (e *claudeWebTextExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func TestClaudeMessagesWebTextPublicErrors(t *testing.T) {
	gin.SetMode(gin.TestMode)
	coreauth.SetCodexWebTextModels([]string{claudeWebTextAlias})
	handlers.SetWebTextErrorStatus(webtextclient.DefaultStatus)
	t.Cleanup(func() {
		coreauth.SetCodexWebTextModels(nil)
		handlers.SetWebTextErrorStatus(0)
	})
	cases := []struct {
		name       string
		stream     bool
		afterData  bool
		err        error
		wantStatus int
		wantCode   string
	}{
		{name: "nonstream unsupported input", err: claudeWebTextInternalError{status: http.StatusBadRequest, code: webtextclient.CodeUnsupportedInput}, wantStatus: webtextclient.DefaultStatus, wantCode: webtextclient.CodeUnsupportedInput},
		{name: "stream failure after first frame", stream: true, afterData: true, err: claudeWebTextInternalError{status: http.StatusBadGateway}, wantStatus: http.StatusOK, wantCode: webtextclient.CodeModelUnavailable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(&internalconfig.Config{})
			manager.RegisterExecutor(&claudeWebTextExecutor{err: tc.err, afterData: tc.afterData})
			auth := &coreauth.Auth{ID: "claude-public-" + uuid.NewString(), Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: claudeWebTextAlias}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			handler := NewClaudeCodeAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
			router := gin.New()
			router.POST("/v1/messages", handler.ClaudeMessages)

			body := `{"model":"` + claudeWebTextAlias + `","max_tokens":16,"messages":[{"role":"user","content":"hi"}],"stream":` + map[bool]string{false: "false", true: "true"}[tc.stream] + `}`
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(body)))
			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			payload := recorder.Body.String()
			if tc.stream {
				if !strings.Contains(payload, "message_start") {
					t.Fatalf("first frame missing: %s", payload)
				}
				idx := strings.LastIndex(payload, "event: error\ndata: ")
				if idx < 0 {
					t.Fatalf("no error event: %s", payload)
				}
				payload = strings.TrimSpace(payload[idx+len("event: error\ndata: "):])
			}
			if got := gjson.Get(payload, "type").String(); got != "error" {
				t.Fatalf("type = %q; body=%s", got, payload)
			}
			if got := gjson.Get(payload, "error.code").String(); got != tc.wantCode {
				t.Fatalf("error.code = %q, want %q; body=%s", got, tc.wantCode, payload)
			}
			want := webtextclient.Map(claudeWebTextInternalError{code: tc.wantCode}, 0, nil)
			if got := gjson.Get(payload, "error.message").String(); got != want.Message {
				t.Fatalf("error.message = %q, want %q", got, want.Message)
			}
			if got := gjson.Get(payload, "error.type").String(); got != want.Type {
				t.Fatalf("error.type = %q, want %q", got, want.Type)
			}
			var all strings.Builder
			for key, values := range recorder.Header() {
				all.WriteString(key + ": " + strings.Join(values, ",") + "\n")
			}
			all.WriteString(recorder.Body.String())
			lower := strings.ToLower(all.String())
			for _, word := range []string{"web", "网页", "chatgpt", "conversation", "browser"} {
				if strings.Contains(lower, word) {
					t.Fatalf("response contains %q:\n%s", word, all.String())
				}
			}
		})
	}
}
