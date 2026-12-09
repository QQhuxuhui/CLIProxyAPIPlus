package handlers

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

// publishWindowExecutor behaves like the codex executor in the alias publish
// window: its alias set already holds the model, so a request the handler
// routed as normal is refused with web_text_config_changed.
type publishWindowExecutor struct {
	status int
	calls  *atomic.Int64
}

func (e publishWindowExecutor) conflict(ctx context.Context) error {
	e.calls.Add(1)
	if routed, decided := coreexecutor.WebTextRouting(ctx); decided && routed {
		return nil
	}
	return &webtext.GatewayError{
		Status:  e.status,
		Code:    "web_text_config_changed",
		Message: "web text configuration changed while the request was in flight; retry the request",
	}
}

func (publishWindowExecutor) Identifier() string { return "codex" }
func (e publishWindowExecutor) Execute(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.conflict(ctx)
}
func (e publishWindowExecutor) ExecuteStream(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	return nil, e.conflict(ctx)
}
func (e publishWindowExecutor) CountTokens(ctx context.Context, _ *coreauth.Auth, _ coreexecutor.Request, _ coreexecutor.Options) (coreexecutor.Response, error) {
	return coreexecutor.Response{}, e.conflict(ctx)
}
func (publishWindowExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}
func (publishWindowExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

// In the reload window (executor alias set published, auth alias table not
// yet) web_text_config_changed still reaches the client as the public
// model_unavailable error with the configured status.
func TestWebTextConfigChangedInPublishWindowIsPublic(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const gatewayStatus = 532
	SetWebTextErrorStatus(gatewayStatus)
	t.Cleanup(func() { SetWebTextErrorStatus(0) })
	coreauth.SetCodexWebTextModels(nil)
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })

	for _, mode := range []string{"execute", "stream", "count"} {
		t.Run(mode, func(t *testing.T) {
			manager := coreauth.NewManager(nil, nil, nil)
			cfg := &internalconfig.Config{}
			cfg.WebText.ErrorStatus = gatewayStatus
			manager.SetConfig(cfg)
			var calls atomic.Int64
			manager.RegisterExecutor(publishWindowExecutor{status: gatewayStatus, calls: &calls})
			auth := &coreauth.Auth{ID: "web-text-window-" + mode, Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: "web-b"}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
			body := []byte(`{"model":"web-b","input":"hi"}`)

			router := gin.New()
			router.POST("/v1/responses", func(c *gin.Context) {
				ctx := context.WithValue(context.Background(), "gin", c)
				if coreauth.IsCodexWebTextModel("web-b") {
					t.Errorf("auth alias table already published")
				}
				var errMsg *interfaces.ErrorMessage
				switch mode {
				case "stream":
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", "web-b", body, "")
					if data != nil {
						for range data {
						}
					}
					for msg := range errs {
						if msg != nil {
							errMsg = msg
						}
					}
				case "count":
					_, _, errMsg = handler.ExecuteCountWithAuthManager(ctx, "openai-response", "web-b", body, "")
				default:
					_, _, errMsg = handler.ExecuteWithAuthManager(ctx, "openai-response", "web-b", body, "")
				}
				if errMsg == nil {
					t.Errorf("expected an error")
					c.Status(http.StatusOK)
					return
				}
				handler.WriteErrorResponse(c, errMsg)
			})
			response := httptest.NewRecorder()
			router.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(string(body))))

			if calls.Load() == 0 {
				t.Fatal("executor was not called")
			}
			if response.Code != gatewayStatus {
				t.Fatalf("status = %d, want %d (body %s)", response.Code, gatewayStatus, response.Body.String())
			}
			if !strings.Contains(response.Body.String(), `"code":"model_unavailable"`) {
				t.Fatalf("body lacks model_unavailable: %s", response.Body.String())
			}
			assertNoWebTextSourceWords(t, response.Body.String())
		})
	}
}

// The handler-level mappers accept a self-classified web text error even
// without the web text route flag.
func TestWebTextSelfClassifiedErrorMappedWithoutRoute(t *testing.T) {
	SetWebTextErrorStatus(534)
	t.Cleanup(func() { SetWebTextErrorStatus(0) })
	raw := &interfaces.ErrorMessage{StatusCode: 529, Error: &webtext.GatewayError{Status: 529, Code: "web_text_config_changed", Message: "web text configuration changed"}}
	ctx := coreexecutor.WithWebTextRouting(context.Background(), false)
	for _, got := range []*interfaces.ErrorMessage{
		webTextPublicErrorForContext(ctx, raw),
		webTextPublicErrorForGin(&gin.Context{}, raw),
	} {
		if got.StatusCode != 534 || !strings.Contains(got.Error.Error(), `"code":"model_unavailable"`) {
			t.Fatalf("mapped = %d %v", got.StatusCode, got.Error)
		}
		assertNoWebTextSourceWords(t, got.Error.Error())
	}
	plain := &interfaces.ErrorMessage{StatusCode: 500, Error: http.ErrHandlerTimeout}
	if webTextPublicErrorForContext(ctx, plain) != plain {
		t.Fatal("an unclassified error of a normal route must not be mapped")
	}
}
