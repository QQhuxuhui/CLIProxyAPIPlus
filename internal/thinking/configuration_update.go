package thinking

import (
	"strings"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// CollapseConfigurationUpdates removes every configuration_update input item. Unless
// keepTopLevelEffort is true, the last non-empty effort among them becomes the top-level
// reasoning.effort. It serves upstreams that reject configuration_update items, such as Sign in
// with ChatGPT (SIWC), at the price of a prompt-cache miss. Pass keepTopLevelEffort when a model
// thinking suffix already resolved the effort. A body without such items is returned unchanged.
func CollapseConfigurationUpdates(body []byte, keepTopLevelEffort bool) []byte {
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return body
	}
	var kept []string
	removed := false
	effort := ""
	input.ForEach(func(_, item gjson.Result) bool {
		if item.Get("type").String() != "configuration_update" {
			kept = append(kept, item.Raw)
			return true
		}
		removed = true
		if value := item.Get("reasoning.effort"); value.Type == gjson.String {
			if normalized := strings.ToLower(strings.TrimSpace(value.Str)); normalized != "" {
				effort = normalized
			}
		}
		return true
	})
	if !removed {
		return body
	}
	updated, errSet := sjson.SetRawBytes(body, "input", []byte("["+strings.Join(kept, ",")+"]"))
	if errSet != nil {
		return body
	}
	if keepTopLevelEffort || effort == "" {
		return updated
	}
	withEffort, errEffort := sjson.SetBytes(updated, "reasoning.effort", effort)
	if errEffort != nil {
		return updated
	}
	return withEffort
}
