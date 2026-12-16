package codex

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/misc"
)

const siwcTestDeviceID = "e61bbe28-07ef-466d-8e5d-a344f94ab305"

func TestGenerateSIWCAuthURL(t *testing.T) {
	auth := NewCodexAuth(&config.Config{})
	pkce := &PKCECodes{CodeVerifier: "test-verifier", CodeChallenge: "test-challenge"}
	rawURL, err := auth.GenerateSIWCAuthURL("test-state", "test-nonce", strings.ToUpper(siwcTestDeviceID), "", pkce)
	if err != nil {
		t.Fatalf("GenerateSIWCAuthURL error: %v", err)
	}
	if !strings.HasPrefix(rawURL, SIWCAuthorizeURL+"?") {
		t.Fatalf("url = %s", rawURL)
	}
	want := map[string]string{
		"client_id": SIWCDynamicClientID, "agent_name_hint": "CLIProxyAPI", "ext_agent_host_id": "urn:uuid:" + siwcTestDeviceID,
		"response_type": "code", "redirect_uri": SIWCRedirectURI, "resource": SIWCResource, "scope": SIWCScope, "state": "test-state",
		"code_challenge": "test-challenge", "code_challenge_method": "S256", "nonce": "test-nonce",
	}
	parsed, _ := url.Parse(rawURL)
	for key, value := range want {
		if got := parsed.Query().Get(key); got != value {
			t.Errorf("%s = %q, want %q", key, got, value)
		}
	}
	if _, errDevice := auth.GenerateSIWCAuthURL("s", "n", "not-a-uuid", "", pkce); errDevice == nil {
		t.Error("expected an error for an invalid device UUID")
	}

	custom := &config.Config{}
	custom.Codex.SignInWithChatGPTIdentifier = "CustomAgent"
	customURL, _ := NewCodexAuth(custom).GenerateSIWCAuthURL("s", "n", siwcTestDeviceID, "", pkce)
	parsed, _ = url.Parse(customURL)
	if got := parsed.Query().Get("agent_name_hint"); got != "CustomAgent" {
		t.Errorf("custom agent_name_hint = %q", got)
	}

	reauth, errReauth := auth.GenerateSIWCReauthURL("oaiapp_1", "s", "n", siwcTestDeviceID, "", pkce)
	if errReauth != nil {
		t.Fatal(errReauth)
	}
	parsed, _ = url.Parse(reauth)
	if parsed.Query().Get("client_id") != "oaiapp_1" || parsed.Query().Has("agent_name_hint") {
		t.Errorf("reauth url = %s", reauth)
	}
	if _, errDynamic := auth.GenerateSIWCReauthURL(SIWCDynamicClientID, "s", "n", siwcTestDeviceID, "", pkce); errDynamic == nil {
		t.Error("the dynamic client ID must not be reused")
	}
}

func TestOAuthCallbackClientID(t *testing.T) {
	parsed, err := misc.ParseOAuthCallback("http://127.0.0.1:1455/auth/callback?code=c&state=s&client_id=oaiapp_9")
	if err != nil || parsed.Code != "c" || parsed.State != "s" || parsed.ClientID != "oaiapp_9" {
		t.Fatalf("parsed = %+v, err = %v", parsed, err)
	}
	srv := NewOAuthServer(0)
	srv.handleCallback(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/auth/callback?code=c1&state=s1&client_id=oaiapp_srv", nil))
	result, errWait := srv.WaitForCallback(time.Second)
	if errWait != nil || result.Code != "c1" || result.State != "s1" || result.ClientID != "oaiapp_srv" {
		t.Fatalf("result = %+v, err = %v", result, errWait)
	}
}

func siwcTokenServer(t *testing.T, status int, body func() any) (*atomic.Int32, *atomic.Pointer[url.Values]) {
	t.Helper()
	calls := &atomic.Int32{}
	form := &atomic.Pointer[url.Values]{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_ = r.ParseForm()
		posted := r.PostForm
		form.Store(&posted)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_ = json.NewEncoder(w).Encode(body())
	}))
	t.Cleanup(srv.Close)
	t.Cleanup(OverrideSIWCTokenEndpointURLForTest(srv.URL))
	return calls, form
}

func TestExchangeAndRefreshSIWCTokens(t *testing.T) {
	response := map[string]any{"access_token": "a1", "refresh_token": "r1", "id_token": "i1", "expires_in": 3600, "scope": SIWCScope}
	_, form := siwcTokenServer(t, http.StatusOK, func() any { return response })
	auth := NewCodexAuth(&config.Config{})
	pkce := &PKCECodes{CodeVerifier: "verifier-1", CodeChallenge: "challenge-1"}
	exchange := func() (*CodexSIWCTokenData, error) {
		return auth.ExchangeSIWCCodeForTokens(context.Background(), "code-xyz", "oaiapp_1", "", siwcTestDeviceID, pkce)
	}

	before := time.Now()
	data, err := exchange()
	if err != nil {
		t.Fatal(err)
	}
	want := url.Values{"grant_type": {"authorization_code"}, "client_id": {"oaiapp_1"}, "code": {"code-xyz"},
		"code_verifier": {"verifier-1"}, "redirect_uri": {SIWCRedirectURI}, "resource": {SIWCResource}}
	if got := form.Load().Encode(); got != want.Encode() {
		t.Errorf("exchange form = %s", got)
	}
	if data.AccessToken != "a1" || data.RefreshToken != "r1" || data.ClientID != "oaiapp_1" || data.DeviceID != siwcTestDeviceID {
		t.Errorf("token data = %+v", data)
	}
	expired, _ := time.Parse(time.RFC3339, data.Expire)
	expiresAt, _ := time.Parse(time.RFC3339, data.ExpiresAt)
	if expiresAt.Sub(expired) != SIWCExpiryMargin || expiresAt.Before(before.Add(59*time.Minute)) {
		t.Errorf("expired = %s, expires_at = %s", data.Expire, data.ExpiresAt)
	}

	// The exchange needs an ID token and the direct scope; a refresh may omit both.
	delete(response, "id_token")
	if _, errID := exchange(); errID == nil {
		t.Error("expected an error without id_token")
	}
	response["id_token"] = "i1"
	response["scope"] = "openid"
	if _, errScope := exchange(); errScope == nil {
		t.Error("expected an error without the direct scope")
	}
	delete(response, "scope")
	delete(response, "id_token")
	response["access_token"], response["refresh_token"] = "a2", "r2"
	refreshed, errRefresh := auth.RefreshSIWCTokens(context.Background(), "r1", "oaiapp_1", siwcTestDeviceID)
	if errRefresh != nil {
		t.Fatal(errRefresh)
	}
	want = url.Values{"grant_type": {"refresh_token"}, "client_id": {"oaiapp_1"}, "refresh_token": {"r1"}, "resource": {SIWCResource}}
	if got := form.Load().Encode(); got != want.Encode() {
		t.Errorf("refresh form = %s", got)
	}

	previous := map[string]any{"access_token": "a1", "refresh_token": "r1", "id_token": "i1", "scope": SIWCScope, "scopes": []any{"x"},
		"client_id": "oaiapp_1", "device_id": siwcTestDeviceID, "earliest_refresh_at": "2030-01-01T00:00:00Z"}
	merged := MergeSIWCRefresh(previous, refreshed)
	if merged["access_token"] != "a2" || merged["refresh_token"] != "r2" || merged["id_token"] != "i1" || merged["scope"] != SIWCScope || merged["scopes"] == nil {
		t.Errorf("merged = %v", merged)
	}
	if _, kept := merged["earliest_refresh_at"]; kept || previous["access_token"] != "a1" {
		t.Error("a stale renewal window was kept, or the previous section was modified")
	}
}

func TestSIWCExpiresInValidation(t *testing.T) {
	for raw, ok := range map[string]bool{`3600`: true, `"3600"`: true, `3600.0`: true, `0`: false, `-1`: false, `1.5`: false, `"x"`: false, `null`: false, `1e300`: false, `true`: false} {
		body := `{"access_token":"a","refresh_token":"r","id_token":"i","scope":"` + SIWCScope + `","expires_in":` + raw + `}`
		if _, err := parseSIWCTokenResponse([]byte(body), "c", "d", true, time.Now()); (err == nil) != ok {
			t.Errorf("expires_in %s: err = %v", raw, err)
		}
	}
}

func TestRefreshSIWCTokensErrors(t *testing.T) {
	for _, tc := range []struct {
		status   int
		body     any
		terminal bool
	}{
		{http.StatusBadRequest, map[string]any{"error": "invalid_grant", "error_description": "secret-detail"}, true},
		{http.StatusUnauthorized, map[string]any{"error": map[string]any{"code": "refresh_token_reused"}}, true},
		{http.StatusServiceUnavailable, map[string]any{"error": "temporarily_unavailable"}, false},
		{http.StatusTooManyRequests, "secret-detail", false},
	} {
		calls, _ := siwcTokenServer(t, tc.status, func() any { return tc.body })
		_, err := NewCodexAuth(&config.Config{}).RefreshSIWCTokens(context.Background(), "r1", "c1", siwcTestDeviceID)
		if err == nil || IsTerminalSIWCError(err) != tc.terminal {
			t.Errorf("status %d: err = %v, want terminal %v", tc.status, err, tc.terminal)
		}
		if err != nil && strings.Contains(err.Error(), "secret-detail") {
			t.Errorf("status %d: the response body leaked into %q", tc.status, err)
		}
		if calls.Load() != 1 {
			t.Errorf("status %d: %d requests, want exactly 1", tc.status, calls.Load())
		}
	}
}

func TestRefreshSIWCTokensDoesNotFollowRedirects(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Redirect(w, r, "/again", http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	defer OverrideSIWCTokenEndpointURLForTest(srv.URL)()
	if _, err := NewCodexAuth(&config.Config{}).RefreshSIWCTokens(context.Background(), "r1", "c1", ""); err == nil || calls.Load() != 1 {
		t.Fatalf("err = %v, calls = %d", err, calls.Load())
	}
}
