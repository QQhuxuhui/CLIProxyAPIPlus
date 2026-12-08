package auth

import (
	"strings"
	"time"
)

// CodexWebLineAuthUsable reports whether auth can serve the codex web line for
// model at now: a codex OAuth credential that is not disabled, whose credential
// is neither revoked nor expired, and that has no active cooldown for model.
// model should be a web-line model (an effective web-text alias), so a codex
// text-quota cooldown alone ("credential_quota") does not block it.
func CodexWebLineAuthUsable(auth *Auth, model string, now time.Time) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	if auth.AuthKind() != AuthKindOAuth {
		return false
	}
	blocked, _, _ := isAuthBlockedForModel(auth, model, now)
	return !blocked
}
