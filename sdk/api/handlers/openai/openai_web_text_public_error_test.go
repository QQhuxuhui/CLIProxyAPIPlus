package openai

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

// The alias avoids the banned words so the whole response can be checked.
const publicErrorAlias = "pub-alias"

const publicErrorStatus = 533

// webTextInternalError mimics an internal web-text error that names its source.
type webTextInternalError struct {
	status int
	code   string
	delay  time.Duration
}

func (e webTextInternalError) Error() string {
	return `{"error":{"message":"web conversation returned status 401 from chatgpt browser 网页","type":"server_error","code":"web_upstream"}}`
}
func (e webTextInternalError) StatusCode() int           { return e.status }
func (e webTextInternalError) WebTextClientCode() string { return e.code }
func (e webTextInternalError) Headers() http.Header {
	return http.Header{"X-Web-Source": {"chatgpt"}}
}

// webTextCapTestError mimics the hourly cap error (rate limited with a reset).
type webTextCapTestError struct{ webTextInternalError }

func (e webTextCapTestError) RetryAfter() *time.Duration { d := e.delay; return &d }

type publicErrorExecutor struct {
	mu        sync.Mutex
	err       error
	afterData bool
}

func (e *publicErrorExecutor) Identifier() string { return "codex" }

func (e *publicErrorExecutor) Execute(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return coreexecutor.Response{}, e.err
}

func (e *publicErrorExecutor) ExecuteStream(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	chunks := make(chan coreexecutor.StreamChunk, 2)
	if e.afterData {
		chunks <- coreexecutor.StreamChunk{Payload: []byte(`{"id":"c1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"hi"}}]}`)}
	}
	chunks <- coreexecutor.StreamChunk{Err: e.err}
	close(chunks)
	return &coreexecutor.StreamResult{Chunks: chunks}, nil
}

func (e *publicErrorExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *publicErrorExecutor) CountTokens(context.Context, *coreauth.Auth, coreexecutor.Request, coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.err
}

func (e *publicErrorExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

type publicErrorHook struct {
	coreauth.NoopHook
	mu      sync.Mutex
	results []coreauth.Result
}

func (h *publicErrorHook) OnResult(_ context.Context, result coreauth.Result) {
	h.mu.Lock()
	h.results = append(h.results, result)
	h.mu.Unlock()
}

func (h *publicErrorHook) snapshot() []coreauth.Result {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]coreauth.Result(nil), h.results...)
}

func newPublicErrorRouter(t *testing.T, executor *publicErrorExecutor) (*gin.Engine, *publicErrorHook) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	coreauth.SetCodexWebTextModels([]string{publicErrorAlias})
	handlers.SetWebTextErrorStatus(publicErrorStatus)
	t.Cleanup(func() {
		coreauth.SetCodexWebTextModels(nil)
		handlers.SetWebTextErrorStatus(0)
	})
	hook := &publicErrorHook{}
	manager := coreauth.NewManager(nil, nil, hook)
	manager.SetConfig(&internalconfig.Config{WebText: internalconfig.WebTextConfig{ErrorStatus: publicErrorStatus}})
	manager.RegisterExecutor(executor)
	auth := &coreauth.Auth{ID: "public-error-" + uuid.NewString(), Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}
	registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: publicErrorAlias}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
	handler := NewOpenAIAPIHandler(handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager))
	router := gin.New()
	router.POST("/v1/chat/completions", handler.ChatCompletions)
	return router, hook
}

func assertNeutralResponse(t *testing.T, recorder *httptest.ResponseRecorder) {
	t.Helper()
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
}

// lastSSEData returns the data of the last SSE event that carries an error.
func lastSSEErrorData(body string) string {
	var last string
	for _, line := range strings.Split(body, "\n") {
		if data, ok := strings.CutPrefix(line, "data: "); ok && gjson.Get(data, "error").Exists() {
			last = data
		}
	}
	return last
}

func assertOriginalResult(t *testing.T, hook *publicErrorHook, status int) {
	t.Helper()
	results := hook.snapshot()
	if len(results) == 0 {
		t.Fatal("no account result recorded")
	}
	last := results[len(results)-1]
	if last.Error == nil || last.Error.HTTPStatus != status || !strings.Contains(last.Error.Message, "chatgpt") {
		t.Fatalf("account result = %+v, want the original internal error", last.Error)
	}
}

func TestWebTextChatCompletionsPublicErrors(t *testing.T) {
	cases := []struct {
		name       string
		stream     bool
		afterData  bool
		err        error
		wantStatus int
		wantCode   string
		retryAfter string
	}{
		{name: "nonstream", err: webTextInternalError{status: http.StatusBadRequest, code: webtextclient.CodeUnsupportedInput}, wantStatus: publicErrorStatus, wantCode: webtextclient.CodeUnsupportedInput},
		{name: "nonstream rate limited", err: webTextCapTestError{webTextInternalError{status: http.StatusTooManyRequests, code: webtextclient.CodeRateLimited, delay: 90 * time.Second}}, wantStatus: publicErrorStatus, wantCode: webtextclient.CodeRateLimited, retryAfter: "90"},
		{name: "sse before first frame", stream: true, err: webTextInternalError{status: http.StatusBadGateway, code: ""}, wantStatus: publicErrorStatus, wantCode: webtextclient.CodeModelUnavailable},
		{name: "sse before first frame rate limited", stream: true, err: webTextCapTestError{webTextInternalError{status: http.StatusTooManyRequests, code: webtextclient.CodeRateLimited, delay: 45 * time.Second}}, wantStatus: publicErrorStatus, wantCode: webtextclient.CodeRateLimited, retryAfter: "45"},
		{name: "sse after first frame", stream: true, afterData: true, err: webTextInternalError{status: http.StatusBadGateway, code: webtextclient.CodeContextLength}, wantStatus: http.StatusOK, wantCode: webtextclient.CodeContextLength},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			executor := &publicErrorExecutor{err: tc.err, afterData: tc.afterData}
			router, hook := newPublicErrorRouter(t, executor)
			body := `{"model":"` + publicErrorAlias + `","messages":[{"role":"user","content":"hi"}],"stream":` + map[bool]string{false: "false", true: "true"}[tc.stream] + `}`
			recorder := httptest.NewRecorder()
			router.ServeHTTP(recorder, httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body)))

			if recorder.Code != tc.wantStatus {
				t.Fatalf("status = %d, want %d; body=%s", recorder.Code, tc.wantStatus, recorder.Body.String())
			}
			payload := recorder.Body.String()
			if tc.afterData {
				if !strings.Contains(payload, `"content":"hi"`) {
					t.Fatalf("first frame missing: %s", payload)
				}
				payload = lastSSEErrorData(payload)
			}
			if got := gjson.Get(payload, "error.code").String(); got != tc.wantCode {
				t.Fatalf("error.code = %q, want %q; body=%s", got, tc.wantCode, recorder.Body.String())
			}
			if got := gjson.Get(payload, "error.message").String(); got == "" || got != webtextclient.Map(webTextInternalError{code: tc.wantCode}, 0, nil).Message {
				t.Fatalf("error.message = %q; body=%s", got, recorder.Body.String())
			}
			if got := recorder.Header().Get("Retry-After"); got != tc.retryAfter {
				t.Fatalf("Retry-After = %q, want %q", got, tc.retryAfter)
			}
			assertNeutralResponse(t, recorder)
			assertOriginalResult(t, hook, tc.err.(interface{ StatusCode() int }).StatusCode())
		})
	}
}
