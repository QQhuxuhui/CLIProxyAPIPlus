package webtext

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const hourlyCapReplyBody = `{"detail":"You've reached our limit of messages per hour. Please try again later."}`

// fakeQuotaHook counts messages per account key with a fixed cap.
type fakeQuotaHook struct {
	mu        sync.Mutex
	cap       int
	committed map[string]int
	reserved  map[string]int
	reserves  int
	commits   int
	releases  int
	fails     int
	capCalls  []string
	limitKeys []string
	onLimit   func()
	capUntil  time.Time
	onCap     func()
}

func newFakeQuotaHook(t *testing.T, cap int) *fakeQuotaHook {
	t.Helper()
	hook := &fakeQuotaHook{cap: cap, committed: map[string]int{}, reserved: map[string]int{}}
	SetQuotaHook(hook)
	t.Cleanup(func() { SetQuotaHook(nil) })
	return hook
}

func (f *fakeQuotaHook) Reserve(auth *cliproxyauth.Auth, _ time.Time) (Ticket, error) {
	key := cliproxyauth.CodexWebTextAccountKey(auth)
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.committed[key]+f.reserved[key] >= f.cap {
		f.fails++
		return nil, ErrReservationFull
	}
	f.reserves++
	f.reserved[key]++
	return &fakeTicket{hook: f, key: key}, nil
}

func (f *fakeQuotaHook) EstimateRecover(string, time.Time) time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.capUntil
}

func (f *fakeQuotaHook) OnHourlyCap(key string, _ time.Time) time.Time {
	f.mu.Lock()
	f.capCalls = append(f.capCalls, key)
	until, onCap := f.capUntil, f.onCap
	f.mu.Unlock()
	if onCap != nil {
		onCap()
	}
	return until
}

func (f *fakeQuotaHook) OnStreamLimit(key string, _ time.Time) time.Time {
	f.mu.Lock()
	f.limitKeys = append(f.limitKeys, key)
	until, onLimit := f.capUntil, f.onLimit
	f.mu.Unlock()
	if onLimit != nil {
		onLimit()
	}
	return until
}

func (f *fakeQuotaHook) streamLimitKeys() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.limitKeys...)
}

func (f *fakeQuotaHook) counts() (reserves, commits, releases, fails int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reserves, f.commits, f.releases, f.fails
}

func (f *fakeQuotaHook) outstanding() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	total := 0
	for _, n := range f.reserved {
		total += n
	}
	return total
}

type fakeTicket struct {
	hook *fakeQuotaHook
	key  string
	once sync.Once
}

func (t *fakeTicket) Commit(time.Time) {
	t.once.Do(func() {
		t.hook.mu.Lock()
		t.hook.reserved[t.key]--
		t.hook.committed[t.key]++
		t.hook.commits++
		t.hook.mu.Unlock()
	})
}

func (t *fakeTicket) Release() {
	t.once.Do(func() {
		t.hook.mu.Lock()
		t.hook.reserved[t.key]--
		t.hook.releases++
		t.hook.mu.Unlock()
	})
}

func (f *fakeWeb) setReplies(replies ...fakeReply) {
	f.mu.Lock()
	f.replies = replies
	f.mu.Unlock()
}

func hourlyCapReply() fakeReply {
	return fakeReply{status: http.StatusTooManyRequests, body: hourlyCapReplyBody}
}

func TestQuotaReservationCommitAndRelease(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	hook := newFakeQuotaHook(t, 100)

	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatalf("stream: %v", err)
	}
	if reserves, commits, releases, _ := hook.counts(); reserves != 2 || commits != 2 || releases != 0 {
		t.Fatalf("success: reserves=%d commits=%d releases=%d", reserves, commits, releases)
	}

	// Upstream errors (stream and non-stream) release the reservation.
	h.web.setReplies(fakeReply{status: http.StatusInternalServerError, body: `{"detail":"boom"}`})
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err == nil {
		t.Fatal("expected upstream error")
	}
	if _, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello); err == nil {
		t.Fatal("expected upstream error (stream)")
	}
	// Transport failures release it too.
	h.web.setReplies(fakeReply{drop: true})
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err == nil {
		t.Fatal("expected transport error")
	}
	// The hourly cap releases it.
	h.web.setReplies(hourlyCapReply())
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err == nil {
		t.Fatal("expected hourly cap error")
	}
	if reserves, commits, releases, _ := hook.counts(); reserves != 6 || commits != 2 || releases != 4 {
		t.Fatalf("errors: reserves=%d commits=%d releases=%d", reserves, commits, releases)
	}
	if hook.outstanding() != 0 {
		t.Fatalf("outstanding reservations = %d", hook.outstanding())
	}

	// Local rejections before the send never reserve.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, false)
	if _, err := h.exec.Execute(ctx, h.auth, req, opts); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-send cancel: %v", err)
	}
	if reserves, _, _, _ := hook.counts(); reserves != 6 {
		t.Fatalf("pre-send cancel reserved: %d", reserves)
	}
}

func TestQuotaReservationReleasedOnCancelledHourlyCap(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	hook := newFakeQuotaHook(t, 100)
	hook.capUntil = h.clock.Now().Add(40 * time.Minute)
	h.web.setReplies(hourlyCapReply())
	before := Snapshot().Counters.HourlyCap

	for _, stream := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		hook.mu.Lock()
		hook.onCap = cancel
		hook.capCalls = nil
		hook.mu.Unlock()
		req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, stream)
		var err error
		if stream {
			_, err = h.exec.ExecuteStream(ctx, h.auth, req, opts)
		} else {
			_, err = h.exec.Execute(ctx, h.auth, req, opts)
		}
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("stream=%v: error = %v, want context.Canceled", stream, err)
		}
		hook.mu.Lock()
		calls := append([]string(nil), hook.capCalls...)
		hook.mu.Unlock()
		if len(calls) != 1 || calls[0] != "acc-1" {
			t.Fatalf("stream=%v: OnHourlyCap calls = %v, want one for acc-1", stream, calls)
		}
	}
	if _, commits, releases, _ := hook.counts(); commits != 0 || releases != 2 {
		t.Fatalf("commits=%d releases=%d", commits, releases)
	}
	if got := Snapshot().Counters.HourlyCap - before; got != 0 {
		t.Fatalf("cancelled hourly cap counted: %d", got)
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatalf("slots leaked: %d", slotsHeld(h.auth.ID))
	}
}

func TestHourlyCapErrorWithHook(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	hook := newFakeQuotaHook(t, 100)
	until := h.clock.Now().Add(37 * time.Minute)
	hook.capUntil = until
	h.web.setReplies(hourlyCapReply())
	before := Snapshot().Counters.HourlyCap

	for _, stream := range []bool{false, true} {
		var err error
		if stream {
			_, err, _ = h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello)
		} else {
			_, err = h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
		}
		var capErr *HourlyCapError
		if !errors.As(err, &capErr) {
			t.Fatalf("stream=%v: error = %T %v, want *HourlyCapError", stream, err, err)
		}
		if capErr.AccountKey != "acc-1" || !capErr.ResetAt.Equal(until) || !capErr.Applied {
			t.Fatalf("stream=%v: error = %+v", stream, capErr)
		}
		assertHourlyCapSignals(t, err, until.Sub(h.clock.Now()))
	}
	hook.mu.Lock()
	calls := len(hook.capCalls)
	hook.mu.Unlock()
	if calls != 2 {
		t.Fatalf("OnHourlyCap calls = %d, want 2", calls)
	}
	if got := Snapshot().Counters.HourlyCap - before; got != 2 {
		t.Fatalf("hourly_cap counter delta = %d", got)
	}
	// The cap says nothing about the candidate.
	if cand := Snapshot().Aliases[0].Candidates[0]; !cand.Available || cand.ConsecutiveFailures != 0 {
		t.Fatalf("candidate penalised: %+v", cand)
	}
}

func TestHourlyCapErrorWithoutHook(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	SetQuotaHook(nil)
	h.web.setReplies(hourlyCapReply())
	_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	var capErr *HourlyCapError
	if !errors.As(err, &capErr) {
		t.Fatalf("error = %T %v, want *HourlyCapError", err, err)
	}
	want := h.clock.Now().Add(60 * time.Minute)
	if capErr.Applied || capErr.AccountKey != "acc-1" || !capErr.ResetAt.Equal(want) {
		t.Fatalf("error = %+v, want unapplied reset at %v", capErr, want)
	}
	assertHourlyCapSignals(t, err, 60*time.Minute)

	// A plain 429 without the detail text keeps the existing mapping.
	h.web.setReplies(fakeReply{status: http.StatusTooManyRequests, body: `{"detail":"slow down"}`})
	_, err = h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if errors.As(err, &capErr) {
		t.Fatalf("plain 429 mapped to HourlyCapError: %v", err)
	}
}

func assertHourlyCapSignals(t *testing.T, err error, wantRetry time.Duration) {
	t.Helper()
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v", err)
	}
	var quota interface {
		QuotaDetail() (cliproxyexecutor.QuotaDetail, bool)
	}
	if !errors.As(err, &quota) {
		t.Fatal("no QuotaDetail")
	}
	detail, ok := quota.QuotaDetail()
	if !ok || detail.ReasonCode != cliproxyauth.WebTextHourlyCapReason || detail.ResetAt.IsZero() {
		t.Fatalf("quota detail = %+v ok=%v", detail, ok)
	}
	var retry interface{ RetryAfter() *time.Duration }
	if !errors.As(err, &retry) || retry.RetryAfter() == nil || *retry.RetryAfter() != wantRetry {
		t.Fatalf("RetryAfter = %v, want %v", retry, wantRetry)
	}
	var signal cliproxyauth.WebTextCapSignal
	if !errors.As(err, &signal) || signal.WebTextCapAccountKey() != "acc-1" {
		t.Fatal("not a WebTextCapSignal")
	}
	var local interface{ IsLocalTerminal() bool }
	if errors.As(err, &local) {
		t.Fatal("HourlyCapError must not be local terminal")
	}
	var scoped interface{ IsRequestScoped() bool }
	if errors.As(err, &scoped) {
		t.Fatal("HourlyCapError must not be request scoped")
	}
	text := err.Error()
	for _, fragment := range bannedMessageFragments {
		if containsFold(text, fragment) {
			t.Fatalf("error text contains %q: %s", fragment, text)
		}
	}
	if !containsFold(text, "rate_limit_exceeded") {
		t.Fatalf("error text = %s", text)
	}
}

func containsFold(s, sub string) bool {
	return strings.Contains(strings.ToLower(s), strings.ToLower(sub))
}

func TestReservationFailureReleasesProbe(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	disableCandidate(t, h)
	hook := newFakeQuotaHook(t, 0)
	callsBefore := h.web.calls()

	_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	var capacity cliproxyexecutor.CapacityError
	if !errors.As(err, &capacity) || !capacity.AccountBusy() {
		t.Fatalf("error = %v, want AccountBusy", err)
	}
	var status interface{ StatusCode() int }
	if !errors.As(err, &status) || status.StatusCode() != http.StatusTooManyRequests {
		t.Fatalf("status = %v", err)
	}
	if h.web.calls() != callsBefore {
		t.Fatal("reservation failure must not reach upstream")
	}
	if _, _, _, fails := hook.counts(); fails != 1 {
		t.Fatalf("reservation failures = %d", fails)
	}
	if cand := Snapshot().Aliases[0].Candidates[0]; cand.NextProbeAt == nil || cand.NextProbeAt.After(h.clock.Now()) {
		t.Fatalf("probe not released: %+v", cand)
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatalf("slots leaked: %d", slotsHeld(h.auth.ID))
	}

	// With room again the next request probes model-a.
	hook.mu.Lock()
	hook.cap = 10
	hook.mu.Unlock()
	h.web.mu.Lock()
	h.web.reply = func(_ int, model string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "ok", model))}
	}
	h.web.mu.Unlock()
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[len(got)-1] != "model-a" {
		t.Fatalf("probe not retried: %v", got)
	}
}

func TestReservationRaceForLastSlot(t *testing.T) {
	const otherAlias = "gpt-6-web-b"
	wt := webTextConfig(defaultCandidate())
	wt.Models = append(wt.Models, config.WebTextModel{Alias: otherAlias, Candidates: []config.WebTextCandidate{defaultCandidate()}})
	h := newHarness(t, wt)
	SetEffectiveAliases(wt, []string{testAlias, otherAlias})
	hook := newFakeQuotaHook(t, 1)
	// Every request gets its own Auth object, as the conductor hands out
	// clones; two credentials share the upstream account acc-1.
	newAuth := func(id, token string) *cliproxyauth.Auth {
		return &cliproxyauth.Auth{ID: id, Provider: "codex", Metadata: map[string]any{
			"access_token": token, "account_id": "acc-1",
		}}
	}

	type run struct {
		auth  *cliproxyauth.Auth
		alias string
	}
	runs := []run{
		{newAuth("auth-1", "oauth-token"), testAlias},
		{newAuth("auth-2", "other-token"), otherAlias},
		{newAuth("auth-1", "oauth-token"), otherAlias},
		{newAuth("auth-2", "other-token"), testAlias},
	}
	start := make(chan struct{})
	errs := make([]error, len(runs))
	var wg sync.WaitGroup
	for i, r := range runs {
		wg.Add(1)
		go func(i int, r run) {
			defer wg.Done()
			payload := `{"model":"` + r.alias + `","input":"Say hello"}`
			req := cliproxyexecutor.Request{Model: r.alias, Payload: []byte(payload), Format: sdktranslator.FormatOpenAIResponse}
			opts := cliproxyexecutor.Options{SourceFormat: sdktranslator.FormatOpenAIResponse, OriginalRequest: []byte(payload)}
			<-start
			_, errs[i] = h.exec.Execute(context.Background(), r.auth, req, opts)
		}(i, r)
	}
	close(start)
	wg.Wait()

	successes, busy := 0, 0
	for i, err := range errs {
		var capacity cliproxyexecutor.CapacityError
		switch {
		case err == nil:
			successes++
		case errors.As(err, &capacity) && capacity.AccountBusy():
			busy++
		default:
			t.Fatalf("run %d: unexpected error %v", i, err)
		}
	}
	if successes != 1 || busy != len(runs)-1 {
		t.Fatalf("successes=%d busy=%d", successes, busy)
	}
	if h.web.calls() != 1 {
		t.Fatalf("upstream sends = %d, want 1", h.web.calls())
	}
	if _, commits, releases, _ := hook.counts(); commits != 1 || releases != 0 {
		t.Fatalf("commits=%d releases=%d", commits, releases)
	}
}
