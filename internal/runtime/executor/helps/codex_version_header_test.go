package helps

import (
	"net/http"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

func TestCodexUAVersion(t *testing.T) {
	cases := map[string]string{
		"codex_cli_rs/0.172.0 (Ubuntu 22.4.0; x86_64) xterm-256color":                    "0.172.0",
		"codex-tui/0.160.0 (Mac OS 26.5.2; arm64) iTerm.app/3.6.11 (codex-tui; 0.160.0)": "0.160.0",
		"codex_exec/0.173.0-alpha.4 (Alpine Linux 3.20.10; x86_64) unknown":              "0.173.0-alpha.4",
		"custom-ua/1.0":          "1.0",
		"codex_cli_rs":           "",
		"codex_cli_rs/latest":    "",
		"codex_cli_rs/1":         "",
		"":                       "",
		"codex_cli_rs/0.172.0;x": "",
	}
	for ua, want := range cases {
		if got := CodexUAVersion(ua); got != want {
			t.Errorf("CodexUAVersion(%q) = %q, want %q", ua, got, want)
		}
	}
}

func TestSyncCodexVersionHeader(t *testing.T) {
	cfg := &config.Config{}
	ua := "codex_cli_rs/0.172.0 (Ubuntu 22.4.0; x86_64) xterm-256color"

	headers := http.Header{}
	headers.Set("User-Agent", ua)
	SyncCodexVersionHeader(headers, cfg, false)
	if got := headers.Get("Version"); got != "0.172.0" {
		t.Errorf("missing Version should be filled, got %q", got)
	}

	headers = http.Header{}
	headers.Set("User-Agent", ua)
	headers.Set("Version", "0.150.0")
	SyncCodexVersionHeader(headers, cfg, false)
	if got := headers.Get("Version"); got != "0.172.0" {
		t.Errorf("mismatched Version should be rewritten, got %q", got)
	}

	headers = http.Header{}
	headers.Set("User-Agent", ua)
	headers.Set("Version", "0.150.0")
	SyncCodexVersionHeader(headers, cfg, true)
	if got := headers.Get("Version"); got != "0.150.0" {
		t.Errorf("API key request Version should stay, got %q", got)
	}

	disabled := &config.Config{}
	disabled.Codex.DisableCodexCloaking = true
	headers = http.Header{}
	headers.Set("User-Agent", ua)
	SyncCodexVersionHeader(headers, disabled, false)
	if got := headers.Get("Version"); got != "" {
		t.Errorf("disabled cloaking should not touch Version, got %q", got)
	}

	headers = http.Header{}
	headers.Set("User-Agent", "codex_cli_rs")
	headers.Set("Version", "0.150.0")
	SyncCodexVersionHeader(headers, cfg, false)
	if got := headers.Get("Version"); got != "0.150.0" {
		t.Errorf("unparsable User-Agent should keep Version, got %q", got)
	}

	SyncCodexVersionHeader(nil, cfg, false)
	SyncCodexVersionHeader(http.Header{}, nil, false)
}
