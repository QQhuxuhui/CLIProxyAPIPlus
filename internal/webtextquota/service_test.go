package webtextquota

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
)

type testClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *testClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

// fakeManager keeps the real cap table rules of *coreauth.Manager and fakes
// the credential listing.
type fakeManager struct {
	*coreauth.Manager
	mu    sync.Mutex
	creds []coreauth.CodexWebTextCredential
	line  bool
}

func newFakeManager(creds ...coreauth.CodexWebTextCredential) *fakeManager {
	return &fakeManager{Manager: coreauth.NewManager(nil, nil, nil), creds: creds, line: true}
}

func (f *fakeManager) CodexWebTextCredentials() []coreauth.CodexWebTextCredential {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]coreauth.CodexWebTextCredential(nil), f.creds...)
}

func (f *fakeManager) WebTextLineActive() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.line
}

func (f *fakeManager) set(creds ...coreauth.CodexWebTextCredential) {
	f.mu.Lock()
	f.creds = creds
	f.mu.Unlock()
}

func (f *fakeManager) setFingerprint(id, fp string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.creds {
		if f.creds[i].ID == id {
			f.creds[i].Fingerprint = fp
		}
	}
}

func cred(id, key string) coreauth.CodexWebTextCredential {
	return coreauth.CodexWebTextCredential{ID: id, Name: id + ".json", AccountKey: key, Fingerprint: "fp-" + id, WebTextAliases: 2, Usable: true}
}

func authFor(id, key string) *coreauth.Auth {
	return &coreauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"account_id": key}}
}

type probeReply struct {
	result ProbeResult
	err    error
}

type probeCall struct {
	id    string
	reply chan probeReply
}

type fakeProbe struct {
	mu    sync.Mutex
	calls []string
	fn    func(id string) (ProbeResult, error)
	gate  chan probeCall
}

func (p *fakeProbe) probe(ctx context.Context, id string) (ProbeResult, error) {
	p.mu.Lock()
	p.calls = append(p.calls, id)
	fn, gate := p.fn, p.gate
	p.mu.Unlock()
	if gate != nil {
		call := probeCall{id: id, reply: make(chan probeReply, 1)}
		select {
		case gate <- call:
		case <-ctx.Done():
			return ProbeResult{}, ctx.Err()
		}
		select {
		case r := <-call.reply:
			return r.result, r.err
		case <-ctx.Done():
			return ProbeResult{}, ctx.Err()
		}
	}
	if fn != nil {
		return fn(id)
	}
	return ProbeResult{}, errors.New("probe not configured")
}

func (p *fakeProbe) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *fakeProbe) reset() {
	p.mu.Lock()
	p.calls = nil
	p.mu.Unlock()
}

// initReply parses body with the real parser, like webtext.FetchInit.
func initReply(key, fp, body string) probeReply {
	info, err := webimage.ParseConversationInit([]byte(body))
	return probeReply{result: ProbeResult{Info: info, AccountKey: key, Fingerprint: fp}, err: err}
}

func blockedBody(resets time.Time) string {
	return fmt.Sprintf(`{"blocked_features":[{"name":"send","resets_after":%q}]}`, resets.UTC().Format(time.RFC3339))
}

type testEnv struct {
	t     *testing.T
	dir   string
	clk   *testClock
	mgr   *fakeManager
	probe *fakeProbe
	capV  atomic.Int64
	s     *Service
}

func newEnv(t *testing.T, mgr *fakeManager) *testEnv {
	t.Helper()
	coreauth.ClearWebTextCapsForTest()
	e := &testEnv{t: t, dir: t.TempDir(), clk: &testClock{t: time.Now().UTC().Truncate(time.Minute)}, mgr: mgr, probe: &fakeProbe{}}
	e.capV.Store(75)
	e.s = e.open()
	t.Cleanup(func() {
		_ = e.s.Shutdown(context.Background())
		webtext.SetQuotaHook(nil)
		coreauth.SetWebTextCapObserver(nil)
		coreauth.ClearWebTextCapsForTest()
	})
	return e
}

func (e *testEnv) open() *Service {
	s := New(e.dir, func() Manager { return e.mgr }, e.probe.probe, func() int { return int(e.capV.Load()) })
	s.now = e.clk.Now
	s.activate()
	return s
}

// reopen simulates a restart: shut down, wipe the in-memory cap table, load again.
func (e *testEnv) reopen() {
	e.t.Helper()
	if err := e.s.Shutdown(context.Background()); err != nil {
		e.t.Fatalf("shutdown: %v", err)
	}
	coreauth.ClearWebTextCapsForTest()
	e.probe.reset()
	e.s = e.open()
}

func (e *testEnv) send(auth *coreauth.Auth, n int) {
	e.t.Helper()
	for i := range n {
		ticket, err := e.s.Reserve(auth, e.clk.Now())
		if err != nil {
			e.t.Fatalf("reserve %d: %v", i, err)
		}
		ticket.Commit(e.clk.Now())
	}
}

func (e *testEnv) account(key string) Account {
	e.s.mu.Lock()
	defer e.s.mu.Unlock()
	if a := e.s.accounts[key]; a != nil {
		return *a
	}
	return Account{}
}

func capOf(key string) coreauth.WebTextCap {
	c, _ := coreauth.WebTextCapFor(key)
	return c
}

func rowFor(t *testing.T, s *Service, key string) Row {
	t.Helper()
	rows, _ := s.Rows("all", 1, 200)
	for _, row := range rows {
		if row.KeyHash == KeyHash(key) {
			return row
		}
	}
	t.Fatalf("no row for %s", key)
	return Row{}
}

func TestSettingsValidate(t *testing.T) {
	if err := DefaultSettings().Validate(); err != nil {
		t.Fatalf("defaults invalid: %v", err)
	}
	if d := DefaultSettings(); d.ScanEnabled || d.ScanConcurrency != 3 || d.ScanIntervalMinutes != 30 {
		t.Fatalf("defaults = %+v", d)
	}
	for _, bad := range []Settings{{ScanConcurrency: 0, ScanIntervalMinutes: 30}, {ScanConcurrency: 21, ScanIntervalMinutes: 30}, {ScanConcurrency: 3, ScanIntervalMinutes: 4}, {ScanConcurrency: 3, ScanIntervalMinutes: 1441}} {
		if bad.Validate() == nil {
			t.Fatalf("%+v accepted", bad)
		}
	}
}

func TestWindowCountingAndLocalCap(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.capV.Store(3)
	t0 := e.clk.Now()
	auth := authFor("a1", "acct")
	e.send(auth, 2)
	e.clk.Advance(10 * time.Minute)
	e.send(auth, 1)
	if got := e.account("acct"); got.Count != 3 || !got.WindowStart.Equal(t0) {
		t.Fatalf("account = %+v", got)
	}
	c := capOf("acct")
	if c.Source != coreauth.WebTextCapSourceLocal || !c.Until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("cap = %+v", c)
	}
	if _, err := e.s.Reserve(auth, e.clk.Now()); !errors.Is(err, webtext.ErrReservationFull) {
		t.Fatalf("reserve over cap err = %v", err)
	}
	if got := e.s.EstimateRecover("acct", e.clk.Now()); !got.Equal(t0.Add(time.Hour)) {
		t.Fatalf("estimate = %v", got)
	}
	// The fixed window ends an hour after its first message and restores all.
	e.clk.Advance(50 * time.Minute)
	e.send(auth, 3)
	if got := e.account("acct"); got.Count != 3 || !got.WindowStart.Equal(t0.Add(time.Hour)) {
		t.Fatalf("new window = %+v", got)
	}
	if got := e.s.EstimateRecover("unknown", e.clk.Now()); !got.Equal(e.clk.Now().Add(time.Hour)) {
		t.Fatalf("unknown estimate = %v", got)
	}
}

func TestReservationConcurrencySharedAccount(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct"), cred("a2", "acct")))
	e.capV.Store(5)
	auths := []*coreauth.Auth{authFor("a1", "acct"), authFor("a2", "acct")}
	var (
		wg      sync.WaitGroup
		start   = make(chan struct{})
		mu      sync.Mutex
		tickets []webtext.Ticket
		full    int
	)
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			ticket, err := e.s.Reserve(auths[i%2], e.clk.Now())
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				full++
				return
			}
			tickets = append(tickets, ticket)
		}()
	}
	close(start)
	wg.Wait()
	if len(tickets) != 5 || full != 15 {
		t.Fatalf("granted %d, refused %d", len(tickets), full)
	}
	tickets[0].Release()
	tickets[0].Release()
	extra, err := e.s.Reserve(auths[0], e.clk.Now())
	if err != nil {
		t.Fatalf("reserve after release: %v", err)
	}
	for _, ticket := range append(tickets[1:], extra) {
		ticket.Commit(e.clk.Now())
		ticket.Commit(e.clk.Now())
	}
	if got := e.account("acct"); got.Count != 5 || got.Reserved != 0 {
		t.Fatalf("account = %+v", got)
	}
}

func TestCapZeroCountsSentOnly(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	e.send(auth, 10)
	e.capV.Store(0)
	e.s.ConfigChanged()
	e.send(auth, 100)
	if got := e.account("acct"); got.Count != 10 {
		t.Fatalf("count with cap 0 = %d", got.Count)
	}
	if _, ok := coreauth.WebTextCapFor("acct"); ok {
		t.Fatal("cap 0 must not create a cap")
	}
	summary := e.s.Summary()
	if summary.MessagesLeft != nil || summary.Cap != 0 {
		t.Fatalf("messages_left = %v cap %d", summary.MessagesLeft, summary.Cap)
	}
	if summary.SentLastHour != 110 {
		t.Fatalf("sent last hour = %d", summary.SentLastHour)
	}
}

func TestLoweredCapAppliesLocalCap(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	t0 := e.clk.Now()
	e.send(authFor("a1", "acct"), 60)
	if _, ok := coreauth.WebTextCapFor("acct"); ok {
		t.Fatal("cap before lowering")
	}
	e.clk.Advance(5 * time.Minute)
	e.capV.Store(50)
	e.s.ConfigChanged()
	c := capOf("acct")
	if c.Source != coreauth.WebTextCapSourceLocal || !c.Until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("cap after 75->50 = %+v", c)
	}
	// 50 -> 0 keeps the existing cap until its own end.
	e.capV.Store(0)
	e.s.ConfigChanged()
	e.s.tick()
	if got := capOf("acct"); !got.Until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("cap after 50->0 = %+v", got)
	}
}

func TestReserveAppliesCapWhenCountReachedLimit(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	t0 := e.clk.Now()
	e.send(authFor("a1", "acct"), 40)
	e.capV.Store(40)
	coreauth.ClearWebTextCapsForTest()
	if _, err := e.s.Reserve(authFor("a1", "acct"), e.clk.Now()); !errors.Is(err, webtext.ErrReservationFull) {
		t.Fatalf("err = %v", err)
	}
	if c := capOf("acct"); !c.Until.Equal(t0.Add(time.Hour)) || c.Source != coreauth.WebTextCapSourceLocal {
		t.Fatalf("cap = %+v", c)
	}
}

func TestTwoHourlyCapsCountTwiceOneDeadline(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	now := e.clk.Now()
	first := e.s.OnHourlyCap("acct", now)
	second := e.s.OnHourlyCap("acct", now)
	e.s.wg.Wait()
	if !first.Equal(now.Add(time.Hour)) || !second.Equal(first) {
		t.Fatalf("untils = %v %v", first, second)
	}
	if got := e.account("acct"); got.Count429 != 2 || !got.Last429At.Equal(now) {
		t.Fatalf("account = %+v", got)
	}
	if caps := e.mgr.CodexWebTextCaps(); len(caps) != 1 || !caps["acct"].Until.Equal(first) || caps["acct"].Source != coreauth.WebTextCapSource429 {
		t.Fatalf("caps = %+v", caps)
	}
	if e.probe.count() < 1 {
		t.Fatal("no init correction")
	}
	if summary := e.s.Summary(); summary.Capped429LastHour != 2 || summary.Capped != 1 {
		t.Fatalf("summary 429 = %d capped = %d", summary.Capped429LastHour, summary.Capped)
	}
}

func TestCorrectionFollowUpForLatestVersion(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.gate = make(chan probeCall)
	t0 := e.clk.Now()
	e.s.OnHourlyCap("acct", t0)
	v1 := coreauth.WebTextCapVersion("acct")
	call1 := <-e.probe.gate
	e.clk.Advance(time.Minute)
	e.s.OnHourlyCap("acct", e.clk.Now())
	if v2 := coreauth.WebTextCapVersion("acct"); v2 == v1 {
		t.Fatal("second 429 did not change the version")
	}
	call1.reply <- initReply("acct", "fp-a1", blockedBody(t0.Add(30*time.Minute)))
	call2 := <-e.probe.gate
	if c := capOf("acct"); c.Source != coreauth.WebTextCapSource429 || !c.Until.Equal(t0.Add(61*time.Minute)) {
		t.Fatalf("stale init applied: %+v", c)
	}
	resets := t0.Add(40 * time.Minute)
	call2.reply <- initReply("acct", "fp-a1", blockedBody(resets))
	e.s.wg.Wait()
	if c := capOf("acct"); c.Source != coreauth.WebTextCapSourceInit || !c.Until.Equal(resets) {
		t.Fatalf("follow-up init not applied: %+v", c)
	}
	got := e.account("acct")
	if got.Count429 != 2 || !got.WindowStart.Equal(resets.Add(-time.Hour)) || got.Count != 75 {
		t.Fatalf("account = %+v", got)
	}
	if e.probe.count() != 2 {
		t.Fatalf("probe calls = %d", e.probe.count())
	}
}

func TestInitResults(t *testing.T) {
	cases := []struct {
		name      string
		body      string
		wantClear bool
	}{
		{name: "empty array clears", body: `{"blocked_features":[]}`, wantClear: true},
		{name: "missing keeps", body: `{}`},
		{name: "null keeps", body: `{"blocked_features":null}`},
		{name: "wrong type keeps", body: `{"blocked_features":"send"}`},
		{name: "send without resets keeps", body: `{"blocked_features":[{"name":"send"}]}`},
		{name: "invalid json keeps", body: `{`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t, newFakeManager(cred("a1", "acct")))
			e.probe.fn = func(string) (ProbeResult, error) {
				r := initReply("acct", "fp-a1", tc.body)
				return r.result, r.err
			}
			auth := authFor("a1", "acct")
			e.send(auth, 5)
			// The clear drops commits older than the init response only.
			e.clk.Advance(time.Second)
			e.s.OnHourlyCap("acct", e.clk.Now())
			e.s.wg.Wait()
			c := capOf("acct")
			got := e.account("acct")
			if tc.wantClear {
				if !c.Until.IsZero() || !got.WindowStart.IsZero() || got.Count != 0 {
					t.Fatalf("not cleared: cap %+v account %+v", c, got)
				}
				return
			}
			if c.Until.IsZero() || c.Source != coreauth.WebTextCapSource429 || got.Count != 5 {
				t.Fatalf("state changed: cap %+v account %+v", c, got)
			}
		})
	}
}

func TestScanResultOlderThanInitClearIsDropped(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.gate = make(chan probeCall)
	queued, err := e.s.Scan(context.Background())
	if err != nil || queued != 1 {
		t.Fatalf("scan = %d, %v", queued, err)
	}
	scanCall := <-e.probe.gate
	// A 429 arrives while the scan is in flight; its init correction
	// reports the account as not blocked and clears the cap.
	e.mgr.ApplyCodexWebTextCap(context.Background(), "acct", coreauth.WebTextCapUpdate{Until: e.clk.Now().Add(time.Hour), Source: coreauth.WebTextCapSource429})
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.s.correctOnce("acct", coreauth.WebTextCapVersion("acct"))
	}()
	initCall := <-e.probe.gate
	initCall.reply <- initReply("acct", "fp-a1", `{"blocked_features":[]}`)
	<-done
	if c := capOf("acct"); !c.Until.IsZero() {
		t.Fatalf("init did not clear: %+v", c)
	}
	scanCall.reply <- initReply("acct", "fp-a1", blockedBody(e.clk.Now().Add(20*time.Minute)))
	e.s.wg.Wait()
	if c := capOf("acct"); !c.Until.IsZero() {
		t.Fatalf("stale scan re-capped: %+v", c)
	}
}

func TestScanStaleToken401DoesNotMarkNewToken(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.gate = make(chan probeCall)
	if _, err := e.s.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	call := <-e.probe.gate
	e.mgr.setFingerprint("a1", "fp-new")
	call.reply <- probeReply{result: ProbeResult{AccountKey: "acct", Fingerprint: "fp-a1", Status: http.StatusUnauthorized}, err: errors.New("401")}
	e.s.wg.Wait()
	if row := rowFor(t, e.s, "acct"); row.Status != StatusAvailable {
		t.Fatalf("stale 401 marked the new token: %s", row.Status)
	}
	if summary := e.s.Summary(); summary.Scan.Failed != 1 || summary.Scan.Running {
		t.Fatalf("scan status = %+v", summary.Scan)
	}

	// A 401 for the current material marks it; a token change clears it.
	if _, err := e.s.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	call = <-e.probe.gate
	call.reply <- probeReply{result: ProbeResult{AccountKey: "acct", Fingerprint: "fp-new", Status: http.StatusUnauthorized}, err: errors.New("401")}
	e.s.wg.Wait()
	if row := rowFor(t, e.s, "acct"); row.Status != StatusInvalid {
		t.Fatalf("current 401 status = %s", row.Status)
	}
	e.mgr.setFingerprint("a1", "fp-newer")
	if row := rowFor(t, e.s, "acct"); row.Status != StatusAvailable {
		t.Fatalf("after token change status = %s", row.Status)
	}
}

func TestScanSelectionAndInterval(t *testing.T) {
	disabled := cred("c1", "acctC")
	disabled.Disabled = true
	expired := cred("x1", "acctX")
	expired.TokenExpired = true
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("a2", "acctA"), cred("b1", "acctB"), disabled, expired, cred("d1", "acctD")))
	resets := e.clk.Now().Add(3 * time.Hour)
	e.probe.fn = func(id string) (ProbeResult, error) {
		key := map[string]string{"a1": "acctA", "a2": "acctA", "b1": "acctB"}[id]
		body := fmt.Sprintf(`{"blocked_features":[],"limits_progress":[{"feature_name":"image_gen","remaining":7,"reset_after":%q}]}`, resets.Format(time.RFC3339))
		r := initReply(key, "fp-"+id, body)
		return r.result, r.err
	}
	e.mgr.ApplyCodexWebTextCap(context.Background(), "acctD", coreauth.WebTextCapUpdate{Until: e.clk.Now().Add(time.Hour), Source: coreauth.WebTextCapSource429})
	if err := e.s.UpdateSettings(Settings{ScanEnabled: true, ScanConcurrency: 2, ScanIntervalMinutes: 30}); err != nil {
		t.Fatal(err)
	}
	e.s.tick()
	e.s.wg.Wait()
	first := append([]string(nil), e.probe.calls...)
	if len(first) != 2 || !containsAll(first, "b1") || (containsAll(first, "a1") == containsAll(first, "a2")) {
		t.Fatalf("first scan = %v", first)
	}
	row := rowFor(t, e.s, "acctA")
	if row.ImageGenRemaining == nil || *row.ImageGenRemaining != 7 || row.LastScanAt == nil {
		t.Fatalf("row A = %+v", row)
	}
	// Consecutive ticks do not rescan.
	e.clk.Advance(time.Minute)
	e.s.tick()
	e.s.wg.Wait()
	if e.probe.count() != 2 {
		t.Fatalf("rescanned: %v", e.probe.calls)
	}
	// After the interval each account is probed again, the other credential first.
	e.clk.Advance(30 * time.Minute)
	e.s.tick()
	e.s.wg.Wait()
	second := e.probe.calls[2:]
	other := "a2"
	if containsAll(first, "a2") {
		other = "a1"
	}
	if len(second) != 2 || !containsAll(second, other, "b1") {
		t.Fatalf("second scan = %v", second)
	}
	// Manual scans ignore the interval and are refused while one runs.
	e.probe.fn = nil
	e.probe.gate = make(chan probeCall)
	queued, err := e.s.Scan(context.Background())
	if err != nil || queued != 2 {
		t.Fatalf("manual scan = %d, %v", queued, err)
	}
	if _, errBusy := e.s.Scan(context.Background()); !errors.Is(errBusy, ErrScanBusy) {
		t.Fatalf("busy err = %v", errBusy)
	}
	for range 2 {
		call := <-e.probe.gate
		call.reply <- probeReply{err: errors.New("down")}
	}
	e.s.wg.Wait()
}

func containsAll(list []string, want ...string) bool {
	for _, w := range want {
		found := false
		for _, item := range list {
			found = found || item == w
		}
		if !found {
			return false
		}
	}
	return true
}

func TestScanDeniedRecheckAfterSixHours(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("e1", "acctE")))
	e.probe.fn = func(string) (ProbeResult, error) {
		return ProbeResult{AccountKey: "acctE", Fingerprint: "fp-e1", Status: http.StatusUnauthorized}, errors.New("401")
	}
	if err := e.s.UpdateSettings(Settings{ScanEnabled: true, ScanConcurrency: 1, ScanIntervalMinutes: 30}); err != nil {
		t.Fatal(err)
	}
	e.s.tick()
	e.s.wg.Wait()
	if e.probe.count() != 1 || rowFor(t, e.s, "acctE").Status != StatusInvalid {
		t.Fatalf("calls %d status %s", e.probe.count(), rowFor(t, e.s, "acctE").Status)
	}
	e.clk.Advance(31 * time.Minute)
	e.s.tick()
	e.s.wg.Wait()
	if queued, _ := e.s.Scan(context.Background()); queued != 0 || e.probe.count() != 1 {
		t.Fatalf("denied credential rescanned early: queued %d calls %d", queued, e.probe.count())
	}
	e.s.wg.Wait()
	e.clk.Advance(6 * time.Hour)
	e.probe.fn = func(string) (ProbeResult, error) {
		r := initReply("acctE", "fp-e1", `{"blocked_features":[]}`)
		return r.result, r.err
	}
	e.s.tick()
	e.s.wg.Wait()
	if e.probe.count() != 2 || rowFor(t, e.s, "acctE").Status != StatusAvailable {
		t.Fatalf("recheck: calls %d status %s", e.probe.count(), rowFor(t, e.s, "acctE").Status)
	}
}

func TestScanBlockedAppliesCapAndAlignsWindow(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	resets := e.clk.Now().Add(25 * time.Minute)
	e.probe.fn = func(string) (ProbeResult, error) {
		r := initReply("acct", "fp-a1", blockedBody(resets))
		return r.result, r.err
	}
	if _, err := e.s.Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	e.s.wg.Wait()
	if c := capOf("acct"); c.Source != coreauth.WebTextCapSourceScan || !c.Until.Equal(resets) {
		t.Fatalf("cap = %+v", c)
	}
	if got := e.account("acct"); !got.WindowStart.Equal(resets.Add(-time.Hour)) || got.Count != 75 {
		t.Fatalf("account = %+v", got)
	}
}

func TestRestartRestoresThreeStates(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("b1", "acctB"), cred("c1", "acctC")))
	t0 := e.clk.Now()
	resetsB := t0.Add(50 * time.Minute)
	e.probe.fn = func(id string) (ProbeResult, error) {
		if id == "b1" {
			r := initReply("acctB", "fp-b1", blockedBody(resetsB))
			return r.result, r.err
		}
		return ProbeResult{}, errors.New("init down")
	}
	e.send(authFor("a1", "acctA"), 74)
	e.s.OnHourlyCap("acctB", t0)
	e.s.OnHourlyCap("acctC", t0)
	e.s.wg.Wait()

	e.reopen()
	if c := capOf("acctB"); c.Source != coreauth.WebTextCapSourceInit || !c.Until.Equal(resetsB) {
		t.Fatalf("B cap = %+v", c)
	}
	if c := capOf("acctC"); c.Source != coreauth.WebTextCapSource429 || !c.Until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("C cap = %+v", c)
	}
	if _, ok := coreauth.WebTextCapFor("acctA"); ok {
		t.Fatal("A capped after restart")
	}
	summary := e.s.Summary()
	if summary.MessagesLeft == nil || *summary.MessagesLeft != 1 || summary.Capped != 2 {
		t.Fatalf("summary left %v capped %d", summary.MessagesLeft, summary.Capped)
	}
	if b, c := e.account("acctB"), e.account("acctC"); b.Count429 != 1 || c.Count429 != 1 || !b.WindowStart.Equal(resetsB.Add(-time.Hour)) {
		t.Fatalf("B %+v C %+v", b, c)
	}
	e.s.tick()
	e.s.wg.Wait()
	if e.probe.count() != 0 {
		t.Fatalf("restart probed %d times", e.probe.count())
	}
	auth := authFor("a1", "acctA")
	e.send(auth, 1)
	if _, err := e.s.Reserve(auth, e.clk.Now()); !errors.Is(err, webtext.ErrReservationFull) {
		t.Fatalf("75th+1 reserve err = %v", err)
	}
}

func TestCredentialRemovedAndReimported(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	e.send(authFor("a1", "acct"), 5)
	e.s.OnHourlyCap("acct", e.clk.Now())
	e.s.wg.Wait()
	e.s.tick()
	e.clk.Advance(11 * time.Minute)
	e.mgr.set()
	e.s.tick()
	if summary := e.s.Summary(); summary.Total != 0 {
		t.Fatalf("removed account still counted: %d", summary.Total)
	}
	if got := e.account("acct"); got.Count != 5 || got.Count429 != 1 {
		t.Fatalf("record dropped early: %+v", got)
	}
	e.clk.Advance(time.Minute)
	e.mgr.set(cred("a9", "acct"))
	e.s.tick()
	row := rowFor(t, e.s, "acct")
	if row.Status != StatusCapped || row.Used != 5 || row.Count429 != 1 || row.Name != "a9.json" {
		t.Fatalf("row after reimport = %+v", row)
	}
	// Records of credential-less accounts go once cap and window expired.
	e.mgr.set()
	e.clk.Advance(2 * time.Hour)
	e.s.tick()
	if _, ok := e.s.accounts["acct"]; ok {
		t.Fatal("expired record kept")
	}
}

func TestShutdownPersistsCommitAndInFlightCorrection(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct"), cred("b1", "acctB")))
	auth := authFor("a1", "acct")
	ticket, err := e.s.Reserve(auth, e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	ticket.Commit(e.clk.Now())

	e.probe.gate = make(chan probeCall)
	e.s.OnHourlyCap("acctB", e.clk.Now())
	call := <-e.probe.gate
	done := make(chan error, 1)
	go func() { done <- e.s.Shutdown(context.Background()) }()
	resets := e.clk.Now().Add(45 * time.Minute)
	call.reply <- initReply("acctB", "fp-b1", blockedBody(resets))
	if errShutdown := <-done; errShutdown != nil {
		t.Fatal(errShutdown)
	}

	coreauth.ClearWebTextCapsForTest()
	e.probe.gate = nil
	e.s = e.open()
	if got := e.account("acct"); got.Count != 1 {
		t.Fatalf("committed message lost: %+v", got)
	}
	if summary := e.s.Summary(); summary.SentLastHour != 1 {
		t.Fatalf("sent last hour = %d", summary.SentLastHour)
	}
	if c := capOf("acctB"); c.Source != coreauth.WebTextCapSourceInit || !c.Until.Equal(resets) {
		t.Fatalf("in-flight correction not persisted: %+v", c)
	}
}

func TestSummaryDedupPagingAndFilter(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acctA"), cred("a2", "acctA"), cred("b1", "acctB"), cred("c1", "acctC")))
	e.probe.fn = func(string) (ProbeResult, error) { return ProbeResult{}, errors.New("init down") }
	e.send(authFor("a1", "acctA"), 10)
	e.s.OnHourlyCap("acctB", e.clk.Now())
	e.s.wg.Wait()
	summary := e.s.Summary()
	if summary.Total != 3 || summary.Capped != 1 || summary.Available != 2 || summary.MessagesLeft == nil || *summary.MessagesLeft != 65+75 {
		t.Fatalf("summary = %+v left %v", summary, summary.MessagesLeft)
	}
	if summary.EarliestRecover == nil || !summary.EarliestRecover.Equal(e.clk.Now().Add(time.Hour)) {
		t.Fatalf("earliest = %v", summary.EarliestRecover)
	}
	if len(summary.Trend) != historyPoints || summary.SentLastHour != 10 || !summary.LineActive || summary.Cap != 75 {
		t.Fatalf("trend %d sent %d", len(summary.Trend), summary.SentLastHour)
	}
	rows, total := e.s.Rows("all", 1, 50)
	if total != 3 || rows[0].Status != StatusCapped || rows[0].CapSource != "429" || len(rows[0].KeyHash) != 8 {
		t.Fatalf("rows = %+v", rows)
	}
	if rows[1].Name != "a1.json" || rows[1].Credentials != 2 || rows[1].Used != 10 || rows[1].WindowStart == nil {
		t.Fatalf("row A = %+v", rows[1])
	}
	page1, total := e.s.Rows(StatusAvailable, 1, 1)
	page2, _ := e.s.Rows(StatusAvailable, 2, 1)
	page3, _ := e.s.Rows(StatusAvailable, 3, 1)
	if total != 2 || len(page1) != 1 || len(page2) != 1 || page1[0].KeyHash == page2[0].KeyHash || len(page3) != 0 {
		t.Fatalf("paging %v %v %v", page1, page2, page3)
	}
	if page, size := PageParams(0, 999); page != 1 || size != 200 {
		t.Fatalf("PageParams = %d %d", page, size)
	}
	if page, size := PageParams(2, 0); page != 2 || size != 50 {
		t.Fatalf("PageParams default = %d %d", page, size)
	}
	if ValidStatusFilter("bogus") || !ValidStatusFilter("") || !ValidStatusFilter(StatusIneligible) {
		t.Fatal("status filter validation")
	}
}

func TestEligibilityAndStatusPriority(t *testing.T) {
	noAlias := cred("n1", "acctNoAlias")
	noAlias.WebTextAliases = 0
	noAlias.Usable = false
	excluded := cred("u1", "acctExcluded")
	excluded.Usable = false
	expired := cred("x1", "acctExpired")
	expired.TokenExpired = true
	bad := cred("m2", "acctMixed")
	bad.Invalid = true
	disabled := cred("d1", "acctDisabled")
	disabled.Disabled = true
	invalid := cred("i1", "acctInvalid")
	invalid.Invalid = true
	e := newEnv(t, newFakeManager(noAlias, excluded, expired, cred("m1", "acctMixed"), bad, disabled, invalid))
	want := map[string]string{
		"acctNoAlias":  StatusIneligible,
		"acctExcluded": StatusIneligible,
		"acctExpired":  StatusIneligible,
		"acctMixed":    StatusAvailable,
		"acctDisabled": StatusDisabled,
		"acctInvalid":  StatusInvalid,
	}
	for key, status := range want {
		if got := rowFor(t, e.s, key).Status; got != status {
			t.Fatalf("%s status = %s, want %s", key, got, status)
		}
	}
	rows, _ := e.s.Rows("all", 1, 50)
	order := []string{}
	for _, row := range rows {
		order = append(order, row.Status)
	}
	if strings.Join(order, ",") != "available,disabled,invalid,ineligible,ineligible,ineligible" {
		t.Fatalf("order = %v", order)
	}
	e.mgr.mu.Lock()
	e.mgr.line = false
	e.mgr.mu.Unlock()
	// Without an effective line nothing is available; the invalid sibling
	// then decides the mixed account's status (D23 priority).
	if got := rowFor(t, e.s, "acctMixed").Status; got != StatusInvalid {
		t.Fatalf("line off status = %s", got)
	}
	if summary := e.s.Summary(); summary.LineActive || summary.Available != 0 {
		t.Fatalf("line off summary = %+v", summary)
	}
}

func TestHistoryRetentionAndCompaction(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	e.capV.Store(0)
	auth := authFor("a1", "acct")
	t0 := e.clk.Now()
	e.send(auth, 2)
	e.s.flush()
	e.send(auth, 1)
	e.s.flush()
	path := filepath.Join(e.dir, historyFile)
	loaded, err := loadHistory(path, e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if got := loaded.buckets[t0.Unix()]; got == nil || got.Sent != 3 {
		t.Fatalf("appended bucket = %+v", got)
	}
	e.clk.Advance(25 * time.Hour)
	e.send(auth, 4)
	e.s.flush()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Count(string(data), "\n"); lines != 1 {
		t.Fatalf("compacted history lines = %d: %s", lines, data)
	}
	points := e.s.Summary().Trend
	if len(points) != historyPoints || points[len(points)-1].Sent != 4 || !points[0].Minute.Equal(minuteOf(e.clk.Now()).Add(-(historyPoints-1)*time.Minute)) {
		t.Fatalf("trend len %d last %+v first %v", len(points), points[len(points)-1], points[0].Minute)
	}
	total := 0
	for _, p := range points {
		total += p.Sent
	}
	if total != 4 {
		t.Fatalf("old buckets kept: total %d", total)
	}
}

func TestCorruptStateIsIgnored(t *testing.T) {
	dir := t.TempDir()
	for name, body := range map[string]string{settingsFile: "{bad", accountsFile: "garbage", historyFile: "{\"minute\":\"x\"\n{partial"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := New(dir, func() Manager { return nil }, nil, func() int { return 75 })
	if s.Settings() != DefaultSettings() || len(s.accounts) != 0 {
		t.Fatalf("settings %+v accounts %d", s.Settings(), len(s.accounts))
	}
	if summary := s.Summary(); summary.Total != 0 || len(summary.Trend) != historyPoints {
		t.Fatalf("summary = %+v", summary)
	}
	if queued, err := s.Scan(context.Background()); queued != 0 || err != nil {
		t.Fatalf("scan without probe = %d %v", queued, err)
	}
	if err := s.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func TestSettingsPersist(t *testing.T) {
	e := newEnv(t, newFakeManager())
	next := Settings{ScanEnabled: true, ScanConcurrency: 7, ScanIntervalMinutes: 90}
	if err := e.s.UpdateSettings(next); err != nil {
		t.Fatal(err)
	}
	if err := e.s.UpdateSettings(Settings{ScanConcurrency: 0, ScanIntervalMinutes: 30}); err == nil {
		t.Fatal("invalid settings accepted")
	}
	e.reopen()
	if got := e.s.Settings(); got != next {
		t.Fatalf("settings = %+v", got)
	}
}

func TestCommitAfterShutdownIsPersisted(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	t0 := e.clk.Now()
	e.send(auth, 2)
	ticket, err := e.s.Reserve(auth, t0)
	if err != nil {
		t.Fatal(err)
	}
	old := e.s
	if err := old.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	// An in-flight request finishes after the final flush.
	ticket.Commit(t0)
	old.OnHourlyCap("acct", t0)
	e.reopen()
	got := e.account("acct")
	if got.Count != 3 || len(got.Commits) != 3 || got.Count429 != 1 || !got.WindowStart.Equal(t0) {
		t.Fatalf("account after reopen = %+v", got)
	}
	if c := capOf("acct"); c.Source != coreauth.WebTextCapSource429 || !c.Until.Equal(t0.Add(time.Hour)) {
		t.Fatalf("cap after reopen = %+v", c)
	}
	loaded, err := loadHistory(filepath.Join(e.dir, historyFile), e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	if b := loaded.buckets[t0.Unix()]; b == nil || b.Sent != 3 || b.Capped429 != 1 {
		t.Fatalf("history bucket = %+v", b)
	}
}

func TestInitClearKeepsCommitAfterClear(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	e.send(auth, 5)
	e.clk.Advance(time.Minute)
	e.probe.fn = func(string) (ProbeResult, error) {
		r := initReply("acct", "fp-a1", `{"blocked_features":[]}`)
		return r.result, r.err
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	coreauth.SetWebTextCapObserver(func(key string, c coreauth.WebTextCap) {
		e.s.onCapChanged(key, c)
		if c.Until.IsZero() {
			close(reached)
			<-release
		}
	})
	e.s.OnHourlyCap("acct", e.clk.Now())
	<-reached
	// The cap is lifted but the old window is not reset yet: a message lands.
	e.clk.Advance(time.Second)
	commitAt := e.clk.Now()
	ticket, err := e.s.Reserve(auth, commitAt)
	if err != nil {
		t.Fatal(err)
	}
	ticket.Commit(commitAt)
	close(release)
	e.s.wg.Wait()

	check := func(stage string, got Account) {
		t.Helper()
		if got.Count != 1 || len(got.Commits) != 1 || !got.WindowStart.Equal(commitAt) {
			t.Fatalf("%s: account = %+v", stage, got)
		}
	}
	check("memory", e.account("acct"))
	data, err := os.ReadFile(filepath.Join(e.dir, accountsFile))
	if err != nil {
		t.Fatal(err)
	}
	var state persistedState
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	var onDisk Account
	for _, a := range state.Accounts {
		if a.Key == "acct" {
			onDisk = *a
		}
	}
	check("disk before flush", onDisk)
	e.reopen()
	check("reopened", e.account("acct"))
}

func TestLoadsWindowWithoutCommitTimes(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	t0 := e.clk.Now()
	legacy := fmt.Sprintf(`{"accounts":[{"key":"acct","window_start":%q,"count":7}]}`, t0.Add(-10*time.Minute).Format(time.RFC3339))
	_ = e.s.Shutdown(context.Background())
	if err := os.WriteFile(filepath.Join(e.dir, accountsFile), []byte(legacy), 0o600); err != nil {
		t.Fatal(err)
	}
	e.s = e.open()
	if got := e.account("acct"); got.Count != 7 || !got.WindowStart.Equal(t0.Add(-10*time.Minute)) {
		t.Fatalf("legacy account = %+v", got)
	}
	e.send(authFor("a1", "acct"), 1)
	e.clk.Advance(time.Second)
	e.s.applyInit(e.mgr, "acct", webimage.InitInfo{}, coreauth.WebTextCapVersion("acct"), t0)
	if got := e.account("acct"); got.Count != 1 || !got.WindowStart.Equal(t0) {
		t.Fatalf("after clear = %+v", got)
	}
}

// TestInitClearPendingIgnoresStaleWindow: a commit that fills the old window
// while an accepted init clear is between lifting the cap and resetting the
// window counts, but must not cap the account from that stale window.
func TestInitClearPendingIgnoresStaleWindow(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	e.send(auth, 74)
	e.clk.Advance(time.Minute)
	e.probe.fn = func(string) (ProbeResult, error) {
		r := initReply("acct", "fp-a1", `{"blocked_features":[]}`)
		return r.result, r.err
	}
	reached := make(chan struct{})
	release := make(chan struct{})
	coreauth.SetWebTextCapObserver(func(key string, c coreauth.WebTextCap) {
		e.s.onCapChanged(key, c)
		if c.Until.IsZero() {
			close(reached)
			<-release
		}
	})
	e.s.OnHourlyCap("acct", e.clk.Now())
	<-reached
	e.clk.Advance(time.Second)
	commitAt := e.clk.Now()
	ticket, err := e.s.Reserve(auth, commitAt)
	if err != nil {
		t.Fatal(err)
	}
	ticket.Commit(commitAt)
	if got := e.account("acct"); got.Count != 75 {
		t.Fatalf("pending commit not counted: %+v", got)
	}
	close(release)
	e.s.wg.Wait()

	if got := e.account("acct"); got.Count != 1 || !got.WindowStart.Equal(commitAt) {
		t.Fatalf("account = %+v", got)
	}
	if c := capOf("acct"); c.Until.After(e.clk.Now()) {
		t.Fatalf("stale window capped the account: %+v", c)
	}
	next, err := e.s.Reserve(auth, e.clk.Now())
	if err != nil {
		t.Fatalf("next reserve: %v", err)
	}
	next.Release()
}

// gatedInitManager blocks init cap updates until release and rejects them.
type gatedInitManager struct {
	*fakeManager
	reached chan struct{}
	release chan struct{}
}

func (g *gatedInitManager) ApplyCodexWebTextCap(ctx context.Context, key string, u coreauth.WebTextCapUpdate) (coreauth.WebTextCap, bool) {
	if u.Source == coreauth.WebTextCapSourceInit {
		close(g.reached)
		<-g.release
		return coreauth.WebTextCap{}, false
	}
	return g.fakeManager.ApplyCodexWebTextCap(ctx, key, u)
}

// TestInitClearRejectedStillCapsFullWindow: when the pending clear is
// rejected, the window stays and a full one is capped once the marker clears.
func TestInitClearRejectedStillCapsFullWindow(t *testing.T) {
	e := newEnv(t, newFakeManager(cred("a1", "acct")))
	auth := authFor("a1", "acct")
	e.send(auth, 74)
	windowEnd := e.account("acct").WindowStart.Add(window)
	e.clk.Advance(time.Minute)
	gated := &gatedInitManager{fakeManager: e.mgr, reached: make(chan struct{}), release: make(chan struct{})}
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.s.applyInit(gated, "acct", webimage.InitInfo{}, coreauth.WebTextCapVersion("acct"), e.clk.Now())
	}()
	<-gated.reached
	e.clk.Advance(time.Second)
	ticket, err := e.s.Reserve(auth, e.clk.Now())
	if err != nil {
		t.Fatal(err)
	}
	ticket.Commit(e.clk.Now())
	if c := capOf("acct"); c.Until.After(e.clk.Now()) {
		t.Fatalf("capped while the clear was pending: %+v", c)
	}
	close(gated.release)
	<-done

	if got := e.account("acct"); got.Count != 75 {
		t.Fatalf("account = %+v", got)
	}
	if c := capOf("acct"); !c.Until.Equal(windowEnd) || c.Source != coreauth.WebTextCapSourceLocal {
		t.Fatalf("cap = %+v, want local until %v", c, windowEnd)
	}
}
