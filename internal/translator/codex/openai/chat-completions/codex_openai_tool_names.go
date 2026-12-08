package chat_completions

// CodexToolNameMap returns the original-to-translated tool name map that
// ConvertOpenAIRequestToCodex applies to rawJSON (character normalization,
// shortening and collision suffixes such as a.b -> a_b and a_b -> a_b_1).
func CodexToolNameMap(rawJSON []byte) map[string]string {
	names := collectRequestToolNames(rawJSON)
	if len(names) == 0 {
		return map[string]string{}
	}
	return buildShortNameMap(names)
}

// CodexToolName returns the translated name for one Chat Completions tool
// name, using the request-wide map first and the single-name rule otherwise.
func CodexToolName(nameMap map[string]string, name string) string {
	if short, ok := nameMap[name]; ok {
		return short
	}
	return shortenNameIfNeeded(name)
}
