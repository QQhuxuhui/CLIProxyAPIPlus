package webtext

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
)

// ThinkingLevels are the reasoning levels registered on web text aliases
// (the service registers them on every alias). A client level outside this
// set is rejected instead of being lowered (U2).
var ThinkingLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

// validateReasoning checks the reasoning level the client explicitly asked
// for, before the generic thinking conversion can lower it. The sources keep
// the pipeline priority: the model name suffix wins over the request body
// (Responses reasoning.effort, Chat reasoning_effort, Claude
// output_config.effort with adaptive thinking or a thinking budget, Gemini
// thinking level). auto, budgets and an absent level are accepted.
func validateReasoning(model, source string, original []byte) error {
	if suffix := thinking.ParseSuffix(model); suffix.HasSuffix {
		if !suffixLevelSupported(suffix.RawSuffix) {
			return NewUnsupportedReasoning(strings.TrimSpace(suffix.RawSuffix))
		}
		return nil
	}
	level := thinking.ExtractReasoningEffort(original, source, "")
	if level == "" || level == string(thinking.LevelAuto) || thinking.HasLevel(ThinkingLevels, level) {
		return nil
	}
	return NewUnsupportedReasoning(level)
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
