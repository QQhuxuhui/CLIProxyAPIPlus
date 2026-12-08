package cliproxy

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

type webTextPublished struct {
	mu        sync.Mutex
	aliases   []string
	reason    string
	dropped   map[string]string
	discovery webtext.DiscoveryState
	etag      string
	etags     []string
}

// stubWebTextHooks isolates the package-level webtext hooks and the global
// effective alias set for one test.
func stubWebTextHooks(t *testing.T) *webTextPublished {
	t.Helper()
	published := &webTextPublished{}
	oldPublish, oldReason, oldRun := webTextPublishAliases, webTextSetInactiveReason, webTextRunDiscovery
	oldNative := webTextNativeCodexCatalogs
	oldWait, oldPick := webTextDiscoveryWait, webTextDiscoveryPick
	oldDropped, oldDiscovery, oldETag := webTextSetDropped, webTextSetDiscoveryState, webTextSetAppliedETag
	webTextSetDropped = func(dropped map[string]string) {
		published.mu.Lock()
		published.dropped = dropped
		published.mu.Unlock()
	}
	webTextSetDiscoveryState = func(d webtext.DiscoveryState) {
		published.mu.Lock()
		published.discovery = d
		published.mu.Unlock()
	}
	webTextSetAppliedETag = func(etag string) {
		published.mu.Lock()
		published.etag = etag
		published.etags = append(published.etags, etag)
		published.mu.Unlock()
	}
	webTextPublishAliases = func(_ internalconfig.WebTextConfig, aliases []string) {
		published.mu.Lock()
		published.aliases = append([]string(nil), aliases...)
		published.mu.Unlock()
	}
	webTextSetInactiveReason = func(reason string) {
		published.mu.Lock()
		published.reason = reason
		published.mu.Unlock()
	}
	t.Cleanup(func() {
		webTextPublishAliases, webTextSetInactiveReason, webTextRunDiscovery = oldPublish, oldReason, oldRun
		webTextNativeCodexCatalogs = oldNative
		webTextDiscoveryWait, webTextDiscoveryPick = oldWait, oldPick
		webTextSetDropped, webTextSetDiscoveryState, webTextSetAppliedETag = oldDropped, oldDiscovery, oldETag
		coreauth.SetCodexWebTextModels(nil)
		resetWebTextAliasWarnings()
	})
	return published
}

func webTextTestConfig(aliases ...string) *config.Config {
	cfg := &config.Config{}
	cfg.WebText.Enabled = true
	for _, alias := range aliases {
		cfg.WebText.Models = append(cfg.WebText.Models, internalconfig.WebTextModel{
			Alias:      alias,
			Candidates: []internalconfig.WebTextCandidate{{Model: "gpt-6-t-mini"}},
		})
	}
	return cfg
}

func codexOAuthTestAuth(id string) *coreauth.Auth {
	return &coreauth.Auth{
		ID:         id,
		Provider:   "codex",
		Status:     coreauth.StatusActive,
		Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth, "plan_type": "free"},
		Metadata:   map[string]any{"access_token": "tok-" + id, "account_id": "acct-" + id},
	}
}

func registeredModels(t *testing.T, authID string) map[string]*ModelInfo {
	t.Helper()
	out := make(map[string]*ModelInfo)
	for _, model := range internalregistry.GetGlobalRegistry().GetModelsForClient(authID) {
		out[model.ID] = model
	}
	return out
}

func registerForTest(t *testing.T, service *Service, auth *coreauth.Auth) map[string]*ModelInfo {
	t.Helper()
	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(auth.ID)
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service.registerModelsForAuth(context.Background(), auth)
	return registeredModels(t, auth.ID)
}

func TestWebTextAliasRegisteredWithThinkingOnCodexOAuthOnly(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	cfg.CodexKey = []config.CodexKey{{APIKey: "k1"}}
	service := &Service{cfg: cfg}
	if !service.applyWebTextConfig(cfg) {
		t.Fatal("first publish must report a change")
	}

	oauthModels := registerForTest(t, service, codexOAuthTestAuth("wt-oauth"))
	model, ok := oauthModels["web-a"]
	if !ok {
		t.Fatalf("web-a missing on codex OAuth auth: %v", oauthModels)
	}
	if model.Thinking == nil || len(model.Thinking.Levels) != len(webTextThinkingLevels) {
		t.Fatalf("web-a thinking = %+v, want levels %v", model.Thinking, webTextThinkingLevels)
	}

	apiKeyAuth := &coreauth.Auth{
		ID:       "wt-apikey",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAPIKey:      "k1",
			coreauth.AttributeConfigIndex: "0",
			coreauth.AttributeSource:      "config:codex:test",
		},
	}
	if _, ok := registerForTest(t, service, apiKeyAuth)["web-a"]; ok {
		t.Fatal("web-a must not be registered on codex API-key auths")
	}
}

func TestWebTextAliasExcludedByOAuthExcludedModels(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a", "web-b")
	cfg.OAuthExcludedModels = map[string][]string{"codex": {"web-a"}}
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)

	models := registerForTest(t, service, codexOAuthTestAuth("wt-excluded"))
	if _, ok := models["web-a"]; ok {
		t.Fatal("web-a must be excluded by oauth-excluded-models")
	}
	if _, ok := models["web-b"]; !ok {
		t.Fatal("web-b must stay registered")
	}
}

func TestWebTextAliasConflictsAreDropped(t *testing.T) {
	native := internalregistry.GetCodexProModels()
	if len(native) == 0 {
		t.Fatal("expected native codex models")
	}
	nativeID := native[0].ID
	published := stubWebTextHooks(t)

	cfg := webTextTestConfig(nativeID, "vendor/web-key", "WEB-OA", "web-img", "auto", "gpt-image-2", "web-plugin", "web-ok")
	cfg.CodexKey = []config.CodexKey{{APIKey: "k1", Models: []internalconfig.CodexModel{{Name: "upstream", Alias: "vendor/web-key"}}}}
	cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{"codex": {{Name: nativeID, Alias: "web-oa(high)"}}}
	cfg.WebImageModels = []string{"web-img"}
	service := &Service{cfg: cfg}
	// A plugin published web-plugin to a codex API-key auth.
	service.webText().pluginAPIKeyModels = map[string][]string{"plugin-key": {"web-plugin"}}

	service.applyWebTextConfig(cfg)
	got := service.effectiveWebTextAliases()
	if len(got) != 1 || got[0] != "web-ok" {
		t.Fatalf("effective aliases = %v, want [web-ok]", got)
	}
	published.mu.Lock()
	gotPublished := append([]string(nil), published.aliases...)
	published.mu.Unlock()
	if len(gotPublished) != 1 || gotPublished[0] != "web-ok" {
		t.Fatalf("published aliases = %v, want [web-ok]", gotPublished)
	}
	if coreauth.IsCodexWebTextModel(nativeID) || coreauth.IsCodexWebTextModel("vendor/web-key") || coreauth.IsCodexWebTextModel("auto") {
		t.Fatal("dropped aliases must not be in the scheduler web-text set")
	}
	if !coreauth.IsCodexWebTextModel("web-ok(high)") {
		t.Fatal("web-ok must be in the scheduler web-text set")
	}
	if handlers.IsWebTextModel("web-plugin") {
		t.Fatal("plugin-published API-key model must win over the web alias")
	}
}

func TestWebTextPluginAPIKeyModelChangeRecomputes(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)
	if !coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("web-a must start effective")
	}
	service.noteWebTextPluginAPIKeyModels("plugin-key", []*ModelInfo{{ID: "web-a"}})
	if coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("web-a must be dropped once a plugin publishes it to a codex API key")
	}
}

func TestWebTextAliasIgnoresAccountPrefix(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	cfg.ForceModelPrefix = true
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)

	auth := codexOAuthTestAuth("wt-prefix")
	auth.Prefix = "team"
	models := registerForTest(t, service, auth)
	if _, ok := models["web-a"]; !ok {
		t.Fatalf("base web-a must be registered with force-model-prefix: %v", models)
	}
	if _, ok := models["team/web-a"]; ok {
		t.Fatal("team/web-a must not be registered")
	}
}

func TestWebTextAliasMappingsPointingAtWebAliasAreIgnored(t *testing.T) {
	native := internalregistry.GetCodexFreeModels()
	if len(native) == 0 {
		t.Fatal("expected native codex free models")
	}
	nativeID := native[0].ID
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	cfg.OAuthModelAlias = map[string][]config.OAuthModelAlias{"codex": {{Name: "web-a", Alias: "global-web"}}}
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)

	toWeb := codexOAuthTestAuth("wt-local-web")
	coreauth.SetOAuthModelAliasesAttribute(toWeb, []internalconfig.OAuthModelAlias{{Name: "web-a", Alias: "local", Fork: true}})
	toNative := codexOAuthTestAuth("wt-local-native")
	coreauth.SetOAuthModelAliasesAttribute(toNative, []internalconfig.OAuthModelAlias{{Name: nativeID, Alias: "local", Fork: true}})

	webModels := registerForTest(t, service, toWeb)
	nativeModels := registerForTest(t, service, toNative)
	if _, ok := webModels["local"]; ok {
		t.Fatal("account alias local -> web-a must be ignored")
	}
	if _, ok := webModels["global-web"]; ok {
		t.Fatal("global alias global-web -> web-a must be ignored")
	}
	if _, ok := webModels["web-a"]; !ok {
		t.Fatal("web-a itself must stay registered")
	}
	if _, ok := nativeModels["local"]; !ok {
		t.Fatalf("account alias local -> %s must stay registered: %v", nativeID, nativeModels)
	}
}

func TestWebTextInactiveWhenKeepAliveOrHome(t *testing.T) {
	for name, mutate := range map[string]func(*config.Config){
		"keepalive": func(cfg *config.Config) { cfg.NonStreamKeepAliveInterval = 5 },
		"home":      func(cfg *config.Config) { cfg.Home.Enabled = true },
		"disabled":  func(cfg *config.Config) { cfg.WebText.Enabled = false },
	} {
		t.Run(name, func(t *testing.T) {
			published := stubWebTextHooks(t)
			cfg := webTextTestConfig("web-a")
			mutate(cfg)
			service := &Service{cfg: cfg}
			service.applyWebTextConfig(cfg)
			if len(service.effectiveWebTextAliases()) != 0 || coreauth.IsCodexWebTextModel("web-a") {
				t.Fatal("inactive web-text must publish no aliases")
			}
			published.mu.Lock()
			reason := published.reason
			published.mu.Unlock()
			if reason == "" {
				t.Fatal("inactive web-text must publish a reason")
			}
			if _, ok := registerForTest(t, service, codexOAuthTestAuth("wt-inactive-"+name))["web-a"]; ok {
				t.Fatal("inactive web-text must not register aliases")
			}
		})
	}
}

func TestWebTextNativeCatalogUpdateDropsAlias(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)
	auth := codexOAuthTestAuth("wt-native-update")
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service.registerModelsForAuth(context.Background(), auth)
	if _, ok := registeredModels(t, auth.ID)["web-a"]; !ok {
		t.Fatal("web-a must be registered before the catalog update")
	}

	oldNative := webTextNativeCodexCatalogs
	webTextNativeCodexCatalogs = func() [][]*ModelInfo {
		return append(oldNative(), []*ModelInfo{{ID: "web-a"}})
	}
	service.handleModelCatalogRefresh([]string{"codex"})

	if coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("web-a must be dropped after a native model with the same name appears")
	}
	if _, ok := registeredModels(t, auth.ID)["web-a"]; ok {
		t.Fatal("web-a must be unregistered from codex OAuth auths after the catalog update")
	}
}

func TestWebTextConfigReloadReregistersCodexOAuth(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig()
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)
	auth := codexOAuthTestAuth("wt-reload")
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service.registerModelsForAuth(context.Background(), auth)

	next := webTextTestConfig("web-a")
	if !service.applyConfigUpdateWithAuthSynthesis(context.Background(), next, false) {
		t.Fatal("config update failed")
	}
	if _, ok := registeredModels(t, auth.ID)["web-a"]; !ok {
		t.Fatal("web-a must be registered after enabling it by reload")
	}
	disabled := webTextTestConfig("web-a")
	disabled.WebText.Enabled = false
	if !service.applyConfigUpdateWithAuthSynthesis(context.Background(), disabled, false) {
		t.Fatal("config update failed")
	}
	if _, ok := registeredModels(t, auth.ID)["web-a"]; ok {
		t.Fatal("web-a must be unregistered after disabling web-text by reload")
	}
}

func TestWebTextPluginCatalogPathAddsAliases(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	cfg.ForceModelPrefix = true
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)

	auth := codexOAuthTestAuth("wt-plugin-catalog")
	auth.Prefix = "team"
	reg := internalregistry.GetGlobalRegistry()
	reg.UnregisterClient(auth.ID)
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service.registerPluginCatalogModels(auth, "codex", coreauth.AuthKindOAuth, nil, []*ModelInfo{{ID: "plugin-model"}})
	models := registeredModels(t, auth.ID)
	if _, ok := models["web-a"]; !ok {
		t.Fatalf("plugin catalog path must add web-a: %v", models)
	}
	if _, ok := models["team/web-a"]; ok {
		t.Fatal("plugin catalog path must not add team/web-a")
	}

	reg.UnregisterClient(auth.ID)
	service.registerPluginCatalogModels(auth, "codex", coreauth.AuthKindOAuth, []string{"web-*"}, []*ModelInfo{{ID: "plugin-model"}})
	if _, ok := registeredModels(t, auth.ID)["web-a"]; ok {
		t.Fatal("plugin catalog path must apply exclusions to web aliases")
	}
}

func TestWebTextDiscoveryScheduleBackoff(t *testing.T) {
	schedule := &webTextDiscoverySchedule{interval: 30 * time.Minute}
	steps := []struct {
		outcome webTextDiscoveryOutcome
		want    time.Duration
	}{
		{webTextDiscoveryNoAuth, time.Minute},
		{webTextDiscoveryNoAuth, time.Minute},
		{webTextDiscoveryFailed, time.Minute},
		{webTextDiscoveryFailed, 2 * time.Minute},
		{webTextDiscoveryFailed, 4 * time.Minute},
		{webTextDiscoveryFailed, 8 * time.Minute},
		{webTextDiscoveryFailed, 16 * time.Minute},
		{webTextDiscoveryFailed, 30 * time.Minute},
		{webTextDiscoveryFailed, 30 * time.Minute},
		{webTextDiscoverySucceeded, 30 * time.Minute},
		{webTextDiscoveryNoAuth, 30 * time.Minute},
		{webTextDiscoveryFailed, time.Minute},
		{webTextDiscoverySucceeded, 30 * time.Minute},
	}
	for i, step := range steps {
		if got := schedule.next(step.outcome); got != step.want {
			t.Fatalf("step %d: next(%v) = %v, want %v", i, step.outcome, got, step.want)
		}
	}
}

func TestWebTextDiscoveryPicksTextQuotaCooledAuthAndSkipsBlocked(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)
	now := time.Now()

	textCooled := codexOAuthTestAuth("wt-disc-text-quota")
	textCooled.Unavailable = true
	textCooled.Quota = coreauth.QuotaState{Exceeded: true, Reason: "credential_quota", NextRecoverAt: now.Add(time.Hour)}
	textCooled.NextRetryAfter = now.Add(time.Hour)
	revoked := codexOAuthTestAuth("wt-disc-revoked")
	revoked.CredentialRevoked = true
	disabled := codexOAuthTestAuth("wt-disc-disabled")
	disabled.Disabled = true
	disabled.Status = coreauth.StatusDisabled
	apiKey := &coreauth.Auth{ID: "wt-disc-apikey", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAPIKey: "k"}}
	for _, auth := range []*coreauth.Auth{textCooled, revoked, disabled, apiKey} {
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register %s: %v", auth.ID, errRegister)
		}
	}

	webTextDiscoveryPick = func(n int) int {
		if n != 1 {
			t.Errorf("usable auths = %d, want 1", n)
		}
		return 0
	}
	picked := service.pickWebTextDiscoveryAuth(now)
	if picked == nil || picked.ID != textCooled.ID {
		t.Fatalf("picked = %v, want %s", picked, textCooled.ID)
	}
	creds := service.webTextCredentials(picked)
	if creds.AccessToken != "tok-"+textCooled.ID || creds.AccountID != "acct-"+textCooled.ID || creds.AuthID != textCooled.ID {
		t.Fatalf("credentials = %+v", creds)
	}
}

func TestWebTextDiscoveryLoopRunsAndStopsOnReload(t *testing.T) {
	stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)
	if _, errRegister := manager.Register(context.Background(), codexOAuthTestAuth("wt-loop")); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}

	attempts := make(chan string, 16)
	webTextRunDiscovery = func(_ context.Context, creds webimage.Credentials, authID string) error {
		attempts <- authID
		return errors.New("boom")
	}
	waits := make(chan time.Duration, 16)
	release := make(chan struct{})
	webTextDiscoveryWait = func(ctx context.Context, d time.Duration, _ <-chan struct{}) bool {
		waits <- d
		select {
		case <-ctx.Done():
			return false
		case <-release:
			return true
		}
	}
	webTextDiscoveryPick = func(int) int { return 0 }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.startWebTextDiscovery(ctx)

	expectAttempt := func() {
		t.Helper()
		select {
		case id := <-attempts:
			if id != "wt-loop" {
				t.Fatalf("discovery auth = %q", id)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("discovery attempt not made")
		}
	}
	expectWait := func(want time.Duration) {
		t.Helper()
		select {
		case got := <-waits:
			if got != want {
				t.Fatalf("wait = %v, want %v", got, want)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("discovery did not wait")
		}
	}
	expectAttempt()
	expectWait(time.Minute)
	release <- struct{}{}
	expectAttempt()
	expectWait(2 * time.Minute)

	// Disabling web-text by reload stops the loop.
	disabled := webTextTestConfig("web-a")
	disabled.WebText.Enabled = false
	service.cfgMu.Lock()
	service.cfg = disabled
	service.cfgMu.Unlock()
	service.applyWebTextConfig(disabled)
	service.syncWebTextDiscovery(disabled)
	if service.webText().discovery != nil {
		t.Fatal("discovery loop must stop when web-text is disabled")
	}
	select {
	case id := <-attempts:
		t.Fatalf("unexpected discovery attempt after stop: %s", id)
	default:
	}

	// Re-enabling restarts it with an immediate attempt; shutdown stops it.
	service.cfgMu.Lock()
	service.cfg = cfg
	service.cfgMu.Unlock()
	service.applyWebTextConfig(cfg)
	service.syncWebTextDiscovery(cfg)
	expectAttempt()
	expectWait(time.Minute)
	service.stopWebTextDiscovery()
	if service.webText().discovery != nil {
		t.Fatal("discovery loop must stop at shutdown")
	}
}

func TestWebTextAliasConflictsWithPrefixedCodexAPIKeyModels(t *testing.T) {
	for _, force := range []bool{false, true} {
		stubWebTextHooks(t)
		cfg := webTextTestConfig("team/lookup", "team/web-ok", "web-ok")
		cfg.ForceModelPrefix = force
		cfg.CodexKey = []config.CodexKey{{APIKey: "k1", Prefix: "team", Models: []internalconfig.CodexModel{{Name: "upstream", Alias: "lookup"}}}}
		service := &Service{cfg: cfg}
		service.applyWebTextConfig(cfg)

		apiKeyAuth := &coreauth.Auth{
			ID:       "wt-prefixed-apikey",
			Provider: "codex",
			Prefix:   "team",
			Status:   coreauth.StatusActive,
			Attributes: map[string]string{
				coreauth.AttributeAPIKey:      "k1",
				coreauth.AttributeConfigIndex: "0",
				coreauth.AttributeSource:      "config:codex:test",
			},
		}
		if _, ok := registerForTest(t, service, apiKeyAuth)["team/lookup"]; !ok {
			t.Fatalf("force=%v: API key must register team/lookup", force)
		}
		got := service.effectiveWebTextAliases()
		if len(got) != 2 || got[0] != "team/web-ok" || got[1] != "web-ok" {
			t.Fatalf("force=%v: effective aliases = %v, want [team/web-ok web-ok]", force, got)
		}
		if coreauth.IsCodexWebTextModel("team/lookup") {
			t.Fatalf("force=%v: team/lookup must be dropped", force)
		}
	}
}

func TestWebTextAliasConflictsWithPrefixedPluginAPIKeyModels(t *testing.T) {
	for _, force := range []bool{false, true} {
		stubWebTextHooks(t)
		cfg := webTextTestConfig("team/lookup", "web-ok")
		cfg.ForceModelPrefix = force
		service := &Service{cfg: cfg}
		service.applyWebTextConfig(cfg)

		auth := &coreauth.Auth{
			ID:         "wt-plugin-prefixed-apikey",
			Provider:   "codex",
			Prefix:     "team",
			Status:     coreauth.StatusActive,
			Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindAPIKey, coreauth.AttributeAPIKey: "pk"},
		}
		reg := internalregistry.GetGlobalRegistry()
		reg.UnregisterClient(auth.ID)
		t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
		service.registerPluginCatalogModels(auth, "codex", coreauth.AuthKindAPIKey, nil, []*ModelInfo{{ID: "lookup"}})
		if _, ok := registeredModels(t, auth.ID)["team/lookup"]; !ok {
			t.Fatalf("force=%v: plugin API key must register team/lookup", force)
		}
		got := service.effectiveWebTextAliases()
		if len(got) != 1 || got[0] != "web-ok" {
			t.Fatalf("force=%v: effective aliases = %v, want [web-ok]", force, got)
		}
	}
}

// Web aliases are accessed only by their plain base name, so an alias containing
// '/' is dropped at config load and never registered or published, also not via an
// account prefix that would strip "team/" and route to a different alias.
func TestWebTextAliasWithSlashDroppedAndNotRegistered(t *testing.T) {
	published := stubWebTextHooks(t)
	cfg, errParse := internalconfig.ParseConfigBytes([]byte(`
web-text:
  enabled: true
  models:
    - alias: team/web-ok
      candidates:
        - model: gpt-6-t-mini
    - alias: web-ok
      candidates:
        - model: gpt-6-t-mini
`))
	if errParse != nil {
		t.Fatalf("ParseConfigBytes() error = %v", errParse)
	}
	service := &Service{cfg: cfg}
	service.applyWebTextConfig(cfg)

	if got := service.effectiveWebTextAliases(); len(got) != 1 || got[0] != "web-ok" {
		t.Fatalf("effective aliases = %v, want [web-ok]", got)
	}
	published.mu.Lock()
	aliases := append([]string(nil), published.aliases...)
	published.mu.Unlock()
	if len(aliases) != 1 || aliases[0] != "web-ok" {
		t.Fatalf("published aliases = %v, want [web-ok]", aliases)
	}
	if coreauth.IsCodexWebTextModel("team/web-ok") {
		t.Fatal("team/web-ok must not be a web-text model")
	}

	auth := codexOAuthTestAuth("wt-slash")
	auth.Prefix = "team"
	models := registerForTest(t, service, auth)
	if _, ok := models["team/web-ok"]; ok {
		t.Fatalf("team/web-ok must not be registered: %v", models)
	}
	if _, ok := models["web-ok"]; !ok {
		t.Fatalf("web-ok must stay registered: %v", models)
	}
}

// TestWebTextPluginAPIKeyConflictClearedWhenSourceGoes checks that a plugin
// conflict record of a codex API-key auth stops dropping web-a once that auth
// is removed, disabled or falls back to the built-in catalog, and that codex
// OAuth registrations get web-a back without a restart.
func TestWebTextPluginAPIKeyConflictClearedWhenSourceGoes(t *testing.T) {
	for _, path := range []string{"removed", "disabled", "builtin-catalog"} {
		t.Run(path, func(t *testing.T) {
			stubWebTextHooks(t)
			cfg := webTextTestConfig("web-a")
			cfg.CodexKey = []config.CodexKey{{APIKey: "k1"}}
			manager := coreauth.NewManager(nil, nil, nil)
			service := &Service{cfg: cfg, coreManager: manager}
			service.applyWebTextConfig(cfg)

			oauth := codexOAuthTestAuth("wt-m2-oauth-" + path)
			apiKey := &coreauth.Auth{
				ID:       "wt-m2-key-" + path,
				Provider: "codex",
				Status:   coreauth.StatusActive,
				Attributes: map[string]string{
					coreauth.AttributeAPIKey:      "k1",
					coreauth.AttributeConfigIndex: "0",
					coreauth.AttributeSource:      "config:codex:test",
				},
			}
			reg := internalregistry.GetGlobalRegistry()
			for _, auth := range []*coreauth.Auth{oauth, apiKey} {
				if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
					t.Fatalf("register %s: %v", auth.ID, errRegister)
				}
				authID := auth.ID
				t.Cleanup(func() { reg.UnregisterClient(authID) })
			}

			// A model-catalog plugin publishes web-a to the codex API key.
			service.registerPluginCatalogModels(apiKey, "codex", coreauth.AuthKindAPIKey, nil, []*ModelInfo{{ID: "web-a"}})
			if coreauth.IsCodexWebTextModel("web-a") {
				t.Fatal("web-a must be dropped while the plugin publishes it to a codex API key")
			}
			service.registerModelsForAuth(context.Background(), oauth)
			if _, ok := registeredModels(t, oauth.ID)["web-a"]; ok {
				t.Fatal("web-a must not be registered on codex OAuth while dropped")
			}

			switch path {
			case "removed":
				service.applyCoreAuthRemoval(context.Background(), apiKey.ID)
			case "disabled":
				disabled := apiKey.Clone()
				disabled.Disabled = true
				disabled.Status = coreauth.StatusDisabled
				if _, errUpdate := manager.Update(context.Background(), disabled); errUpdate != nil {
					t.Fatalf("disable: %v", errUpdate)
				}
				service.registerModelsForAuth(context.Background(), disabled)
			case "builtin-catalog":
				// No plugin handles the catalog any more (pluginHost is nil).
				service.registerModelsForAuth(context.Background(), apiKey)
			}

			if !coreauth.IsCodexWebTextModel("web-a") {
				t.Fatal("web-a must become effective again once its last conflicting source is gone")
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				if _, ok := registeredModels(t, oauth.ID)["web-a"]; ok {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("codex OAuth registration was not refreshed with web-a")
				}
				time.Sleep(5 * time.Millisecond)
			}
		})
	}
}

// TestWebTextSuffixAliasConsistentAcrossLevels checks that routing/quota
// (coreauth) and the web executor (webtext) agree on which names are web-text
// aliases: a configured "web-a(high)" is dropped everywhere, while a configured
// "web-a" requested as "web-a(high)" is web at both levels.
func TestWebTextSuffixAliasConsistentAcrossLevels(t *testing.T) {
	stubWebTextHooks(t)
	webTextPublishAliases = webtext.SetEffectiveAliases
	t.Cleanup(func() { webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil) })

	suffixed := webTextTestConfig("web-a(high)")
	suffixed.NormalizeWebTextConfig()
	service := &Service{cfg: suffixed}
	service.applyWebTextConfig(suffixed)
	for _, name := range []string{"web-a", "web-a(high)"} {
		if coreauth.IsCodexWebTextModel(name) || webtext.IsEffectiveAlias(name) {
			t.Fatalf("%q: coreauth=%v webtext=%v, want both false for a suffixed configured alias",
				name, coreauth.IsCodexWebTextModel(name), webtext.IsEffectiveAlias(name))
		}
	}

	plain := webTextTestConfig("web-a")
	plain.NormalizeWebTextConfig()
	service = &Service{cfg: plain}
	service.applyWebTextConfig(plain)
	for _, name := range []string{"web-a", "web-a(high)", "WEB-A(low)"} {
		if !coreauth.IsCodexWebTextModel(name) || !webtext.IsEffectiveAlias(name) || !handlers.IsWebTextModel(name) {
			t.Fatalf("%q: coreauth=%v webtext=%v handlers=%v, want all true",
				name, coreauth.IsCodexWebTextModel(name), webtext.IsEffectiveAlias(name), handlers.IsWebTextModel(name))
		}
	}
}
