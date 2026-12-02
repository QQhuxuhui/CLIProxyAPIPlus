package executor

import (
	"net/http"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

// applyModelHeaderOverridesForAuth applies the model header overrides and then, as the last
// header step, aligns the Version header of a cloaked Codex OAuth request with its final
// User-Agent.
func applyModelHeaderOverridesForAuth(headers http.Header, modelName string, cfg *config.Config, auth *cliproxyauth.Auth) {
	applyModelHeaderOverrides(headers, modelName, cfg)
	helps.SyncCodexVersionHeader(headers, cfg, codexAuthUsesAPIKey(auth))
}
