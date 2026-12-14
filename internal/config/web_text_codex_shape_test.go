package config

import (
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func shapeModel(shape *WebTextCodexShape) WebTextConfig {
	return WebTextConfig{Enabled: true, Models: []WebTextModel{{Alias: "web-gpt", Candidates: []WebTextCandidate{{Model: "m"}}, CodexShape: shape}}}
}

func intPtr(v int) *int { return &v }

func TestWebTextCodexShapeDefaultsAndZero(t *testing.T) {
	cfg := shapeModel(&WebTextCodexShape{Enabled: true, OutputOverheadTokens: intPtr(0)})
	if warnings := cfg.Normalize(); len(warnings) != 0 {
		t.Fatalf("warnings %v", warnings)
	}
	shape := cfg.Models[0].CodexShape
	if shape == nil {
		t.Fatal("enabled block dropped")
	}
	got := []int{shape.EffectiveInputOverheadTokens(), shape.EffectiveInstructionsOverheadTokens(), shape.EffectiveOutputOverheadTokens(),
		shape.EffectiveToolOverheadTokens(), shape.EffectiveToolsBaseOverheadTokens(), shape.EffectiveReasoningTokensPerSecond(), shape.PrefixTokens, shape.PrefixCachedTokens}
	if want := []int{6, 4, 0, 0, 93, 30, 0, 0}; !reflect.DeepEqual(got, want) {
		t.Fatalf("effective values %v, want %v", got, want)
	}
	if shape.AccessProgramsJSON() != nil || shape.InputOverheadTokens != nil {
		t.Fatalf("unset fields were filled: %+v", shape)
	}
}

// A disabled block keeps its values (it can be turned on again); an absent
// block stays absent.
func TestWebTextCodexShapeDisabledKept(t *testing.T) {
	cfg := shapeModel(nil)
	cfg.Normalize()
	if cfg.Models[0].CodexShape != nil {
		t.Fatalf("absent block created: %+v", cfg.Models[0].CodexShape)
	}
	cfg = shapeModel(&WebTextCodexShape{Enabled: false, PrefixTokens: 4147})
	cfg.Normalize()
	if shape := cfg.Models[0].CodexShape; shape == nil || shape.Enabled || shape.PrefixTokens != 4147 {
		t.Fatalf("disabled block: %+v", shape)
	}
}

func TestWebTextCodexShapeMinSecondsBounds(t *testing.T) {
	for value, want := range map[float64]float64{3601: 3601, 1000000: 1000000, 1000001: 0, -1: 0} {
		cfg := shapeModel(&WebTextCodexShape{Enabled: true, ReasoningMinSeconds: value})
		cfg.Normalize()
		if got := cfg.Models[0].CodexShape.ReasoningMinSeconds; got != want {
			t.Errorf("reasoning-min-seconds %v normalized to %v, want %v", value, got, want)
		}
	}
}

func TestWebTextCodexShapeInvalidValues(t *testing.T) {
	cfg := shapeModel(&WebTextCodexShape{
		Enabled: true, PrefixTokens: -1, PrefixCachedTokens: 2000000, AccessPrograms: `["not an object"]`,
		InputOverheadTokens: intPtr(-5), ReasoningTokensPerSecond: intPtr(5000000), ReasoningMinSeconds: -2,
	})
	warnings := cfg.Normalize()
	if len(warnings) != 6 {
		t.Fatalf("warnings %d: %v", len(warnings), warnings)
	}
	for _, warning := range warnings {
		if !strings.Contains(warning, "codex-shape.") {
			t.Fatalf("warning %q", warning)
		}
	}
	shape := cfg.Models[0].CodexShape
	if shape.PrefixTokens != 0 || shape.PrefixCachedTokens != 0 || shape.AccessPrograms != "" || shape.InputOverheadTokens != nil ||
		shape.ReasoningTokensPerSecond != nil || shape.ReasoningMinSeconds != 0 || shape.EffectiveInputOverheadTokens() != 6 || shape.EffectiveReasoningTokensPerSecond() != 30 {
		t.Fatalf("invalid values kept: %+v", shape)
	}
}

func TestWebTextCodexShapeNormalizeTwiceAndCopies(t *testing.T) {
	source := &WebTextCodexShape{Enabled: true, PrefixTokens: 4147, PrefixCachedTokens: 3968, AccessPrograms: ` {"cyber":"standard"} `, ToolsBaseOverheadTokens: intPtr(90), ReasoningMinSeconds: 0.5}
	cfg := shapeModel(source)
	cfg.Normalize()
	first := *cfg.Models[0].CodexShape
	if warnings := cfg.Normalize(); len(warnings) != 0 {
		t.Fatalf("second normalize warnings %v", warnings)
	}
	second := cfg.Models[0].CodexShape
	if !reflect.DeepEqual(first, *second) {
		t.Fatalf("normalize is not stable: %+v vs %+v", first, *second)
	}
	if second == source || second.ToolsBaseOverheadTokens == source.ToolsBaseOverheadTokens {
		t.Fatal("the normalized block shares memory with its source")
	}
	if string(second.AccessProgramsJSON()) != `{"cyber":"standard"}` || second.EffectiveToolsBaseOverheadTokens() != 90 {
		t.Fatalf("values: %+v", second)
	}
}

func TestWebTextCodexShapeYAML(t *testing.T) {
	text := `
enabled: true
models:
  - alias: web-gpt
    candidates:
      - model: m
    codex-shape:
      enabled: true
      prefix-tokens: 4147
      prefix-cached-tokens: 3968
      access-programs: '{"cyber":"standard"}'
      output-overhead-tokens: 0
`
	var cfg WebTextConfig
	if errParse := yaml.Unmarshal([]byte(text), &cfg); errParse != nil {
		t.Fatal(errParse)
	}
	cfg.Normalize()
	shape := cfg.Models[0].CodexShape
	if shape == nil || shape.PrefixTokens != 4147 || shape.PrefixCachedTokens != 3968 || shape.EffectiveOutputOverheadTokens() != 0 || shape.EffectiveInputOverheadTokens() != 6 {
		t.Fatalf("parsed %+v", shape)
	}
	// A type error is a parse error, as for every other field.
	if errParse := yaml.Unmarshal([]byte("models:\n  - alias: a\n    codex-shape:\n      prefix-tokens: many\n"), &cfg); errParse == nil {
		t.Fatal("a non-numeric prefix-tokens parsed")
	}
}
