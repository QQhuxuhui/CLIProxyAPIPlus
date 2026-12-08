package cliproxy

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	internalregistry "github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

// A model-catalog refresh that computed its alias set from the enabled config
// must not republish it after a reload has disabled web-text in the meantime.
func TestWebTextStaleCatalogRefreshDoesNotReenable(t *testing.T) {
	stubWebTextHooks(t)
	webTextPublishAliases = webtext.SetEffectiveAliases
	t.Cleanup(func() { webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil) })

	enabled := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: enabled, coreManager: manager}
	service.applyWebTextConfig(enabled)
	auth := codexOAuthTestAuth("wt-stale-refresh")
	if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
		t.Fatalf("register auth: %v", errRegister)
	}
	reg := internalregistry.GetGlobalRegistry()
	t.Cleanup(func() { reg.UnregisterClient(auth.ID) })
	service.registerModelsForAuth(context.Background(), auth)
	if _, ok := registeredModels(t, auth.ID)["web-a"]; !ok || !webtext.IsEffectiveAlias("web-a") {
		t.Fatal("web-a must be published before the race")
	}

	// The refresh pauses inside its alias computation (the native catalog read).
	entered := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	oldNative := webTextNativeCodexCatalogs
	webTextNativeCodexCatalogs = func() [][]*ModelInfo {
		once.Do(func() {
			close(entered)
			<-release
		})
		return oldNative()
	}
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		service.handleModelCatalogRefresh([]string{"codex"})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not start computing aliases")
	}

	disabled := webTextTestConfig("web-a")
	disabled.WebText.Enabled = false
	if !service.applyConfigUpdateWithAuthSynthesis(context.Background(), disabled, false) {
		t.Fatal("config update failed")
	}
	if coreauth.IsCodexWebTextModel("web-a") || webtext.IsEffectiveAlias("web-a") {
		t.Fatal("web-a must be disabled after the reload")
	}

	close(release)
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not finish")
	}

	if coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("stale refresh re-enabled web-a in the coreauth set")
	}
	if webtext.IsEffectiveAlias("web-a") {
		t.Fatal("stale refresh re-enabled web-a in the webtext executor")
	}
	if len(service.effectiveWebTextAliases()) != 0 {
		t.Fatalf("service aliases = %v, want none", service.effectiveWebTextAliases())
	}
	if _, ok := registeredModels(t, auth.ID)["web-a"]; ok {
		t.Fatal("stale refresh re-registered web-a on the codex OAuth auth")
	}
}

// A catalog-refresh re-registration that started before a reload disabled
// web-text must not write web-a after the reload re-registered the auth.
func TestWebTextStaleRefreshRegistrationDoesNotReaddAlias(t *testing.T) {
	stubWebTextHooks(t)
	webTextPublishAliases = webtext.SetEffectiveAliases
	t.Cleanup(func() { webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil) })

	enabled := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: enabled, coreManager: manager}
	service.applyWebTextConfig(enabled)
	reg := internalregistry.GetGlobalRegistry()
	authIDs := []string{"wt-stale-reg-1", "wt-stale-reg-2"}
	for _, id := range authIDs {
		auth := codexOAuthTestAuth(id)
		if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
			t.Fatalf("register auth: %v", errRegister)
		}
		t.Cleanup(func() { reg.UnregisterClient(id) })
		service.registerModelsForAuth(context.Background(), auth)
		if _, ok := registeredModels(t, id)["web-a"]; !ok {
			t.Fatalf("%s: web-a must be registered before the race", id)
		}
	}

	// The refresh registers each auth twice (the second pass re-applies the
	// latest auth snapshot) in parallel workers; the final write of every auth
	// pauses right before writing, after its alias set was read. Pausing all of
	// them also orders every earlier refresh read before the reload.
	entered := make(chan string, len(authIDs))
	release := make(chan struct{})
	var mu sync.Mutex
	calls := make(map[string]int)
	oldHook := webTextBeforeRegistrationWrite
	webTextBeforeRegistrationWrite = func(authID string) {
		mu.Lock()
		calls[authID]++
		n := calls[authID]
		mu.Unlock()
		if n == 2 {
			entered <- authID
			<-release
		}
	}
	t.Cleanup(func() { webTextBeforeRegistrationWrite = oldHook })

	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		service.handleModelCatalogRefresh([]string{"codex"})
	}()
	for range authIDs {
		select {
		case <-entered:
		case <-time.After(5 * time.Second):
			t.Fatal("refresh registrations did not reach their final write")
		}
	}

	disabled := webTextTestConfig("web-a")
	disabled.WebText.Enabled = false
	if !service.applyConfigUpdateWithAuthSynthesis(context.Background(), disabled, false) {
		t.Fatal("config update failed")
	}
	for _, id := range authIDs {
		if _, ok := registeredModels(t, id)["web-a"]; ok {
			t.Fatalf("%s: web-a must be unregistered after the reload", id)
		}
	}

	close(release)
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("catalog refresh did not finish")
	}
	for _, id := range authIDs {
		if _, ok := registeredModels(t, id)["web-a"]; ok {
			t.Fatalf("%s: stale refresh registration re-added web-a", id)
		}
	}
	if coreauth.IsCodexWebTextModel("web-a") || webtext.IsEffectiveAlias("web-a") {
		t.Fatal("web-a must stay disabled")
	}
}

// A callback that computed web-a as available must not republish it after a
// plugin published web-a to a codex API key and a newer callback withdrew the
// alias: plugin API-key records change the conflict inputs without changing
// the config pointer.
func TestWebTextStaleConflictSnapshotDoesNotRepublishAlias(t *testing.T) {
	stubWebTextHooks(t)
	webTextPublishAliases = webtext.SetEffectiveAliases
	t.Cleanup(func() { webtext.SetEffectiveAliases(internalconfig.WebTextConfig{}, nil) })

	cfg := webTextTestConfig("web-a")
	cfg.CodexKey = []config.CodexKey{{APIKey: "k1"}}
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)

	oauth := codexOAuthTestAuth("wt-stale-conflict-oauth")
	apiKey := &coreauth.Auth{
		ID:       "wt-stale-conflict-key",
		Provider: "codex",
		Status:   coreauth.StatusActive,
		Attributes: map[string]string{
			coreauth.AttributeAuthKind:    coreauth.AuthKindAPIKey,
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
		reg.UnregisterClient(authID)
		t.Cleanup(func() { reg.UnregisterClient(authID) })
	}
	service.registerModelsForAuth(context.Background(), oauth)
	if _, ok := registeredModels(t, oauth.ID)["web-a"]; !ok || !coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("web-a must be effective before the race")
	}

	// Callback A (a plugin model update of another codex API key) computes
	// web-a as available and pauses before publishing.
	entered := make(chan struct{})
	release := make(chan struct{})
	// Only the first computation pauses; sync.Once would also block B.
	var paused atomic.Bool
	oldHook := webTextAfterPublicationCompute
	webTextAfterPublicationCompute = func() {
		if paused.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	t.Cleanup(func() { webTextAfterPublicationCompute = oldHook })
	refreshDone := make(chan struct{})
	go func() {
		defer close(refreshDone)
		service.noteWebTextPluginAPIKeyModels("wt-stale-conflict-other-key", []*ModelInfo{{ID: "other-model"}})
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("callback A did not compute its publication")
	}

	// A plugin publishes web-a to the codex API key; callback B withdraws it.
	service.registerPluginCatalogModels(apiKey, "codex", coreauth.AuthKindAPIKey, nil, []*ModelInfo{{ID: "web-a"}})
	if coreauth.IsCodexWebTextModel("web-a") || webtext.IsEffectiveAlias("web-a") {
		t.Fatal("callback B must withdraw web-a")
	}

	close(release)
	select {
	case <-refreshDone:
	case <-time.After(5 * time.Second):
		t.Fatal("callback A did not finish")
	}

	if coreauth.IsCodexWebTextModel("web-a") {
		t.Fatal("stale callback republished web-a in the coreauth set")
	}
	if webtext.IsEffectiveAlias("web-a") {
		t.Fatal("stale callback republished web-a in the webtext executor")
	}
	if got := service.effectiveWebTextAliases(); len(got) != 0 {
		t.Fatalf("service aliases = %v, want none", got)
	}
	if _, ok := registeredModels(t, apiKey.ID)["web-a"]; !ok {
		t.Fatal("the codex API key must register web-a")
	}
	// B re-registers codex OAuth auths asynchronously; the final registration
	// must not carry web-a.
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := registeredModels(t, oauth.ID)["web-a"]; !ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("web-a stays registered on the codex OAuth auth")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
