package management

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextquota"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type webTextQuotaFakeManager struct{}

func (webTextQuotaFakeManager) ApplyCodexWebTextCap(context.Context, string, coreauth.WebTextCapUpdate) (coreauth.WebTextCap, bool) {
	return coreauth.WebTextCap{}, false
}
func (webTextQuotaFakeManager) RestoreCodexWebTextCaps(map[string]coreauth.WebTextCap) {}
func (webTextQuotaFakeManager) CodexWebTextCaps() map[string]coreauth.WebTextCap {
	return map[string]coreauth.WebTextCap{}
}
func (webTextQuotaFakeManager) CodexWebTextCredentials() []coreauth.CodexWebTextCredential {
	return []coreauth.CodexWebTextCredential{{ID: "a1", Name: "a1.json", AccountKey: "acct", Fingerprint: "fp", WebTextAliases: 1, Usable: true}}
}
func (webTextQuotaFakeManager) WebTextLineActive() bool             { return true }
func (webTextQuotaFakeManager) PruneCodexWebTextCaps(time.Time) int { return 0 }

func webTextQuotaRequest(t *testing.T, handle gin.HandlerFunc, method, target, body string) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(method, target, bytes.NewBufferString(body))
	handle(ctx)
	decoded := map[string]any{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &decoded)
	return recorder, decoded
}

func TestWebTextQuotaEndpointsRequireStartedService(t *testing.T) {
	h := &Handler{}
	for _, item := range []struct {
		handle gin.HandlerFunc
		method string
	}{{h.GetWebTextQuota, http.MethodGet}, {h.PutWebTextQuotaSettings, http.MethodPut}, {h.PostWebTextQuotaScan, http.MethodPost}} {
		recorder, body := webTextQuotaRequest(t, item.handle, item.method, "/v0/management/web-text/quota", `{}`)
		if recorder.Code != http.StatusServiceUnavailable || body["error"] != "web text quota is unavailable" {
			t.Fatalf("%s status = %d body = %v", item.method, recorder.Code, body)
		}
	}
}

func TestWebTextQuotaEndpoints(t *testing.T) {
	release := make(chan struct{})
	probe := func(ctx context.Context, _ string) (webtextquota.ProbeResult, error) {
		select {
		case <-release:
		case <-ctx.Done():
		}
		return webtextquota.ProbeResult{}, errors.New("down")
	}
	service := webtextquota.New(t.TempDir(), func() webtextquota.Manager { return webTextQuotaFakeManager{} }, probe, func() int { return 75 })
	t.Cleanup(func() {
		_ = service.Shutdown(context.Background())
		webtext.SetQuotaHook(nil)
		coreauth.SetWebTextCapObserver(nil)
	})
	h := &Handler{webTextQuota: service}

	recorder, body := webTextQuotaRequest(t, h.GetWebTextQuota, http.MethodGet, "/v0/management/web-text/quota?status=available&page=0&size=999", "")
	if recorder.Code != http.StatusOK {
		t.Fatalf("GET status = %d body = %s", recorder.Code, recorder.Body.String())
	}
	summary, _ := body["summary"].(map[string]any)
	trend, _ := summary["trend"].([]any)
	accounts, _ := body["accounts"].([]any)
	if len(trend) != 1440 || summary["cap"] != float64(75) || summary["messages_left"] != float64(75) || len(accounts) != 1 {
		t.Fatalf("GET body summary=%v accounts=%v", summary["cap"], accounts)
	}
	if body["page"] != float64(1) || body["size"] != float64(200) || body["total_filtered"] != float64(1) {
		t.Fatalf("paging = %v %v %v", body["page"], body["size"], body["total_filtered"])
	}
	row, _ := accounts[0].(map[string]any)
	for _, field := range []string{"key_hash", "name", "credentials", "status", "used", "cap", "window_start", "capped_until", "cap_source", "last_429_at", "count_429", "last_scan_at", "image_gen_remaining", "image_gen_reset_after"} {
		if _, ok := row[field]; !ok {
			t.Fatalf("row lacks %s: %v", field, row)
		}
	}
	if recorder, _ = webTextQuotaRequest(t, h.GetWebTextQuota, http.MethodGet, "/v0/management/web-text/quota?status=bogus", ""); recorder.Code != http.StatusBadRequest {
		t.Fatalf("bad status filter = %d", recorder.Code)
	}

	recorder, body = webTextQuotaRequest(t, h.PutWebTextQuotaSettings, http.MethodPut, "/v0/management/web-text/quota/settings", `{"scan_enabled":false,"scan_concurrency":4,"scan_interval_minutes":60}`)
	if recorder.Code != http.StatusOK || body["scan_concurrency"] != float64(4) || body["scan_interval_minutes"] != float64(60) {
		t.Fatalf("PUT = %d %v", recorder.Code, body)
	}
	if recorder, _ = webTextQuotaRequest(t, h.PutWebTextQuotaSettings, http.MethodPut, "/", `{"scan_concurrency":0}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("invalid settings = %d", recorder.Code)
	}
	if recorder, _ = webTextQuotaRequest(t, h.PutWebTextQuotaSettings, http.MethodPut, "/", `{"unknown":1}`); recorder.Code != http.StatusBadRequest {
		t.Fatalf("unknown field = %d", recorder.Code)
	}

	recorder, body = webTextQuotaRequest(t, h.PostWebTextQuotaScan, http.MethodPost, "/v0/management/web-text/quota/scan", "")
	if recorder.Code != http.StatusAccepted || body["queued"] != float64(1) {
		t.Fatalf("scan = %d %v", recorder.Code, body)
	}
	recorder, body = webTextQuotaRequest(t, h.PostWebTextQuotaScan, http.MethodPost, "/v0/management/web-text/quota/scan", "")
	if recorder.Code != http.StatusConflict || body["error"] != "scan already running" {
		t.Fatalf("busy scan = %d %v", recorder.Code, body)
	}
	close(release)
}

func TestWebTextQuotaConfigChangedUpdatesCap(t *testing.T) {
	h := &Handler{}
	zero := 0
	cfg := &config.Config{}
	cfg.WebText.MessagesPerHour = &zero
	h.SetConfig(cfg)
	if got := h.webTextQuotaCap(); got != 0 {
		t.Fatalf("cap = %d", got)
	}
	h.SetConfig(&config.Config{})
	if got := h.webTextQuotaCap(); got != 75 {
		t.Fatalf("default cap = %d", got)
	}
}

// writeWebTextQuotaDir seeds an auth dir with scan settings and one account
// whose cap is still running.
func writeWebTextQuotaDir(t *testing.T, concurrency int, key string, until time.Time) string {
	t.Helper()
	authDir := t.TempDir()
	stateDir := filepath.Join(authDir, webtextquota.DirName)
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	settings := fmt.Sprintf(`{"scan_enabled":false,"scan_concurrency":%d,"scan_interval_minutes":30}`, concurrency)
	accounts := fmt.Sprintf(`{"accounts":[{"key":%q,"cap":{"until":%q,"source":"429","at":%q}}]}`, key, until.Format(time.RFC3339), until.Add(-time.Hour).Format(time.RFC3339))
	for name, body := range map[string]string{"settings.conf": settings, "accounts.dat": accounts} {
		if err := os.WriteFile(filepath.Join(stateDir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return authDir
}

func readWebTextQuotaAccounts(t *testing.T, authDir string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(authDir, webtextquota.DirName, "accounts.dat"))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestWebTextQuotaAuthDirSwitch(t *testing.T) {
	coreauth.ClearWebTextCapsForTest()
	t.Cleanup(func() {
		webtext.SetQuotaHook(nil)
		coreauth.SetWebTextCapObserver(nil)
		coreauth.ClearWebTextCapsForTest()
	})
	until := time.Now().Add(30 * time.Minute).UTC().Truncate(time.Second)
	dirA := writeWebTextQuotaDir(t, 4, "acct-a", until)
	dirB := writeWebTextQuotaDir(t, 7, "acct-b", until)
	h := &Handler{cfg: &config.Config{AuthDir: dirA}, authManager: coreauth.NewManager(nil, nil, nil)}
	h.StartWebTextQuota(context.Background())

	concurrency := func() float64 {
		t.Helper()
		recorder, body := webTextQuotaRequest(t, h.GetWebTextQuota, http.MethodGet, "/v0/management/web-text/quota", "")
		if recorder.Code != http.StatusOK {
			t.Fatalf("GET status = %d", recorder.Code)
		}
		summary, _ := body["summary"].(map[string]any)
		settings, _ := summary["settings"].(map[string]any)
		return settings["scan_concurrency"].(float64)
	}
	if got := concurrency(); got != 4 {
		t.Fatalf("A concurrency = %v", got)
	}
	first := h.webTextQuotaService()

	h.SetConfig(&config.Config{AuthDir: dirB})
	if h.webTextQuotaService() == first {
		t.Fatal("service not replaced")
	}
	if got := concurrency(); got != 7 {
		t.Fatalf("B concurrency = %v", got)
	}
	if c, ok := coreauth.WebTextCapFor("acct-b"); !ok || !c.Until.Equal(until) {
		t.Fatalf("B cap not restored: %+v", c)
	}
	h.SetConfig(&config.Config{AuthDir: dirB})
	second := h.webTextQuotaService()

	h.SetConfig(&config.Config{AuthDir: dirA})
	if h.webTextQuotaService() == second {
		t.Fatal("service not replaced on switch back")
	}
	if got := concurrency(); got != 4 {
		t.Fatalf("A concurrency after switch back = %v", got)
	}
	h.StopWebTextQuota(context.Background())
	h.SetConfig(&config.Config{AuthDir: dirB})
	if got := concurrency(); got != 4 {
		t.Fatalf("switched after stop: concurrency = %v", got)
	}

	if b := readWebTextQuotaAccounts(t, dirB); strings.Contains(b, "acct-a") || !strings.Contains(b, "acct-b") {
		t.Fatalf("B accounts = %s", b)
	}
	if a := readWebTextQuotaAccounts(t, dirA); strings.Contains(a, "acct-b") || !strings.Contains(a, "acct-a") {
		t.Fatalf("A accounts = %s", a)
	}
}
