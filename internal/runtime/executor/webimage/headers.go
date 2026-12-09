package webimage

import (
	"bytes"
	"context"
	"net/http"
	"net/url"
	"strings"
)

func newAPIRequest(ctx context.Context, session *Session, credentials Credentials, method, baseURL, path string, body []byte) (*http.Request, error) {
	endpoint, errParse := url.Parse(strings.TrimSuffix(baseURL, "/") + path)
	if errParse != nil {
		return nil, errParse
	}
	request, errRequest := http.NewRequestWithContext(ctx, method, endpoint.String(), bytes.NewReader(body))
	if errRequest != nil {
		return nil, errRequest
	}
	applyBrowserHeaders(request, session, languageFromContext(ctx))
	if token := strings.TrimSpace(credentials.AccessToken); token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	if accountID := strings.TrimSpace(credentials.AccountID); accountID != "" {
		request.Header.Set("ChatGPT-Account-ID", accountID)
	}
	request.Header.Set("X-OpenAI-Target-Path", path)
	request.Header.Set("X-OpenAI-Target-Route", path)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	return request, nil
}

func sentinelHeaders(state *generationState) http.Header {
	headers := make(http.Header)
	if state == nil {
		return headers
	}
	if state.chatRequirementsToken != "" {
		headers.Set("OpenAI-Sentinel-Chat-Requirements-Token", state.chatRequirementsToken)
		if state.proofToken != "" {
			headers.Set("OpenAI-Sentinel-Proof-Token", state.proofToken)
		}
		return headers
	}
	headers.Set("OpenAI-Sentinel-Chat-Requirements-Prepare-Token", state.prepareToken)
	headers.Set("OpenAI-Sentinel-Proof-Token", state.proofToken)
	headers.Set("OpenAI-Sentinel-Turnstile-Token", state.turnstileToken)
	return headers
}

// imageLanguage is the request language of the image line (unchanged).
const imageLanguage = "zh-CN"

type languageContextKey struct{}

// withLanguage returns ctx carrying the request language of every upstream
// request made with it (the text line sets ConversationRequest.Language).
func withLanguage(ctx context.Context, language string) context.Context {
	language = strings.TrimSpace(language)
	if language == "" {
		return ctx
	}
	return context.WithValue(ctx, languageContextKey{}, language)
}

// languageFromContext returns the request language carried by ctx, or the
// image line language.
func languageFromContext(ctx context.Context) string {
	if ctx != nil {
		if language, ok := ctx.Value(languageContextKey{}).(string); ok && language != "" {
			return language
		}
	}
	return imageLanguage
}

// acceptLanguageValue returns the Accept-Language header of a language tag:
// "<tag>,<lang>;q=0.9,en;q=0.8" (zh-CN -> "zh-CN,zh;q=0.9,en;q=0.8"), and
// "en-US,en;q=0.9" for English tags.
func acceptLanguageValue(language string) string {
	primary, _, _ := strings.Cut(language, "-")
	primary = strings.ToLower(primary)
	parts := []string{language}
	q := "0.9"
	if primary != "" && !strings.EqualFold(primary, language) {
		parts = append(parts, primary+";q=0.9")
		q = "0.8"
	}
	if primary != "en" {
		parts = append(parts, "en;q="+q)
	}
	return strings.Join(parts, ",")
}

// applyBrowserHeaders sets the browser headers of an upstream request;
// language is the request language tag (OAI-Language, Accept-Language).
func applyBrowserHeaders(request *http.Request, session *Session, language string) {
	if request == nil || session == nil {
		return
	}
	if strings.TrimSpace(language) == "" {
		language = imageLanguage
	}
	request.Header.Set("User-Agent", session.UserAgent)
	request.Header.Set("Accept-Language", acceptLanguageValue(language))
	request.Header.Set("Origin", "https://chatgpt.com")
	request.Header.Set("Referer", "https://chatgpt.com/")
	request.Header.Set("OAI-Device-ID", session.Identity.DeviceID)
	request.Header.Set("OAI-Session-ID", session.Identity.SessionID)
	request.Header.Set("OAI-Language", language)
	request.Header.Set("Cache-Control", "no-cache")
	request.Header.Set("Pragma", "no-cache")
	if session.ClientVersion != "" {
		request.Header.Set("OAI-Client-Version", session.ClientVersion)
		request.Header.Set("OAI-Client-Build-Number", session.ClientBuild)
	}
}
