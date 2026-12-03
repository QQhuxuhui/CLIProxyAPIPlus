package executor

import (
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// applyModelHeaderOverridesForAuth applies the model header overrides and then, as the last
// header steps, aligns the Version header of a cloaked Codex OAuth request with its final
// User-Agent and sets the Codex beta feature and routing hint headers from body, the payload
// actually sent upstream.
func applyModelHeaderOverridesForAuth(headers http.Header, modelName string, cfg *config.Config, auth *cliproxyauth.Auth, body []byte) {
	applyModelHeaderOverrides(headers, modelName, cfg)
	apiKey := codexAuthUsesAPIKey(auth)
	helps.SyncCodexVersionHeader(headers, cfg, apiKey)
	helps.ApplyCodexUpstreamAlignHeaders(headers, apiKey, body)
}
