package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/api/middleware"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	runtimeexecutor "github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// webTextBarrierInterceptorHost pauses every request in the before-auth
// interceptor until release is closed, signalling reached first.
type webTextBarrierInterceptorHost struct {
	handlerModelRouterTestHost
	reached chan struct{}
	release chan struct{}
	once    sync.Once
}

func (h *webTextBarrierInterceptorHost) HasRequestInterceptors() bool { return true }

func (h *webTextBarrierInterceptorHost) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	h.once.Do(func() { close(h.reached) })
	<-h.release
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers), Body: cloneBytes(req.Body)}
}

// TestWebTextAliasPublishedDuringBeforeAuthInterceptorRejectsDispatch covers a
// reload that turns a normal model into a web-text alias after the handler
// routed the request as normal (body capture active at entry) while the request
// is paused in the before-auth interceptor. The Codex auto executor must not run
// it on the web line: it fails with the public model_unavailable error, no upstream is
// contacted and the error log holds no body (G33).
func TestWebTextAliasPublishedDuringBeforeAuthInterceptorRejectsDispatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const gatewayStatus = 531
	for _, tc := range []struct {
		name    string
		stream  bool
		large   bool
		chunked bool
	}{
		{name: "execute"},
		{name: "execute-stream", stream: true},
		{name: "execute-large-chunked", large: true, chunked: true},
		{name: "execute-stream-large-chunked", stream: true, large: true, chunked: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			coreauth.SetCodexWebTextModels(nil)
			webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil)
			t.Cleanup(func() {
				coreauth.SetCodexWebTextModels(nil)
				webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil)
			})

			var upstreamHits atomic.Int64
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				upstreamHits.Add(1)
				w.WriteHeader(http.StatusBadGateway)
			}))
			t.Cleanup(upstream.Close)

			const alias = "late-web-model"
			cfg := &internalconfig.Config{SDKConfig: internalconfig.SDKConfig{DisableImageGeneration: internalconfig.DisableImageGenerationAll}}
			cfg.WebText = internalconfig.WebTextConfig{Enabled: true, ErrorStatus: gatewayStatus, Models: []internalconfig.WebTextModel{{Alias: alias, Candidates: []internalconfig.WebTextCandidate{{Model: "gpt-6-t-mini"}}}}}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.SetConfig(cfg)
			manager.RegisterExecutor(runtimeexecutor.NewCodexAutoExecutor(cfg))
			auth := &coreauth.Auth{
				ID:         "web-text-dispatch-race-" + tc.name,
				Provider:   "codex",
				Status:     coreauth.StatusActive,
				ProxyURL:   upstream.URL,
				Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "base_url": upstream.URL},
				Metadata:   map[string]any{"access_token": "tok", "account_id": "acc"},
			}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, "codex", []*registry.ModelInfo{{ID: alias}})
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)
			host := &webTextBarrierInterceptorHost{reached: make(chan struct{}), release: make(chan struct{})}
			handler.SetPluginHost(host)

			payload := []byte(`{"model":"` + alias + `","input":"` + webTextRaceBodyMarker)
			if tc.large {
				payload = append(payload, bytes.Repeat([]byte("lorem ipsum "), (1<<20)/12+512)...)
			}
			payload = append(payload, `"}`...)

			logsDir := t.TempDir()
			router := gin.New()
			router.Use(middleware.RequestLoggingMiddleware(logging.NewFileRequestLogger(false, logsDir, "", 10)))
			router.POST("/v1/responses", func(c *gin.Context) {
				body, _ := io.ReadAll(c.Request.Body)
				ctx := context.WithValue(context.Background(), "gin", c)
				if tc.stream {
					data, _, errs := handler.ExecuteStreamWithAuthManager(ctx, "openai-response", alias, body, "")
					if data != nil {
						for range data {
						}
					}
					for errMsg := range errs {
						if errMsg != nil {
							handler.WriteErrorResponse(c, errMsg)
						}
					}
					return
				}
				_, _, errMsg := handler.ExecuteWithAuthManager(ctx, "openai-response", alias, body, "")
				if errMsg == nil {
					c.Status(http.StatusOK)
					return
				}
				handler.WriteErrorResponse(c, errMsg)
			})

			request := httptest.NewRequest(http.MethodPost, "/v1/responses", bytes.NewReader(payload))
			request.Header.Set("Content-Type", "application/json")
			if tc.chunked {
				request.ContentLength = -1
			}
			response := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				router.ServeHTTP(response, request)
			}()
			select {
			case <-host.reached:
			case <-done:
				t.Fatalf("request finished without reaching the before-auth interceptor: status %d body %.500s", response.Code, response.Body.String())
			}
			// The reload lands while the request waits in the before-auth interceptor.
			coreauth.SetCodexWebTextModels([]string{alias})
			webtext.SetEffectiveAliases(cfg.WebText, []string{alias})
			close(host.release)
			<-done

			if got := upstreamHits.Load(); got != 0 {
				t.Fatalf("upstream calls = %d, want 0", got)
			}
			if response.Code != gatewayStatus {
				t.Fatalf("status = %d, want %d (body %s)", response.Code, gatewayStatus, response.Body.String())
			}
			// The config race leaves as the public model_unavailable error (spec §4.8).
			if !strings.Contains(response.Body.String(), `"code":"model_unavailable"`) {
				t.Fatalf("response body lacks model_unavailable: %s", response.Body.String())
			}
			assertNoWebTextSourceWords(t, response.Body.String())
			if parts := countRequestLogTempParts(t, logsDir); parts != 0 {
				t.Fatalf("temp part dirs after the request = %d, want 0", parts)
			}
			logs := readRequestErrorLogs(t, logsDir)
			if len(logs) != 1 {
				t.Fatalf("error logs = %d, want 1", len(logs))
			}
			if bytes.Contains(logs[0], []byte(webTextRaceBodyMarker)) {
				t.Fatalf("error log contains the request body:\n%.2000s", logs[0])
			}
		})
	}
}
