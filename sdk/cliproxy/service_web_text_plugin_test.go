package cliproxy

import (
	"context"
	"sync"
	"testing"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/pluginhost"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// webTextTestModelRegistrar publishes a mutable model list for one provider.
type webTextTestModelRegistrar struct {
	mu       sync.Mutex
	provider string
	models   []string
}

func (r *webTextTestModelRegistrar) set(models ...string) {
	r.mu.Lock()
	r.models = append([]string(nil), models...)
	r.mu.Unlock()
}

func (r *webTextTestModelRegistrar) RegisterModels(context.Context, pluginapi.ModelRegistrationRequest) (pluginapi.ModelRegistrationResponse, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	resp := pluginapi.ModelRegistrationResponse{Provider: r.provider}
	for _, id := range r.models {
		resp.Models = append(resp.Models, pluginapi.ModelInfo{ID: id, Object: "model"})
	}
	return resp, nil
}

// A plugin that starts publishing a provider-level codex model named like a
// web-text alias during a plugin model sync withdraws the alias right after
// that sync, without another reload; once it stops, the alias comes back.
func TestWebTextPluginProviderModelSyncRecomputesAliases(t *testing.T) {
	stubWebTextHooks(t)
	webTextPublishAliases = webtext.SetEffectiveAliases
	t.Cleanup(func() { webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil) })

	registrar := &webTextTestModelRegistrar{provider: "codex", models: []string{"plugin-other"}}
	host := pluginhost.New()
	host.RegisterPluginForTest("wt-codex-models", pluginapi.Plugin{
		Metadata:     pluginapi.Metadata{Name: "wt-codex-models"},
		Capabilities: pluginapi.Capabilities{ModelRegistrar: registrar},
	})

	cfg := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager, pluginHost: host}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient("plugin:wt-codex-models:codex") })
	service.syncPluginModelRuntime(context.Background())
	service.applyWebTextConfig(cfg)

	oauth := codexOAuthTestAuth("wt-plugin-provider-oauth")
	if _, errRegister := manager.Register(context.Background(), oauth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	if _, ok := registerForTest(t, service, oauth)["web-a"]; !ok || !coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("web-a must be effective before the plugin publishes it")
	}

	effective := func() bool {
		return coreauth.IsCodexWebTextModel("web-a") || webtext.IsEffectiveAlias("web-a")
	}
	registrar.set("plugin-other", "web-a")
	service.syncPluginModelRuntime(context.Background())
	if effective() {
		t.Fatal("web-a must not be effective after the plugin published a codex model named web-a")
	}
	if len(service.effectiveWebTextAliases()) != 0 {
		t.Fatalf("service aliases = %v, want none", service.effectiveWebTextAliases())
	}
	if model, ok := registeredModels(t, oauth.ID)["web-a"]; ok && model.Thinking != nil && len(model.Thinking.Levels) == len(webTextThinkingLevels) {
		t.Fatal("codex OAuth auth still carries the web-text alias registration")
	}

	registrar.set("plugin-other")
	service.syncPluginModelRuntime(context.Background())
	if !coreauth.IsCodexWebTextModel("web-a") || !webtext.IsEffectiveAlias("web-a") {
		t.Fatal("web-a must be effective again once the plugin stops publishing it")
	}
	if _, ok := registeredModels(t, oauth.ID)["web-a"]; !ok {
		t.Fatal("codex OAuth auth must carry web-a again")
	}
}
