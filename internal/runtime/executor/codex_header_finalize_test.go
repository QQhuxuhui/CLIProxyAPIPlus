package executor

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

func registerVersionTestModel(t *testing.T, clientID, modelID string, headers map[string]string) {
	t.Helper()
	reg := registry.GetGlobalRegistry()
	reg.RegisterClient(clientID, "codex", []*registry.ModelInfo{{
		ID:     modelID,
		Config: &registry.ModelConfig{OverrideHeader: headers},
	}})
	t.Cleanup(func() { reg.UnregisterClient(clientID) })
}

func oauthAuthForVersionTest(withAccountID bool) *cliproxyauth.Auth {
	metadata := map[string]any{"access_token": "oauth-token", "email": "user@example.com"}
	if withAccountID {
		metadata["account_id"] = "acct-version-test"
	}
	return &cliproxyauth.Auth{ID: "version-test.json", Provider: "codex", Metadata: metadata}
}

func newVersionTestRequest(t *testing.T) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, "https://chatgpt.com/backend-api/codex/responses", nil)
	if err != nil {
		t.Fatalf("NewRequest error = %v", err)
	}
	return req
}

func TestApplyModelHeaderOverridesForAuthSyncsVersionForOAuth(t *testing.T) {
	cfg := &config.Config{}
	cfg.Codex.CloakingUserAgent = "codex_cli_rs/0.172.0 (Ubuntu 22.4.0; x86_64) xterm-256color"

	for _, withAccountID := range []bool{true, false} {
		auth := oauthAuthForVersionTest(withAccountID)

		req := newVersionTestRequest(t)
		applyCodexHeaders(req, auth, "oauth-token", true, cfg, http.Header{})
		applyModelHeaderOverridesForAuth(req.Header, "gpt-5.6-luna", cfg, auth, nil)
		if got := req.Header.Get("Version"); got != "0.172.0" {
			t.Errorf("account_id=%v: missing Version should be filled from UA, got %q", withAccountID, got)
		}

		req = newVersionTestRequest(t)
		client := http.Header{}
		client.Set("Version", "0.150.0")
		applyCodexHeaders(req, auth, "oauth-token", true, cfg, client)
		applyModelHeaderOverridesForAuth(req.Header, "gpt-5.6-luna", cfg, auth, nil)
		if got := req.Header.Get("Version"); got != "0.172.0" {
			t.Errorf("account_id=%v: client Version should be rewritten to the UA version, got %q", withAccountID, got)
		}
	}
}

func TestApplyModelHeaderOverridesForAuthUsesFinalModelUserAgent(t *testing.T) {
	registerVersionTestModel(t, "version-test-model-ua", "version-test-model-ua", map[string]string{
		"user-agent": "codex_cli_rs/0.199.0 (Ubuntu 22.4.0; x86_64) xterm-256color",
	})
	cfg := &config.Config{} // no cloaking-user-agent: the model override decides the final UA
	auth := oauthAuthForVersionTest(true)

	req := newVersionTestRequest(t)
	applyCodexHeaders(req, auth, "oauth-token", true, cfg, http.Header{})
	applyModelHeaderOverridesForAuth(req.Header, "version-test-model-ua", cfg, auth, nil)
	if ua, version := req.Header.Get("User-Agent"), req.Header.Get("Version"); version != "0.199.0" {
		t.Fatalf("HTTP Version = %q for UA %q, want 0.199.0", version, ua)
	}

	ws := applyCodexWebsocketHeaders(req.Context(), http.Header{}, auth, "oauth-token", cfg, false, http.Header{})
	applyModelHeaderOverridesForAuth(ws, "version-test-model-ua", cfg, auth, nil)
	if ua, version := ws.Get("User-Agent"), ws.Get("Version"); version != "0.199.0" {
		t.Fatalf("WS Version = %q for UA %q, want 0.199.0", version, ua)
	}
}

func TestApplyModelHeaderOverridesForAuthKeepsClientVersionForVersionlessUA(t *testing.T) {
	registerVersionTestModel(t, "version-test-model-bare", "version-test-model-bare", map[string]string{
		"user-agent": "codex_cli_rs",
	})
	cfg := &config.Config{}
	auth := oauthAuthForVersionTest(true)

	req := newVersionTestRequest(t)
	client := http.Header{}
	client.Set("Version", "0.150.0")
	applyCodexHeaders(req, auth, "oauth-token", true, cfg, client)
	applyModelHeaderOverridesForAuth(req.Header, "version-test-model-bare", cfg, auth, nil)
	if got := req.Header.Get("Version"); got != "0.150.0" {
		t.Fatalf("Version = %q, want the client value 0.150.0 when the final UA has no version", got)
	}
}

func TestApplyModelHeaderOverridesForAuthLeavesAPIKeyVersion(t *testing.T) {
	registerVersionTestModel(t, "version-test-model-apikey", "version-test-model-apikey", map[string]string{
		"user-agent": "codex_cli_rs/0.199.0",
	})
	cfg := &config.Config{}
	cfg.Codex.CloakingUserAgent = "codex_cli_rs/0.172.0 (Ubuntu 22.4.0; x86_64) xterm-256color"
	auth := &cliproxyauth.Auth{
		ID:         "apikey.json",
		Provider:   "codex",
		Attributes: map[string]string{"api_key": "sk-test", "header:ChatGPT-Account-ID": "acct-custom"},
	}

	req := newVersionTestRequest(t)
	client := http.Header{}
	client.Set("Version", "0.150.0")
	applyCodexHeaders(req, auth, "sk-test", true, cfg, client)
	applyModelHeaderOverridesForAuth(req.Header, "version-test-model-apikey", cfg, auth, nil)
	if got := req.Header.Get("Version"); got != "0.150.0" {
		t.Fatalf("API key Version = %q, want unchanged 0.150.0", got)
	}
}

func TestApplyModelHeaderOverridesForAuthRespectsDisabledCloaking(t *testing.T) {
	cfg := &config.Config{}
	cfg.Codex.DisableCodexCloaking = true
	auth := oauthAuthForVersionTest(true)

	req := newVersionTestRequest(t)
	client := http.Header{}
	client.Set("Version", "0.150.0")
	client.Set("User-Agent", "codex_cli_rs/0.172.0")
	applyCodexHeaders(req, auth, "oauth-token", true, cfg, client)
	applyModelHeaderOverridesForAuth(req.Header, "gpt-5.6-luna", cfg, auth, nil)
	if got := req.Header.Get("Version"); got != "0.150.0" {
		t.Fatalf("Version with cloaking disabled = %q, want 0.150.0", got)
	}
}
