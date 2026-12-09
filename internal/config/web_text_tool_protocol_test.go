package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const webTextToolProtocolFixture = `port: 8317
web-text:
  enabled: true
  models:
    - alias: web-a
      tool-protocol: action
      candidates:
        - model: m-one
    - alias: web-b
      tool-protocol: " Tool_Call "
      candidates:
        - model: m-two
    - alias: web-c
      candidates:
        - model: m-three
    - alias: web-d
      tool-protocol: bogus
      candidates:
        - model: m-four
`

func TestWebTextToolProtocolNormalize(t *testing.T) {
	c := WebTextConfig{Models: []WebTextModel{
		{Alias: "a", ToolProtocol: "AUTO", Candidates: []WebTextCandidate{{Model: "m"}}},
		{Alias: "b", ToolProtocol: "action", Candidates: []WebTextCandidate{{Model: "m"}}},
		{Alias: "c", ToolProtocol: "xml", Candidates: []WebTextCandidate{{Model: "m"}}},
		{Alias: "d", Candidates: []WebTextCandidate{{Model: "m"}}},
	}}
	warnings := c.Normalize()
	if len(warnings) != 1 || !strings.Contains(warnings[0], `"xml"`) {
		t.Fatalf("warnings = %v", warnings)
	}
	got := []string{c.Models[0].ToolProtocol, c.Models[1].ToolProtocol, c.Models[2].ToolProtocol, c.Models[3].ToolProtocol}
	want := []string{"auto", "action", "", ""}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("tool protocols = %q, want %q", got, want)
		}
	}
}

func TestWebTextToolProtocolLoadAndRoundTrip(t *testing.T) {
	// File load (the hot-reload path) normalizes values and drops invalid ones.
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(webTextToolProtocolFixture), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	want := map[string]string{"web-a": "action", "web-b": "tool_call", "web-c": "", "web-d": ""}
	for _, model := range cfg.WebText.Models {
		if model.ToolProtocol != want[model.Alias] {
			t.Fatalf("alias %s tool-protocol = %q, want %q", model.Alias, model.ToolProtocol, want[model.Alias])
		}
	}

	// YAML write-back keeps the field inside models[] and reloads unchanged.
	wt := cfg.WebText
	wt.Models = append([]WebTextModel(nil), cfg.WebText.Models...)
	wt.Models[2].ToolProtocol = "auto"
	out, reloaded := replaceAndReload(t, webTextToolProtocolFixture, wt)
	assertKept(t, out, "tool-protocol: action", "tool-protocol: tool_call", "tool-protocol: auto")
	if strings.Contains(out, "bogus") {
		t.Fatalf("invalid value written back:\n%s", out)
	}
	if strings.Count(out, "tool-protocol") != 3 {
		t.Fatalf("tool-protocol count:\n%s", out)
	}
	if reloaded.WebText.Models[2].ToolProtocol != "auto" || reloaded.WebText.Models[0].ToolProtocol != "action" {
		t.Fatalf("reloaded models = %+v", reloaded.WebText.Models)
	}
	parsed, errParse := ParseWebTextSubtree([]byte(out))
	if errParse != nil || parsed.Models[1].ToolProtocol != "tool_call" {
		t.Fatalf("parsed = %+v, %v", parsed.Models, errParse)
	}
}

func TestWebTextToolProtocolChangesETag(t *testing.T) {
	base := WebTextConfig{Models: []WebTextModel{{Alias: "a", Candidates: []WebTextCandidate{{Model: "m"}}}}}
	withAction := WebTextConfig{Models: []WebTextModel{{Alias: "a", ToolProtocol: "action", Candidates: []WebTextCandidate{{Model: "m"}}}}}
	if WebTextConfigETag(base) == WebTextConfigETag(withAction) {
		t.Fatal("tool-protocol must change the etag")
	}
	if !strings.Contains(string(WebTextConfigJSON(withAction)), `"tool-protocol":"action"`) {
		t.Fatalf("json = %s", WebTextConfigJSON(withAction))
	}
	if strings.Contains(string(WebTextConfigJSON(base)), "tool-protocol") {
		t.Fatalf("empty tool-protocol must be omitted: %s", WebTextConfigJSON(base))
	}
}
