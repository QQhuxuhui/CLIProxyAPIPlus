package management

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	sdkAuth "github.com/router-for-me/CLIProxyAPI/v7/sdk/auth"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type fakeSIWCOAuth struct {
	*codex.CodexAuth
	exchanges atomic.Int32
	exchange  func(code, clientID string) (*codex.CodexSIWCTokenData, error)
}

func (f *fakeSIWCOAuth) ExchangeSIWCCodeForTokens(ctx context.Context, code, clientID, _, deviceID string, _ *codex.PKCECodes) (*codex.CodexSIWCTokenData, error) {
	f.exchanges.Add(1)
	if f.exchange != nil {
		return f.exchange(code, clientID)
	}
	return siwcGrant(clientID, deviceID, "acct-1"), nil
}

func siwcGrant(clientID, deviceID, account string) *codex.CodexSIWCTokenData {
	claims, _ := json.Marshal(map[string]any{"https://api.openai.com/auth": map[string]any{"chatgpt_account_id": account}})
	idToken := "e30." + base64.RawURLEncoding.EncodeToString(claims) + ".sig"
	return &codex.CodexSIWCTokenData{AccessToken: "secret-a", RefreshToken: "secret-r", IDToken: idToken, ClientID: clientID, DeviceID: deviceID,
		ExpiresAt: time.Now().Add(time.Hour).Format(time.RFC3339)}
}

type siwcAPI struct {
	t       *testing.T
	handler *Handler
	oauth   *fakeSIWCOAuth
	dir     string
	router  *gin.Engine
	proxies []string
}

func newSIWCAPI(t *testing.T) *siwcAPI {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	cfg := &config.Config{AuthDir: dir}
	store := sdkAuth.NewFileTokenStore()
	store.SetBaseDir(dir)
	manager := coreauth.NewManager(store, nil, nil)
	manager.SetConfig(cfg)
	api := &siwcAPI{t: t, dir: dir, oauth: &fakeSIWCOAuth{CodexAuth: codex.NewCodexAuth(cfg)}}
	api.handler = &Handler{cfg: cfg, authManager: manager, tokenStore: store}
	api.handler.siwcOAuthFactory = func(proxyURL string) siwcOAuthService {
		api.proxies = append(api.proxies, proxyURL)
		return api.oauth
	}
	api.router = gin.New()
	api.router.GET("/siwc/status", api.handler.GetSIWCStatus)
	api.router.POST("/siwc/bind", api.handler.PostSIWCBind)
	api.router.POST("/siwc/callback", api.handler.PostSIWCCallback)
	api.router.PATCH("/fields", api.handler.PatchAuthFileFields)
	api.router.POST("/auth-files", api.handler.UploadAuthFile)
	api.router.DELETE("/auth-files", api.handler.DeleteAuthFile)
	return api
}

func (a *siwcAPI) call(method, path string, body any) (int, map[string]any) {
	a.t.Helper()
	raw, ok := body.(string)
	if !ok {
		encoded, _ := json.Marshal(body)
		raw = string(encoded)
	}
	recorder := httptest.NewRecorder()
	a.router.ServeHTTP(recorder, httptest.NewRequest(method, path, strings.NewReader(raw)))
	if strings.Contains(recorder.Body.String(), "secret-") {
		a.t.Errorf("%s %s leaked a secret: %s", method, path, recorder.Body)
	}
	var parsed map[string]any
	_ = json.Unmarshal(recorder.Body.Bytes(), &parsed)
	return recorder.Code, parsed
}

func (a *siwcAPI) upload(name string, metadata map[string]any) {
	a.t.Helper()
	if status, response := a.call(http.MethodPost, "/auth-files?name="+name, metadata); status != http.StatusOK {
		a.t.Fatalf("upload: %d %v", status, response)
	}
}

func (a *siwcAPI) file(name string) map[string]any {
	a.t.Helper()
	metadata, err := codex.ReadCredentialMap(filepath.Join(a.dir, name))
	if err != nil {
		a.t.Fatal(err)
	}
	return metadata
}

func siwcOuter(account string) map[string]any {
	return map[string]any{"type": "codex", "access_token": "outer", "refresh_token": "outer-r", "account_id": account, "email": account + "@example.com"}
}

func siwcCallbackURL(state, extra string) map[string]any {
	return map[string]any{"redirect_url": codex.SIWCRedirectURI + "?state=" + url.QueryEscape(state) + extra}
}

func (a *siwcAPI) start(name string) (string, *url.URL) {
	a.t.Helper()
	status, response := a.call(http.MethodPost, "/siwc/bind", gin.H{"name": name, "restart": true})
	if status != http.StatusOK {
		a.t.Fatalf("bind: %d %v", status, response)
	}
	parsed, _ := url.Parse(response["url"].(string))
	return response["state"].(string), parsed
}

func TestSIWCBindFlow(t *testing.T) {
	api := newSIWCAPI(t)
	api.handler.cfg.ProxyURL = "http://proxy.example:1"
	api.upload("a.json", siwcOuter("acct-1"))
	api.upload("b.json", siwcOuter("acct-2"))

	_, list := api.call(http.MethodGet, "/siwc/status?status=unbound&limit=1&offset=1", "")
	items := list["items"].([]any)
	if list["total"] != 2.0 || len(items) != 1 || items[0].(map[string]any)["name"] != "b.json" || items[0].(map[string]any)["eligible"] != true {
		t.Fatalf("list = %v", list)
	}

	state, authURL := api.start("a.json")
	if authURL.Query().Get("client_id") != codex.SIWCDynamicClientID || len(api.proxies) != 1 || api.proxies[0] != "http://proxy.example:1" {
		t.Errorf("url = %s, proxies = %v", authURL, api.proxies)
	}
	if status, response := api.call(http.MethodPost, "/siwc/bind", gin.H{"name": "a.json"}); status != http.StatusConflict || response["code"] != "pending" {
		t.Errorf("second bind: %d %v", status, response)
	}
	status, response := api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c1&client_id=oaiapp_1"))
	if status != http.StatusOK || response["name"] != "a.json" || response["siwc_status"] != "valid" || response["expires_at"] == nil {
		t.Fatalf("callback: %d %v", status, response)
	}
	if file := api.file("a.json"); file["use_siwc"] != true || file["siwc"].(map[string]any)["refresh_token"] != "secret-r" || file["access_token"] != "outer" {
		t.Errorf("file = %v", file)
	}
	if status, _ = api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c1&client_id=oaiapp_1")); status != http.StatusNotFound || api.oauth.exchanges.Load() != 1 {
		t.Errorf("a used state was accepted: %d", status)
	}
	if _, item := api.call(http.MethodGet, "/siwc/status?name=a.json", ""); item["status"] != "valid" || item["bound"] != true {
		t.Errorf("status = %v", item)
	}

	// Rebinding reuses the registration and the device.
	device := api.file("a.json")["siwc"].(map[string]any)["device_id"].(string)
	state, authURL = api.start("a.json")
	if authURL.Query().Get("client_id") != "oaiapp_1" || authURL.Query().Get("ext_agent_host_id") != "urn:uuid:"+device {
		t.Errorf("rebind url = %s", authURL)
	}
	if status, _ = api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c2&client_id=other")); status != http.StatusBadRequest {
		t.Errorf("foreign client_id: %d", status)
	}
	if status, response = api.call(http.MethodPost, "/siwc/callback", gin.H{"state": state, "code": "c2"}); status != http.StatusOK {
		t.Errorf("saved client_id: %d %v", status, response)
	}
}

func TestSIWCBindRejectsIneligibleTargets(t *testing.T) {
	api := newSIWCAPI(t)
	api.upload("noaccount.json", map[string]any{"type": "codex", "access_token": "a", "refresh_token": "r"})
	api.upload("claude.json", map[string]any{"type": "claude", "access_token": "a", "refresh_token": "r", "account_id": "x"})
	for name, want := range map[string]int{"noaccount.json": http.StatusBadRequest, "claude.json": http.StatusBadRequest, "missing.json": http.StatusNotFound, "": http.StatusBadRequest} {
		if status, response := api.call(http.MethodPost, "/siwc/bind", gin.H{"name": name}); status != want {
			t.Errorf("%q: %d %v", name, status, response)
		}
	}
	if status, _ := api.call(http.MethodGet, "/siwc/status?status=bogus", ""); status != http.StatusBadRequest {
		t.Errorf("unknown filter: %d", status)
	}
}

func TestSIWCCallbackFailures(t *testing.T) {
	api := newSIWCAPI(t)
	api.upload("a.json", siwcOuter("acct-1"))
	before, _ := os.ReadFile(filepath.Join(api.dir, "a.json"))

	state, _ := api.start("a.json")
	good := "&code=c&client_id=oaiapp_1"
	for name, body := range map[string]any{
		"other host":       gin.H{"redirect_url": "http://evil.example/auth/callback?state=" + state + good},
		"repeated code":    siwcCallbackURL(state, good+"&code=d"),
		"conflicting code": gin.H{"redirect_url": codex.SIWCRedirectURI + "?state=" + state + good, "code": "d"},
		"missing code":     siwcCallbackURL(state, "&client_id=oaiapp_1"),
		"missing client":   siwcCallbackURL(state, "&code=c"),
		"not json":         "{",
	} {
		if status, response := api.call(http.MethodPost, "/siwc/callback", body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %v", name, status, response)
		}
	}
	if api.oauth.exchanges.Load() != 0 {
		t.Fatal("a malformed callback reached the token endpoint")
	}

	for _, tc := range []struct {
		name     string
		extra    string
		exchange func(code, clientID string) (*codex.CodexSIWCTokenData, error)
		status   int
		code     string
	}{
		{"denied", "&error=access_denied", nil, http.StatusBadRequest, "authorization_denied"},
		{"exchange failed", good, func(string, string) (*codex.CodexSIWCTokenData, error) { return nil, errors.New("secret-detail") }, http.StatusBadGateway, "exchange_failed"},
		{"other account", good, func(string, string) (*codex.CodexSIWCTokenData, error) { return siwcGrant("c", "d", "acct-9"), nil }, http.StatusConflict, "account_mismatch"},
	} {
		state, _ = api.start("a.json")
		api.oauth.exchange = tc.exchange
		status, response := api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, tc.extra))
		if status != tc.status || response["code"] != tc.code {
			t.Errorf("%s: %d %v", tc.name, status, response)
		}
		// The credential is free for a new binding.
		api.oauth.exchange = nil
		api.start("a.json")
	}
	if after, _ := os.ReadFile(filepath.Join(api.dir, "a.json")); !bytes.Equal(before, after) {
		t.Error("a failed binding changed the file")
	}
}

func TestSIWCCallbackDuringExchange(t *testing.T) {
	api := newSIWCAPI(t)
	api.upload("a.json", siwcOuter("acct-1"))
	state, _ := api.start("a.json")
	api.oauth.exchange = func(_, clientID string) (*codex.CodexSIWCTokenData, error) {
		if status, response := api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c&client_id=oaiapp_1")); status != http.StatusConflict || response["code"] != "state_used" {
			t.Errorf("duplicate callback: %d %v", status, response)
		}
		if status, _ := api.call(http.MethodPost, "/siwc/bind", gin.H{"name": "a.json", "restart": true}); status != http.StatusConflict {
			t.Errorf("restart during the exchange: %d", status)
		}
		return siwcGrant(clientID, "d", "acct-1"), nil
	}
	// A client that disconnects does not lose the grant.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	body, _ := json.Marshal(siwcCallbackURL(state, "&code=c&client_id=oaiapp_1"))
	api.router.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/siwc/callback", bytes.NewReader(body)).WithContext(ctx))
	if api.file("a.json")["use_siwc"] != true {
		t.Error("the binding was not saved")
	}
}

func TestSIWCLateCallbackAfterReplacement(t *testing.T) {
	for _, tc := range []struct {
		name    string
		replace func(api *siwcAPI)
	}{
		{"deleted and uploaded again", func(api *siwcAPI) {
			if status, response := api.call(http.MethodDelete, "/auth-files?name=a.json", ""); status != http.StatusOK {
				t.Fatalf("delete: %d %v", status, response)
			}
			api.upload("a.json", siwcOuter("acct-1"))
		}},
		{"same account uploaded with its own partition", func(api *siwcAPI) {
			upload := siwcOuter("acct-1")
			upload["use_siwc"] = false
			upload["siwc"] = map[string]any{"refresh_token": "uploaded", "client_id": "c9"}
			api.upload("a.json", upload)
		}},
		{"other account uploaded", func(api *siwcAPI) { api.upload("a.json", siwcOuter("acct-2")) }},
	} {
		api := newSIWCAPI(t)
		api.upload("a.json", siwcOuter("acct-1"))
		state, _ := api.start("a.json")
		api.oauth.exchange = func(_, clientID string) (*codex.CodexSIWCTokenData, error) {
			tc.replace(api)
			return siwcGrant(clientID, "d", "acct-1"), nil
		}
		if status, response := api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c&client_id=oaiapp_1")); status != http.StatusConflict || response["code"] != "target_changed" {
			t.Errorf("%s: %d %v", tc.name, status, response)
		}
		section, _ := api.file("a.json")["siwc"].(map[string]any)
		if section["refresh_token"] == "secret-r" || api.file("a.json")["use_siwc"] == true {
			t.Errorf("%s: the late callback changed the new file: %v", tc.name, api.file("a.json"))
		}
	}
	// A waiting session ends with its file.
	api := newSIWCAPI(t)
	api.upload("a.json", siwcOuter("acct-1"))
	state, _ := api.start("a.json")
	api.upload("a.json", siwcOuter("acct-1"))
	if status, _ := api.call(http.MethodPost, "/siwc/callback", siwcCallbackURL(state, "&code=c&client_id=oaiapp_1")); status != http.StatusNotFound {
		t.Errorf("session after upload: %d", status)
	}
}

func TestSIWCUploadKeepsBinding(t *testing.T) {
	api := newSIWCAPI(t)
	first := siwcOuter("acct-1")
	first["use_siwc"] = true
	first["siwc"] = siwcGrant("c", "d", "acct-1").ToMap()
	api.upload("a.json", first)
	if file := api.file("a.json"); file["siwc"] == nil {
		t.Fatal("a first import lost its partition")
	}
	for name, upload := range map[string]map[string]any{
		"re-login": siwcOuter("acct-1"),
		"old backup": func() map[string]any {
			m := siwcOuter("acct-1")
			m["siwc"] = map[string]any{"refresh_token": "old"}
			return m
		}(),
		"null": func() map[string]any { m := siwcOuter("acct-1"); m["siwc"] = nil; return m }(),
	} {
		upload["access_token"] = name
		api.upload("a.json", upload)
		file := api.file("a.json")
		auth, _ := api.handler.authManager.GetByID("a.json")
		if section, _ := file["siwc"].(map[string]any); section["refresh_token"] != "secret-r" || file["use_siwc"] != true || file["access_token"] != name {
			t.Errorf("%s: file = %v", name, file)
		}
		if coreauth.CodexSIWCToken(auth) != "secret-a" || auth.Metadata["access_token"] != name {
			t.Errorf("%s: runtime = %v", name, auth.Metadata)
		}
	}
	api.upload("a.json", siwcOuter("acct-2"))
	auth, _ := api.handler.authManager.GetByID("a.json")
	if codex.HasSIWC(api.file("a.json")) || coreauth.CodexSIWCBound(auth) {
		t.Error("another account inherited the binding")
	}
}

func TestSIWCFieldPatch(t *testing.T) {
	api := newSIWCAPI(t)
	bound := siwcOuter("acct-1")
	bound["use_siwc"] = true
	bound["siwc"] = siwcGrant("c", "d", "acct-1").ToMap()
	api.upload("a.json", bound)
	api.upload("plain.json", siwcOuter("acct-2"))
	for _, tc := range []struct {
		body   string
		status int
		on     any
	}{
		{`{"name":"a.json","use_siwc":false}`, http.StatusOK, false},
		{`{"name":"a.json","use_siwc":true}`, http.StatusOK, true},
		{`{"name":"a.json","use_siwc":"false"}`, http.StatusBadRequest, true},
		{`{"name":"a.json","use_siwc":null}`, http.StatusBadRequest, true},
		{`{"name":"a.json","use_siwc":false,"note":"x"}`, http.StatusBadRequest, true},
		{`{"name":"a.json","siwc":{}}`, http.StatusBadRequest, true},
		{`{"name":"a.json","siwc.access_token":"x"}`, http.StatusBadRequest, true},
		{`{"name":"a.json","account_id":"acct-9"}`, http.StatusBadRequest, true},
		{`{"name":"a.json","note":"hello"}`, http.StatusOK, true},
		{`{"name":"plain.json","use_siwc":true}`, http.StatusBadRequest, true},
		{`{"name":"missing.json","use_siwc":true}`, http.StatusNotFound, true},
	} {
		status, response := api.call(http.MethodPatch, "/fields", tc.body)
		file := api.file("a.json")
		section, _ := file["siwc"].(map[string]any)
		if status != tc.status || file["use_siwc"] != tc.on || section["refresh_token"] != "secret-r" || file["account_id"] != "acct-1" {
			t.Errorf("%s: %d %v, file = %v", tc.body, status, response, file)
		}
	}
	if api.file("a.json")["note"] != "hello" || codex.HasSIWC(api.file("plain.json")) {
		t.Error("ordinary fields were not saved, or an unbound credential was changed")
	}
}
