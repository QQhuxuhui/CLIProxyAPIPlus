package webtext

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/tidwall/gjson"
)

// ThinkingLevels are the reasoning levels registered on web text aliases
// (the service registers them on every alias). A client level outside this
// set is rejected instead of being lowered (U2).
var ThinkingLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}

// validateReasoning checks the reasoning level the client explicitly asked
// for, before the generic thinking conversion can lower it. The sources keep
// the pipeline priority: the model name suffix wins over the request body
// (Responses reasoning.effort, Chat reasoning_effort, Claude
// output_config.effort with adaptive thinking or a thinking budget, Gemini
// thinking level). auto, budgets and an absent level are accepted. Besides
// the generic extractor, the explicit level fields are read directly from the
// body, because the extractor skips some of them (for example a Claude
// output_config.effort without a thinking field).
func validateReasoning(model, source string, original []byte) error {
	if suffix := thinking.ParseSuffix(model); suffix.HasSuffix {
		if !suffixLevelSupported(suffix.RawSuffix) {
			return NewUnsupportedReasoning(strings.TrimSpace(suffix.RawSuffix))
		}
		return nil
	}
	levels := append(explicitBodyLevels(original), thinking.ExtractReasoningEffort(original, source, ""))
	for _, level := range levels {
		if !bodyLevelSupported(level) {
			return NewUnsupportedReasoning(strings.TrimSpace(level))
		}
	}
	return nil
}

// explicitLevelPaths are the request body fields that carry an explicit
// reasoning level in the supported client formats.
var explicitLevelPaths = []string{
	"output_config.effort", // Claude
	"thinking.effort",      // Claude-style thinking object
	"reasoning.effort",     // Responses (and Chat reasoning object)
	"reasoning_effort",     // Chat Completions
	// Gemini: the Codex translator reads a level placed directly under
	// generationConfig before the nested thinkingConfig, in both spellings.
	"generationConfig.thinkingLevel",
	"generationConfig.thinking_level",
	"generationConfig.thinkingConfig.thinkingLevel",
	"generationConfig.thinkingConfig.thinking_level",
	"generationConfig.reasoning.effort",
	// Gemini CLI / Antigravity envelope.
	"request.generationConfig.thinkingLevel",
	"request.generationConfig.thinking_level",
	"request.generationConfig.thinkingConfig.thinkingLevel",
	"request.generationConfig.thinkingConfig.thinking_level",
	// Interactions snake_case config.
	"generation_config.thinking_level",
	"generation_config.thinkingLevel",
	"generation_config.thinking_config.thinking_level",
	"generation_config.thinking_config.thinkingLevel",
	"generation_config.thinkingConfig.thinking_level",
	"generation_config.thinkingConfig.thinkingLevel",
	"generation_config.reasoning.effort",
}

// explicitBodyLevels returns the normalized string levels present in the
// explicit level fields of body.
func explicitBodyLevels(body []byte) []string {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil
	}
	var levels []string
	for _, path := range explicitLevelPaths {
		if value := gjson.GetBytes(body, path); value.Type == gjson.String {
			levels = append(levels, value.String())
		}
	}
	return levels
}

// bodyLevelSupported reports whether a level read from the body is absent,
// auto or a registered level.
func bodyLevelSupported(level string) bool {
	level = strings.ToLower(strings.TrimSpace(level))
	return level == "" || level == string(thinking.LevelAuto) || thinking.HasLevel(ThinkingLevels, level)
}

// suffixLevelSupported reports whether a "(value)" model suffix is a
// supported setting: none/auto/-1, a numeric budget or a registered level.
func suffixLevelSupported(raw string) bool {
	if _, ok := thinking.ParseSpecialSuffix(raw); ok {
		return true
	}
	if _, ok := thinking.ParseNumericSuffix(raw); ok {
		return true
	}
	return thinking.HasLevel(ThinkingLevels, strings.TrimSpace(raw))
}
