package codex

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	log "github.com/sirupsen/logrus"
	"github.com/tidwall/gjson"
)

// OAuth configuration constants for OpenAI Sign in with ChatGPT (SIWC).
const (
	SIWCDynamicClientID  = "dynamic_agent_client"
	SIWCAgentNameHint    = "CLIProxyAPI"
	SIWCAuthorizeURL     = "https://auth.openai.com/api/accounts/authorize"
	SIWCTokenURL         = "https://auth.openai.com/api/accounts/oauth/token"
	SIWCResource         = "https://api.openai.com/v1"
	SIWCCallbackHost     = "127.0.0.1"
	SIWCCallbackPort     = 1455
	SIWCCallbackPath     = "/auth/callback"
	SIWCRedirectURI      = "http://127.0.0.1:1455/auth/callback"
	SIWCDirectTokenScope = "chatgpt.tokens.use.direct"
	SIWCScope            = "openid profile email offline_access resource.invoke chatgpt.tokens.use.direct"
	// SIWCExpiryMargin is subtracted from the lifetime stored in the "expired" field.
	SIWCExpiryMargin = 3 * time.Minute
)

var (
	siwcUUIDPattern      = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	siwcTokenEndpointURL = SIWCTokenURL
)

// OverrideSIWCTokenEndpointURLForTest overrides the SIWC token endpoint for tests and returns a
// restore function.
func OverrideSIWCTokenEndpointURLForTest(endpoint string) func() {
	previous := siwcTokenEndpointURL
	siwcTokenEndpointURL = endpoint
	return func() { siwcTokenEndpointURL = previous }
}

// CodexSIWCTokenData holds the tokens issued by the Sign in with ChatGPT (SIWC) flow.
type CodexSIWCTokenData struct {
	AccessToken       string
	RefreshToken      string
	IDToken           string
	ClientID          string
	Scope             string
	Scopes            []string
	Expire            string
	ExpiresAt         string
	EarliestRefreshAt any
	LastRefresh       string
	DeviceID          string
}

// ToMap converts the token data into the "siwc" section of a credential file. Optional values
// the server did not send are left out.
func (d *CodexSIWCTokenData) ToMap() map[string]any {
	if d == nil {
		return nil
	}
	out := map[string]any{
		"access_token":  d.AccessToken,
		"refresh_token": d.RefreshToken,
		"client_id":     d.ClientID,
		"expired":       d.Expire,
		"last_refresh":  d.LastRefresh,
	}
	if d.ExpiresAt != "" {
		out["expires_at"] = d.ExpiresAt
	}
	if d.EarliestRefreshAt != nil {
		out["earliest_refresh_at"] = d.EarliestRefreshAt
	}
	if d.IDToken != "" {
		out["id_token"] = d.IDToken
	}
	if d.Scope != "" {
		out["scope"] = d.Scope
	}
	if len(d.Scopes) > 0 {
		out["scopes"] = slices.Clone(d.Scopes)
	}
	if d.DeviceID != "" {
		out["device_id"] = d.DeviceID
	}
	return out
}

// MergeSIWCRefresh applies a refresh result to the previous "siwc" section. Values a refresh
// response may omit (id_token, scope, scopes, client_id, device_id) are kept, while a missing
// earliest_refresh_at removes the previous renewal window.
func MergeSIWCRefresh(previous map[string]any, refreshed *CodexSIWCTokenData) map[string]any {
	out := make(map[string]any, len(previous)+4)
	for key, value := range previous {
		out[key] = value
	}
	delete(out, "earliest_refresh_at")
	for key, value := range refreshed.ToMap() {
		if text, ok := value.(string); ok && text == "" {
			continue
		}
		out[key] = value
	}
	return out
}

// SIWCTokenError describes a rejected SIWC token request. It carries no response body, because
// bodies may contain credentials.
type SIWCTokenError struct {
	Status int
	Code   string
}

func (e *SIWCTokenError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("SIWC token request rejected with status %d (%s)", e.Status, e.Code)
	}
	return fmt.Sprintf("SIWC token request rejected with status %d", e.Status)
}

// Terminal reports whether the grant can no longer be refreshed and needs a new binding.
func (e *SIWCTokenError) Terminal() bool {
	switch e.Code {
	case "invalid_grant", "invalid_client", "refresh_token_reused":
		return true
	default:
		return false
	}
}

// IsTerminalSIWCError reports whether err means the SIWC grant needs a new binding.
func IsTerminalSIWCError(err error) bool {
	var tokenErr *SIWCTokenError
	return errors.As(err, &tokenErr) && tokenErr.Terminal()
}

// IsValidUUID reports whether raw is a canonical 36-character UUID string.
func IsValidUUID(raw string) bool {
	return siwcUUIDPattern.MatchString(strings.TrimSpace(raw))
}

// GenerateRandomBase64URL returns 32 cryptographically random bytes as base64url text.
func GenerateRandomBase64URL() (string, error) {
	buf := make([]byte, 32)
	if _, errRead := rand.Read(buf); errRead != nil {
		return "", fmt.Errorf("failed to generate random bytes: %w", errRead)
	}
	return base64.RawURLEncoding.EncodeToString(buf), nil
}

// GenerateSIWCAuthURL constructs the Sign in with ChatGPT authorization URL.
func (o *CodexAuth) GenerateSIWCAuthURL(state, nonce, deviceID, redirectURI string, pkceCodes *PKCECodes) (string, error) {
	if pkceCodes == nil {
		return "", fmt.Errorf("PKCE codes are required")
	}
	deviceID = strings.TrimSpace(deviceID)
	if !IsValidUUID(deviceID) {
		return "", fmt.Errorf("SIWC requires a valid device UUID")
	}
	if strings.TrimSpace(state) == "" {
		return "", fmt.Errorf("state is required")
	}
	if strings.TrimSpace(nonce) == "" {
		return "", fmt.Errorf("nonce is required")
	}
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = SIWCRedirectURI
	}
	agentNameHint := SIWCAgentNameHint
	if o != nil && strings.TrimSpace(o.siwcAgentNameHint) != "" {
		agentNameHint = strings.TrimSpace(o.siwcAgentNameHint)
	}
	params := url.Values{
		"client_id":             {SIWCDynamicClientID},
		"agent_name_hint":       {agentNameHint},
		"ext_agent_host_id":     {"urn:uuid:" + strings.ToLower(deviceID)},
		"response_type":         {"code"},
		"redirect_uri":          {strings.TrimSpace(redirectURI)},
		"resource":              {SIWCResource},
		"scope":                 {SIWCScope},
		"state":                 {strings.TrimSpace(state)},
		"code_challenge":        {pkceCodes.CodeChallenge},
		"code_challenge_method": {"S256"},
		"nonce":                 {strings.TrimSpace(nonce)},
	}
	return SIWCAuthorizeURL + "?" + params.Encode(), nil
}

// GenerateSIWCReauthURL reuses the client registration issued by an earlier binding.
func (o *CodexAuth) GenerateSIWCReauthURL(clientID, state, nonce, deviceID, redirectURI string, pkceCodes *PKCECodes) (string, error) {
	clientID = strings.TrimSpace(clientID)
	if clientID == "" || clientID == SIWCDynamicClientID {
		return "", fmt.Errorf("SIWC reauthorization requires the saved issued client ID")
	}
	rawURL, errGenerate := o.GenerateSIWCAuthURL(state, nonce, deviceID, redirectURI, pkceCodes)
	if errGenerate != nil {
		return "", errGenerate
	}
	parsed, errParse := url.Parse(rawURL)
	if errParse != nil {
		return "", fmt.Errorf("failed to parse SIWC authorization URL: %w", errParse)
	}
	query := parsed.Query()
	query.Set("client_id", clientID)
	query.Del("agent_name_hint")
	parsed.RawQuery = query.Encode()
	return parsed.String(), nil
}

// ExchangeSIWCCodeForTokens exchanges a SIWC authorization code for tokens.
func (o *CodexAuth) ExchangeSIWCCodeForTokens(ctx context.Context, code, issuedClientID, redirectURI, deviceID string, pkceCodes *PKCECodes) (*CodexSIWCTokenData, error) {
	if pkceCodes == nil {
		return nil, fmt.Errorf("PKCE codes are required for SIWC token exchange")
	}
	issuedClientID = strings.TrimSpace(issuedClientID)
	if issuedClientID == "" {
		return nil, fmt.Errorf("SIWC callback did not contain an issued client ID")
	}
	code = strings.TrimSpace(code)
	if code == "" {
		return nil, fmt.Errorf("authorization code is required")
	}
	if strings.TrimSpace(redirectURI) == "" {
		redirectURI = SIWCRedirectURI
	}
	return o.requestSIWCToken(ctx, url.Values{
		"grant_type":    {"authorization_code"},
		"client_id":     {issuedClientID},
		"code":          {code},
		"code_verifier": {pkceCodes.CodeVerifier},
		"redirect_uri":  {strings.TrimSpace(redirectURI)},
		"resource":      {SIWCResource},
	}, issuedClientID, deviceID, true)
}

// RefreshSIWCTokens sends exactly one refresh request. It never retries: the refresh token
// rotates, and replaying one whose outcome is unknown can void the grant. Callers serialize
// refreshes of one credential. The request is detached from the caller's cancellation so a
// rotated token is not lost with it.
func (o *CodexAuth) RefreshSIWCTokens(ctx context.Context, refreshToken, clientID, deviceID string) (*CodexSIWCTokenData, error) {
	refreshToken = strings.TrimSpace(refreshToken)
	if refreshToken == "" {
		return nil, fmt.Errorf("SIWC refresh token is required")
	}
	clientID = strings.TrimSpace(clientID)
	if clientID == "" {
		return nil, fmt.Errorf("SIWC credential has no issued client ID; bind it again")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	refreshCtx, cancelRefresh := context.WithTimeout(context.WithoutCancel(ctx), codexRefreshTimeout)
	defer cancelRefresh()
	return o.requestSIWCToken(refreshCtx, url.Values{
		"grant_type":    {"refresh_token"},
		"client_id":     {clientID},
		"refresh_token": {refreshToken},
		"resource":      {SIWCResource},
	}, clientID, deviceID, false)
}

func (o *CodexAuth) requestSIWCToken(ctx context.Context, form url.Values, clientID, deviceID string, exchange bool) (*CodexSIWCTokenData, error) {
	req, errReq := http.NewRequestWithContext(ctx, http.MethodPost, siwcTokenEndpointURL, strings.NewReader(form.Encode()))
	if errReq != nil {
		return nil, fmt.Errorf("failed to create SIWC token request: %w", errReq)
	}
	// Neither the transport nor a redirect may replay a rotating token or a one-time code.
	req.GetBody = nil
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")

	client := *o.httpClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, errDo := client.Do(req)
	if errDo != nil {
		return nil, fmt.Errorf("SIWC token request failed: %w", errDo)
	}
	defer func() {
		if errClose := resp.Body.Close(); errClose != nil {
			log.Errorf("SIWC token response body close error: %v", errClose)
		}
	}()
	body, errRead := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if errRead != nil {
		return nil, fmt.Errorf("failed to read SIWC token response: %w", errRead)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, &SIWCTokenError{Status: resp.StatusCode, Code: siwcErrorCode(body)}
	}
	return parseSIWCTokenResponse(body, clientID, deviceID, exchange, time.Now())
}

// siwcErrorCode extracts a short machine-readable code from an OAuth error body.
func siwcErrorCode(body []byte) string {
	if !gjson.ValidBytes(body) {
		return ""
	}
	for _, path := range []string{"error.code", "error", "code"} {
		value := gjson.GetBytes(body, path)
		if value.Type == gjson.String && siwcErrorCodePattern.MatchString(value.Str) {
			return value.Str
		}
	}
	return ""
}

var siwcErrorCodePattern = regexp.MustCompile(`^[a-z_]{1,64}$`)

func parseSIWCTokenResponse(body []byte, clientID, deviceID string, exchange bool, now time.Time) (*CodexSIWCTokenData, error) {
	parsed := gjson.ParseBytes(body)
	if !gjson.ValidBytes(body) || !parsed.IsObject() {
		return nil, fmt.Errorf("failed to parse SIWC token response: expected a JSON object")
	}
	accessToken := parsed.Get("access_token")
	if accessToken.Type != gjson.String || strings.TrimSpace(accessToken.Str) == "" {
		return nil, fmt.Errorf("SIWC token response has an invalid access_token")
	}
	refreshToken := parsed.Get("refresh_token")
	if refreshToken.Type != gjson.String || strings.TrimSpace(refreshToken.Str) == "" {
		return nil, fmt.Errorf("SIWC token response has an invalid refresh_token")
	}
	idToken := parsed.Get("id_token")
	if idToken.Type != gjson.Null && idToken.Type != gjson.String {
		return nil, fmt.Errorf("SIWC token response has an invalid id_token")
	}
	if exchange && strings.TrimSpace(idToken.Str) == "" {
		return nil, fmt.Errorf("SIWC token response did not contain an ID token")
	}
	// A refresh may omit an unchanged scope; that must not discard the rotated refresh token.
	scope := parsed.Get("scope")
	if (exchange || scope.Exists()) && (scope.Type != gjson.String || strings.TrimSpace(scope.Str) == "") {
		return nil, fmt.Errorf("SIWC token response has an invalid scope")
	}
	scopes := strings.Fields(scope.Str)
	if scope.Exists() && !slices.Contains(scopes, SIWCDirectTokenScope) {
		return nil, fmt.Errorf("SIWC grant did not include %s", SIWCDirectTokenScope)
	}
	lifetime, errLifetime := parseSIWCExpiresIn(parsed.Get("expires_in"))
	if errLifetime != nil {
		return nil, errLifetime
	}
	buffered := lifetime - SIWCExpiryMargin
	if buffered <= 0 {
		buffered = lifetime
	}
	var earliest any
	if value := parsed.Get("earliest_refresh_at"); value.Exists() && value.Type != gjson.Null {
		earliest = value.Value()
		if value.Type == gjson.Number {
			earliest = json.Number(value.Raw)
		}
	}
	return &CodexSIWCTokenData{
		AccessToken:       strings.TrimSpace(accessToken.Str),
		RefreshToken:      strings.TrimSpace(refreshToken.Str),
		IDToken:           idToken.Str,
		ClientID:          strings.TrimSpace(clientID),
		Scope:             strings.TrimSpace(scope.Str),
		Scopes:            scopes,
		Expire:            now.Add(buffered).Format(time.RFC3339),
		ExpiresAt:         now.Add(lifetime).Format(time.RFC3339),
		EarliestRefreshAt: earliest,
		LastRefresh:       now.Format(time.RFC3339),
		DeviceID:          strings.TrimSpace(deviceID),
	}, nil
}

func parseSIWCExpiresIn(value gjson.Result) (time.Duration, error) {
	raw := ""
	switch value.Type {
	case gjson.Number:
		raw = value.Raw
	case gjson.String:
		raw = strings.TrimSpace(value.Str)
	}
	seconds, errParse := strconv.ParseFloat(raw, 64)
	if errParse != nil || math.IsNaN(seconds) || seconds <= 0 || seconds != math.Trunc(seconds) || seconds >= float64(math.MaxInt64/int64(time.Second)) {
		return 0, fmt.Errorf("SIWC token response has an invalid expires_in")
	}
	return time.Duration(int64(seconds)) * time.Second, nil
}

// SIWCGrantMatchesAccount reports whether the grant belongs to accountID. A grant whose ID token
// names no account cannot be checked and is accepted.
func SIWCGrantMatchesAccount(data *CodexSIWCTokenData, accountID string) bool {
	if data == nil {
		return false
	}
	claims, errParse := ParseJWTToken(data.IDToken)
	if errParse != nil || claims == nil {
		return true
	}
	granted := strings.TrimSpace(claims.GetAccountID())
	return granted == "" || granted == strings.TrimSpace(accountID)
}
