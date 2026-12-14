package webtext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// fakeUploads scripts the upload endpoints of the fake web upstream.
type fakeUploads struct {
	mu sync.Mutex
	// createStatus / processStatus return the status of a step for the
	// account token of the request (0 = success).
	createStatus  func(token string) int
	processStatus func(token string) int
	creates       []map[string]any // create bodies, with "token"
	puts          map[string][]byte
	next          int
}

func installUploads(h *harness) *fakeUploads {
	u := &fakeUploads{puts: map[string][]byte{}}
	h.web.extra = func(w http.ResponseWriter, r *http.Request) bool {
		token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		switch {
		case r.URL.Path == "/backend-api/files":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			body["token"] = token
			u.mu.Lock()
			u.creates = append(u.creates, body)
			u.next++
			id := fmt.Sprintf("file_%d", u.next)
			status := 0
			if u.createStatus != nil {
				status = u.createStatus(token)
			}
			u.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"detail":{"code":"throttled","reason":"upload_protection_limit_exceeded"}}`)
				return true
			}
			_, _ = fmt.Fprintf(w, `{"status":"success","file_id":%q,"upload_url":%q}`, id, h.web.server.URL+"/upload/"+id)
			return true
		case strings.HasPrefix(r.URL.Path, "/upload/"):
			data, _ := io.ReadAll(r.Body)
			u.mu.Lock()
			u.puts[strings.TrimPrefix(r.URL.Path, "/upload/")] = data
			u.mu.Unlock()
			w.WriteHeader(http.StatusCreated)
			return true
		case r.URL.Path == "/backend-api/files/process_upload_stream":
			_, _ = io.Copy(io.Discard, r.Body)
			status := 0
			u.mu.Lock()
			if u.processStatus != nil {
				status = u.processStatus(token)
			}
			u.mu.Unlock()
			if status != 0 {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, `{"detail":"limited"}`)
				return true
			}
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = io.WriteString(w, "data: {\"event\":\"file.processing.file_ready\"}\n\ndata: {\"event\":\"file.processing.completed\"}\n\n")
			return true
		}
		return false
	}
	return u
}

func (u *fakeUploads) createTokens() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	out := make([]string, 0, len(u.creates))
	for _, body := range u.creates {
		out = append(out, body["token"].(string))
	}
	return out
}

func zipHarness(t *testing.T, plan string) (*harness, *fakeUploads) {
	t.Helper()
	wt := webTextConfig(defaultCandidate())
	wt.MaxImages = 3
	h := newHarness(t, wt)
	h.auth.Attributes = map[string]string{"plan_type": plan}
	t.Cleanup(func() { uploadBlocks.Delete(cliproxyauth.CodexWebTextAccountKey(h.auth)) })
	return h, installUploads(h)
}

func TestExecuteZipRequestOnPaidAccount(t *testing.T) {
	h, uploads := zipHarness(t, "plus")
	resp, errExec := h.execute(t, sdktranslator.FromString(formatResponses), string(responsesBody(imageURLs(t, 5), "")))
	if errExec != nil {
		t.Fatal(errExec)
	}
	if !strings.Contains(string(resp.Payload), "Hello world") {
		t.Fatalf("payload = %s", resp.Payload)
	}
	if len(uploads.creates) != 1 {
		t.Fatalf("creates = %d", len(uploads.creates))
	}
	create := uploads.creates[0]
	if create["use_case"] != "my_files" || create["mime_type"] != "application/zip" || create["file_name"] != "images.zip" {
		t.Fatalf("create body = %+v", create)
	}
	names := archiveNames(t, &webimage.InputFile{Data: uploads.puts["file_1"]})
	if len(names) != 5 || names[4] != "Image #5.png" {
		t.Fatalf("uploaded archive = %v", names)
	}
	messages := h.web.lastBody()["messages"].([]any)
	last := messages[len(messages)-1].(map[string]any)
	content := last["content"].(map[string]any)
	attachments := last["metadata"].(map[string]any)["attachments"].([]any)
	if content["content_type"] != "text" || len(attachments) != 1 || attachments[0].(map[string]any)["id"] != "file_1" || attachments[0].(map[string]any)["mime_type"] != "application/zip" {
		t.Fatalf("last message = %+v", last)
	}
	system := messages[0].(map[string]any)["content"].(map[string]any)["parts"].([]any)[0].(string)
	if !strings.Contains(system, `"Image #1" to "Image #5"`) {
		t.Fatalf("system text = %q", system)
	}
}

func TestZipRequestSkipsAccountsThatCannotOpenIt(t *testing.T) {
	for _, plan := range []string{"free", "", "FREE "} {
		h, uploads := zipHarness(t, plan)
		_, errExec := h.execute(t, sdktranslator.FromString(formatResponses), string(responsesBody(imageURLs(t, 5), "")))
		var busy *AccountBusyError
		if !errors.As(errExec, &busy) {
			t.Fatalf("plan %q: err = %v", plan, errExec)
		}
		if len(uploads.creates) != 0 || h.web.calls() != 0 {
			t.Fatalf("plan %q: nothing may be sent upstream", plan)
		}
		if uploadBlocked(cliproxyauth.CodexWebTextAccountKey(h.auth), nowFunc()) {
			t.Fatalf("plan %q: the account must not be marked", plan)
		}
	}
}

func TestZipUploadLimitBlocksTheAccountForImagesOnly(t *testing.T) {
	for _, step := range []string{"create", "process"} {
		h, uploads := zipHarness(t, "plus")
		limited := func(string) int { return http.StatusTooManyRequests }
		if step == "create" {
			uploads.createStatus = limited
		} else {
			uploads.processStatus = limited
		}
		_, errExec := h.execute(t, sdktranslator.FromString(formatResponses), string(responsesBody(imageURLs(t, 5), "")))
		var busy *AccountBusyError
		if !errors.As(errExec, &busy) {
			t.Fatalf("%s: err = %v", step, errExec)
		}
		key := cliproxyauth.CodexWebTextAccountKey(h.auth)
		if !uploadBlocked(key, nowFunc()) || h.web.calls() != 0 {
			t.Fatalf("%s: the account must be blocked for uploads and nothing sent", step)
		}
		// Inline images share the block; text is still served.
		uploads.createStatus, uploads.processStatus = nil, nil
		_, errInline := h.execute(t, sdktranslator.FromString(formatResponses), string(responsesBody(imageURLs(t, 2), "")))
		if !errors.As(errInline, &busy) || h.web.calls() != 0 {
			t.Fatalf("%s: inline images must skip the blocked account: %v", step, errInline)
		}
		if _, errText := h.execute(t, sdktranslator.FromString(formatResponses), `{"input":"hello"}`); errText != nil || h.web.calls() != 1 {
			t.Fatalf("%s: text must still be served: %v", step, errText)
		}
		uploadBlocks.Delete(key)
	}
}

// A 429 of the process step of an inline image is not an upload limit: the
// behaviour of inline images is unchanged.
func TestInlineImageProcessLimitDoesNotBlockTheAccount(t *testing.T) {
	h, uploads := zipHarness(t, "free")
	uploads.processStatus = func(string) int { return http.StatusTooManyRequests }
	_, errExec := h.execute(t, sdktranslator.FromString(formatResponses), string(responsesBody(imageURLs(t, 2), "")))
	var busy *AccountBusyError
	if errExec == nil || errors.As(errExec, &busy) {
		t.Fatalf("err = %v", errExec)
	}
	if uploadBlocked(cliproxyauth.CodexWebTextAccountKey(h.auth), nowFunc()) {
		t.Fatal("the account must not be blocked")
	}
}

// zipPoolExecutor makes the web text executor a provider executor.
type zipPoolExecutor struct{ *Executor }

func (zipPoolExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (zipPoolExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, errors.New("not used")
}

// zipPool is a Manager with one free and two paid accounts on the real web
// text executor and the fake upstream.
type zipPool struct {
	h       *harness
	uploads *fakeUploads
	m       *cliproxyauth.Manager
	keys    map[string]string // token -> account key
	auths   map[string]*cliproxyauth.Auth
}

func newZipPool(t *testing.T) *zipPool {
	t.Helper()
	wt := webTextConfig(defaultCandidate())
	wt.MaxImages = 3
	h := newHarness(t, wt)
	uploads := installUploads(h)
	cliproxyauth.SetCodexWebTextModels([]string{testAlias})
	cliproxyauth.ClearWebTextCapsForTest()
	t.Cleanup(func() {
		cliproxyauth.SetCodexWebTextModels(nil)
		cliproxyauth.ClearWebTextCapsForTest()
	})
	m := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	m.SetRetryConfig(0, 0, 8)
	m.RegisterExecutor(zipPoolExecutor{h.exec})
	pool := &zipPool{h: h, uploads: uploads, m: m, keys: map[string]string{}, auths: map[string]*cliproxyauth.Auth{}}
	base := uuid.NewString()
	reg := registry.GetGlobalRegistry()
	for _, account := range []struct{ name, plan string }{{"1-free", "free"}, {"2-plus-a", "plus"}, {"3-plus-b", "plus"}} {
		id := base + "-" + account.name
		token := "token-" + account.name
		a := &cliproxyauth.Auth{ID: id, Provider: "codex", Status: cliproxyauth.StatusActive,
			Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth, "plan_type": account.plan},
			Metadata:   map[string]any{"type": "codex", "access_token": token, "account_id": base + "-acct-" + account.name}}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: testAlias}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, errRegister := m.Register(context.Background(), a); errRegister != nil {
			t.Fatalf("register: %v", errRegister)
		}
		m.RefreshSchedulerEntry(id)
		key := cliproxyauth.CodexWebTextAccountKey(a)
		pool.keys[token] = key
		pool.auths[token] = a
		t.Cleanup(func() { uploadBlocks.Delete(key) })
	}
	return pool
}

// run sends one Responses request through the Manager and returns the tokens
// of the accounts that received the conversation.
func (p *zipPool) run(t *testing.T, stream bool, body string) error {
	t.Helper()
	req, opts := p.h.request(sdktranslator.FromString(formatResponses), body, stream)
	if !stream {
		_, errExec := p.m.Execute(context.Background(), []string{"codex"}, req, opts)
		return errExec
	}
	result, errStream := p.m.ExecuteStream(context.Background(), []string{"codex"}, req, opts)
	if errStream != nil {
		return errStream
	}
	return drainStream(result)
}

func TestManagerSendsZipRequestsToPaidAccountsOnly(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			p := newZipPool(t)
			zipBody := string(responsesBody(imageURLs(t, 5), ""))
			// Plus A is at its upload limit: plus B serves the request.
			p.uploads.createStatus = func(token string) int {
				if token == "token-2-plus-a" {
					return http.StatusTooManyRequests
				}
				return 0
			}
			if errRun := p.run(t, stream, zipBody); errRun != nil {
				t.Fatal(errRun)
			}
			if got := strings.Join(p.uploads.createTokens(), ","); got != "token-2-plus-a,token-3-plus-b" {
				t.Fatalf("uploads went to %s", got)
			}
			if !uploadBlocked(p.keys["token-2-plus-a"], nowFunc()) || uploadBlocked(p.keys["token-3-plus-b"], nowFunc()) {
				t.Fatal("only plus A must be blocked for uploads")
			}
			// A second zip request skips the blocked account before
			// building: one archive, for plus B.
			built := zipArchivesBuilt.Load()
			if errAgain := p.run(t, stream, zipBody); errAgain != nil {
				t.Fatal(errAgain)
			}
			if got := zipArchivesBuilt.Load() - built; got != 1 {
				t.Fatalf("the archive was built %d times, want 1", got)
			}
			// A later inline image request skips plus A; text is served by
			// any account and the free account never receives a zip.
			before := len(p.uploads.creates)
			if errInline := p.run(t, stream, string(responsesBody(imageURLs(t, 2), ""))); errInline != nil {
				t.Fatal(errInline)
			}
			for _, token := range p.uploads.createTokens()[before:] {
				if token == "token-2-plus-a" {
					t.Fatal("the blocked account received an upload")
				}
			}
			if errText := p.run(t, stream, `{"input":"hello"}`); errText != nil {
				t.Fatal(errText)
			}
			for _, body := range p.uploads.creates {
				if body["token"] == "token-1-free" && body["use_case"] == "my_files" {
					t.Fatal("the free account received a zip")
				}
			}
			// Every paid account limited: the public error is rate_limited.
			p.uploads.createStatus = func(token string) int {
				if token == "token-1-free" {
					return 0
				}
				return http.StatusTooManyRequests
			}
			uploadBlocks.Delete(p.keys["token-2-plus-a"])
			errLimited := p.run(t, stream, zipBody)
			if errLimited == nil || !strings.Contains(errLimited.Error(), `"rate_limited"`) {
				t.Fatalf("err = %v", errLimited)
			}
		})
	}
}

// Without a paid account a zip request finds no account; other requests are
// not affected.
func TestManagerZipRequestWithoutPaidAccount(t *testing.T) {
	p := newZipPool(t)
	for token, key := range p.keys {
		if token != "token-1-free" {
			blockUploads(key, nowFunc())
		}
	}
	// Blocked paid accounts: rate limited, and no account builds the archive.
	built := zipArchivesBuilt.Load()
	for _, stream := range []bool{false, true} {
		errBlocked := p.run(t, stream, string(responsesBody(imageURLs(t, 5), "")))
		if errBlocked == nil || !strings.Contains(errBlocked.Error(), `"rate_limited"`) || len(p.uploads.creates) != 0 {
			t.Fatalf("stream=%t: err = %v creates = %d", stream, errBlocked, len(p.uploads.creates))
		}
	}
	if got := zipArchivesBuilt.Load() - built; got != 0 {
		t.Fatalf("the archive was built %d time(s) for accounts that cannot take it", got)
	}
	// Above the zip limit the request is not restricted to paid accounts
	// and is rejected as before.
	p.h.cfg.WebText.ZipMaxImages = intPtr(4)
	SetEffectiveAliases(p.h.cfg.WebText, []string{testAlias})
	errOver := p.run(t, false, string(responsesBody(imageURLs(t, 5), "")))
	if errOver == nil || !strings.Contains(errOver.Error(), `"unsupported_input"`) {
		t.Fatalf("err = %v", errOver)
	}
}

// Paid accounts whose concurrency slots are full are skipped before the
// archive is built.
func TestManagerZipRequestWithBusyPaidAccounts(t *testing.T) {
	p := newZipPool(t)
	for token, auth := range p.auths {
		if token == "token-1-free" {
			continue
		}
		for i := 0; i < p.h.exec.maxConcurrency(); i++ {
			release := acquireAccountSlot(auth, p.h.exec.maxConcurrency())
			if release == nil {
				t.Fatal("slot expected")
			}
			t.Cleanup(release)
		}
	}
	built := zipArchivesBuilt.Load()
	for _, stream := range []bool{false, true} {
		errBusy := p.run(t, stream, string(responsesBody(imageURLs(t, 5), "")))
		if errBusy == nil || !strings.Contains(errBusy.Error(), `"rate_limited"`) || len(p.uploads.creates) != 0 {
			t.Fatalf("stream=%t: err = %v creates = %d", stream, errBusy, len(p.uploads.creates))
		}
	}
	if got := zipArchivesBuilt.Load() - built; got != 0 {
		t.Fatalf("the archive was built %d time(s) for busy accounts", got)
	}
	// A request that is not a zip request still reports its own error first.
	errInvalid := p.run(t, false, `{"input":[{"type":"message","role":"user","content":[{"type":"input_file","file_data":"AAAA"}]}]}`)
	if errInvalid == nil || !strings.Contains(errInvalid.Error(), `"unsupported_input"`) {
		t.Fatalf("err = %v", errInvalid)
	}
}
