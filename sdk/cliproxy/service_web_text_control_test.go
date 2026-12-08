package cliproxy

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
)

// newDiscoveryTestService returns a service with one usable codex OAuth
// account and an active web-text config.
func newDiscoveryTestService(t *testing.T) (*Service, *config.Config) {
	t.Helper()
	cfg := webTextTestConfig("web-a")
	manager := coreauth.NewManager(nil, nil, nil)
	service := &Service{cfg: cfg, coreManager: manager}
	service.applyWebTextConfig(cfg)
	if _, errRegister := manager.Register(context.Background(), codexOAuthTestAuth("wt-round")); errRegister != nil {
		t.Fatalf("register: %v", errRegister)
	}
	webTextDiscoveryPick = func(int) int { return 0 }
	return service, cfg
}

// installTestLoop attaches a discovery loop without starting its goroutine.
func installTestLoop(service *Service, ctx context.Context) *webTextDiscoveryLoop {
	loopCtx, cancel := context.WithCancel(ctx)
	loop := &webTextDiscoveryLoop{ctx: loopCtx, cancel: cancel, done: make(chan struct{}), trigger: make(chan struct{}, 1)}
	st := service.webText()
	st.mu.Lock()
	st.discovery = loop
	st.discoveryInterval = time.Hour
	st.mu.Unlock()
	return loop
}

func recentRounds(service *Service) []webtext.DiscoveryRound {
	st := service.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]webtext.DiscoveryRound(nil), st.recentRounds...)
}

func waitFor(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func TestWebTextTriggerWithoutLoopIsRejected(t *testing.T) {
	stubWebTextHooks(t)
	service := &Service{cfg: webTextTestConfig("web-a")}
	if round, ok := service.triggerWebTextDiscovery(); ok || round != 0 {
		t.Fatalf("trigger without loop = (%d, %v), want (0, false)", round, ok)
	}
	if round, ok := (serviceWebTextControl{s: service}).TriggerDiscovery(); ok || round != 0 {
		t.Fatalf("control trigger without loop = (%d, %v), want (0, false)", round, ok)
	}
}

func TestWebTextTriggerBeforeFirstRoundRunsOnce(t *testing.T) {
	published := stubWebTextHooks(t)
	service, _ := newDiscoveryTestService(t)
	var calls atomic.Int32
	webTextRunDiscovery = func(context.Context, webimage.Credentials, string) error {
		calls.Add(1)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loop := installTestLoop(service, ctx)

	round, ok := service.triggerWebTextDiscovery()
	if !ok || round != 1 {
		t.Fatalf("trigger = (%d, %v), want (1, true)", round, ok)
	}
	if again, _ := service.triggerWebTextDiscovery(); again != round {
		t.Fatalf("repeat trigger = %d, want the queued round %d", again, round)
	}
	published.mu.Lock()
	if published.discovery.State != webtext.DiscoveryStateQueued || published.discovery.CurrentRound != 1 {
		t.Fatalf("published state = %+v, want queued round 1", published.discovery)
	}
	published.mu.Unlock()

	waited := make(chan struct{})
	var pending int
	webTextDiscoveryWait = func(waitCtx context.Context, _ time.Duration, trigger <-chan struct{}) bool {
		pending = len(trigger)
		close(waited)
		<-waitCtx.Done()
		return false
	}
	go func() {
		defer close(loop.done)
		service.runWebTextDiscovery(loop.ctx, time.Hour, loop)
	}()
	waitFor(t, waited, "first wait")
	if pending != 0 {
		t.Fatalf("stale trigger signal left after the claimed round: %d", pending)
	}
	if got := calls.Load(); got != 1 {
		t.Fatalf("upstream calls = %d, want 1", got)
	}
	recent := recentRounds(service)
	if len(recent) != 1 || recent[0].Round != 1 || recent[0].Outcome != webtext.DiscoveryOutcomeSucceeded {
		t.Fatalf("recent = %+v, want round 1 succeeded", recent)
	}
	published.mu.Lock()
	if published.discovery.State != webtext.DiscoveryStateIdle || published.discovery.LatestRound != 1 || !published.discovery.LoopRunning {
		t.Fatalf("published state = %+v, want idle, latest 1, loop running", published.discovery)
	}
	published.mu.Unlock()
	loop.cancel()
	<-loop.done
}

func TestWebTextTimerAndTriggerReadyClaimOneRound(t *testing.T) {
	stubWebTextHooks(t)
	service, _ := newDiscoveryTestService(t)
	var calls atomic.Int32
	webTextRunDiscovery = func(context.Context, webimage.Credentials, string) error {
		calls.Add(1)
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	loop := installTestLoop(service, ctx)

	var waits atomic.Int32
	secondWait := make(chan struct{})
	var pendingAtSecondWait int
	var triggered uint64
	webTextDiscoveryWait = func(waitCtx context.Context, _ time.Duration, trigger <-chan struct{}) bool {
		switch waits.Add(1) {
		case 1:
			// A manual trigger arrives while the timer also expires: both are
			// ready, and the timer wins the select.
			triggered, _ = service.triggerWebTextDiscovery()
			return true
		case 2:
			pendingAtSecondWait = len(trigger)
			close(secondWait)
		}
		<-waitCtx.Done()
		return false
	}
	go func() {
		defer close(loop.done)
		service.runWebTextDiscovery(loop.ctx, time.Hour, loop)
	}()
	waitFor(t, secondWait, "second wait")
	if triggered != 2 {
		t.Fatalf("triggered round = %d, want 2", triggered)
	}
	if got := calls.Load(); got != 2 {
		t.Fatalf("upstream calls = %d, want 2 (first round + one claimed round)", got)
	}
	if pendingAtSecondWait != 0 {
		t.Fatal("stale trigger signal must be dropped after its round was claimed by the timer")
	}
	recent := recentRounds(service)
	if len(recent) != 2 || recent[0].Round != 2 || recent[1].Round != 1 {
		t.Fatalf("recent = %+v, want rounds [2 1]", recent)
	}
	st := service.webText()
	st.mu.Lock()
	latest := st.roundSeq
	st.mu.Unlock()
	if latest != 2 {
		t.Fatalf("latest round = %d, want 2 (no extra round)", latest)
	}
	loop.cancel()
	<-loop.done
}

func TestWebTextRebuildCancelsRunningAndQueuedRoundsWithMonotonicIDs(t *testing.T) {
	published := stubWebTextHooks(t)
	service, cfg := newDiscoveryTestService(t)
	started := make(chan string, 8)
	webTextRunDiscovery = func(ctx context.Context, _ webimage.Credentials, _ string) error {
		started <- "run"
		<-ctx.Done()
		return ctx.Err()
	}
	webTextDiscoveryWait = func(waitCtx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		<-waitCtx.Done()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.startWebTextDiscovery(ctx)
	waitFor(t, chanOf(started), "first round")

	// A trigger while round 1 runs returns the running round.
	if round, ok := service.triggerWebTextDiscovery(); !ok || round != 1 {
		t.Fatalf("trigger during round 1 = (%d, %v), want (1, true)", round, ok)
	}

	// Changing the interval rebuilds the loop mid-round.
	rebuilt := *cfg
	rebuilt.WebText.DiscoveryInterval = "45m"
	service.cfgMu.Lock()
	service.cfg = &rebuilt
	service.cfgMu.Unlock()
	service.syncWebTextDiscovery(&rebuilt)
	waitFor(t, chanOf(started), "first round of the rebuilt loop")

	recent := recentRounds(service)
	if len(recent) != 1 || recent[0].Round != 1 || recent[0].Outcome != webtext.DiscoveryOutcomeCancelled {
		t.Fatalf("recent after rebuild = %+v, want round 1 cancelled", recent)
	}
	published.mu.Lock()
	if published.discovery.CurrentRound != 2 || published.discovery.State != webtext.DiscoveryStateRunning {
		t.Fatalf("published state = %+v, want round 2 running", published.discovery)
	}
	published.mu.Unlock()

	service.stopWebTextDiscovery()
	recent = recentRounds(service)
	if len(recent) != 2 || recent[0].Round != 2 || recent[0].Outcome != webtext.DiscoveryOutcomeCancelled {
		t.Fatalf("recent after stop = %+v, want round 2 cancelled first", recent)
	}
	published.mu.Lock()
	if published.discovery.LoopRunning || published.discovery.State != webtext.DiscoveryStateIdle || published.discovery.CurrentRound != 0 {
		t.Fatalf("published state after stop = %+v, want idle without loop", published.discovery)
	}
	published.mu.Unlock()

	// A restarted loop keeps allocating new ids.
	service.startWebTextDiscovery(ctx)
	waitFor(t, chanOf(started), "first round after restart")
	published.mu.Lock()
	if published.discovery.CurrentRound != 3 {
		t.Fatalf("round after restart = %d, want 3", published.discovery.CurrentRound)
	}
	published.mu.Unlock()
	service.stopWebTextDiscovery()
}

func TestWebTextStopCancelsQueuedRound(t *testing.T) {
	stubWebTextHooks(t)
	service, _ := newDiscoveryTestService(t)
	webTextRunDiscovery = func(context.Context, webimage.Credentials, string) error {
		return errors.New("boom")
	}
	waiting := make(chan struct{}, 4)
	webTextDiscoveryWait = func(waitCtx context.Context, _ time.Duration, _ <-chan struct{}) bool {
		waiting <- struct{}{}
		<-waitCtx.Done()
		return false
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	service.startWebTextDiscovery(ctx)
	waitFor(t, chanOf(waiting), "wait after round 1")
	round, ok := service.triggerWebTextDiscovery()
	if !ok || round != 2 {
		t.Fatalf("trigger = (%d, %v), want (2, true)", round, ok)
	}
	service.stopWebTextDiscovery()
	recent := recentRounds(service)
	if len(recent) != 2 || recent[0].Round != 2 || recent[0].Outcome != webtext.DiscoveryOutcomeCancelled ||
		recent[1].Round != 1 || recent[1].Outcome != webtext.DiscoveryOutcomeFailed {
		t.Fatalf("recent = %+v, want [2 cancelled, 1 failed]", recent)
	}
	if _, okAfter := service.triggerWebTextDiscovery(); okAfter {
		t.Fatal("trigger after stop must be rejected")
	}
}

func TestWebTextRecentRoundsBounded(t *testing.T) {
	st := &webTextState{}
	for i := 1; i <= 20; i++ {
		st.addWebTextRoundLocked(uint64(i), webtext.DiscoveryOutcomeSucceeded)
	}
	if len(st.recentRounds) != webtext.DiscoveryRecentLimit || st.recentRounds[0].Round != 20 {
		t.Fatalf("recent = %d entries, newest %d", len(st.recentRounds), st.recentRounds[0].Round)
	}
}

func TestWebTextValidateAliasesIgnoresActivation(t *testing.T) {
	published := stubWebTextHooks(t)
	cfg := webTextTestConfig("auto", "web-ok")
	cfg.WebText.Enabled = false
	cfg.OAuthModelAlias = map[string][]internalconfig.OAuthModelAlias{"codex": {{Name: "gpt-x", Alias: "web-ok"}}}
	service := &Service{cfg: cfg}
	dropped := serviceWebTextControl{s: service}.ValidateAliases(cfg)
	if _, ok := dropped["auto"]; !ok {
		t.Fatalf("dropped = %v, want auto", dropped)
	}
	if _, ok := dropped["web-ok"]; !ok {
		t.Fatalf("dropped = %v, want web-ok (oauth-model-alias conflict)", dropped)
	}

	// Publication reports dropped aliases only while the line is active.
	service.applyWebTextConfig(cfg)
	published.mu.Lock()
	if published.dropped != nil {
		t.Fatalf("inactive line published dropped = %v, want nil", published.dropped)
	}
	published.mu.Unlock()
	cfg.WebText.Enabled = true
	service.applyWebTextConfig(cfg)
	published.mu.Lock()
	if _, ok := published.dropped["auto"]; !ok {
		t.Fatalf("active line published dropped = %v, want auto", published.dropped)
	}
	published.mu.Unlock()
}

func TestWebTextAppliedETagPublishedOnlyAfterFullApply(t *testing.T) {
	published := stubWebTextHooks(t)
	service := &Service{cfg: &config.Config{}}
	next := webTextTestConfig("web-a")
	want := internalconfig.WebTextConfigETag(next.WebText)

	ctx, cancel := context.WithCancel(context.Background())
	service.applyPprofConfigContextFn = func(context.Context, *config.Config) bool {
		published.mu.Lock()
		defer published.mu.Unlock()
		if len(published.etags) != 0 {
			t.Errorf("etag published before the apply completed: %v", published.etags)
		}
		cancel()
		return true
	}
	if service.applyConfigRuntime(ctx, service.commitConfigUpdate(next), false) {
		t.Fatal("cancelled apply must report failure")
	}
	published.mu.Lock()
	if len(published.etags) != 0 {
		t.Fatalf("cancelled apply published etag %v", published.etags)
	}
	published.mu.Unlock()

	service.applyPprofConfigContextFn = func(context.Context, *config.Config) bool {
		published.mu.Lock()
		defer published.mu.Unlock()
		if len(published.etags) != 0 {
			t.Errorf("etag published before the apply completed: %v", published.etags)
		}
		return true
	}
	if !service.applyConfigRuntime(context.Background(), service.commitConfigUpdate(next), false) {
		t.Fatal("apply failed")
	}
	published.mu.Lock()
	defer published.mu.Unlock()
	if published.etag != want || len(published.etags) != 1 {
		t.Fatalf("applied etags = %v, want [%s]", published.etags, want)
	}
}

func TestWebTextStartupETagSkippedAfterReloadCommit(t *testing.T) {
	published := stubWebTextHooks(t)
	cfg := webTextTestConfig("web-a")
	service := &Service{cfg: cfg}
	service.publishStartupWebTextETag()
	published.mu.Lock()
	if published.etag != internalconfig.WebTextConfigETag(cfg.WebText) {
		t.Fatalf("startup etag = %q", published.etag)
	}
	published.etags = nil
	published.mu.Unlock()

	service.commitConfigUpdate(webTextTestConfig("web-b"))
	service.publishStartupWebTextETag()
	published.mu.Lock()
	defer published.mu.Unlock()
	if len(published.etags) != 0 {
		t.Fatalf("startup etag published after a reload commit: %v", published.etags)
	}
}

// chanOf adapts a string channel to a signal channel for waitFor.
func chanOf[T any](ch <-chan T) <-chan struct{} {
	out := make(chan struct{})
	go func() {
		<-ch
		close(out)
	}()
	return out
}

func TestWebTextSyncFromStaleConfigFollowsLatestCommit(t *testing.T) {
	stubWebTextHooks(t)
	service, cfg := newDiscoveryTestService(t)
	calls := make(chan struct{}, 8)
	webTextRunDiscovery = func(context.Context, webimage.Credentials, string) error {
		calls <- struct{}{}
		return nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	st := service.webText()
	st.mu.Lock()
	st.runCtx = ctx
	st.mu.Unlock()

	// Startup captured the enabled config, then a reload committed and synced
	// a disabled one before the startup sync ran.
	stale := cfg
	disabled := *cfg
	disabled.WebText.Enabled = false
	service.cfgMu.Lock()
	service.cfg = &disabled
	service.cfgMu.Unlock()
	service.syncWebTextDiscovery(&disabled)
	service.syncWebTextDiscovery(stale)

	st.mu.Lock()
	running := st.discovery != nil
	st.mu.Unlock()
	if running {
		service.stopWebTextDiscovery()
		t.Fatal("a sync with a stale enabled config started discovery after the line was disabled")
	}
	select {
	case <-calls:
		t.Fatal("discovery called the upstream after the line was disabled")
	default:
	}
}
