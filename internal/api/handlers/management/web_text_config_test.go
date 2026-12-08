package management

import (
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
)

// aliasConflictControl drops web-text aliases that also appear as codex
// oauth-model-alias aliases of the validated config.
type aliasConflictControl struct {
	round uint64
	ok    bool
}

func (aliasConflictControl) ValidateAliases(cfg *config.Config) map[string]string {
	dropped := map[string]string{}
	for _, entry := range cfg.OAuthModelAlias["codex"] {
		for _, model := range cfg.WebText.Models {
			if strings.EqualFold(model.Alias, entry.Alias) {
				dropped[model.Alias] = "oauth-model-alias.codex alias"
			}
		}
	}
	return dropped
}

func (c aliasConflictControl) TriggerDiscovery() (uint64, bool) { return c.round, c.ok }

const webTextHandlerFixture = `# keep me
port: 8317
web-text:
  enabled: false
  models: []
`

type webTextHandlerEnv struct {
	h    *Handler
	path string
}

func newWebTextHandlerEnv(t *testing.T, disk string, control webtext.Control) *webTextHandlerEnv {
	t.Helper()
	gin.SetMode(gin.TestMode)
	path := filepath.Join(t.TempDir(), "config.yaml")
	if errWrite := os.WriteFile(path, []byte(disk), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	prevControl, prevRename := webTextCurrentControl, webTextRename
	webTextCurrentControl = func() webtext.Control { return control }
	t.Cleanup(func() { webTextCurrentControl, webTextRename = prevControl, prevRename })
	return &webTextHandlerEnv{h: &Handler{cfg: &config.Config{AuthDir: "/runtime/auths"}, configFilePath: path}, path: path}
}

func (e *webTextHandlerEnv) do(t *testing.T, method, ifMatch, body string, handler func(*gin.Context)) (*httptest.ResponseRecorder, map[string]any) {
	t.Helper()
	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(method, "/v0/management/web-text/config", strings.NewReader(body))
	if ifMatch != "" {
		c.Request.Header.Set("If-Match", ifMatch)
	}
	handler(c)
	var decoded map[string]any
	_ = json.Unmarshal(rec.Body.Bytes(), &decoded)
	return rec, decoded
}

func (e *webTextHandlerEnv) get(t *testing.T) (string, map[string]any) {
	t.Helper()
	rec, body := e.do(t, http.MethodGet, "", "", e.h.GetWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("GET status = %d body=%s", rec.Code, rec.Body.String())
	}
	etag, _ := body["etag"].(string)
	if rec.Header().Get("ETag") != `"`+etag+`"` {
		t.Fatalf("ETag header = %q, want quoted %q", rec.Header().Get("ETag"), etag)
	}
	return etag, body
}

func (e *webTextHandlerEnv) disk(t *testing.T) string {
	t.Helper()
	data, errRead := os.ReadFile(e.path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	return string(data)
}

const validPutBody = `{"enabled":true,"discovery-interval":"24h","models":[{"alias":"web-a","candidates":[{"model":"m-one","thinking-effort":true}]}]}`

func TestGetWebTextConfigFromDisk(t *testing.T) {
	env := newWebTextHandlerEnv(t, "port: 1\n", aliasConflictControl{})
	etag, body := env.get(t)
	if len(etag) != 32 {
		t.Fatalf("etag = %q", etag)
	}
	cfg, _ := body["config"].(map[string]any)
	if cfg["error-status"] != float64(529) || cfg["discovery-interval"] != "30m" || cfg["max-concurrency-per-account"] != float64(2) {
		t.Fatalf("defaults missing: %v", cfg)
	}
	if models, ok := cfg["models"].([]any); !ok || len(models) != 0 {
		t.Fatalf("models = %v, want []", cfg["models"])
	}
	// h.cfg is ignored: the disk is the source of truth.
	env.h.cfg.WebText.Enabled = true
	if again, _ := env.get(t); again != etag {
		t.Fatal("etag must come from disk, not h.cfg")
	}
}

func TestPutWebTextConfigSuccess(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, `"`+etag+`"`, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK || body["status"] != "ok" {
		t.Fatalf("PUT status = %d body=%s", rec.Code, rec.Body.String())
	}
	newETag, _ := env.get(t)
	if body["etag"] != newETag || newETag == etag {
		t.Fatalf("PUT etag = %v, GET etag = %s (old %s)", body["etag"], newETag, etag)
	}
	if body["inactive_reason"] != "" {
		t.Fatalf("inactive_reason = %v", body["inactive_reason"])
	}
	disk := env.disk(t)
	if !strings.Contains(disk, "# keep me") || !strings.Contains(disk, "port: 8317") || !strings.Contains(disk, "thinking-effort: true") {
		t.Fatalf("disk = %s", disk)
	}
	if env.h.cfg == nil || !env.h.cfg.WebText.Enabled || env.h.cfg.WebText.DiscoveryInterval != "24h" || env.h.cfg.AuthDir != "/runtime/auths" {
		t.Fatalf("h.cfg not replaced by the disk config: %+v", env.h.cfg)
	}
	entries, _ := os.ReadDir(filepath.Dir(env.path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
	// Bare etags are accepted too, and clearing models is allowed.
	rec, _ = env.do(t, http.MethodPut, newETag, `{"enabled":true,"models":[]}`, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK || !strings.Contains(env.disk(t), "models: []") {
		t.Fatalf("clear status = %d disk=%s", rec.Code, env.disk(t))
	}
}

func TestPutWebTextConfigInactiveReason(t *testing.T) {
	env := newWebTextHandlerEnv(t, "nonstream-keepalive-interval: 5\n", aliasConflictControl{})
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if reason, _ := body["inactive_reason"].(string); !strings.Contains(reason, "nonstream-keepalive-interval") {
		t.Fatalf("inactive_reason = %v", body["inactive_reason"])
	}
}

func TestPutWebTextConfigPreconditions(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	rec, body := env.do(t, http.MethodPut, "", validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusPreconditionRequired || body["error"] != "If-Match is required" {
		t.Fatalf("no If-Match: %d %s", rec.Code, rec.Body.String())
	}
	etag, _ := env.get(t)
	// Another writer changes the web-text block on disk; h.cfg is not updated.
	changed := strings.Replace(webTextHandlerFixture, "enabled: false", "enabled: true", 1)
	if errWrite := os.WriteFile(env.path, []byte(changed), 0o600); errWrite != nil {
		t.Fatal(errWrite)
	}
	rec, body = env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	current, _ := env.get(t)
	if rec.Code != http.StatusPreconditionFailed || body["etag"] != current || body["error"] != "web-text config was changed" {
		t.Fatalf("stale etag: %d %s", rec.Code, rec.Body.String())
	}
	if env.disk(t) != changed {
		t.Fatal("412 must not write")
	}
}

func TestPutWebTextConfigBadRequests(t *testing.T) {
	cases := map[string]string{
		"missing enabled": `{"models":[]}`,
		"missing models":  `{"enabled":true}`,
		"null models":     `{"enabled":true,"models":null}`,
		"unknown field":   `{"enabled":true,"models":[],"extra":1}`,
		"unknown nested":  `{"enabled":true,"models":[{"alias":"a","candidates":[{"model":"m","x":1}]}]}`,
		"two objects":     `{"enabled":true,"models":[]} {}`,
		"normalize":       `{"enabled":true,"error-status":200,"models":[]}`,
		"empty alias":     `{"enabled":true,"models":[{"alias":"","candidates":[{"model":"m"}]}]}`,
	}
	for name, payload := range cases {
		t.Run(name, func(t *testing.T) {
			env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
			etag, _ := env.get(t)
			rec, body := env.do(t, http.MethodPut, etag, payload, env.h.PutWebTextConfig)
			problems, _ := body["problems"].([]any)
			if rec.Code != http.StatusBadRequest || len(problems) == 0 {
				t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
			}
			if env.disk(t) != webTextHandlerFixture {
				t.Fatal("400 must not write")
			}
		})
	}
}

func TestPutWebTextConfigDiskOnlyAliasConflict(t *testing.T) {
	disk := webTextHandlerFixture + "oauth-model-alias:\n  codex:\n    - name: gpt-x\n      alias: web-a\n"
	env := newWebTextHandlerEnv(t, disk, aliasConflictControl{})
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	problems, _ := body["problems"].([]any)
	if rec.Code != http.StatusBadRequest || len(problems) != 1 || problems[0] != "alias web-a: oauth-model-alias.codex alias" {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if env.disk(t) != disk {
		t.Fatal("conflict must not write")
	}
}

func TestPutWebTextConfigInvalidOtherBlock(t *testing.T) {
	disk := webTextHandlerFixture + "provider-request-rate-cap:\n  codex:\n    fail-fast: true\n"
	env := newWebTextHandlerEnv(t, disk, aliasConflictControl{})
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusBadRequest || body["error"] != "config file is invalid" {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if env.disk(t) != disk {
		t.Fatal("invalid config must not write")
	}
}

func TestPutWebTextConfigWithoutControl(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, nil)
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusServiceUnavailable || body["error"] != "web-text validation is unavailable" {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if env.disk(t) != webTextHandlerFixture {
		t.Fatal("503 must not write")
	}
}

func TestPutWebTextConfigRenameFallback(t *testing.T) {
	forceRenameWritePath(t)
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	renames := 0
	webTextRename = func(string, string) error {
		renames++
		return errors.New("device or resource busy")
	}
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK || renames != 1 {
		t.Fatalf("status = %d renames=%d body=%s", rec.Code, renames, rec.Body.String())
	}
	if after, _ := env.get(t); after != body["etag"] {
		t.Fatalf("fallback write etag = %s, want %v", after, body["etag"])
	}
	entries, _ := os.ReadDir(filepath.Dir(env.path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestPostWebTextDiscovery(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := webTextCurrentControl
	t.Cleanup(func() { webTextCurrentControl = prev })
	run := func(control webtext.Control) (*httptest.ResponseRecorder, map[string]any) {
		webTextCurrentControl = func() webtext.Control { return control }
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/web-text/discovery", nil)
		(&Handler{}).PostWebTextDiscovery(c)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec, body
	}
	if rec, body := run(nil); rec.Code != http.StatusConflict || body["error"] != "web-text discovery loop is not running" {
		t.Fatalf("nil control: %d %v", rec.Code, body)
	}
	if rec, _ := run(aliasConflictControl{ok: false}); rec.Code != http.StatusConflict {
		t.Fatalf("stopped loop: %d", rec.Code)
	}
	rec, body := run(aliasConflictControl{round: 8, ok: true})
	if rec.Code != http.StatusAccepted || body["round"] != float64(8) || body["boot_id"] != webtext.BootID() {
		t.Fatalf("trigger: %d %v", rec.Code, body)
	}
}

func TestPostWebTextCandidateRestore(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prev := webTextRestoreCandidate
	t.Cleanup(func() { webTextRestoreCandidate = prev })
	var gotAlias, gotModel string
	webTextRestoreCandidate = func(alias, model string) error {
		gotAlias, gotModel = alias, model
		if model == "gone" {
			return webtext.ErrCandidateNotFound
		}
		if alias == "missing" {
			return webtext.ErrAliasNotFound
		}
		return nil
	}
	run := func(payload string) (*httptest.ResponseRecorder, map[string]any) {
		rec := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v0/management/web-text/candidates/restore", strings.NewReader(payload))
		(&Handler{}).PostWebTextCandidateRestore(c)
		var body map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &body)
		return rec, body
	}
	if rec, body := run(`{"alias":"web-a","model":"m-one"}`); rec.Code != http.StatusOK || body["status"] != "ok" || gotAlias != "web-a" || gotModel != "m-one" {
		t.Fatalf("restore: %d %v", rec.Code, body)
	}
	for _, payload := range []string{`{"alias":"web-a","model":"gone"}`, `{"alias":"missing","model":"m"}`} {
		if rec, body := run(payload); rec.Code != http.StatusNotFound || body["code"] != "candidate_not_found" {
			t.Fatalf("%s: %d %v", payload, rec.Code, body)
		}
	}
	for _, payload := range []string{`{"alias":"web-a"}`, `not json`, `{"alias":"a","model":"m","x":1}`} {
		if rec, _ := run(payload); rec.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d", payload, rec.Code)
		}
	}
}

func TestPutWebTextConfigTempWriteFailureKeepsOriginal(t *testing.T) {
	forceRenameWritePath(t)
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	prevWrite := webTextTempWrite
	t.Cleanup(func() { webTextTempWrite = prevWrite })
	webTextTempWrite = func(*os.File, []byte) (int, error) { return 0, errors.New("no space left on device") }
	before := env.disk(t)
	etag, _ := env.get(t)
	rec, _ := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if after := env.disk(t); after != before {
		t.Fatalf("original config changed after temp write failure:\n%s", after)
	}
	entries, _ := os.ReadDir(filepath.Dir(env.path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestPutWebTextConfigKeepsPendingInMemoryEdits(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	original := env.h.cfg
	// Another management handler mutates h.cfg before taking h.mu and has not
	// persisted yet; the web-text save must not drop that edit.
	original.WebsocketAuth = true
	etag, _ := env.get(t)
	rec, _ := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if !env.h.cfg.WebsocketAuth {
		t.Fatal("pending in-memory edit was dropped by the web-text save")
	}
	if env.h.cfg == original || original.WebText.Enabled || len(original.WebText.Models) != 0 {
		t.Fatal("the previous config object (possibly shared with a running apply) was mutated")
	}
	if !env.h.cfg.WebText.Enabled || len(env.h.cfg.WebText.Models) != 1 {
		t.Fatalf("web-text not applied in memory: %+v", env.h.cfg.WebText)
	}
}

func TestPutWebTextConfigCreateTempNoSpaceKeepsOriginal(t *testing.T) {
	forceRenameWritePath(t)
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	prevCreate := webTextCreateTemp
	t.Cleanup(func() { webTextCreateTemp = prevCreate })
	webTextCreateTemp = func(string, string) (*os.File, error) { return nil, syscall.ENOSPC }
	before := env.disk(t)
	etag, _ := env.get(t)
	rec, _ := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if after := env.disk(t); after != before {
		t.Fatalf("original config changed after temp create failure:\n%s", after)
	}
}

func TestPutWebTextConfigCreateTempPermissionFallsBack(t *testing.T) {
	forceRenameWritePath(t)
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	prevCreate := webTextCreateTemp
	t.Cleanup(func() { webTextCreateTemp = prevCreate })
	webTextCreateTemp = func(string, string) (*os.File, error) { return nil, fs.ErrPermission }
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if after, _ := env.get(t); after != body["etag"] {
		t.Fatalf("in-place write etag = %s, want %v", after, body["etag"])
	}
}

func TestPutWebTextConfigAccessMismatchRewritesInPlace(t *testing.T) {
	forceRenameWritePath(t)
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	prevAccess, prevRename := webTextMatchAccess, webTextRename
	t.Cleanup(func() { webTextMatchAccess, webTextRename = prevAccess, prevRename })
	webTextMatchAccess = func(string, string) error { return errors.New("config file has a POSIX ACL") }
	webTextRename = func(string, string) error {
		t.Fatal("rename must not be used when the owner/ACL cannot be kept")
		return nil
	}
	before, errStat := os.Stat(env.path)
	if errStat != nil {
		t.Fatal(errStat)
	}
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	after, _ := os.Stat(env.path)
	if !os.SameFile(before, after) {
		t.Fatal("config file was replaced instead of rewritten in place")
	}
	if got, _ := env.get(t); got != body["etag"] {
		t.Fatalf("etag = %s, want %v", got, body["etag"])
	}
	entries, _ := os.ReadDir(filepath.Dir(env.path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}

func TestPutWebTextConfigWithoutRenameNeverCreatesTemp(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	prevReplace, prevCreate := webTextReplaceByRename, webTextCreateTemp
	t.Cleanup(func() { webTextReplaceByRename, webTextCreateTemp = prevReplace, prevCreate })
	webTextReplaceByRename = false
	webTextCreateTemp = func(string, string) (*os.File, error) {
		t.Fatal("no temporary config copy may be created when rename is not used")
		return nil, errors.New("unreachable")
	}
	before, _ := os.Stat(env.path)
	etag, _ := env.get(t)
	rec, body := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	after, _ := os.Stat(env.path)
	if !os.SameFile(before, after) {
		t.Fatal("config file was replaced instead of rewritten in place")
	}
	if got, _ := env.get(t); got != body["etag"] {
		t.Fatalf("etag = %s, want %v", got, body["etag"])
	}
}

// forceRenameWritePath selects the temp file + rename write path with an
// access check that always passes, so the tests run on every platform.
func forceRenameWritePath(t *testing.T) {
	t.Helper()
	prevReplace, prevAccess := webTextReplaceByRename, webTextMatchAccess
	t.Cleanup(func() { webTextReplaceByRename, webTextMatchAccess = prevReplace, prevAccess })
	webTextReplaceByRename = true
	webTextMatchAccess = func(string, string) error { return nil }
}

func TestPutWebTextConfigAccessCheckSeesEmptyTempFile(t *testing.T) {
	env := newWebTextHandlerEnv(t, webTextHandlerFixture, aliasConflictControl{})
	forceRenameWritePath(t)
	var sizes []int64
	webTextMatchAccess = func(tmp, _ string) error {
		info, errStat := os.Stat(tmp)
		if errStat != nil {
			return errStat
		}
		sizes = append(sizes, info.Size())
		return errors.New("label differs")
	}
	etag, _ := env.get(t)
	rec, _ := env.do(t, http.MethodPut, etag, validPutBody, env.h.PutWebTextConfig)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rec.Code, rec.Body.String())
	}
	if len(sizes) != 1 || sizes[0] != 0 {
		t.Fatalf("temp file sizes at access check = %v, want [0]", sizes)
	}
	entries, _ := os.ReadDir(filepath.Dir(env.path))
	if len(entries) != 1 {
		t.Fatalf("temporary files left: %v", entries)
	}
}
