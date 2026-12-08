package claude

// CodexToolNameMap returns the original-to-translated tool name map that
// ConvertClaudeRequestToCodex applies to the tool declarations of rawJSON.
// Names missing from the map are translated with the single-name shortening
// rule, which leaves names of up to 64 characters unchanged.
func CodexToolNameMap(rawJSON []byte) map[string]string {
	return buildReverseMapFromClaudeOriginalToShort(rawJSON)
}

// CodexToolName returns the translated name for one Claude tool name, using
// the request-wide map first and the single-name shortening rule otherwise,
// exactly as the translator does.
func CodexToolName(nameMap map[string]string, name string) string {
	if short, ok := nameMap[name]; ok {
		return short
	}
	return shortenNameIfNeeded(name)
}
