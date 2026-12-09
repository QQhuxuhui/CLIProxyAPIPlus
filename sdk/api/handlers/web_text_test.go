package handlers

import (
	"bytes"
	"context"
	"net/http"
	"sync"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// webTextTestExecutor is a provider executor that records calls and returns
// configurable usage-estimated flags and headers.
type webTextTestExecutor struct {
	provider  string
	estimated bool
	headers   http.Header

	mu          sync.Mutex
	calls       int
	payloads    [][]byte
	clientBodys [][]byte
	models      []string
}

func (e *webTextTestExecutor) Identifier() string { return e.provider }

func (e *webTextTestExecutor) record(req coreexecutor.Request, opts coreexecutor.Options) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls++
	e.payloads = append(e.payloads, bytes.Clone(req.Payload))
	e.clientBodys = append(e.clientBodys, bytes.Clone(opts.ClientRequestBody))
	e.models = append(e.models, req.Model)
}

func (e *webTextTestExecutor) modelsSnapshot() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.models...)
}

func (e *webTextTestExecutor) Execute(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return coreexecutor.Response{Payload: []byte(`{"ok":true}`), Headers: e.headers.Clone(), UsageEstimated: e.estimated}, nil
}

func (e *webTextTestExecutor) ExecuteStream(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (*coreexecutor.StreamResult, error) {
	e.record(req, opts)
	chunks := make(chan coreexecutor.StreamChunk, 1)
	chunks <- coreexecutor.StreamChunk{Payload: []byte("data: {\"ok\":true}\n\n")}
	close(chunks)
	return &coreexecutor.StreamResult{Headers: e.headers.Clone(), Chunks: chunks, UsageEstimated: e.estimated}, nil
}

func (e *webTextTestExecutor) Refresh(_ context.Context, auth *coreauth.Auth) (*coreauth.Auth, error) {
	return auth, nil
}

func (e *webTextTestExecutor) CountTokens(_ context.Context, _ *coreauth.Auth, req coreexecutor.Request, opts coreexecutor.Options) (coreexecutor.Response, error) {
	e.record(req, opts)
	return coreexecutor.Response{Payload: []byte(`{"input_tokens":1}`), Headers: e.headers.Clone(), UsageEstimated: e.estimated}, nil
}

func (e *webTextTestExecutor) HttpRequest(context.Context, *coreauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *webTextTestExecutor) snapshot() (int, [][]byte, [][]byte) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.calls, e.payloads, e.clientBodys
}

type webTextHandlerFixture struct {
	handler *BaseAPIHandler
	codex   *webTextTestExecutor
	claude  *webTextTestExecutor
}

// newWebTextHandlerFixture registers web-a on a codex OAuth auth and on a
// claude auth, and publishes web-a as an effective web-text alias.
func newWebTextHandlerFixture(t *testing.T, cfg *sdkconfig.SDKConfig) *webTextHandlerFixture {
	t.Helper()
	coreauth.SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })

	fixture := &webTextHandlerFixture{
		codex:  &webTextTestExecutor{provider: "codex", estimated: true},
		claude: &webTextTestExecutor{provider: "claude"},
	}
	manager := coreauth.NewManager(nil, nil, nil)
	manager.RegisterExecutor(fixture.codex)
	manager.RegisterExecutor(fixture.claude)
	for _, auth := range []*coreauth.Auth{
		{ID: "web-text-handler-codex", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}},
		{ID: "web-text-handler-claude", Provider: "claude", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAPIKey: "k"}},
	} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
		models := []*registry.ModelInfo{{ID: "web-a"}}
		if auth.Provider == "codex" {
			models = append(models, &registry.ModelInfo{ID: "plain-model"})
		} else {
			models = append(models, &registry.ModelInfo{ID: "support"})
		}
		registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, models)
		authID := auth.ID
		t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(authID) })
	}
	fixture.handler = NewBaseAPIHandlers(cfg, manager)
	return fixture
}

func drainStream(t *testing.T, data <-chan []byte, errs <-chan *interfaces.ErrorMessage) {
	t.Helper()
	for range data {
	}
	for errMsg := range errs {
		if errMsg != nil {
			t.Fatalf("stream error: %v", errMsg.Error)
		}
	}
}

func TestWebTextAliasBypassesModelRouterAndOtherProviders(t *testing.T) {
	routes := map[string]pluginapi.ModelRouteResponse{
		"plugin-executor": {Handled: true, TargetKind: pluginapi.ModelRouteTargetExecutor, Target: "router-plugin"},
		"other-provider":  {Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "claude", TargetModel: "web-a"},
		"no-router":       {},
	}
	for name, route := range routes {
		t.Run(name, func(t *testing.T) {
			fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{})
			host := &handlerDirectExecutorRouteHost{}
			host.hasRouters = route.Handled
			host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				return route, route.Handled
			}
			fixture.handler.SetModelRouterHost(host)
			body := []byte(`{"model":"web-a","input":"hi"}`)

			if _, _, errMsg := fixture.handler.ExecuteWithAuthManager(context.Background(), "openai-response", "web-a", body, ""); errMsg != nil {
				t.Fatalf("non-stream: %v", errMsg.Error)
			}
			data, _, errs := fixture.handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "web-a(high)", body, "")
			drainStream(t, data, errs)
			if _, _, errMsg := fixture.handler.ExecuteCountWithAuthManager(context.Background(), "openai-response", "web-a", body, ""); errMsg != nil {
				t.Fatalf("count: %v", errMsg.Error)
			}

			if calls, _, _ := fixture.codex.snapshot(); calls != 3 {
				t.Fatalf("codex calls = %d, want 3", calls)
			}
			if calls, _, _ := fixture.claude.snapshot(); calls != 0 {
				t.Fatalf("claude calls = %d, want 0", calls)
			}
			if host.called {
				t.Fatal("model router must not be consulted for a web-text alias")
			}
			if host.lastPluginID != "" {
				t.Fatalf("plugin executor %q received a web-text request", host.lastPluginID)
			}
		})
	}
}

// TestModelRouterCannotRedirectIntoWebTextAlias checks that a model-router
// decision targeting an effective web-text alias under another client model
// name is ignored (G29): the request follows normal routing and the codex web
// line never sees it.
func TestModelRouterCannotRedirectIntoWebTextAlias(t *testing.T) {
	for _, target := range []string{"web-a", "WEB-A(high)"} {
		t.Run(target, func(t *testing.T) {
			fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{})
			host := &handlerDirectExecutorRouteHost{}
			host.hasRouters = true
			host.route = func(context.Context, pluginapi.ModelRouteRequest) (pluginapi.ModelRouteResponse, bool) {
				return pluginapi.ModelRouteResponse{Handled: true, TargetKind: pluginapi.ModelRouteTargetProvider, Target: "codex", TargetModel: target}, true
			}
			fixture.handler.SetModelRouterHost(host)
			body := []byte(`{"model":"support","input":"hi"}`)

			if _, _, errMsg := fixture.handler.ExecuteWithAuthManager(context.Background(), "openai-response", "support", body, ""); errMsg != nil {
				t.Fatalf("non-stream: %v", errMsg.Error)
			}
			data, _, errs := fixture.handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "support", body, "")
			drainStream(t, data, errs)
			preparedCtx, _ := fixture.handler.PrepareStreamModelRoute(context.Background(), "openai-response", "support", body)
			data, _, errs = fixture.handler.ExecuteStreamWithAuthManager(preparedCtx, "openai-response", "support", body, "")
			drainStream(t, data, errs)
			if _, _, errMsg := fixture.handler.ExecuteCountWithAuthManager(context.Background(), "openai-response", "support", body, ""); errMsg != nil {
				t.Fatalf("count: %v", errMsg.Error)
			}

			if models := fixture.codex.modelsSnapshot(); len(models) != 0 {
				t.Fatalf("codex executor received %v, want no calls", models)
			}
			if calls, _, _ := fixture.claude.snapshot(); calls != 4 {
				t.Fatalf("claude calls = %d, want 4 (normal routing for support)", calls)
			}
		})
	}
}

// webTextRewritingInterceptorHost rewrites the request body before auth.
type webTextRewritingInterceptorHost struct {
	handlerModelRouterTestHost
}

func (h *webTextRewritingInterceptorHost) HasRequestInterceptors() bool { return true }

func (h *webTextRewritingInterceptorHost) InterceptRequestBeforeAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Headers: cloneHeader(req.Headers), Body: []byte(`{"model":"web-a","input":"rewritten"}`)}
}

func TestWebTextClientBodySnapshotSurvivesBeforeAuthInterceptor(t *testing.T) {
	fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{})
	fixture.handler.SetPluginHost(&webTextRewritingInterceptorHost{})
	original := []byte(`{"model":"web-a","input":[{"type":"item_reference","id":"x"}]}`)

	if _, _, errMsg := fixture.handler.ExecuteWithAuthManager(context.Background(), "openai-response", "web-a", original, ""); errMsg != nil {
		t.Fatalf("non-stream: %v", errMsg.Error)
	}
	data, _, errs := fixture.handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "web-a", original, "")
	drainStream(t, data, errs)

	calls, payloads, clientBodies := fixture.codex.snapshot()
	if calls != 2 {
		t.Fatalf("codex calls = %d, want 2", calls)
	}
	for i := range payloads {
		if string(payloads[i]) != `{"model":"web-a","input":"rewritten"}` {
			t.Fatalf("call %d payload = %s, want the interceptor rewrite", i, payloads[i])
		}
		if !bytes.Equal(clientBodies[i], original) {
			t.Fatalf("call %d client body = %s, want the original body", i, clientBodies[i])
		}
	}
}

// R3-7: web text responses carry no X-CPA-Usage-Estimated header, although
// the executor result still reports estimated usage.
func TestWebTextUsageEstimatedHeader(t *testing.T) {
	fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{})
	if !fixture.codex.estimated {
		t.Fatal("fixture executor must report estimated usage")
	}
	body := []byte(`{"model":"web-a","input":"hi"}`)

	_, headers, errMsg := fixture.handler.ExecuteWithAuthManager(context.Background(), "openai-response", "web-a", body, "")
	if errMsg != nil {
		t.Fatalf("non-stream: %v", errMsg.Error)
	}
	if _, ok := headers["X-Cpa-Usage-Estimated"]; ok {
		t.Fatalf("non-stream X-CPA-Usage-Estimated = %q, want none", headers.Get("X-CPA-Usage-Estimated"))
	}
	data, streamHeaders, errs := fixture.handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "web-a", body, "")
	drainStream(t, data, errs)
	if _, ok := streamHeaders["X-Cpa-Usage-Estimated"]; ok {
		t.Fatalf("stream X-CPA-Usage-Estimated = %q, want none", streamHeaders.Get("X-CPA-Usage-Estimated"))
	}
}

func TestUpstreamUsageEstimatedHeaderIsDropped(t *testing.T) {
	fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{PassthroughHeaders: true})
	fixture.codex.estimated = false
	fixture.codex.headers = http.Header{"X-Cpa-Usage-Estimated": []string{"true"}, "X-Upstream": []string{"1"}}
	body := []byte(`{"model":"plain-model","input":"hi"}`)

	_, headers, errMsg := fixture.handler.ExecuteWithAuthManager(context.Background(), "openai-response", "plain-model", body, "")
	if errMsg != nil {
		t.Fatalf("non-stream: %v", errMsg.Error)
	}
	if headers.Get("X-Upstream") != "1" {
		t.Fatalf("passthrough headers missing: %v", headers)
	}
	if got := headers.Get("X-CPA-Usage-Estimated"); got != "" {
		t.Fatalf("upstream X-CPA-Usage-Estimated leaked: %q", got)
	}
	data, streamHeaders, errs := fixture.handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "plain-model", body, "")
	drainStream(t, data, errs)
	if got := streamHeaders.Get("X-CPA-Usage-Estimated"); got != "" {
		t.Fatalf("stream upstream X-CPA-Usage-Estimated leaked: %q", got)
	}
}

// Count endpoints (Claude count_tokens, Gemini countTokens) do not mark
// web-text estimates either (R3-7), and never pass an upstream copy of the
// header through for a normal model.
func TestWebTextCountUsageEstimatedHeader(t *testing.T) {
	for _, handlerType := range []string{"claude", "gemini"} {
		t.Run(handlerType, func(t *testing.T) {
			fixture := newWebTextHandlerFixture(t, &sdkconfig.SDKConfig{PassthroughHeaders: true})
			_, headers, errMsg := fixture.handler.ExecuteCountWithAuthManager(context.Background(), handlerType, "web-a", []byte(`{"model":"web-a"}`), "")
			if errMsg != nil {
				t.Fatalf("web count: %v", errMsg.Error)
			}
			if got := headers.Get("X-CPA-Usage-Estimated"); got != "" {
				t.Fatalf("web count X-CPA-Usage-Estimated = %q, want none", got)
			}

			fixture.codex.estimated = false
			fixture.codex.headers = http.Header{"X-Cpa-Usage-Estimated": []string{"true"}}
			_, headers, errMsg = fixture.handler.ExecuteCountWithAuthManager(context.Background(), handlerType, "plain-model", []byte(`{"model":"plain-model"}`), "")
			if errMsg != nil {
				t.Fatalf("normal count: %v", errMsg.Error)
			}
			if got := headers.Get("X-CPA-Usage-Estimated"); got != "" {
				t.Fatalf("normal count X-CPA-Usage-Estimated = %q, want none", got)
			}
		})
	}
}
