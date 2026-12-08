package auth

import (
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestOAuthModelAliasIgnoresEntriesNamingWebTextAlias(t *testing.T) {
	SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { SetCodexWebTextModels(nil) })

	m := NewManager(nil, nil, nil)
	m.SetOAuthModelAlias(map[string][]internalconfig.OAuthModelAlias{
		"codex": {
			{Name: "web-a", Alias: "global-web"},
			{Name: "gpt-5.5", Alias: "global-native"},
		},
	})

	toWeb := &Auth{ID: "a-web", Provider: "codex", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	SetOAuthModelAliasesAttribute(toWeb, []internalconfig.OAuthModelAlias{{Name: "web-a", Alias: "local"}})
	toNative := &Auth{ID: "a-native", Provider: "codex", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	SetOAuthModelAliasesAttribute(toNative, []internalconfig.OAuthModelAlias{{Name: "gpt-5.5", Alias: "local"}})
	asWebAlias := &Auth{ID: "a-alias", Provider: "codex", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	SetOAuthModelAliasesAttribute(asWebAlias, []internalconfig.OAuthModelAlias{{Name: "gpt-5.5", Alias: "WEB-A"}})

	if got := m.resolveOAuthModelAliasWithResult(toWeb, "local").UpstreamModel; got != "" {
		t.Fatalf("account alias local -> web-a resolved to %q, want ignored", got)
	}
	if got := m.resolveOAuthModelAliasWithResult(toNative, "local").UpstreamModel; got != "gpt-5.5" {
		t.Fatalf("account alias local -> gpt-5.5 resolved to %q", got)
	}
	if got := m.resolveOAuthModelAliasWithResult(toNative, "global-web").UpstreamModel; got != "" {
		t.Fatalf("global alias global-web -> web-a resolved to %q, want ignored", got)
	}
	if got := m.resolveOAuthModelAliasWithResult(toNative, "global-native").UpstreamModel; got != "gpt-5.5" {
		t.Fatalf("global alias global-native resolved to %q", got)
	}
	if got := m.resolveOAuthModelAliasWithResult(asWebAlias, "web-a(high)").UpstreamModel; got != "" {
		t.Fatalf("account alias named after the web alias resolved to %q, want ignored", got)
	}
}

func TestFilterWebTextAliasConflictsOnlyAffectsCodex(t *testing.T) {
	SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { SetCodexWebTextModels(nil) })
	aliases := []internalconfig.OAuthModelAlias{{Name: "web-a", Alias: "x"}, {Name: "y", Alias: "web-a(low)"}, {Name: "y", Alias: "z"}}
	kept, ignored := FilterWebTextAliasConflicts("codex", aliases)
	if len(kept) != 1 || kept[0].Alias != "z" || len(ignored) != 2 {
		t.Fatalf("codex filter kept=%v ignored=%v", kept, ignored)
	}
	kept, ignored = FilterWebTextAliasConflicts("claude", aliases)
	if len(kept) != 3 || len(ignored) != 0 {
		t.Fatalf("claude filter kept=%v ignored=%v", kept, ignored)
	}
}

func TestCodexWebLineAuthUsable(t *testing.T) {
	SetCodexWebTextModels([]string{"web-a"})
	t.Cleanup(func() { SetCodexWebTextModels(nil) })
	oauth := &Auth{ID: "u1", Provider: "codex", Attributes: map[string]string{AttributeAuthKind: AuthKindOAuth}}
	if !CodexWebLineAuthUsable(oauth, "web-a", time.Now()) {
		t.Fatal("plain codex OAuth auth must be usable")
	}
	apiKey := &Auth{ID: "u2", Provider: "codex", Attributes: map[string]string{AttributeAPIKey: "k"}}
	if CodexWebLineAuthUsable(apiKey, "web-a", time.Now()) {
		t.Fatal("codex API-key auth must not be usable")
	}
}
