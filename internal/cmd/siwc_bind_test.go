package cmd

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

const siwcCredential = `{"type":"codex","access_token":"a","refresh_token":"r","account_id":"acct-1","big":12345678901234567890}`

func TestResolveSIWCBindTarget(t *testing.T) {
	dir := t.TempDir()
	outside := filepath.Join(t.TempDir(), "outside.json")
	files := map[string]string{
		filepath.Join(dir, "a.json"):      strings.Replace(siwcCredential, `"big"`, `"siwc":{"client_id":"c1","device_id":"E61BBE28-07EF-466D-8E5D-A344F94AB305"},"proxy_url":"http://own.example:1","big"`, 1),
		filepath.Join(dir, "claude.json"): `{"type":"claude","access_token":"a","refresh_token":"r","account_id":"x"}`,
		filepath.Join(dir, "noacct.json"): `{"type":"codex","access_token":"a","refresh_token":"r"}`,
		outside:                           siwcCredential,
	}
	for path, content := range files {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg := &config.Config{AuthDir: dir}
	target, err := resolveSIWCBindTarget(cfg, "a.json")
	if err != nil {
		t.Fatal(err)
	}
	if target.accountID != "acct-1" || target.clientID != "c1" || target.deviceID != "e61bbe28-07ef-466d-8e5d-a344f94ab305" || target.proxyURL != "http://own.example:1" {
		t.Errorf("target = %+v", target)
	}
	if _, err = resolveSIWCBindTarget(cfg, filepath.Join(dir, "a.json")); err != nil {
		t.Errorf("absolute path: %v", err)
	}
	for _, raw := range []string{"", "..", "../a.json", "sub/a.json", "missing.json", "claude.json", "noacct.json", outside} {
		if _, err = resolveSIWCBindTarget(cfg, raw); err == nil {
			t.Errorf("%q was accepted", raw)
		}
	}
	home := &config.Config{AuthDir: dir}
	home.Home.Enabled = true
	if _, err = resolveSIWCBindTarget(home, "a.json"); err == nil {
		t.Error("Home mode was accepted")
	}
}

func TestSaveSIWCBinding(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "a.json")
	if err := os.WriteFile(path, []byte(siwcCredential), 0o600); err != nil {
		t.Fatal(err)
	}
	target, err := resolveSIWCBindTarget(&config.Config{AuthDir: dir}, "a.json")
	if err != nil {
		t.Fatal(err)
	}
	grant := func(account string) *codex.CodexSIWCTokenData {
		claims := base64.RawURLEncoding.EncodeToString([]byte(`{"https://api.openai.com/auth":{"chatgpt_account_id":"` + account + `"}}`))
		return &codex.CodexSIWCTokenData{AccessToken: "sa", RefreshToken: "sr", ClientID: "c", IDToken: "e30." + claims + ".s"}
	}
	if err = saveSIWCBinding(target, grant("acct-2")); err == nil {
		t.Error("the grant of another account was saved")
	}
	if raw, _ := os.ReadFile(path); string(raw) != siwcCredential {
		t.Fatalf("file = %s", raw)
	}
	if err = saveSIWCBinding(target, grant("acct-1")); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	saved, _ := codex.ReadCredentialMap(path)
	section, _ := saved["siwc"].(map[string]any)
	if saved["use_siwc"] != true || section["access_token"] != "sa" || saved["access_token"] != "a" || !strings.Contains(string(raw), "12345678901234567890") {
		t.Errorf("file = %s", raw)
	}
}
