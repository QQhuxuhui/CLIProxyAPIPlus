package gemini

import "github.com/tidwall/gjson"

// CodexToolNameMap returns the original-to-translated function name map that
// ConvertGeminiRequestToCodex applies to the functionDeclarations of rawJSON.
func CodexToolNameMap(rawJSON []byte) map[string]string {
	shortMap := map[string]string{}
	tools := gjson.GetBytes(rawJSON, "tools")
	if !tools.IsArray() {
		return shortMap
	}
	var names []string
	for _, tool := range tools.Array() {
		fns := tool.Get("functionDeclarations")
		if !fns.IsArray() {
			continue
		}
		for _, fn := range fns.Array() {
			if v := fn.Get("name"); v.Exists() {
				names = append(names, v.String())
			}
		}
	}
	if len(names) > 0 {
		shortMap = buildShortNameMap(names)
	}
	return shortMap
}

// CodexToolName returns the translated name for one Gemini function name,
// using the request-wide map first and the single-name rule otherwise.
func CodexToolName(nameMap map[string]string, name string) string {
	if short, ok := nameMap[name]; ok {
		return short
	}
	return shortenNameIfNeeded(name)
}
