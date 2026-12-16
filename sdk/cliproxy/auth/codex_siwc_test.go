package auth

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

type siwcTestExecutor struct {
	refreshes atomic.Int32
	outer     atomic.Int32
	refresh   func(refreshToken string) (*codex.CodexSIWCTokenData, error)
	execute   func(auth *Auth, opts cliproxyexecutor.Options) error
}

func (e *siwcTestExecutor) Identifier() string { return "codex" }
func (e *siwcTestExecutor) Execute(_ context.Context, auth *Auth, _ cliproxyexecutor.Request, opts cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	if e.execute == nil {
		return cliproxyexecutor.Response{}, nil
	}
	return cliproxyexecutor.Response{}, e.execute(auth, opts)
}
func (e *siwcTestExecutor) ExecuteStream(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return nil, errors.New("not used")
}
func (e *siwcTestExecutor) Refresh(_ context.Context, auth *Auth) (*Auth, error) {
	e.outer.Add(1)
	return auth, nil
}
func (e *siwcTestExecutor) CountTokens(context.Context, *Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}
func (e *siwcTestExecutor) HttpRequest(context.Context, *Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}
func (e *siwcTestExecutor) RefreshCodexSIWC(_ context.Context, _ *Auth, refreshToken, _, _ string) (*codex.CodexSIWCTokenData, error) {
	e.refreshes.Add(1)
	if e.refresh != nil {
		return e.refresh(refreshToken)
	}
	return siwcTestTokens("siwc-a2", "siwc-r2", time.Hour), nil
}

func siwcTestTokens(access, refresh string, ttl time.Duration) *codex.CodexSIWCTokenData {
	expiry := time.Now().Add(ttl).Format(time.RFC3339)
	return &codex.CodexSIWCTokenData{AccessToken: access, RefreshToken: refresh, ClientID: "client-1", DeviceID: "device-1",
		ExpiresAt: expiry, Expire: expiry, LastRefresh: time.Now().Format(time.RFC3339)}
}

type siwcFixture struct {
	t        *testing.T
	manager  *Manager
	executor *siwcTestExecutor
	dir      string
}

func newSIWCFixture(t *testing.T, pools ...bool) *siwcFixture {
	t.Helper()
	f := &siwcFixture{t: t, manager: NewManager(nil, nil, nil), executor: &siwcTestExecutor{}, dir: t.TempDir()}
	cfg := &internalconfig.Config{AuthDir: f.dir}
	cfg.Codex.Pools.Enable = len(pools) > 0 && pools[0]
	f.manager.SetConfig(cfg)
	if (f.manager.codexPools.Load() != nil) != cfg.Codex.Pools.Enable {
		t.Fatal("codex pools were not configured as requested")
	}
	f.manager.RegisterExecutor(f.executor)
	return f
}

// siwcTestOldRefresh dates the last refresh back, so the minimum refresh interval has passed.
func siwcTestOldRefresh(metadata map[string]any) {
	metadata["siwc"].(map[string]any)["last_refresh"] = time.Now().Add(-time.Hour).Format(time.RFC3339)
}

// forEachSIWCStorage runs a test with and without codex account pools, which store credentials apart
// from the manager.
func forEachSIWCStorage(t *testing.T, run func(t *testing.T, f *siwcFixture)) {
	for name, pools := range map[string]bool{"plain": false, "pools": true} {
		t.Run(name, func(t *testing.T) { run(t, newSIWCFixture(t, pools)) })
	}
}

// add writes a credential file and registers it. ttl is the lifetime left on its SIWC token; zero
// means no SIWC partition.
func (f *siwcFixture) add(name, account string, ttl time.Duration, change func(metadata map[string]any)) *Auth {
	f.t.Helper()
	metadata := map[string]any{"type": "codex", "access_token": "outer-a", "refresh_token": "outer-r", "account_id": account, "custom": 1234567890123456.0}
	if ttl != 0 {
		metadata["use_siwc"] = true
		metadata["siwc"] = siwcTestTokens("siwc-a1", "siwc-r1", ttl).ToMap()
	}
	if change != nil {
		change(metadata)
	}
	f.write(name, metadata)
	path := f.path(name)
	registered, err := f.manager.Register(context.Background(), &Auth{ID: name, FileName: name, Provider: "codex", Status: StatusActive,
		Metadata: f.read(name), Attributes: map[string]string{AttributePath: path, AttributeSource: path, AttributeSourceBackend: AuthSourceFile}})
	if err != nil {
		f.t.Fatal(err)
	}
	return registered
}

func (f *siwcFixture) path(name string) string { return filepath.Join(f.dir, name) }

func (f *siwcFixture) write(name string, metadata map[string]any) {
	f.t.Helper()
	raw, _ := json.Marshal(metadata)
	if err := os.WriteFile(f.path(name), raw, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *siwcFixture) read(name string) map[string]any {
	f.t.Helper()
	metadata, err := readCodexCredential(f.path(name))
	if err != nil {
		f.t.Fatal(err)
	}
	return metadata
}

func (f *siwcFixture) get(id string) *Auth {
	f.t.Helper()
	auth, ok := f.manager.GetByID(id)
	if !ok {
		f.t.Fatalf("auth %s is missing", id)
	}
	return auth
}

func (f *siwcFixture) bind(auth *Auth, account string, tokens *codex.CodexSIWCTokenData) (*Auth, error) {
	return f.manager.BindCodexSIWC(context.Background(), auth.ID, auth.RegistrationEpoch, account, tokens, nil)
}

func TestUseCodexSIWCForRequest(t *testing.T) {
	bound := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "a", "use_siwc": true, "siwc": map[string]any{"access_token": "s"}}}
	header := func(ua string) cliproxyexecutor.Options {
		return cliproxyexecutor.Options{Headers: http.Header{"User-Agent": {ua}}}
	}
	for _, tc := range []struct {
		name  string
		auth  *Auth
		opts  cliproxyexecutor.Options
		model string
		want  bool
	}{
		{"plain client", bound, header("OpenAI/Python 1.0"), "gpt-6", true},
		{"no user agent", bound, cliproxyexecutor.Options{}, "gpt-6", true},
		{"codex cli", bound, header("codex_cli_rs/0.155.0 (Linux)"), "gpt-6", false},
		{"codex desktop", bound, header("Codex Desktop/1.2"), "gpt-6", false},
		{"codex acp", bound, header("x codex-acp/1"), "gpt-6", false},
		{"images api", bound, cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-image")}, "gpt-image-2", false},
		{"web line model", bound, cliproxyexecutor.Options{}, internalconfig.DefaultWebImageModel, false},
		{"web line requested model", bound, cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: internalconfig.DefaultWebImageModel}}, "", false},
		{"switched off", &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "a", "use_siwc": false}}, cliproxyexecutor.Options{}, "gpt-6", false},
		{"other provider", &Auth{Provider: "xai", Metadata: map[string]any{"access_token": "a", "use_siwc": true}}, cliproxyexecutor.Options{}, "gpt-6", false},
		{"api key", &Auth{Provider: "codex", Attributes: map[string]string{"api_key": "k"}, Metadata: map[string]any{"use_siwc": true}}, cliproxyexecutor.Options{}, "gpt-6", false},
	} {
		if got := UseCodexSIWCForRequest(context.Background(), tc.auth, tc.opts, tc.model); got != tc.want {
			t.Errorf("%s: got %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCodexSIWCStates(t *testing.T) {
	now := time.Now()
	build := func(change func(auth *Auth, section map[string]any)) *Auth {
		section := siwcTestTokens("a", "r", time.Hour).ToMap()
		auth := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "o", "use_siwc": true, "siwc": section}}
		if change != nil {
			change(auth, section)
		}
		return auth
	}
	expired := now.Add(-time.Minute).Format(time.RFC3339)
	for _, tc := range []struct {
		name       string
		auth       *Auth
		want       CodexSIWCState
		selectable bool
	}{
		{"valid", build(nil), CodexSIWCValid, true},
		{"inside the early refresh window", build(func(_ *Auth, s map[string]any) { s["expires_at"] = now.Add(2 * time.Minute).Format(time.RFC3339) }), CodexSIWCValid, true},
		{"expired", build(func(_ *Auth, s map[string]any) { s["expires_at"] = expired }), CodexSIWCRefreshDue, true},
		{"unknown expiry", build(func(_ *Auth, s map[string]any) { delete(s, "expires_at") }), CodexSIWCRefreshDue, true},
		{"access token rejected", build(func(a *Auth, _ map[string]any) { a.siwc.rejectedAccess = "a" }), CodexSIWCRefreshDue, true},
		{"renewal window closed", build(func(a *Auth, s map[string]any) {
			a.siwc.rejectedAccess = "a"
			s["earliest_refresh_at"] = float64(now.Add(time.Hour).Unix())
		}), CodexSIWCRefreshDue, false},
		{"backoff", build(func(a *Auth, _ map[string]any) {
			a.siwc = codexSIWCMarkers{rejectedAccess: "a", backoffToken: "r", backoffUntil: now.Add(time.Minute)}
		}), CodexSIWCRefreshDue, false},
		{"backoff of an older token", build(func(a *Auth, _ map[string]any) {
			a.siwc = codexSIWCMarkers{rejectedAccess: "a", backoffToken: "r0", backoffUntil: now.Add(time.Minute)}
		}), CodexSIWCRefreshDue, true},
		{"grant rejected but token alive", build(func(a *Auth, _ map[string]any) { a.siwc.rejectedRefresh = "r" }), CodexSIWCValid, true},
		{"dead grant", build(func(a *Auth, s map[string]any) { a.siwc.rejectedRefresh = "r"; s["expires_at"] = expired }), CodexSIWCInvalid, false},
		{"no client id", build(func(_ *Auth, s map[string]any) { delete(s, "client_id"); s["expires_at"] = expired }), CodexSIWCInvalid, false},
		{"off", build(func(a *Auth, _ map[string]any) { a.Metadata["use_siwc"] = false }), CodexSIWCOff, true},
		{"unbound", &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "o"}}, CodexSIWCUnbound, false},
	} {
		if got := CodexSIWCStateOf(tc.auth, now); got != tc.want {
			t.Errorf("%s: state = %s, want %s", tc.name, got, tc.want)
		}
		if got := codexSIWCSelectable(tc.auth, now); got != tc.selectable {
			t.Errorf("%s: selectable = %v, want %v", tc.name, got, tc.selectable)
		}
	}
}

func TestSIWCSelectionEligibility(t *testing.T) {
	dead := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "o", "use_siwc": true, "siwc": map[string]any{"access_token": "a"}}}
	plain := &Auth{Provider: "codex", Metadata: map[string]any{"access_token": "o"}}
	for _, tc := range []struct {
		name string
		opts cliproxyexecutor.Options
		want bool
	}{
		{"siwc request", cliproxyexecutor.Options{}, false},
		{"codex client", cliproxyexecutor.Options{Headers: http.Header{"User-Agent": {"codex_cli_rs/1"}}}, true},
		{"image request", cliproxyexecutor.Options{SourceFormat: sdktranslator.FromString("openai-image")}, true},
		{"web line request", cliproxyexecutor.Options{Metadata: map[string]any{cliproxyexecutor.RequestedModelMetadataKey: internalconfig.DefaultWebImageModel}}, true},
	} {
		eligibility := authSelectionEligibilityForRequest(context.Background(), tc.opts)
		if got := eligibility.allows(dead); got != tc.want {
			t.Errorf("%s: dead partition allowed = %v, want %v", tc.name, got, tc.want)
		}
		if !eligibility.allows(plain) {
			t.Errorf("%s: a credential without SIWC was rejected", tc.name)
		}
	}
}

func TestBindCodexSIWC(t *testing.T) { forEachSIWCStorage(t, testBindCodexSIWC) }

func testBindCodexSIWC(t *testing.T, f *siwcFixture) {
	auth := f.add("a.json", "acct-1", 0, nil)
	before, _ := os.ReadFile(f.path("a.json"))
	tokens := siwcTestTokens("a", "r", time.Hour)

	stale := auth.Clone()
	stale.RegistrationEpoch++
	if _, err := f.bind(stale, "acct-1", tokens); !errors.Is(err, codex.ErrSIWCTarget) {
		t.Errorf("stale epoch: err = %v", err)
	}
	if _, err := f.bind(auth, "acct-2", tokens); !errors.Is(err, codex.ErrSIWCTarget) {
		t.Errorf("other account: err = %v", err)
	}
	if after, _ := os.ReadFile(f.path("a.json")); string(after) != string(before) {
		t.Fatal("a refused binding modified the file")
	}

	bound, err := f.bind(auth, "acct-1", tokens)
	if err != nil || CodexSIWCStateOf(bound, time.Now()) != CodexSIWCValid {
		t.Fatalf("bind: state = %s, err = %v", CodexSIWCStateOf(bound, time.Now()), err)
	}
	disk := f.read("a.json")
	if !sameSIWCKeys(disk, f.get(auth.ID).Metadata) || disk["use_siwc"] != true || disk["access_token"] != "outer-a" || disk["custom"] != 1234567890123456.0 {
		t.Errorf("file = %v", disk)
	}

	// A file that was deleted meanwhile is not created again.
	if err = codex.RemoveCredentialFile(f.path("a.json")); err != nil {
		t.Fatal(err)
	}
	if _, err = f.bind(auth, "acct-1", tokens); err == nil {
		t.Error("bound a deleted credential")
	}
	if _, errStat := os.Stat(f.path("a.json")); !os.IsNotExist(errStat) {
		t.Error("the deleted file was created again")
	}
}

func TestBindCodexSIWCRejectsSymlink(t *testing.T) {
	f := newSIWCFixture(t)
	auth := f.add("a.json", "acct-1", 0, nil)
	if err := os.Rename(f.path("a.json"), f.path("real.json")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.path("real.json"), f.path("a.json")); err != nil {
		t.Skip("symbolic links are not available")
	}
	if _, err := f.bind(auth, "acct-1", siwcTestTokens("a", "r", time.Hour)); !errors.Is(err, codex.ErrSIWCTarget) {
		t.Errorf("err = %v", err)
	}
	if CodexSIWCBound(f.get(auth.ID)) || codex.HasSIWC(f.read("real.json")) {
		t.Error("a failed binding was published")
	}
}

func TestRefreshCodexSIWC(t *testing.T) { forEachSIWCStorage(t, testRefreshCodexSIWC) }

func testRefreshCodexSIWC(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", -time.Minute, func(m map[string]any) {
		section := m["siwc"].(map[string]any)
		section["scope"], section["earliest_refresh_at"] = "kept", "2020-01-01T00:00:00Z"
	})
	var wg sync.WaitGroup
	for range 10 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			refreshed, err := f.manager.refreshCodexSIWC(context.Background(), "a.json", siwcRefreshNeeded)
			if err != nil || CodexSIWCToken(refreshed) != "siwc-a2" {
				t.Errorf("refresh: token = %q, err = %v", CodexSIWCToken(refreshed), err)
			}
		}()
	}
	wg.Wait()
	if got := f.executor.refreshes.Load(); got != 1 {
		t.Fatalf("%d token requests, want 1", got)
	}
	section := f.read("a.json")["siwc"].(map[string]any)
	if section["refresh_token"] != "siwc-r2" || section["scope"] != "kept" || section["earliest_refresh_at"] != nil {
		t.Errorf("section = %v", section)
	}
	if f.executor.outer.Load() != 0 || f.get("a.json").Metadata["access_token"] != "outer-a" {
		t.Error("the outer credential was touched")
	}
	// A refresh queued before the token was renewed finds nothing to do.
	if _, err := f.manager.refreshCodexSIWC(context.Background(), "a.json", siwcRefreshScheduled); err != nil || f.executor.refreshes.Load() != 1 {
		t.Errorf("a renewed token was refreshed again: err = %v", err)
	}
}

func TestRefreshCodexSIWCTwoManagersShareOneFile(t *testing.T) {
	for name, trigger := range map[string]siwcRefreshTrigger{"needed": siwcRefreshNeeded, "scheduled": siwcRefreshScheduled} {
		t.Run(name, func(t *testing.T) { testTwoManagersRefreshOnce(t, trigger) })
	}
}

func testTwoManagersRefreshOnce(t *testing.T, trigger siwcRefreshTrigger) {
	f := newSIWCFixture(t)
	f.add("a.json", "acct-1", -time.Minute, siwcTestOldRefresh)
	// The new token is inside the early refresh window from the start.
	f.executor.refresh = func(string) (*codex.CodexSIWCTokenData, error) {
		return siwcTestTokens("siwc-a2", "siwc-r2", 2*time.Minute), nil
	}
	second := NewManager(nil, nil, nil)
	second.SetConfig(&internalconfig.Config{AuthDir: f.dir})
	second.RegisterExecutor(f.executor)
	if _, err := second.Register(context.Background(), f.get("a.json")); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for _, manager := range []*Manager{f.manager, second} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if refreshed, err := manager.refreshCodexSIWC(context.Background(), "a.json", trigger); err != nil || CodexSIWCToken(refreshed) != "siwc-a2" {
				t.Errorf("token = %q, err = %v", CodexSIWCToken(refreshed), err)
			} else if next, ok := nextCodexSIWCCheckAt(time.Now(), refreshed); !ok || next.Before(time.Now().Add(siwcMinRefreshInterval/2)) {
				t.Errorf("next check = %v, %v", next, ok)
			}
		}()
	}
	wg.Wait()
	if got := f.executor.refreshes.Load(); got != 1 {
		t.Fatalf("%d token requests, want 1", got)
	}
}

func TestSIWCRenewalServerWindowWithoutUsableAccessToken(t *testing.T) {
	opens := time.Now().Add(time.Hour)
	for _, window := range []any{opens.Format(time.RFC3339), float64(opens.Unix())} {
		f := newSIWCFixture(t)
		f.add("a.json", "acct-1", -time.Minute, func(m map[string]any) { m["siwc"].(map[string]any)["earliest_refresh_at"] = window })
		for _, trigger := range []siwcRefreshTrigger{siwcRefreshScheduled, siwcRefreshNeeded} {
			_, err := f.manager.refreshCodexSIWC(context.Background(), "a.json", trigger)
			if _, ok := siwcPartitionError(err); !ok || f.executor.refreshes.Load() != 0 {
				t.Errorf("window %v: err = %v, requests = %d", window, err, f.executor.refreshes.Load())
			}
		}
		if next, ok := nextCodexSIWCCheckAt(time.Now(), f.get("a.json")); !ok || next.Unix() != opens.Unix() {
			t.Errorf("window %v: next check = %v, %v", window, next, ok)
		}
	}
}

func TestRefreshCodexSIWCFailures(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		state     CodexSIWCState
		scheduled bool
	}{
		{"terminal", &codex.SIWCTokenError{Status: 400, Code: "invalid_grant"}, CodexSIWCInvalid, false},
		{"temporary", &codex.SIWCTokenError{Status: 503}, CodexSIWCRefreshDue, true},
	} {
		f := newSIWCFixture(t)
		f.add("a.json", "acct-1", -time.Minute, nil)
		f.executor.refresh = func(string) (*codex.CodexSIWCTokenData, error) { return nil, tc.err }
		for range 3 {
			if _, err := f.manager.refreshCodexSIWC(context.Background(), "a.json", siwcRefreshNeeded); err == nil {
				t.Fatalf("%s: expected an error", tc.name)
			}
		}
		auth := f.get("a.json")
		if got := f.executor.refreshes.Load(); got != 1 {
			t.Errorf("%s: %d token requests, want 1", tc.name, got)
		}
		if CodexSIWCStateOf(auth, time.Now()) != tc.state || codexSIWCSelectable(auth, time.Now()) {
			t.Errorf("%s: state = %s", tc.name, CodexSIWCStateOf(auth, time.Now()))
		}
		next, ok := nextCodexSIWCCheckAt(time.Now(), auth)
		if ok != tc.scheduled || (ok && next.Before(time.Now().Add(refreshFailureBackoff-time.Minute))) {
			t.Errorf("%s: next check = %v, %v", tc.name, next, ok)
		}
		if auth.Unavailable || auth.LastError != nil || !auth.NextRefreshAfter.IsZero() || auth.AuthFailures != 0 {
			t.Errorf("%s: the outer state changed: %+v", tc.name, auth)
		}
		// A new binding clears the failure.
		if _, err := f.bind(auth, "acct-1", siwcTestTokens("a", "siwc-r1", time.Hour)); err != nil {
			t.Fatal(err)
		}
		if got := f.get("a.json"); CodexSIWCStateOf(got, time.Now()) != CodexSIWCValid || got.siwc != (codexSIWCMarkers{}) {
			t.Errorf("%s: after binding state = %s, markers = %+v", tc.name, CodexSIWCStateOf(got, time.Now()), got.siwc)
		}
	}
}

func TestSIWCSwitchedOffDuringRefreshKeepsRotatedToken(t *testing.T) {
	forEachSIWCStorage(t, testSIWCSwitchedOffDuringRefreshKeepsRotatedToken)
}

func testSIWCSwitchedOffDuringRefreshKeepsRotatedToken(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", -time.Minute, nil)
	f.executor.refresh = func(string) (*codex.CodexSIWCTokenData, error) {
		if _, err := f.manager.SetCodexSIWCEnabled(context.Background(), "a.json", false); err != nil {
			t.Errorf("switch off: %v", err)
		}
		return siwcTestTokens("siwc-a2", "siwc-r2", time.Hour), nil
	}
	if _, err := f.manager.refreshCodexSIWC(context.Background(), "a.json", siwcRefreshNeeded); err != nil {
		t.Fatal(err)
	}
	disk := f.read("a.json")
	if disk["use_siwc"] != false || disk["siwc"].(map[string]any)["refresh_token"] != "siwc-r2" || !sameSIWCKeys(disk, f.get("a.json").Metadata) {
		t.Fatalf("file = %v", disk)
	}
	if _, ok := nextCodexSIWCCheckAt(time.Now(), f.get("a.json")); ok {
		t.Error("a switched-off partition is still scheduled")
	}
	if auth, err := f.manager.SetCodexSIWCEnabled(context.Background(), "a.json", true); err != nil || CodexSIWCStateOf(auth, time.Now()) != CodexSIWCValid {
		t.Errorf("switch on: err = %v", err)
	}
}

func TestSetCodexSIWCEnabledNeedsUsablePartition(t *testing.T) {
	f := newSIWCFixture(t)
	f.add("none.json", "acct-1", 0, nil)
	f.add("dead.json", "acct-2", -time.Minute, func(m map[string]any) {
		m["use_siwc"] = false
		delete(m["siwc"].(map[string]any), "client_id")
	})
	for _, name := range []string{"none.json", "dead.json"} {
		if _, err := f.manager.SetCodexSIWCEnabled(context.Background(), name, true); !errors.Is(err, ErrCodexSIWCNotBound) {
			t.Errorf("%s: err = %v", name, err)
		}
	}
}

func TestStaleSnapshotsCannotRevertSIWC(t *testing.T) {
	forEachSIWCStorage(t, testStaleSnapshotsCannotRevertSIWC)
}

func testStaleSnapshotsCannotRevertSIWC(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", time.Hour, nil)
	stale := f.get("a.json")
	if _, err := f.bind(stale, "acct-1", siwcTestTokens("new-a", "new-r", time.Hour)); err != nil {
		t.Fatal(err)
	}
	stale.Metadata["note"] = "patched"
	updated, err := f.manager.Update(context.Background(), stale)
	if err != nil || CodexSIWCToken(updated) != "new-a" || updated.Metadata["note"] != "patched" {
		t.Fatalf("token = %q, note = %v, err = %v", CodexSIWCToken(updated), updated.Metadata["note"], err)
	}

	// The file is replaced by another account: snapshots of the old one are refused afterwards.
	old := f.get("a.json")
	f.write("a.json", map[string]any{"type": "codex", "access_token": "b", "refresh_token": "br", "account_id": "acct-2"})
	replacement := old.Clone()
	replacement.Metadata = f.read("a.json")
	if updated, err = f.manager.Update(context.Background(), replacement); err != nil || CodexSIWCBound(updated) {
		t.Fatalf("replacement: bound = %v, err = %v", CodexSIWCBound(updated), err)
	}
	if _, err = f.manager.Update(context.Background(), old.Clone()); err == nil {
		t.Error("a snapshot of the replaced account was installed")
	}
	if got := f.get("a.json"); codex.CredentialAccountID(got.Metadata) != "acct-2" || CodexSIWCBound(got) {
		t.Errorf("runtime = %v", got.Metadata)
	}
}

func TestOuterRefreshOfReplacedAccountIsRefused(t *testing.T) {
	forEachSIWCStorage(t, testOuterRefreshOfReplacedAccountIsRefused)
}

func testOuterRefreshOfReplacedAccountIsRefused(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", time.Hour, nil)
	base := f.get("a.json")
	refreshed := base.Clone()
	refreshed.Metadata["access_token"] = "outer-a2"
	f.write("a.json", map[string]any{"type": "codex", "access_token": "b", "refresh_token": "br", "account_id": "acct-2"})
	if _, err := f.manager.UpdateRefreshedAuth(context.Background(), base, refreshed); err == nil {
		t.Error("the refresh result of a replaced account was installed")
	}
	if got := f.get("a.json"); authAccessToken(got) != "outer-a" {
		t.Errorf("outer token = %q", authAccessToken(got))
	}
}

func TestSIWC401RefreshesPartitionOnly(t *testing.T) {
	forEachSIWCStorage(t, testSIWC401RefreshesPartitionOnly)
}

func testSIWC401RefreshesPartitionOnly(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", time.Hour, nil)
	unauthorized := &CodexSIWCPartitionError{Status: http.StatusUnauthorized, Err: errors.New("token_revoked")}

	refreshed, retry := f.manager.tryRefreshAfterUnauthorized(context.Background(), f.get("a.json"), unauthorized, false)
	if !retry || CodexSIWCToken(refreshed) != "siwc-a2" || f.executor.refreshes.Load() != 1 || f.executor.outer.Load() != 0 {
		t.Fatalf("retry = %v, token = %q, siwc = %d, outer = %d", retry, CodexSIWCToken(refreshed), f.executor.refreshes.Load(), f.executor.outer.Load())
	}
	if _, retry = f.manager.tryRefreshAfterUnauthorized(context.Background(), refreshed, unauthorized, true); retry {
		t.Error("a second 401 was retried")
	}
	f.manager.markExecutionResult(context.Background(), Result{AuthID: "a.json", Provider: "codex", Model: "gpt-6", Error: resultErrorFromError(unauthorized)}, refreshed)
	auth := f.get("a.json")
	if CodexSIWCStateOf(auth, time.Now()) != CodexSIWCRefreshDue {
		t.Errorf("state = %s", CodexSIWCStateOf(auth, time.Now()))
	}
	if auth.AuthFailures != 0 || auth.CredentialRevoked || auth.Unavailable || auth.LastError != nil || len(auth.ModelStates) != 0 || auth.Failed != 0 {
		t.Errorf("the outer state changed: %+v", auth)
	}
}

func TestExecuteRefreshesExpiredSIWCBeforeSending(t *testing.T) {
	forEachSIWCStorage(t, testExecuteRefreshesExpiredSIWCBeforeSending)
}

func testExecuteRefreshesExpiredSIWCBeforeSending(t *testing.T, f *siwcFixture) {
	f.add("a.json", "acct-1", -time.Minute, nil)
	registry.GetGlobalRegistry().RegisterClient("a.json", "codex", []*registry.ModelInfo{{ID: "gpt-6"}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("a.json") })
	var sent []string
	f.executor.execute = func(auth *Auth, opts cliproxyexecutor.Options) error {
		if UseCodexSIWCForRequest(context.Background(), auth, opts) {
			sent = append(sent, CodexSIWCToken(auth))
		} else {
			sent = append(sent, authAccessToken(auth))
		}
		return nil
	}
	run := func(userAgent string) error {
		_, err := f.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-6"}, cliproxyexecutor.Options{Headers: http.Header{"User-Agent": {userAgent}}})
		return err
	}
	// A native Codex client neither uses nor refreshes the partition.
	if err := run("codex_cli_rs/1"); err != nil || f.executor.refreshes.Load() != 0 {
		t.Fatalf("codex client: err = %v, refreshes = %d", err, f.executor.refreshes.Load())
	}
	if err := run("python"); err != nil || f.executor.refreshes.Load() != 1 {
		t.Fatalf("siwc client: err = %v, refreshes = %d", err, f.executor.refreshes.Load())
	}
	if want := []string{"outer-a", "siwc-a2"}; !reflect.DeepEqual(sent, want) {
		t.Fatalf("tokens = %v, want %v", sent, want)
	}
}

func TestSIWCRefreshLoop(t *testing.T) { forEachSIWCStorage(t, testSIWCRefreshLoop) }

func testSIWCRefreshLoop(t *testing.T, f *siwcFixture) {
	f.add("due.json", "acct-1", time.Minute, siwcTestOldRefresh)
	f.add("later.json", "acct-2", time.Hour, nil)
	f.add("plain.json", "acct-3", 0, nil)
	// The outer partition is in backoff; that must not delay SIWC.
	if _, err := f.manager.mutateCodexSIWC(context.Background(), "due.json", 0, func(a *Auth) { a.NextRefreshAfter = time.Now().Add(time.Hour) }); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}), make(chan struct{})
	f.executor.refresh = func(string) (*codex.CodexSIWCTokenData, error) {
		close(started)
		<-release
		// A lifetime shorter than the refresh lead must not cause continuous refreshes.
		return siwcTestTokens("siwc-a2", "siwc-r2", 2*time.Minute), nil
	}
	loop := newCodexSIWCRefreshLoop(f.manager, time.Second)
	loop.rebuild(time.Now())
	if len(loop.index) != 2 || loop.index["plain.json"] != nil {
		t.Fatalf("scheduled = %v", loop.index)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go loop.worker(ctx)
	loop.handleDue(ctx, time.Now())
	<-started
	// Rescheduling while the refresh runs does not queue it twice.
	loop.queueReschedule("due.json")
	<-loop.wakeCh
	loop.applyDirty(time.Now())
	loop.handleDue(ctx, time.Now())
	if len(loop.jobs) != 0 {
		t.Error("a running refresh was queued again")
	}
	close(release)
	select {
	case <-loop.wakeCh:
	case <-time.After(10 * time.Second):
		t.Fatal("the worker did not reschedule the credential")
	}
	auth := f.get("due.json")
	if CodexSIWCToken(auth) != "siwc-a2" || f.executor.refreshes.Load() != 1 || f.executor.outer.Load() != 0 {
		t.Errorf("token = %q, siwc = %d, outer = %d", CodexSIWCToken(auth), f.executor.refreshes.Load(), f.executor.outer.Load())
	}
	if next, ok := nextCodexSIWCCheckAt(time.Now(), auth); !ok || next.Before(time.Now().Add(siwcMinRefreshInterval/2)) {
		t.Errorf("next check = %v, %v", next, ok)
	}
	if auth.NextRefreshAfter.Before(time.Now()) {
		t.Error("the outer backoff was changed")
	}
}

func TestMergeExistingAuthMetadataSIWCAccount(t *testing.T) {
	existing := map[string]any{"account_id": "acct-1", "note": "n", "use_siwc": true, "siwc": map[string]any{"access_token": "s"}}
	for account, inherits := range map[string]bool{"acct-1": true, "acct-2": false, "": false} {
		// A CLI login knows the account only through its storage.
		target := &Auth{Provider: "codex", Metadata: map[string]any{"email": "e"}, Storage: &codex.CodexTokenStorage{AccountID: account}}
		MergeExistingAuthMetadata(target, existing)
		if codex.HasSIWC(target.Metadata) != inherits || target.Metadata["note"] != "n" {
			t.Errorf("account %q: metadata = %v", account, target.Metadata)
		}
		if account != "" && target.Metadata["account_id"] != account {
			t.Errorf("account %q became %v", account, target.Metadata["account_id"])
		}
	}
}

// An upload replaced the account in the file and in memory before the outer refresh of the old
// account finished.
func TestSIWCOuterRefreshAfterCompletedReplacement(t *testing.T) {
	for _, account := range []string{"acct-2", ""} {
		t.Run("account "+account, func(t *testing.T) { testOuterRefreshAfterReplacement(t, account) })
	}
}

func testOuterRefreshAfterReplacement(t *testing.T, account string) {
	forEachSIWCStorage(t, func(t *testing.T, f *siwcFixture) {
		f.add("a.json", "acct-1", time.Hour, nil)
		base := f.get("a.json")
		uploaded := map[string]any{"type": "codex", "access_token": "b", "refresh_token": "br"}
		if account != "" {
			uploaded["account_id"] = account
		}
		f.write("a.json", uploaded)
		replacement := base.Clone()
		replacement.Metadata = f.read("a.json")
		if _, err := f.manager.Update(context.Background(), replacement); err != nil {
			t.Fatal(err)
		}
		refreshed := base.Clone()
		refreshed.Metadata["access_token"] = "outer-a2"
		if _, err := f.manager.UpdateRefreshedAuth(context.Background(), base, refreshed); err == nil {
			t.Error("tokens of the old account were accepted")
		}
		if _, err := f.manager.Update(context.Background(), base.Clone()); err == nil {
			t.Error("a snapshot of the old account was accepted")
		}
		if got := f.get("a.json"); authAccessToken(got) != "b" || f.read("a.json")["access_token"] != "b" {
			t.Errorf("runtime token = %q, file = %v", authAccessToken(got), f.read("a.json"))
		}
	})
}

func TestSIWCSyncDoesNotPublishOlderFile(t *testing.T) {
	f := newSIWCFixture(t)
	auth := f.add("a.json", "acct-1", -time.Minute, nil)
	store := func(access string) map[string]any {
		disk := f.read("a.json")
		disk["siwc"] = siwcTestTokens(access, access+"-r", time.Hour).ToMap()
		f.write("a.json", disk)
		return f.read("a.json")
	}
	store("other-process")
	done := make(chan *Auth, 1)
	err := codex.WithAuthDirLock(f.dir, func(bool) error {
		go func() {
			refreshed, errRefresh := f.manager.refreshCodexSIWC(context.Background(), "a.json", siwcRefreshNeeded)
			if errRefresh != nil {
				t.Errorf("refresh: %v", errRefresh)
			}
			done <- refreshed
		}()
		select {
		case <-done:
			t.Error("the refresh read the file while a commit was in progress")
		case <-time.After(100 * time.Millisecond):
		}
		_, errPublish := f.manager.publishCodexSIWC(context.Background(), auth.ID, auth.RegistrationEpoch, store("new-binding"), nil)
		return errPublish
	})
	if err != nil {
		t.Fatal(err)
	}
	if t.Failed() {
		return
	}
	if refreshed := <-done; CodexSIWCToken(refreshed) != "new-binding" || CodexSIWCToken(f.get("a.json")) != "new-binding" || f.executor.refreshes.Load() != 0 {
		t.Errorf("returned %q, runtime %q, requests %d", CodexSIWCToken(refreshed), CodexSIWCToken(f.get("a.json")), f.executor.refreshes.Load())
	}
}

// siwcIntentStore records the replace intent of saves.
type siwcIntentStore struct{ intents []string }

func (s *siwcIntentStore) List(context.Context) ([]*Auth, error) { return nil, nil }
func (s *siwcIntentStore) Delete(context.Context, string) error  { return nil }
func (s *siwcIntentStore) Save(ctx context.Context, _ *Auth) (string, error) {
	if from, ok := AccountReplaceIntent(ctx); ok {
		s.intents = append(s.intents, from)
	}
	return "", nil
}

func TestSIWCOuterRefreshReturningAnotherAccount(t *testing.T) {
	for _, bound := range []bool{true, false} {
		f := newSIWCFixture(t)
		store := &siwcIntentStore{}
		f.manager.SetStore(store)
		ttl := time.Duration(0)
		if bound {
			ttl = time.Hour
		}
		f.add("a.json", "acct-1", ttl, nil)
		base := f.get("a.json")
		refreshed := base.Clone()
		refreshed.Metadata["access_token"], refreshed.Metadata["account_id"] = "outer-a2", "acct-2"
		updated, err := f.manager.UpdateRefreshedAuth(context.Background(), base, refreshed)
		if err != nil || authAccessToken(updated) != "outer-a2" || CodexSIWCBound(updated) {
			t.Errorf("bound %v: token = %q, err = %v", bound, authAccessToken(updated), err)
		}
		want := []string(nil)
		if bound {
			want = []string{"acct-1"}
		}
		if !reflect.DeepEqual(store.intents, want) {
			t.Errorf("bound %v: intents = %v, want %v", bound, store.intents, want)
		}
	}
}

func TestSIWCQueuedRefreshSkipsDisabledCredential(t *testing.T) {
	forEachSIWCStorage(t, func(t *testing.T, f *siwcFixture) {
		f.add("a.json", "acct-1", -time.Minute, siwcTestOldRefresh)
		loop := newCodexSIWCRefreshLoop(f.manager, time.Second)
		loop.rebuild(time.Now())
		loop.handleDue(context.Background(), time.Now())
		if len(loop.jobs) != 1 {
			t.Fatalf("%d queued refreshes, want 1", len(loop.jobs))
		}
		disabled := f.get("a.json")
		disabled.Disabled, disabled.Status = true, StatusDisabled
		if _, err := f.manager.Update(context.Background(), disabled); err != nil {
			t.Fatal(err)
		}
		f.manager.refreshScheduledSIWC(context.Background(), <-loop.jobs)
		if got := f.executor.refreshes.Load(); got != 0 {
			t.Errorf("%d token requests for a disabled credential", got)
		}
	})
}

// A request selected for SIWC never reaches the outer token, even when SIWC is switched off while
// its token is being refreshed.
func TestSIWCSwitchedOffDuringRequestDoesNotFallBack(t *testing.T) {
	for name, ttl := range map[string]time.Duration{"before the request": -time.Minute, "after a 401": time.Hour} {
		t.Run(name, func(t *testing.T) {
			forEachSIWCStorage(t, func(t *testing.T, f *siwcFixture) {
				f.add("a.json", "acct-1", ttl, nil)
				registry.GetGlobalRegistry().RegisterClient("a.json", "codex", []*registry.ModelInfo{{ID: "gpt-6"}})
				t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient("a.json") })
				f.executor.refresh = func(string) (*codex.CodexSIWCTokenData, error) {
					if _, err := f.manager.SetCodexSIWCEnabled(context.Background(), "a.json", false); err != nil {
						t.Errorf("switch off: %v", err)
					}
					return siwcTestTokens("siwc-a2", "siwc-r2", time.Hour), nil
				}
				outer := 0
				f.executor.execute = func(auth *Auth, opts cliproxyexecutor.Options) error {
					if !UseCodexSIWCForRequest(context.Background(), auth, opts) {
						outer++
						return nil
					}
					return &CodexSIWCPartitionError{Status: http.StatusUnauthorized, Err: errors.New("rejected")}
				}
				_, err := f.manager.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: "gpt-6"}, cliproxyexecutor.Options{})
				if err == nil || outer != 0 || f.executor.refreshes.Load() != 1 {
					t.Errorf("err = %v, outer requests = %d, refreshes = %d", err, outer, f.executor.refreshes.Load())
				}
				if section := f.read("a.json")["siwc"].(map[string]any); section["refresh_token"] != "siwc-r2" {
					t.Errorf("the rotated token was lost: %v", section)
				}
			})
		})
	}
}
