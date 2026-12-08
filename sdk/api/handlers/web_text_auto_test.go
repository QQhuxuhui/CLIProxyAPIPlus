package handlers

import (
	"context"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

// TestAutoModelNeverResolvesToWebTextAlias checks that "auto" model
// resolution skips effective web-text aliases, so a web alias is reachable
// only by its exact base name.
func TestAutoModelNeverResolvesToWebTextAlias(t *testing.T) {
	cases := map[string]struct {
		extraModels []string
		wantCalls   int
	}{
		"only-web-alias":      {wantCalls: 0},
		"web-alias-and-plain": {extraModels: []string{"auto-plain-model"}, wantCalls: 3},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			coreauth.SetCodexWebTextModels([]string{"web-only"})
			t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })

			codex := &webTextTestExecutor{provider: "codex"}
			manager := coreauth.NewManager(nil, nil, nil)
			manager.RegisterExecutor(codex)
			auth := &coreauth.Auth{ID: "web-text-auto-codex", Provider: "codex", Status: coreauth.StatusActive, Attributes: map[string]string{coreauth.AttributeAuthKind: coreauth.AuthKindOAuth}}
			if _, errRegister := manager.Register(context.Background(), auth); errRegister != nil {
				t.Fatalf("register: %v", errRegister)
			}
			models := []*registry.ModelInfo{{ID: "web-only"}}
			for _, id := range tc.extraModels {
				models = append(models, &registry.ModelInfo{ID: id})
			}
			registry.GetGlobalRegistry().RegisterClient(auth.ID, auth.Provider, models)
			t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(auth.ID) })
			handler := NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, manager)

			for _, model := range []string{"auto", "auto(high)"} {
				if _, normalized, _ := handler.getRequestDetails(model); IsWebTextModel(thinking.ParseSuffix(normalized).ModelName) {
					t.Fatalf("%s resolved to web-text alias %q", model, normalized)
				}
			}
			body := []byte(`{"model":"auto","input":"hi"}`)
			_, _, _ = handler.ExecuteWithAuthManager(context.Background(), "openai-response", "auto", body, "")
			data, _, errs := handler.ExecuteStreamWithAuthManager(context.Background(), "openai-response", "auto(high)", body, "")
			if data != nil {
				for range data {
				}
			}
			for range errs {
			}
			_, _, _ = handler.ExecuteCountWithAuthManager(context.Background(), "openai-response", "auto", body, "")

			if calls, _, _ := codex.snapshot(); calls != tc.wantCalls {
				t.Fatalf("codex calls = %d, want %d", calls, tc.wantCalls)
			}
		})
	}
}
