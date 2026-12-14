package webtext

import (
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// ThinkingEffortExtra maps reasoning.effort to the web thinking_effort field:
// none/minimal -> "zero", high/xhigh -> "extended", max -> "max" when the
// candidate declares thinking-effort-max and "extended" otherwise; anything
// else is omitted. Nothing is sent unless the candidate declares
// thinking-effort support.
func ThinkingEffortExtra(effort string, candidate config.WebTextCandidate) map[string]any {
	if !candidate.ThinkingEffort {
		return nil
	}
	switch strings.ToLower(strings.TrimSpace(effort)) {
	case "none", "minimal":
		return map[string]any{"thinking_effort": "zero"}
	case "high", "xhigh":
		return map[string]any{"thinking_effort": "extended"}
	case "max":
		if candidate.ThinkingEffortMax {
			return map[string]any{"thinking_effort": "max"}
		}
		return map[string]any{"thinking_effort": "extended"}
	default:
		return nil
	}
}
