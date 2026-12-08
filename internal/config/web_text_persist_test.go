package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const webTextPersistFixture = `# top comment
port: 8317 # port comment
# web text block
web-text:
  enabled: true
  error-status: 530
  future-key: keep-me # unknown key comment
  models:
    - alias: web-a
      candidates:
        - model: m-one
          thinking-effort: true
        - model: m-two
    - alias: web-b
      candidates:
        - model: m-three
# alias block comment
oauth-model-alias:
  codex:
    - name: gpt-x
      alias: other-alias
`

func replaceAndReload(t *testing.T, data string, wt WebTextConfig) (string, *Config) {
	t.Helper()
	n := wt
	n.Normalize()
	out, errReplace := ReplaceWebTextSubtree([]byte(data), n)
	if errReplace != nil {
		t.Fatalf("ReplaceWebTextSubtree: %v", errReplace)
	}
	cfg, errLoad := LoadConfigBytes(out)
	if errLoad != nil {
		t.Fatalf("LoadConfigBytes: %v\n%s", errLoad, out)
	}
	if got, want := WebTextConfigETag(cfg.WebText), WebTextConfigETag(n); got != want {
		t.Fatalf("reloaded etag = %s, want %s\n%s", got, want, out)
	}
	return string(out), cfg
}

func assertKept(t *testing.T, out string, parts ...string) {
	t.Helper()
	for _, part := range parts {
		if !strings.Contains(out, part) {
			t.Fatalf("output lost %q:\n%s", part, out)
		}
	}
}

func TestReplaceWebTextSubtreeEdits(t *testing.T) {
	base := WebTextConfig{Enabled: true, ErrorStatus: 530, Models: []WebTextModel{
		{Alias: "web-a", Candidates: []WebTextCandidate{{Model: "m-one", ThinkingEffort: true}, {Model: "m-two"}}},
		{Alias: "web-b", Candidates: []WebTextCandidate{{Model: "m-three"}}},
	}}
	cases := map[string]func(WebTextConfig) WebTextConfig{
		"clear models": func(wt WebTextConfig) WebTextConfig { wt.Models = []WebTextModel{}; return wt },
		"drop thinking-effort": func(wt WebTextConfig) WebTextConfig {
			wt.Models = []WebTextModel{{Alias: "web-a", Candidates: []WebTextCandidate{{Model: "m-one"}, {Model: "m-two"}}}, wt.Models[1]}
			return wt
		},
		"reorder candidates": func(wt WebTextConfig) WebTextConfig {
			wt.Models = []WebTextModel{{Alias: "web-a", Candidates: []WebTextCandidate{{Model: "m-two"}, {Model: "m-one", ThinkingEffort: true}}}, wt.Models[1]}
			return wt
		},
		"rename alias": func(wt WebTextConfig) WebTextConfig {
			wt.Models = []WebTextModel{wt.Models[0], {Alias: "web-renamed", Candidates: wt.Models[1].Candidates}}
			return wt
		},
		"globals only": func(wt WebTextConfig) WebTextConfig {
			wt.Enabled = false
			wt.ErrorStatus = 0
			wt.DiscoveryInterval = "24h"
			wt.MaxConcurrencyPerAccount = 3
			return wt
		},
	}
	for name, edit := range cases {
		t.Run(name, func(t *testing.T) {
			want := edit(base)
			out, cfg := replaceAndReload(t, webTextPersistFixture, want)
			assertKept(t, out, "# top comment", "# port comment", "# web text block", "future-key: keep-me", "# unknown key comment", "# alias block comment", "alias: other-alias")
			if cfg.Port != 8317 || len(cfg.OAuthModelAlias["codex"]) != 1 {
				t.Fatalf("other blocks changed: port=%d alias=%v", cfg.Port, cfg.OAuthModelAlias)
			}
			n := NormalizedWebTextConfig(want)
			got := NormalizedWebTextConfig(cfg.WebText)
			if !reflect.DeepEqual(got, n) {
				t.Fatalf("reloaded web-text = %+v, want %+v", got, n)
			}
		})
	}
}

func TestReplaceWebTextSubtreeClearWritesEmptyList(t *testing.T) {
	out, _ := replaceAndReload(t, webTextPersistFixture, WebTextConfig{Enabled: true, Models: []WebTextModel{}})
	if !strings.Contains(out, "models: []") {
		t.Fatalf("cleared models not written as []:\n%s", out)
	}
	if strings.Contains(out, "thinking-effort") || strings.Contains(out, "m-one") {
		t.Fatalf("old models remain:\n%s", out)
	}
	if strings.Contains(out, "error-status: 530") {
		t.Fatalf("old error-status remains:\n%s", out)
	}
}

func TestReplaceWebTextSubtreeAppendsBlock(t *testing.T) {
	out, cfg := replaceAndReload(t, "# only\nport: 9000\n", WebTextConfig{Enabled: true, Models: []WebTextModel{{Alias: "web-a", Candidates: []WebTextCandidate{{Model: "m"}}}}})
	assertKept(t, out, "# only", "port: 9000", "web-text:")
	if cfg.Port != 9000 || len(cfg.WebText.Models) != 1 {
		t.Fatalf("cfg = %+v", cfg.WebText)
	}
	out, _ = replaceAndReload(t, "", WebTextConfig{Models: []WebTextModel{}})
	assertKept(t, out, "web-text:", "models: []")
}

func TestReplaceWebTextSubtreeKeepsConcurrentOtherBlockEdits(t *testing.T) {
	// The caller passes the bytes it just read: another writer's change to a
	// different block is part of them and must survive.
	edited := strings.Replace(webTextPersistFixture, "port: 8317", "port: 9999", 1)
	_, cfg := replaceAndReload(t, edited, WebTextConfig{Enabled: false, Models: []WebTextModel{}})
	if cfg.Port != 9999 {
		t.Fatalf("port = %d, want 9999", cfg.Port)
	}
}

func TestReplaceWebTextSubtreeRejectsInvalidYAML(t *testing.T) {
	if _, errReplace := ReplaceWebTextSubtree([]byte("a: [\n"), WebTextConfig{}); errReplace == nil {
		t.Fatal("expected parse error")
	}
	if _, errReplace := ReplaceWebTextSubtree([]byte("- a\n- b\n"), WebTextConfig{}); errReplace == nil {
		t.Fatal("expected root mapping error")
	}
}

func TestWebTextConfigETag(t *testing.T) {
	a := WebTextConfig{Enabled: true}
	b := WebTextConfig{Enabled: true, ErrorStatus: 529, DiscoveryInterval: "30m", MaxConcurrencyPerAccount: 2, Models: []WebTextModel{}}
	if WebTextConfigETag(a) != WebTextConfigETag(b) {
		t.Fatal("defaults and nil models must not change the etag")
	}
	if len(WebTextConfigETag(a)) != 32 {
		t.Fatalf("etag length = %d, want 32", len(WebTextConfigETag(a)))
	}
	c := b
	c.Enabled = false
	if WebTextConfigETag(c) == WebTextConfigETag(b) {
		t.Fatal("enabled must change the etag")
	}
	if got := string(WebTextConfigJSON(a)); !strings.Contains(got, `"models":[]`) || !strings.Contains(got, `"error-status":529`) {
		t.Fatalf("json = %s", got)
	}
	// The input is not modified.
	in := WebTextConfig{Models: []WebTextModel{{Alias: " x ", Candidates: []WebTextCandidate{{Model: " m "}}}}}
	WebTextConfigETag(in)
	if in.Models[0].Alias != " x " || in.ErrorStatus != 0 {
		t.Fatalf("input mutated: %+v", in)
	}
}

func TestParseWebTextSubtree(t *testing.T) {
	wt, errParse := ParseWebTextSubtree([]byte(webTextPersistFixture))
	if errParse != nil {
		t.Fatal(errParse)
	}
	if wt.ErrorStatus != 530 || wt.DiscoveryInterval != "30m" || len(wt.Models) != 2 {
		t.Fatalf("wt = %+v", wt)
	}
	empty, errEmpty := ParseWebTextSubtree(nil)
	if errEmpty != nil || empty.Models == nil || empty.ErrorStatus != 529 {
		t.Fatalf("empty = %+v, %v", empty, errEmpty)
	}
}

func TestLoadConfigBytesMatchesLoadConfig(t *testing.T) {
	data := []byte(webTextPersistFixture + "provider-request-rate-cap:\n  codex:\n    enabled: true\n")
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, data, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	fromFile, errFile := LoadConfig(path)
	fromBytes, errBytes := LoadConfigBytes(data)
	if (errFile == nil) != (errBytes == nil) {
		t.Fatalf("errors differ: file=%v bytes=%v", errFile, errBytes)
	}
	if errFile == nil {
		a, _ := yaml.Marshal(fromFile)
		b, _ := yaml.Marshal(fromBytes)
		if string(a) != string(b) {
			t.Fatalf("configs differ:\n%s\n---\n%s", a, b)
		}
	}
	// Validation failures of other blocks are reported by both.
	bad := []byte("provider-request-rate-cap:\n  codex:\n    fail-fast: true\n")
	if errWrite := os.WriteFile(path, bad, 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	_, errFileBad := LoadConfig(path)
	_, errBytesBad := LoadConfigBytes(bad)
	if errFileBad == nil || errBytesBad == nil {
		t.Fatalf("invalid config must fail both: file=%v bytes=%v", errFileBad, errBytesBad)
	}
}

func TestReplaceWebTextSubtreeKeepsBlockScalarHashLines(t *testing.T) {
	src := "port: 1\nnote: |-\n  Instructions\n  # Privacy\nweb-text:\n  enabled: false\n"
	out, errReplace := ReplaceWebTextSubtree([]byte(src), WebTextConfig{Enabled: true, Models: []WebTextModel{}})
	if errReplace != nil {
		t.Fatal(errReplace)
	}
	var decoded map[string]any
	if errUnmarshal := yaml.Unmarshal(out, &decoded); errUnmarshal != nil {
		t.Fatal(errUnmarshal)
	}
	if decoded["note"] != "Instructions\n# Privacy" {
		t.Fatalf("block scalar changed: %q", decoded["note"])
	}
}

func TestSaveConfigPreserveCommentsKeepWebTextKeepsDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	disk := "port: 1\nweb-text:\n  enabled: false\n  models: []\n"
	if err := os.WriteFile(path, []byte(disk), 0o600); err != nil {
		t.Fatal(err)
	}
	// A stale in-memory copy still has web-text enabled with an alias.
	stale := &Config{Port: 2}
	stale.WebText = WebTextConfig{Enabled: true, Models: []WebTextModel{{Alias: "web-a", Candidates: []WebTextCandidate{{Model: "m"}}}}}
	if err := SaveConfigPreserveCommentsKeepWebText(path, stale); err != nil {
		t.Fatal(err)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	if cfg.Port != 2 {
		t.Fatalf("port = %d, want 2", cfg.Port)
	}
	if cfg.WebText.Enabled || len(cfg.WebText.Models) != 0 {
		t.Fatalf("general save rewrote web-text from a stale copy: %+v", cfg.WebText)
	}
}

func TestSaveConfigPreserveCommentsWritesWebText(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(path, []byte("port: 1\nweb-text:\n  enabled: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, errLoad := LoadConfig(path)
	if errLoad != nil {
		t.Fatal(errLoad)
	}
	cfg.WebText.Enabled = false
	if err := SaveConfigPreserveComments(path, cfg); err != nil {
		t.Fatal(err)
	}
	again, errAgain := LoadConfig(path)
	if errAgain != nil {
		t.Fatal(errAgain)
	}
	if again.WebText.Enabled {
		t.Fatal("public SaveConfigPreserveComments must keep writing web-text")
	}
}
