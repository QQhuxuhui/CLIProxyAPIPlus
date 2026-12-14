package config

import (
	"strings"
	"testing"
)

func TestNormalizeProviderProxyURLs(t *testing.T) {
	cfg := &SDKConfig{ProviderProxyURLs: map[string]string{
		" Antigravity ": " socks5://a:1080 ",
		"codex":         "",
		"":              "http://x",
	}}
	cfg.NormalizeProviderProxyURLs()
	if len(cfg.ProviderProxyURLs) != 1 {
		t.Fatalf("expected 1 entry, got %v", cfg.ProviderProxyURLs)
	}
	if got := cfg.ProviderProxyURLs["antigravity"]; got != "socks5://a:1080" {
		t.Fatalf("unexpected normalized value: %q", got)
	}

	empty := &SDKConfig{ProviderProxyURLs: map[string]string{"codex": " "}}
	empty.NormalizeProviderProxyURLs()
	if empty.ProviderProxyURLs != nil {
		t.Fatalf("expected nil map after dropping empty entries, got %v", empty.ProviderProxyURLs)
	}

	var nilCfg *SDKConfig
	nilCfg.NormalizeProviderProxyURLs() // must not panic
}

func TestResolveProxyURLPriority(t *testing.T) {
	cfg := &SDKConfig{
		ProxyURL:          "http://global:8080",
		ProviderProxyURLs: map[string]string{"antigravity": "socks5://ag:1080", "codex": "direct"},
	}

	tests := []struct {
		name      string
		authProxy string
		provider  string
		want      string
	}{
		{"auth wins over provider and global", "http://auth:1", "antigravity", "http://auth:1"},
		{"provider wins over global", "", "antigravity", "socks5://ag:1080"},
		{"provider match is case-insensitive", "", "AntiGravity", "socks5://ag:1080"},
		{"provider direct is honored", "", "codex", "direct"},
		{"unknown provider falls back to global", "", "claude", "http://global:8080"},
		{"empty provider falls back to global", "", "", "http://global:8080"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := cfg.ResolveProxyURL(tc.authProxy, tc.provider); got != tc.want {
				t.Fatalf("ResolveProxyURL(%q,%q) = %q, want %q", tc.authProxy, tc.provider, got, tc.want)
			}
		})
	}

	var nilCfg *SDKConfig
	if got := nilCfg.ResolveProxyURL(" http://auth:1 ", "codex"); got != "http://auth:1" {
		t.Fatalf("nil cfg should still return trimmed auth proxy, got %q", got)
	}
	if got := nilCfg.ResolveProxyURL("", "codex"); got != "" {
		t.Fatalf("nil cfg with no auth proxy should return empty, got %q", got)
	}
}

func TestResolveProxyURLForBind6(t *testing.T) {
	cfg := &SDKConfig{
		ProxyURL:          "http://global.example.com:8080",
		ProviderProxyURLs: map[string]string{"codex": "bind6://[2001:db8:1:ff00::]/56"},
	}
	first := cfg.ResolveProxyURLFor("", "codex", "auth-a")
	second := cfg.ResolveProxyURLFor("", "codex", "auth-b")
	if !strings.HasPrefix(first, "bind6://[2001:db8:1:ff") || strings.Contains(first, "/56") {
		t.Fatalf("credential route = %q, want one address inside the prefix", first)
	}
	if first == second {
		t.Fatalf("two credentials share the source address %q", first)
	}
	if again := cfg.ResolveProxyURLFor("", "codex", "auth-a"); again != first {
		t.Fatalf("credential route changed: %q then %q", first, again)
	}
	if got := cfg.ResolveProxyURLFor("socks5://own.example.com:1080", "codex", "auth-a"); got != "socks5://own.example.com:1080" {
		t.Fatalf("credential proxy_url lost priority: %q", got)
	}
	if got := cfg.ResolveProxyURLFor("", "codex", ""); got != "bind6://[2001:db8:1:ff00::]/56" {
		t.Fatalf("route without a sticky key = %q, want the prefix", got)
	}

	cfg.ProviderProxyURLs["codex"] = "bind6://[2001:db8:1:ff00::]/56?percent=0"
	if got := cfg.ResolveProxyURLFor("", "codex", "auth-a"); got != "http://global.example.com:8080" {
		t.Fatalf("credential outside the percent = %q, want the global proxy", got)
	}
}

func TestIPv6EgressBlock(t *testing.T) {
	cfg := &SDKConfig{
		ProxyURL:   "http://global.example.com:8080",
		IPv6Egress: IPv6EgressConfig{Enable: true, Prefix: " 2001:db8:1:ff93::5/57 ", Percent: 100, Providers: []string{" Codex "}},
	}
	cfg.IPv6Egress.Normalize()
	if cfg.IPv6Egress.Prefix != "2001:db8:1:ff80::/57" {
		t.Fatalf("normalized prefix = %q", cfg.IPv6Egress.Prefix)
	}
	route := cfg.ResolveProxyURLFor("", "codex", "auth-a")
	if !strings.HasPrefix(route, "bind6://[2001:db8:1:ff") || strings.Contains(route, "/57") {
		t.Fatalf("codex route = %q, want one address inside the prefix", route)
	}
	if got := cfg.ResolveProxyURLFor("", "claude", "auth-a"); got != "http://global.example.com:8080" {
		t.Fatalf("other provider route = %q, want the global proxy", got)
	}
	if _, percent, legacy, ok := cfg.IPv6EgressFor("codex"); !ok || legacy || percent != 100 {
		t.Fatalf("IPv6EgressFor = percent %d legacy %t ok %t", percent, legacy, ok)
	}

	// A provider proxy wins; a bind6 provider entry is reported as the legacy source.
	cfg.ProviderProxyURLs = map[string]string{"codex": "socks5://p.example.com:1080"}
	if got := cfg.ResolveProxyURLFor("", "codex", "auth-a"); got != "socks5://p.example.com:1080" {
		t.Fatalf("provider proxy lost priority: %q", got)
	}
	if _, _, _, ok := cfg.IPv6EgressFor("codex"); ok {
		t.Fatal("ipv6 egress reported active behind a provider proxy")
	}
	cfg.ProviderProxyURLs["codex"] = "bind6://[2001:db8:2::]/48?percent=20"
	if prefix, percent, legacy, ok := cfg.IPv6EgressFor("codex"); !ok || !legacy || percent != 20 || prefix.String() != "2001:db8:2::/48" {
		t.Fatalf("legacy entry = %s percent %d legacy %t ok %t", prefix, percent, legacy, ok)
	}

	cfg.ProviderProxyURLs = nil
	cfg.IPv6Egress.Enable = false
	if got := cfg.ResolveProxyURLFor("", "codex", "auth-a"); got != "http://global.example.com:8080" {
		t.Fatalf("disabled block still routes: %q", got)
	}
}
