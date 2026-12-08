package auth

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// Codex credentials serve two upstream lines with separate quotas: the OAuth
// text line and the chatgpt.com web line (web image and web text). A text
// quota cooldown (auth-level "credential_quota") must not block web-line models
// and vice versa, while credential invalidation stays shared by both lines.

// codexWebTextModels holds the effective web-text alias set (lower-cased base
// names). It is replaced atomically by SetCodexWebTextModels.
var codexWebTextModels atomic.Pointer[map[string]struct{}]

// SetCodexWebTextModels atomically replaces the set of effective web-text
// aliases. Names are matched after stripping a thinking suffix,
// case-insensitively and exactly (no prefix inference).
func SetCodexWebTextModels(names []string) {
	set := make(map[string]struct{}, len(names))
	for _, name := range names {
		key := strings.ToLower(canonicalModelKey(name))
		if key == "" {
			continue
		}
		set[key] = struct{}{}
	}
	codexWebTextModels.Store(&set)
}

// HasCodexWebTextModels reports whether any effective web-text alias is published.
// Callers use it to skip web-text specific work entirely when the line is off.
func HasCodexWebTextModels() bool {
	set := codexWebTextModels.Load()
	return set != nil && len(*set) > 0
}

// IsCodexWebTextModel reports whether name is an effective web-text alias.
// A thinking suffix is ignored; the comparison is case-insensitive and exact.
func IsCodexWebTextModel(name string) bool {
	set := codexWebTextModels.Load()
	if set == nil || len(*set) == 0 {
		return false
	}
	key := strings.ToLower(canonicalModelKey(name))
	if key == "" {
		return false
	}
	_, ok := (*set)[key]
	return ok
}

// codexWebLineModelKey reports whether model is served by the codex web line:
// the internal selection model of the web-image line (client-facing names from
// web-image-models are mapped to it by the images handler before a credential
// is selected) or an effective web-text alias.
func codexWebLineModelKey(model string) bool {
	return strings.EqualFold(canonicalModelKey(model), internalconfig.DefaultWebImageModel) || IsCodexWebTextModel(model)
}

// isCodexWebLineModel reports whether model belongs to the web-line quota
// domain of a codex credential.
func isCodexWebLineModel(auth *Auth, model string) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") && codexWebLineModelKey(model)
}

// isCodexWebLineSelection reports whether a request selects a codex
// credential for a web-line model.
func isCodexWebLineSelection(providers []string, model string) bool {
	if !codexWebLineModelKey(model) {
		return false
	}
	for _, provider := range providers {
		if strings.EqualFold(strings.TrimSpace(provider), "codex") {
			return true
		}
	}
	return false
}

// codexTextQuotaActive reports whether the credential-wide quota cooldown,
// which for codex always comes from the text line, is still running.
func codexTextQuotaActive(auth *Auth, now time.Time) bool {
	return auth != nil && auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now)
}

var codexRevocationMarkers = []string{
	"token_revoked",
	"token_invalidated",
	"invalidated oauth token",
	"token has been invalidated",
}

// codexRevocationResult reports whether a result error is an explicit upstream
// token revocation. Either line reports it for the whole credential.
func codexRevocationResult(err *Error) bool {
	if err == nil || err.StatusCode() != http.StatusUnauthorized {
		return false
	}
	text := strings.ToLower(err.Code + " " + err.Message)
	for _, marker := range codexRevocationMarkers {
		if strings.Contains(text, marker) {
			return true
		}
	}
	return false
}

type rateExemptContextKey struct{}
type resultAccessTokenKey struct{}

// withCodexWebLineRateExemption takes a web-line (image or text) request out of
// the codex text RPM cap and the model-agnostic pool availability hint.
func withCodexWebLineRateExemption(ctx context.Context, providers []string, model string) context.Context {
	if !isCodexWebLineSelection(providers, model) {
		return ctx
	}
	return context.WithValue(nonNilContext(ctx), rateExemptContextKey{}, true)
}

func rateExempt(ctx context.Context) bool {
	return ctx != nil && ctx.Value(rateExemptContextKey{}) == true
}

// rateCapSkipped reports whether the RPM cap does not apply to this request.
func rateCapSkipped(ctx context.Context) bool {
	return rateBypassed(ctx) || rateExempt(ctx)
}

// withResultAccessToken records the access token a request was executed with,
// so a late revocation answer for a replaced token cannot revoke the new one.
func withResultAccessToken(ctx context.Context, auth *Auth) context.Context {
	token := authAccessToken(auth)
	if token == "" {
		return ctx
	}
	return context.WithValue(nonNilContext(ctx), resultAccessTokenKey{}, token)
}

// resultFromReplacedToken reports whether the result belongs to an access
// token that is no longer the credential's current one.
func resultFromReplacedToken(ctx context.Context, auth *Auth) bool {
	if ctx == nil {
		return false
	}
	token, _ := ctx.Value(resultAccessTokenKey{}).(string)
	return token != "" && token != authAccessToken(auth)
}
