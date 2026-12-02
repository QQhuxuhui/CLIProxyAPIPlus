package helps

import (
	"net/http"
	"regexp"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// codexClientVersionPattern accepts official Codex client versions such as 0.172.0 and
// 0.173.0-alpha.4, matching sub2api's NormalizeCodexClientVersion.
var codexClientVersionPattern = regexp.MustCompile(`^[0-9]+(\.[0-9]+){1,3}(-[0-9A-Za-z.]+)?$`)

// CodexUAVersion returns the version from the product/version token that starts a Codex
// User-Agent, or "" when it carries no valid version.
func CodexUAVersion(userAgent string) string {
	fields := strings.Fields(userAgent)
	if len(fields) == 0 {
		return ""
	}
	_, version, ok := strings.Cut(fields[0], "/")
	if !ok || !codexClientVersionPattern.MatchString(version) {
		return ""
	}
	return version
}

// SyncCodexVersionHeader makes the Version header of a cloaked Codex OAuth request carry the
// same version as its final User-Agent. API key requests, disabled cloaking and a User-Agent
// without a version leave the header untouched.
func SyncCodexVersionHeader(headers http.Header, cfg *config.Config, isAPIKey bool) {
	if headers == nil || isAPIKey || cfg == nil || cfg.Codex.DisableCodexCloaking {
		return
	}
	if version := CodexUAVersion(headers.Get("User-Agent")); version != "" {
		headers.Set("Version", version)
	}
}
