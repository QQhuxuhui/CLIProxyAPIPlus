// Package requestmodel normalizes client-supplied model names exactly as the
// API handlers do before routing. It is shared by the handlers and by
// middleware that must classify a request by its effective model (for example
// web-text request-log suppression) before the handler runs.
package requestmodel

import (
	"strings"

	claudemodels "github.com/router-for-me/CLIProxyAPI/v7/internal/client/claude/models"
)

const geminiModelResourcePrefix = "models/"

// GeminiResourceName strips a Gemini "models/" resource-name prefix, as the
// Interactions handler does with the body model. A bare "models/" is kept.
func GeminiResourceName(model string) string {
	model = strings.TrimSpace(model)
	if strings.HasPrefix(model, geminiModelResourcePrefix) && len(model) > len(geminiModelResourcePrefix) {
		return strings.TrimPrefix(model, geminiModelResourcePrefix)
	}
	return model
}

// ClaudeCatalogID decodes a Claude catalog model ID back into the routed model,
// as the Claude messages and count-tokens handlers do.
func ClaudeCatalogID(model string) string {
	return claudemodels.ResolveClaudeModelIDPrefix(model)
}

// ForRequestPath returns the model a handler routes for the body model of a
// request to the given URL path:
//   - Claude messages and count-tokens decode Claude catalog IDs;
//   - Gemini Interactions strips the "models/" resource-name prefix;
//   - every other entry point (OpenAI chat/completions/responses, ...) routes
//     the raw body model.
//
// Gemini generateContent-style routes carry the model in the URL path, not in
// the body; see PathModel.
func ForRequestPath(path, model string) string {
	path = strings.TrimSuffix(path, "/")
	switch {
	case strings.HasSuffix(path, "/messages"), strings.HasSuffix(path, "/messages/count_tokens"):
		return ClaudeCatalogID(model)
	case strings.HasSuffix(path, "/interactions"):
		return GeminiResourceName(model)
	default:
		return model
	}
}

// PathModel returns the model named in a Gemini-style URL path
// (".../models/{model}:{method}"), or "" when the path names none.
func PathModel(path string) string {
	idx := strings.LastIndex(path, "/"+geminiModelResourcePrefix)
	if idx < 0 {
		return ""
	}
	rest := path[idx+len("/"+geminiModelResourcePrefix):]
	if cut := strings.IndexAny(rest, ":/"); cut >= 0 {
		rest = rest[:cut]
	}
	return strings.TrimSpace(rest)
}
