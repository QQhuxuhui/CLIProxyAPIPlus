package webtext

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdkconfig "github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
	"github.com/tidwall/gjson"
)

// liveClock is a controllable clock for the live metrics.
type liveClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *liveClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *liveClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

// useLiveClock resets the live metrics and installs a clock at the start of
// a minute.
func useLiveClock(t *testing.T) *liveClock {
	t.Helper()
	clock := &liveClock{now: time.Unix(1_800_000_000, 0).Truncate(time.Minute)}
	prev := liveNow
	liveNow = clock.Now
	resetLive()
	t.Cleanup(func() {
		liveNow = prev
		resetLive()
	})
	return clock
}

func resetLive() {
	live.inflight.Store(0)
	live.mu.Lock()
	live.buckets = [liveSeriesMinutes + 1]liveBucket{}
	live.mu.Unlock()
	slots.mu.Lock()
	slots.counts = map[string]int{}
	slots.accounts = map[string]int{}
	slots.total = 0
	slots.mu.Unlock()
}

// liveTotals sums the current minute and the complete minutes of the series.
func liveTotals(clock *liveClock) (requests, sends, errs int64, inflight int64) {
	// Move past the current minute so it is part of the series.
	clock.Advance(time.Minute)
	defer clock.Advance(-time.Minute)
	snap := liveSnapshot(0)
	for _, p := range snap.Series {
		requests += p.Requests
		sends += p.Sends
		errs += p.Errors
	}
	return requests, sends, errs, snap.InflightRequests
}

func TestLiveCrossMinute(t *testing.T) {
	clock := useLiveClock(t)
	ctx, owned := cliproxyexecutor.EnsureWebTextLogicalRequest(context.Background(), "web-a", 2)
	if !owned {
		t.Fatal("state not created")
	}
	cliproxyexecutor.NoteWebTextConversationSend(ctx)
	clock.Advance(59 * time.Second)
	cliproxyexecutor.NoteWebTextConversationSend(ctx)
	clock.Advance(2 * time.Second) // next minute
	if got := liveSnapshot(0).InflightRequests; got != 1 {
		t.Fatalf("inflight = %d, want 1", got)
	}
	cliproxyexecutor.SettleWebTextLogicalRequest(ctx, errors.New("boom"))
	cliproxyexecutor.SettleWebTextLogicalRequest(ctx, errors.New("again"))
	clock.Advance(time.Minute)

	snap := liveSnapshot(3)
	if len(snap.Series) != liveSeriesMinutes {
		t.Fatalf("series length = %d", len(snap.Series))
	}
	first, second := snap.Series[len(snap.Series)-2], snap.Series[len(snap.Series)-1]
	if first.Requests != 1 || first.Sends != 2 || first.Errors != 0 {
		t.Fatalf("first minute = %+v, want 1/2/0", first)
	}
	if second.Requests != 0 || second.Sends != 0 || second.Errors != 1 {
		t.Fatalf("second minute = %+v, want 0/0/1 (settled once)", second)
	}
	if second.Minute-first.Minute != 60 {
		t.Fatalf("minutes = %d, %d", first.Minute, second.Minute)
	}
	if snap.RPMRequests != 0 || snap.RPMSends != 0 || snap.RPMErrors != 1 {
		t.Fatalf("rpm = %d/%d/%d, want the last complete minute 0/0/1", snap.RPMRequests, snap.RPMSends, snap.RPMErrors)
	}
	if snap.InflightRequests != 0 || snap.MaxConcurrencyPerAccount != 3 {
		t.Fatalf("snapshot = %+v", snap)
	}
	// An hour later the old minutes have left the series.
	clock.Advance(time.Hour)
	for _, p := range liveSnapshot(0).Series {
		if p.Requests != 0 || p.Sends != 0 || p.Errors != 0 {
			t.Fatalf("stale bucket in series: %+v", p)
		}
	}
}

func TestLiveInflightAccountsDeduplicated(t *testing.T) {
	useLiveClock(t)
	acct := func(id, account string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{"access_token": "t-" + id, "account_id": account}}
	}
	releaseA := acquireAccountSlot(acct("cred-1", "acct-1"), 2)
	releaseB := acquireAccountSlot(acct("cred-2", "acct-1"), 2)
	releaseC := acquireAccountSlot(acct("cred-3", "acct-2"), 2)
	if releaseA == nil || releaseB == nil || releaseC == nil {
		t.Fatal("slot refused")
	}
	snap := liveSnapshot(2)
	if snap.InflightAccounts != 2 || snap.InflightCredentials != 3 {
		t.Fatalf("accounts/credentials = %d/%d, want 2/3", snap.InflightAccounts, snap.InflightCredentials)
	}
	releaseC()
	if snap := liveSnapshot(2); snap.InflightAccounts != 1 || snap.InflightCredentials != 2 {
		t.Fatalf("two credentials of one account: accounts/credentials = %d/%d, want 1/2", snap.InflightAccounts, snap.InflightCredentials)
	}
	releaseA()
	releaseA()
	releaseB()
	if snap := liveSnapshot(2); snap.InflightAccounts != 0 || snap.InflightCredentials != 0 {
		t.Fatalf("after release: %d/%d", snap.InflightAccounts, snap.InflightCredentials)
	}
}

// liveStep is the behaviour of one executor call.
type liveStep func(ctx context.Context, call int) (*cliproxyexecutor.StreamResult, error)

// liveExecutor is a codex executor whose behaviour is scripted per account.
type liveExecutor struct {
	mu    sync.Mutex
	calls []string
	steps map[string]liveStep
}

func (e *liveExecutor) Identifier() string { return "codex" }

func (e *liveExecutor) next(ctx context.Context, auth *cliproxyauth.Auth) (*cliproxyexecutor.StreamResult, error) {
	e.mu.Lock()
	e.calls = append(e.calls, auth.ID)
	call := len(e.calls)
	step := e.steps[auth.ID]
	e.mu.Unlock()
	cliproxyexecutor.MarkUpstreamAttempt(ctx)
	if step == nil {
		cliproxyexecutor.NoteWebTextConversationSend(ctx)
		ch := make(chan cliproxyexecutor.StreamChunk, 1)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	}
	return step(ctx, call)
}

func (e *liveExecutor) Execute(ctx context.Context, auth *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	result, err := e.next(ctx, auth)
	if err != nil {
		return cliproxyexecutor.Response{}, err
	}
	var payload []byte
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			return cliproxyexecutor.Response{}, chunk.Err
		}
		payload = append(payload, chunk.Payload...)
	}
	return cliproxyexecutor.Response{Payload: payload}, nil
}

func (e *liveExecutor) ExecuteStream(ctx context.Context, auth *cliproxyauth.Auth, _ cliproxyexecutor.Request, _ cliproxyexecutor.Options) (*cliproxyexecutor.StreamResult, error) {
	return e.next(ctx, auth)
}

func (e *liveExecutor) Refresh(_ context.Context, auth *cliproxyauth.Auth) (*cliproxyauth.Auth, error) {
	return auth, nil
}

func (e *liveExecutor) CountTokens(context.Context, *cliproxyauth.Auth, cliproxyexecutor.Request, cliproxyexecutor.Options) (cliproxyexecutor.Response, error) {
	return cliproxyexecutor.Response{}, nil
}

func (e *liveExecutor) HttpRequest(context.Context, *cliproxyauth.Auth, *http.Request) (*http.Response, error) {
	return nil, nil
}

func (e *liveExecutor) Calls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

// liveFailure is a retryable upstream failure.
type liveFailure struct{ status int }

func (e liveFailure) Error() string   { return "web conversation returned status 502 (upstream_error)" }
func (e liveFailure) StatusCode() int { return e.status }

const liveAlias = "live-web-alias"

type liveFixture struct {
	m   *cliproxyauth.Manager
	e   *liveExecutor
	ids []string
}

// newLiveFixture registers two codex OAuth accounts serving liveAlias.
func newLiveFixture(t *testing.T) *liveFixture {
	t.Helper()
	cliproxyauth.SetCodexWebTextModels([]string{liveAlias})
	cliproxyauth.ClearWebTextCapsForTest()
	t.Cleanup(func() {
		cliproxyauth.SetCodexWebTextModels(nil)
		cliproxyauth.ClearWebTextCapsForTest()
	})
	m := cliproxyauth.NewManager(nil, &cliproxyauth.FillFirstSelector{}, nil)
	m.SetRetryConfig(0, 0, 8)
	e := &liveExecutor{steps: map[string]liveStep{}}
	m.RegisterExecutor(e)
	base := uuid.NewString()
	reg := registry.GetGlobalRegistry()
	f := &liveFixture{m: m, e: e}
	for _, suffix := range []string{"a", "b"} {
		id := base + "-" + suffix
		a := &cliproxyauth.Auth{ID: id, Provider: "codex", Status: cliproxyauth.StatusActive,
			Attributes: map[string]string{cliproxyauth.AttributeAuthKind: cliproxyauth.AuthKindOAuth},
			Metadata:   map[string]any{"type": "codex", "access_token": "t-" + suffix, "account_id": base + "-acct-" + suffix}}
		reg.RegisterClient(id, "codex", []*registry.ModelInfo{{ID: liveAlias}})
		t.Cleanup(func() { reg.UnregisterClient(id) })
		if _, err := m.Register(context.Background(), a); err != nil {
			t.Fatalf("register: %v", err)
		}
		m.RefreshSchedulerEntry(id)
		f.ids = append(f.ids, id)
	}
	return f
}

func failStep(ctx context.Context, _ int) (*cliproxyexecutor.StreamResult, error) {
	cliproxyexecutor.NoteWebTextConversationSend(ctx)
	return nil, liveFailure{status: http.StatusBadGateway}
}

func drainStream(result *cliproxyexecutor.StreamResult) error {
	var streamErr error
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			streamErr = chunk.Err
		}
	}
	return streamErr
}

func TestLiveAccountSwitchSuccessIsNoError(t *testing.T) {
	clock := useLiveClock(t)
	f := newLiveFixture(t)
	f.e.steps[f.ids[0]] = failStep
	if _, err := f.m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: liveAlias}, cliproxyexecutor.Options{}); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if f.e.Calls() != 2 {
		t.Fatalf("calls = %d, want A then B", f.e.Calls())
	}
	requests, sends, errs, inflight := liveTotals(clock)
	if requests != 1 || sends != 2 || errs != 0 || inflight != 0 {
		t.Fatalf("requests/sends/errors/inflight = %d/%d/%d/%d, want 1/2/0/0", requests, sends, errs, inflight)
	}
}

func TestLiveFailureAfterFirstByteCountsError(t *testing.T) {
	clock := useLiveClock(t)
	f := newLiveFixture(t)
	for _, id := range f.ids {
		f.e.steps[id] = func(ctx context.Context, _ int) (*cliproxyexecutor.StreamResult, error) {
			cliproxyexecutor.NoteWebTextConversationSend(ctx)
			ch := make(chan cliproxyexecutor.StreamChunk, 2)
			ch <- cliproxyexecutor.StreamChunk{Payload: []byte("partial")}
			ch <- cliproxyexecutor.StreamChunk{Err: liveFailure{status: http.StatusBadGateway}}
			close(ch)
			return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
		}
	}
	result, err := f.m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: liveAlias}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	if drainStream(result) == nil {
		t.Fatal("expected an in-stream failure")
	}
	requests, sends, errs, inflight := liveTotals(clock)
	if requests != 1 || sends != 1 || errs != 1 || inflight != 0 {
		t.Fatalf("requests/sends/errors/inflight = %d/%d/%d/%d, want 1/1/1/0", requests, sends, errs, inflight)
	}
}

func TestLiveAllAccountsCappedCountsOneFailedRequest(t *testing.T) {
	clock := useLiveClock(t)
	f := newLiveFixture(t)
	for _, id := range f.ids {
		a, _ := f.m.GetByID(id)
		if _, ok := f.m.ApplyCodexWebTextCap(context.Background(), cliproxyauth.CodexWebTextAccountKey(a), cliproxyauth.WebTextCapUpdate{Until: time.Now().Add(time.Hour), Source: cliproxyauth.WebTextCapSource429}); !ok {
			t.Fatalf("cap %s not applied", id)
		}
	}
	if _, err := f.m.Execute(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: liveAlias}, cliproxyexecutor.Options{}); err == nil {
		t.Fatal("expected the all-capped failure")
	}
	if f.e.Calls() != 0 {
		t.Fatalf("executor calls = %d, want 0", f.e.Calls())
	}
	requests, sends, errs, inflight := liveTotals(clock)
	if requests != 1 || sends != 0 || errs != 1 || inflight != 0 {
		t.Fatalf("requests/sends/errors/inflight = %d/%d/%d/%d, want 1/0/1/0", requests, sends, errs, inflight)
	}
}

func TestLiveHandlerFirstByteRetryKeepsLogicalState(t *testing.T) {
	clock := useLiveClock(t)
	f := newLiveFixture(t)
	type seen struct {
		fallback bool
		sends    int
	}
	var mu sync.Mutex
	var observed []seen
	step := func(ctx context.Context, call int) (*cliproxyexecutor.StreamResult, error) {
		mu.Lock()
		observed = append(observed, seen{fallback: cliproxyexecutor.WebTextActionFallback(ctx), sends: cliproxyexecutor.WebTextSendsUsed(ctx)})
		mu.Unlock()
		ch := make(chan cliproxyexecutor.StreamChunk, 1)
		if call == 1 {
			// The first attempt entered the fallback and drew a send, then
			// failed before the first byte.
			cliproxyexecutor.MarkWebTextActionFallback(ctx)
			cliproxyexecutor.TakeWebTextSend(ctx)
			cliproxyexecutor.NoteWebTextConversationSend(ctx)
			ch <- cliproxyexecutor.StreamChunk{Err: liveFailure{status: http.StatusUnauthorized}}
		} else {
			cliproxyexecutor.NoteWebTextConversationSend(ctx)
			ch <- cliproxyexecutor.StreamChunk{Payload: []byte("ok")}
		}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	}
	for _, id := range f.ids {
		f.e.steps[id] = step
	}
	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{Streaming: sdkconfig.StreamingConfig{BootstrapRetries: 1}}, f.m)
	dataChan, _, errChan := handler.ExecuteStreamWithAuthManager(context.Background(), "openai", liveAlias, []byte(`{"model":"`+liveAlias+`"}`), "")
	var got []byte
	for chunk := range dataChan {
		got = append(got, chunk...)
	}
	for msg := range errChan {
		if msg != nil {
			t.Fatalf("stream error: %+v", msg.Error)
		}
	}
	if string(got) != "ok" {
		t.Fatalf("payload = %q", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(observed) != 2 {
		t.Fatalf("attempts = %d, want 2", len(observed))
	}
	if !observed[1].fallback || observed[1].sends != 1 {
		t.Fatalf("retry saw fallback=%v sends=%d, want the state of the first attempt (true, 1)", observed[1].fallback, observed[1].sends)
	}
	requests, sends, errs, inflight := liveTotals(clock)
	if requests != 1 || sends != 2 || errs != 0 || inflight != 0 {
		t.Fatalf("requests/sends/errors/inflight = %d/%d/%d/%d, want 1/2/0/0", requests, sends, errs, inflight)
	}
}

func TestLiveHandlerValidationFailureCountsError(t *testing.T) {
	clock := useLiveClock(t)
	f := newLiveFixture(t)
	handler := handlers.NewBaseAPIHandlers(&sdkconfig.SDKConfig{}, f.m)
	// A request interceptor that rejects the request is a handler-side
	// failure after the web route was decided.
	handler.SetPluginHost(rejectingInterceptorHost{})
	_, _, errMsg := handler.ExecuteWithAuthManager(context.Background(), "openai", liveAlias, []byte(`{"model":"`+liveAlias+`"}`), "")
	if errMsg == nil {
		t.Fatal("expected the interceptor rejection")
	}
	if f.e.Calls() != 0 {
		t.Fatalf("executor calls = %d, want 0", f.e.Calls())
	}
	requests, sends, errs, inflight := liveTotals(clock)
	if requests != 1 || sends != 0 || errs != 1 || inflight != 0 {
		t.Fatalf("requests/sends/errors/inflight = %d/%d/%d/%d, want 1/0/1/0", requests, sends, errs, inflight)
	}
}

// rejectingInterceptorHost terminates every request before auth.
type rejectingInterceptorHost struct{}

func (rejectingInterceptorHost) InterceptRequestBeforeAuth(context.Context, pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{Terminate: true, StatusCode: http.StatusForbidden, ResponseBody: []byte(`{"error":"rejected"}`)}
}

func (rejectingInterceptorHost) InterceptRequestAfterAuth(_ context.Context, req pluginapi.RequestInterceptRequest) pluginapi.RequestInterceptResponse {
	return pluginapi.RequestInterceptResponse{}
}

func (rejectingInterceptorHost) InterceptResponse(_ context.Context, req pluginapi.ResponseInterceptRequest) pluginapi.ResponseInterceptResponse {
	return pluginapi.ResponseInterceptResponse{Body: req.Body}
}

func (rejectingInterceptorHost) InterceptStreamChunk(_ context.Context, req pluginapi.StreamChunkInterceptRequest) pluginapi.StreamChunkInterceptResponse {
	return pluginapi.StreamChunkInterceptResponse{Body: req.Body}
}

func TestSnapshotIncludesLive(t *testing.T) {
	useLiveClock(t)
	raw, err := json.Marshal(Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	live := gjson.GetBytes(raw, "live")
	for _, key := range []string{"inflight_requests", "inflight_accounts", "inflight_credentials", "max_concurrency_per_account", "rpm_requests", "rpm_sends", "rpm_errors"} {
		if !live.Get(key).Exists() {
			t.Fatalf("live.%s missing: %s", key, live.Raw)
		}
	}
	if n := len(live.Get("series").Array()); n != liveSeriesMinutes {
		t.Fatalf("series length = %d", n)
	}
	if live.Get("max_concurrency_per_account").Int() < 1 {
		t.Fatalf("max concurrency = %s", live.Get("max_concurrency_per_account").Raw)
	}
}
