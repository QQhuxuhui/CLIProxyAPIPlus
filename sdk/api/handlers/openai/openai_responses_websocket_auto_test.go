package openai

import (
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func TestResponsesWebsocketAutoSkipsWebTextAlias(t *testing.T) {
	coreauth.SetCodexWebTextModels([]string{"ws-web-only"})
	t.Cleanup(func() { coreauth.SetCodexWebTextModels(nil) })
	registry.GetGlobalRegistry().RegisterClient("ws-auto-codex", "codex", []*registry.ModelInfo{{ID: "ws-web-only"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("ws-auto-codex") })

	for _, model := range []string{"auto", "auto(high)"} {
		if got := responsesWebsocketResolvedModelName(model); got != model {
			t.Fatalf("%s resolved to %q, want unresolved", model, got)
		}
	}
}
