package config

import (
	"encoding/json"
	"fmt"
	"math"
	"strings"
)

// Defaults of the web-text codex-shape block (used when the block is enabled
// and the field is not set).
const (
	// DefaultWebTextShapeInputOverheadTokens is the fixed input overhead of
	// one request (message framing), measured against the Codex line.
	DefaultWebTextShapeInputOverheadTokens = 6
	// DefaultWebTextShapeInstructionsOverheadTokens is added when the client
	// sent instructions or a system/developer message.
	DefaultWebTextShapeInstructionsOverheadTokens = 4
	// DefaultWebTextShapeOutputOverheadTokens is the fixed output overhead of
	// one response.
	DefaultWebTextShapeOutputOverheadTokens = 4
	// DefaultWebTextShapeToolOverheadTokens is an extra fixed overhead of one
	// tool declaration (its compact text is counted separately).
	DefaultWebTextShapeToolOverheadTokens = 0
	// DefaultWebTextShapeToolsBaseOverheadTokens is the one-time overhead of a
	// request that declares tools.
	DefaultWebTextShapeToolsBaseOverheadTokens = 93
	// DefaultWebTextShapeReasoningTokensPerSecond converts the upstream
	// thinking time into an estimated reasoning token count.
	DefaultWebTextShapeReasoningTokensPerSecond = 30
	// maxWebTextShapeTokens bounds every token value of the block.
	maxWebTextShapeTokens = 1000000
	// maxWebTextShapeMinSeconds bounds reasoning-min-seconds.
	maxWebTextShapeMinSeconds = 1000000
)

// WebTextCodexShape makes the usage and the response fields of a web-text
// alias follow the shape of a Codex OAuth reverse proxy: a base-instructions
// prefix and image tokens in the input, cached tokens, estimated reasoning
// tokens, fixed overheads and the response fields below. A nil block (or
// enabled: false) leaves the alias unchanged.
type WebTextCodexShape struct {
	Enabled bool `yaml:"enabled" json:"enabled"`
	// PrefixTokens is added to the input of a request without instructions
	// and without a system/developer message (0 = no prefix).
	PrefixTokens int `yaml:"prefix-tokens,omitempty" json:"prefix-tokens,omitempty"`
	// PrefixCachedTokens is reported as cached_tokens when the prefix is
	// applied (0 = report 0).
	PrefixCachedTokens int `yaml:"prefix-cached-tokens,omitempty" json:"prefix-cached-tokens,omitempty"`
	// AccessPrograms is the JSON object text of the access_programs response
	// field ("" = null).
	AccessPrograms string `yaml:"access-programs,omitempty" json:"access-programs,omitempty"`
	// The fields below use their default when nil; an explicit 0 is kept.
	InputOverheadTokens        *int `yaml:"input-overhead-tokens,omitempty" json:"input-overhead-tokens,omitempty"`
	InstructionsOverheadTokens *int `yaml:"instructions-overhead-tokens,omitempty" json:"instructions-overhead-tokens,omitempty"`
	OutputOverheadTokens       *int `yaml:"output-overhead-tokens,omitempty" json:"output-overhead-tokens,omitempty"`
	ToolOverheadTokens         *int `yaml:"tool-overhead-tokens,omitempty" json:"tool-overhead-tokens,omitempty"`
	ToolsBaseOverheadTokens    *int `yaml:"tools-base-overhead-tokens,omitempty" json:"tools-base-overhead-tokens,omitempty"`
	ReasoningTokensPerSecond   *int `yaml:"reasoning-tokens-per-second,omitempty" json:"reasoning-tokens-per-second,omitempty"`
	// ReasoningMinSeconds is the thinking time below which a reasoning recap
	// does not count as reasoning (0 = every positive time counts).
	ReasoningMinSeconds float64 `yaml:"reasoning-min-seconds,omitempty" json:"reasoning-min-seconds,omitempty"`
	// ReasoningCountHidden also counts a recap the web UI hides (recap type
	// "hide_all", short thinking); reasoning-min-seconds still applies.
	ReasoningCountHidden bool `yaml:"reasoning-count-hidden,omitempty" json:"reasoning-count-hidden,omitempty"`
}

func effectiveShapeInt(value *int, fallback int) int {
	if value == nil || *value < 0 || *value > maxWebTextShapeTokens {
		return fallback
	}
	return *value
}

// EffectiveInputOverheadTokens returns the per-request input overhead.
func (s *WebTextCodexShape) EffectiveInputOverheadTokens() int {
	return effectiveShapeInt(s.InputOverheadTokens, DefaultWebTextShapeInputOverheadTokens)
}

// EffectiveInstructionsOverheadTokens returns the overhead of a request with
// instructions or a system/developer message.
func (s *WebTextCodexShape) EffectiveInstructionsOverheadTokens() int {
	return effectiveShapeInt(s.InstructionsOverheadTokens, DefaultWebTextShapeInstructionsOverheadTokens)
}

// EffectiveOutputOverheadTokens returns the per-response output overhead.
func (s *WebTextCodexShape) EffectiveOutputOverheadTokens() int {
	return effectiveShapeInt(s.OutputOverheadTokens, DefaultWebTextShapeOutputOverheadTokens)
}

// EffectiveToolOverheadTokens returns the overhead of one tool declaration.
func (s *WebTextCodexShape) EffectiveToolOverheadTokens() int {
	return effectiveShapeInt(s.ToolOverheadTokens, DefaultWebTextShapeToolOverheadTokens)
}

// EffectiveToolsBaseOverheadTokens returns the one-time overhead of a request
// with tools.
func (s *WebTextCodexShape) EffectiveToolsBaseOverheadTokens() int {
	return effectiveShapeInt(s.ToolsBaseOverheadTokens, DefaultWebTextShapeToolsBaseOverheadTokens)
}

// EffectiveReasoningTokensPerSecond returns the reasoning estimate rate.
func (s *WebTextCodexShape) EffectiveReasoningTokensPerSecond() int {
	return effectiveShapeInt(s.ReasoningTokensPerSecond, DefaultWebTextShapeReasoningTokensPerSecond)
}

// AccessProgramsJSON returns the access_programs value: the configured JSON
// object, or nil for null.
func (s *WebTextCodexShape) AccessProgramsJSON() json.RawMessage {
	text := strings.TrimSpace(s.AccessPrograms)
	if text == "" {
		return nil
	}
	return json.RawMessage(text)
}

// normalizeWebTextCodexShape returns the normalized copy of a codex-shape
// block: nil when it is absent. A disabled block is kept (with its values)
// so that it can be turned on again. A value that parsed but is not
// valid falls back to the unset state of its field and is reported. Defaults
// are not written back (the Effective methods apply them), so normalizing a
// normalized block changes nothing.
func normalizeWebTextCodexShape(alias string, shape *WebTextCodexShape) (*WebTextCodexShape, []string) {
	if shape == nil {
		return nil, nil
	}
	var warnings []string
	out := *shape
	warn := func(field string, value any) {
		warnings = append(warnings, fmt.Sprintf("web-text alias %q codex-shape.%s %v is invalid; using default", alias, field, value))
	}
	if out.PrefixTokens < 0 || out.PrefixTokens > maxWebTextShapeTokens {
		warn("prefix-tokens", out.PrefixTokens)
		out.PrefixTokens = 0
	}
	if out.PrefixCachedTokens < 0 || out.PrefixCachedTokens > maxWebTextShapeTokens {
		warn("prefix-cached-tokens", out.PrefixCachedTokens)
		out.PrefixCachedTokens = 0
	}
	out.AccessPrograms = strings.TrimSpace(out.AccessPrograms)
	if out.AccessPrograms != "" {
		var object map[string]any
		if errParse := json.Unmarshal([]byte(out.AccessPrograms), &object); errParse != nil || object == nil {
			warn("access-programs", fmt.Sprintf("%q", out.AccessPrograms))
			out.AccessPrograms = ""
		}
	}
	pointer := func(field string, value *int) *int {
		if value == nil {
			return nil
		}
		if *value < 0 || *value > maxWebTextShapeTokens {
			warn(field, *value)
			return nil
		}
		// Copy so a normalized copy never shares the pointer with its source.
		copied := *value
		return &copied
	}
	out.InputOverheadTokens = pointer("input-overhead-tokens", out.InputOverheadTokens)
	out.InstructionsOverheadTokens = pointer("instructions-overhead-tokens", out.InstructionsOverheadTokens)
	out.OutputOverheadTokens = pointer("output-overhead-tokens", out.OutputOverheadTokens)
	out.ToolOverheadTokens = pointer("tool-overhead-tokens", out.ToolOverheadTokens)
	out.ToolsBaseOverheadTokens = pointer("tools-base-overhead-tokens", out.ToolsBaseOverheadTokens)
	out.ReasoningTokensPerSecond = pointer("reasoning-tokens-per-second", out.ReasoningTokensPerSecond)
	if math.IsNaN(out.ReasoningMinSeconds) || out.ReasoningMinSeconds < 0 || out.ReasoningMinSeconds > maxWebTextShapeMinSeconds {
		warn("reasoning-min-seconds", out.ReasoningMinSeconds)
		out.ReasoningMinSeconds = 0
	}
	return &out, warnings
}
