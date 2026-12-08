package cliproxy

import (
	"context"
	"math/rand/v2"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/api/handlers"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/config"
	log "github.com/sirupsen/logrus"
)

// webTextThinkingLevels are the reasoning levels registered on web-text aliases,
// so the thinking pipeline keeps the request effort and "(level)" suffixes.
var webTextThinkingLevels = []string{"none", "minimal", "low", "medium", "high", "xhigh"}

// webTextDiscoveryRetryInterval is the retry period before the first
// successful discovery and the base of the failure backoff.
const webTextDiscoveryRetryInterval = time.Minute

// webTextNativeCodexCatalogs returns every native codex catalog (all plans,
// including builtins); tests replace it.
var webTextNativeCodexCatalogs = func() [][]*ModelInfo {
	return [][]*ModelInfo{
		registry.GetCodexProModels(),
		registry.GetCodexPlusModels(),
		registry.GetCodexTeamModels(),
		registry.GetCodexFreeModels(),
	}
}

// Package hooks for the webtext line; tests replace them.
var (
	webTextPublishAliases    = webtext.SetEffectiveAliases
	webTextSetInactiveReason = webtext.SetInactiveReason
	webTextRunDiscovery      = webtext.RunDiscovery
	webTextSetDropped        = webtext.SetDroppedAliases
	webTextSetDiscoveryState = webtext.SetDiscoveryState
	webTextSetAppliedETag    = webtext.SetAppliedConfigETag
	// webTextBeforeRegistrationWrite runs right before a model registration
	// carrying web-text aliases is written; tests pause there.
	webTextBeforeRegistrationWrite = func(string) {}
	// webTextAfterPublicationCompute runs after a callback computed its
	// publication and before it takes publishMu; tests pause there.
	webTextAfterPublicationCompute = func() {}
)

// webTextState is the service-owned state of the web text line.
type webTextState struct {
	mu sync.Mutex
	// publishMu serializes publication of the activation and alias set, so a
	// computation made stale by a concurrent config reload is never published
	// after the newer one. Codex OAuth registry writes also hold it, so they
	// always carry the alias set published at the moment of writing.
	publishMu sync.Mutex
	// syncMu serializes discovery loop start/stop decisions (startup and
	// every config apply), so a decision made from an older config can never
	// run after one made from a newer config.
	syncMu sync.Mutex
	// active and aliases are the last published activation and effective alias set.
	active    bool
	published bool
	aliases   []string
	// pluginAPIKeyModels records the model IDs plugins published to codex API-key auths.
	pluginAPIKeyModels map[string][]string
	// inputsVersion counts changes to the inputs of the alias computation that
	// a computation cannot otherwise detect under publishMu: the committed
	// config pointer, plugin API-key model records, provider-level plugin
	// models (plugin model syncs) and native codex catalog refreshes. Every change bumps it before the alias set is recomputed, and
	// a computation is published only if the version is unchanged since it
	// started; otherwise it is redone.
	inputsVersion atomic.Uint64
	// discovery is the running discovery loop, if any.
	discovery         *webTextDiscoveryLoop
	discoveryInterval time.Duration
	runCtx            context.Context
	// roundSeq allocates discovery round ids; it is service-level, so ids stay
	// monotonic across loop rebuilds.
	roundSeq uint64
	// recentRounds are the latest terminal round results, newest first.
	recentRounds []webtext.DiscoveryRound
}

// bumpWebTextInputs records a change to an input of the alias computation.
func (s *Service) bumpWebTextInputs() {
	if s == nil {
		return
	}
	s.webText().inputsVersion.Add(1)
}

func (s *Service) webText() *webTextState {
	s.webTextOnce.Do(func() {
		s.webTextStateValue = &webTextState{}
	})
	return s.webTextStateValue
}

// effectiveWebTextAliases returns a copy of the current effective alias set.
func (s *Service) effectiveWebTextAliases() []string {
	if s == nil {
		return nil
	}
	st := s.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	return append([]string(nil), st.aliases...)
}

func webTextModelKey(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	base := strings.TrimSpace(thinking.ParseSuffix(name).ModelName)
	if base == "" {
		base = name
	}
	return strings.ToLower(base)
}

// webTextConflictNames collects every name a web-text alias must not shadow,
// keyed by webTextModelKey, with a human-readable source for warnings.
func (s *Service) webTextConflictNames(cfg *config.Config) map[string]string {
	out := make(map[string]string)
	add := func(name, source string) {
		key := webTextModelKey(name)
		if key == "" {
			return
		}
		if _, exists := out[key]; !exists {
			out[key] = source
		}
	}
	for _, models := range webTextNativeCodexCatalogs() {
		for _, model := range models {
			if model != nil {
				add(model.ID, "codex native model")
			}
		}
	}
	add("auto", "reserved model name")
	if cfg != nil {
		for i := range cfg.CodexKey {
			for _, model := range cfg.CodexKey[i].Models {
				add(model.Name, "codex-api-key model")
				add(model.Alias, "codex-api-key model alias")
			}
			// The exact IDs codex API-key registration publishes, account prefix forms included.
			entry := &cfg.CodexKey[i]
			models := applyExcludedModels(buildCodexConfigModels(entry), entry.ExcludedModels)
			models = s.appendPluginModels("codex", models)
			for _, model := range applyModelPrefixes(models, strings.TrimSpace(entry.Prefix), cfg.ForceModelPrefix) {
				if model != nil {
					add(model.ID, "codex-api-key model")
				}
			}
		}
		for _, entry := range cfg.OAuthModelAlias["codex"] {
			add(entry.Alias, "oauth-model-alias.codex alias")
		}
		webImageModels := cfg.WebImageModels
		if len(webImageModels) == 0 {
			webImageModels = []string{internalconfig.DefaultWebImageModel}
		}
		for _, name := range webImageModels {
			add(name, "web-image-models name")
		}
	}
	for _, model := range s.pluginModelsForProvider("codex") {
		if model != nil {
			add(model.ID, "plugin codex model")
		}
	}
	st := s.webText()
	st.mu.Lock()
	for _, ids := range st.pluginAPIKeyModels {
		for _, id := range ids {
			add(id, "plugin codex API key model")
		}
	}
	st.mu.Unlock()
	return out
}

// computeWebTextAliases returns the effective web-text alias set for cfg and
// the dropped aliases with their conflict source.
func (s *Service) computeWebTextAliases(cfg *config.Config) (aliases []string, dropped map[string]string) {
	if cfg == nil {
		return nil, nil
	}
	conflicts := s.webTextConflictNames(cfg)
	dropped = make(map[string]string)
	seen := make(map[string]struct{})
	for _, model := range cfg.WebText.Models {
		alias := strings.TrimSpace(model.Alias)
		key := webTextModelKey(alias)
		if key == "" || len(model.Candidates) == 0 {
			continue
		}
		if thinking.ParseSuffix(alias).HasSuffix {
			// Normalize drops these; guard configs that bypassed it so every
			// level indexes the same plain base name.
			dropped[alias] = "thinking suffix (aliases must be plain base names)"
			continue
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		if source, conflict := conflicts[key]; conflict {
			dropped[alias] = source
			continue
		}
		if handlers.IsTextEntryImageOnlyModel(alias) {
			dropped[alias] = "image-only model name"
			continue
		}
		aliases = append(aliases, alias)
	}
	return aliases, dropped
}

// webTextPublication is the web-text activation and alias set computed for a config.
type webTextPublication struct {
	active  bool
	reason  string
	aliases []string
	dropped map[string]string
}

// computeWebTextPublication computes the web-text activation and effective
// alias set for cfg without publishing anything.
func (s *Service) computeWebTextPublication(cfg *config.Config) webTextPublication {
	active, reason := internalconfig.WebTextActive(cfg)
	pub := webTextPublication{active: active, reason: reason}
	if active {
		pub.aliases, pub.dropped = s.computeWebTextAliases(cfg)
	}
	if !active && !cfg.WebText.Enabled {
		pub.reason = "web-text.enabled is false"
	}
	return pub
}

// applyWebTextConfig recomputes the web-text activation and effective alias set
// for cfg and publishes them to the webtext executor, the scheduler quota domain
// and the handlers. It reports whether the published alias set or activation
// changed, so callers can re-register codex models.
func (s *Service) applyWebTextConfig(cfg *config.Config) bool {
	if s == nil || cfg == nil {
		return false
	}
	st := s.webText()
	for {
		version := st.inputsVersion.Load()
		pub := s.computeWebTextPublication(cfg)
		st.publishMu.Lock()
		if st.inputsVersion.Load() != version {
			// An input changed during the computation: redo it.
			st.publishMu.Unlock()
			continue
		}
		changed := s.publishWebText(cfg, pub)
		st.publishMu.Unlock()
		return changed
	}
}

// applyCurrentWebTextConfig is applyWebTextConfig for the latest committed
// config. Callbacks that are not part of a config reload (model catalog
// refresh, plugin model changes) use it: a computation whose config was
// replaced, or whose other inputs changed (inputsVersion), before publication
// is discarded and redone from the current inputs.
func (s *Service) applyCurrentWebTextConfig() bool {
	if s == nil {
		return false
	}
	st := s.webText()
	for {
		version := st.inputsVersion.Load()
		cfg := s.currentConfig()
		pub := s.computeWebTextPublication(cfg)
		webTextAfterPublicationCompute()
		st.publishMu.Lock()
		if !s.isCurrentConfig(cfg) || st.inputsVersion.Load() != version {
			st.publishMu.Unlock()
			continue
		}
		changed := s.publishWebText(cfg, pub)
		st.publishMu.Unlock()
		return changed
	}
}

// applyWebTextAfterPluginModelSync recomputes the effective alias set after a
// plugin model sync may have changed the provider-level plugin codex models.
// It must not be called while holding publishMu or cfgMu.
func (s *Service) applyWebTextAfterPluginModelSync() bool {
	if s == nil {
		return false
	}
	s.bumpWebTextInputs()
	return s.applyCurrentWebTextConfig()
}

// isCurrentConfig reports whether cfg is still the committed config.
func (s *Service) isCurrentConfig(cfg *config.Config) bool {
	s.cfgMu.RLock()
	defer s.cfgMu.RUnlock()
	return s.cfg == nil || s.cfg == cfg
}

// publishWebText publishes pub; the caller holds publishMu.
func (s *Service) publishWebText(cfg *config.Config, pub webTextPublication) bool {
	active, aliases := pub.active, pub.aliases
	if active {
		names := make([]string, 0, len(pub.dropped))
		for alias := range pub.dropped {
			names = append(names, alias)
		}
		sort.Strings(names)
		for _, alias := range names {
			log.Warnf("web-text: alias %q dropped: it conflicts with a %s", alias, pub.dropped[alias])
		}
		if cfg.RequestLog {
			log.Warn("web-text: request-log is enabled; web text conversation content will be written to request logs")
		}
	} else if cfg.WebText.Enabled {
		log.Warnf("web-text: line inactive: %s", pub.reason)
	}

	handlers.SetWebTextErrorStatus(cfg.WebText.ErrorStatus)
	if active {
		webTextSetInactiveReason("")
	} else {
		webTextSetInactiveReason(pub.reason)
	}
	webTextPublishAliases(cfg.WebText, aliases)
	if active {
		webTextSetDropped(pub.dropped)
	} else {
		webTextSetDropped(nil)
	}
	coreauth.SetCodexWebTextModels(aliases)

	st := s.webText()
	st.mu.Lock()
	changed := !st.published || st.active != active || !equalFoldStringSlices(st.aliases, aliases)
	st.published = true
	st.active = active
	st.aliases = append([]string(nil), aliases...)
	st.mu.Unlock()
	if changed {
		resetWebTextAliasWarnings()
	}
	return changed
}

func equalFoldStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !strings.EqualFold(a[i], b[i]) {
			return false
		}
	}
	return true
}

// webTextAliasModels returns the registry entries for the effective web-text
// aliases after excluded patterns are applied. Only codex OAuth credentials
// carry them, always under the base alias (no account prefix forms).
func (s *Service) webTextAliasModels(provider, authKind string, excluded []string) []*ModelInfo {
	if s == nil || !webTextAuthCarriesAliases(provider, authKind) {
		return nil
	}
	aliases := s.effectiveWebTextAliases()
	if len(aliases) == 0 {
		return nil
	}
	models := make([]*ModelInfo, 0, len(aliases))
	for _, alias := range aliases {
		models = append(models, &ModelInfo{
			ID:          alias,
			Object:      "model",
			OwnedBy:     "openai",
			Type:        "openai",
			DisplayName: alias,
			Thinking:    &registry.ThinkingSupport{Levels: append([]string(nil), webTextThinkingLevels...)},
		})
	}
	return applyExcludedModels(models, excluded)
}

// webTextAuthCarriesAliases reports whether credentials of provider and
// authKind carry the web-text aliases (codex OAuth only).
func webTextAuthCarriesAliases(provider, authKind string) bool {
	return strings.EqualFold(strings.TrimSpace(provider), "codex") && authKind == coreauth.AuthKindOAuth
}

// writeModelRegistrationWithWebText writes the model registration of a:
// models plus, for codex OAuth credentials, the effective web-text aliases.
// For those credentials the alias set is read and the registry written while
// holding publishMu, so a write always carries the alias set published at that
// moment; a later publication that changes the set re-registers them. Lock
// order is publishMu -> webTextState.mu / registry; publication never takes
// the registry lock and registry hooks run asynchronously. It reports whether
// a registration was written (false: the client was unregistered).
func (s *Service) writeModelRegistrationWithWebText(a *coreauth.Auth, key, provider, authKind string, excluded []string, models []*ModelInfo) bool {
	webTextBeforeRegistrationWrite(a.ID)
	if webTextAuthCarriesAliases(provider, authKind) {
		st := s.webText()
		st.publishMu.Lock()
		defer st.publishMu.Unlock()
	}
	webTextModels := s.webTextAliasModels(provider, authKind, excluded)
	if len(models) > 0 || len(webTextModels) > 0 {
		s.registerResolvedModelsForAuth(a, key, appendWebTextAliasModels(models, webTextModels))
		return true
	}
	GlobalModelRegistry().UnregisterClient(a.ID)
	return false
}

// appendWebTextAliasModels appends web alias models that are not already present.
func appendWebTextAliasModels(models, webModels []*ModelInfo) []*ModelInfo {
	if len(webModels) == 0 {
		return models
	}
	seen := make(map[string]struct{}, len(models))
	for _, model := range models {
		if model != nil {
			seen[strings.ToLower(strings.TrimSpace(model.ID))] = struct{}{}
		}
	}
	out := append([]*ModelInfo(nil), models...)
	for _, model := range webModels {
		key := strings.ToLower(strings.TrimSpace(model.ID))
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		out = append(out, model)
	}
	return out
}

// webTextAliasWarnings deduplicates alias-conflict warnings per published alias set.
var webTextAliasWarnings struct {
	mu   sync.Mutex
	seen map[string]struct{}
}

func resetWebTextAliasWarnings() {
	webTextAliasWarnings.mu.Lock()
	webTextAliasWarnings.seen = nil
	webTextAliasWarnings.mu.Unlock()
}

// filterWebTextAliasConflicts drops codex OAuth alias entries that name an
// effective web-text alias and warns once per entry. It shares its rule with
// runtime alias resolution (coreauth.FilterWebTextAliasConflicts), so model
// registration and request routing always agree.
func filterWebTextAliasConflicts(channel, source string, aliases []config.OAuthModelAlias) []config.OAuthModelAlias {
	kept, ignored := coreauth.FilterWebTextAliasConflicts(channel, aliases)
	if len(ignored) == 0 {
		return kept
	}
	var fresh []config.OAuthModelAlias
	webTextAliasWarnings.mu.Lock()
	if webTextAliasWarnings.seen == nil {
		webTextAliasWarnings.seen = make(map[string]struct{})
	}
	for _, entry := range ignored {
		key := source + "\x00" + strings.ToLower(entry.Name) + "\x00" + strings.ToLower(entry.Alias)
		if _, done := webTextAliasWarnings.seen[key]; done {
			continue
		}
		webTextAliasWarnings.seen[key] = struct{}{}
		fresh = append(fresh, entry)
	}
	webTextAliasWarnings.mu.Unlock()
	for _, entry := range fresh {
		log.Warnf("web-text: ignoring %s entry %q -> %q: it names a web-text alias", source, entry.Name, entry.Alias)
	}
	return kept
}

// noteWebTextPluginAPIKeyModels records the models a plugin published to a
// codex API-key auth and, when they change, recomputes the effective alias
// set and re-registers codex OAuth models if it changed.
func (s *Service) noteWebTextPluginAPIKeyModels(authID string, models []*ModelInfo) {
	if s == nil || authID == "" {
		return
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		if model != nil && strings.TrimSpace(model.ID) != "" {
			ids = append(ids, strings.TrimSpace(model.ID))
		}
	}
	sort.Strings(ids)
	st := s.webText()
	st.mu.Lock()
	if equalFoldStringSlices(st.pluginAPIKeyModels[authID], ids) {
		st.mu.Unlock()
		return
	}
	if st.pluginAPIKeyModels == nil {
		st.pluginAPIKeyModels = make(map[string][]string)
	}
	st.pluginAPIKeyModels[authID] = ids
	st.inputsVersion.Add(1)
	st.mu.Unlock()
	if s.applyCurrentWebTextConfig() {
		go s.refreshCodexOAuthModelRegistrations(context.Background())
	}
}

// forgetWebTextPluginAPIKeyModels drops the plugin-published model record of
// authID (auth removed, disabled, or no longer served by a model-catalog
// plugin) and, when one existed, recomputes the effective alias set and
// re-registers codex OAuth models if it changed.
func (s *Service) forgetWebTextPluginAPIKeyModels(authID string) {
	if s == nil || authID == "" {
		return
	}
	st := s.webText()
	st.mu.Lock()
	if _, exists := st.pluginAPIKeyModels[authID]; !exists {
		st.mu.Unlock()
		return
	}
	delete(st.pluginAPIKeyModels, authID)
	st.inputsVersion.Add(1)
	st.mu.Unlock()
	if s.applyCurrentWebTextConfig() {
		go s.refreshCodexOAuthModelRegistrations(context.Background())
	}
}

// refreshCodexOAuthModelRegistrations re-registers models for every enabled
// codex OAuth credential, applying web alias additions and removals.
func (s *Service) refreshCodexOAuthModelRegistrations(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	var auths []*coreauth.Auth
	for _, auth := range s.coreManager.List() {
		if auth == nil || auth.Disabled || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthKind() == coreauth.AuthKindAPIKey {
			continue
		}
		auths = append(auths, auth)
	}
	s.registerModelsForAuthBatch(ctx, auths)
	s.warnWebTextProviderOverlap()
}

// warnWebTextProviderOverlap warns when a provider other than codex also
// registers an effective web-text alias; the web line takes precedence.
func (s *Service) warnWebTextProviderOverlap() {
	for _, alias := range s.effectiveWebTextAliases() {
		var others []string
		for _, provider := range util.GetProviderName(alias) {
			if !strings.EqualFold(provider, "codex") {
				others = append(others, provider)
			}
		}
		if len(others) > 0 {
			log.Warnf("web-text: alias %q is also registered by %v; requests for it are served by the web text line only", alias, others)
		}
	}
}

// ---------------------------------------------------------------------------
// Hidden-model discovery loop
// ---------------------------------------------------------------------------

type webTextDiscoveryOutcome int

const (
	webTextDiscoveryNoAuth webTextDiscoveryOutcome = iota
	webTextDiscoveryFailed
	webTextDiscoverySucceeded
)

// webTextDiscoverySchedule decides the delay before the next discovery attempt.
type webTextDiscoverySchedule struct {
	interval  time.Duration
	succeeded bool
	failures  int
}

func (sch *webTextDiscoverySchedule) next(outcome webTextDiscoveryOutcome) time.Duration {
	switch outcome {
	case webTextDiscoverySucceeded:
		sch.succeeded = true
		sch.failures = 0
		return sch.interval
	case webTextDiscoveryFailed:
		sch.failures++
		delay := webTextDiscoveryRetryInterval
		for i := 1; i < sch.failures && delay < sch.interval; i++ {
			delay *= 2
		}
		if delay > sch.interval {
			delay = sch.interval
		}
		return delay
	default:
		if sch.succeeded {
			return sch.interval
		}
		return webTextDiscoveryRetryInterval
	}
}

type webTextDiscoveryLoop struct {
	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// trigger wakes the loop for a queued manual round (capacity 1).
	trigger chan struct{}
	// queuedRound and runningRound are the round ids of this loop waiting to
	// run and running (0 = none); guarded by webTextState.mu.
	queuedRound  uint64
	runningRound uint64
}

func (l *webTextDiscoveryLoop) stop() {
	if l == nil {
		return
	}
	l.cancel()
	<-l.done
}

// webTextDiscoveryWait waits for d, a trigger signal or ctx cancellation. It
// returns false when ctx is done; tests replace it.
var webTextDiscoveryWait = func(ctx context.Context, d time.Duration, trigger <-chan struct{}) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	case <-trigger:
		return true
	}
}

// webTextDiscoveryPick chooses a random index in [0,n); tests replace it.
var webTextDiscoveryPick = func(n int) int { return rand.IntN(n) }

// startWebTextDiscovery records the service run context and starts the
// discovery loop when the web text line is active.
func (s *Service) startWebTextDiscovery(ctx context.Context) {
	if s == nil {
		return
	}
	st := s.webText()
	st.mu.Lock()
	st.runCtx = ctx
	st.mu.Unlock()
	s.syncWebTextDiscovery(s.currentConfig())
}

// syncWebTextDiscovery starts, stops or restarts the discovery loop to match
// the latest committed config (cfg when it is still current).
func (s *Service) syncWebTextDiscovery(cfg *config.Config) {
	if s == nil {
		return
	}
	s.webText().syncMu.Lock()
	defer s.webText().syncMu.Unlock()
	if latest := s.currentConfig(); latest != nil && !s.isCurrentConfig(cfg) {
		// A newer config was committed after the caller captured cfg; its
		// own sync may already have run, so follow it instead of cfg.
		cfg = latest
	}
	active, _ := internalconfig.WebTextActive(cfg)
	interval := time.Duration(0)
	if active {
		interval = cfg.WebText.DiscoveryIntervalDuration()
	}
	st := s.webText()
	st.mu.Lock()
	runCtx := st.runCtx
	current := st.discovery
	if runCtx == nil || (current != nil && active && st.discoveryInterval == interval) || (current == nil && !active) {
		st.mu.Unlock()
		return
	}
	st.cancelWebTextDiscoveryRoundsLocked(current)
	st.discovery = nil
	st.discoveryInterval = 0
	s.publishWebTextDiscoveryLocked()
	st.mu.Unlock()
	current.stop()
	if !active || runCtx.Err() != nil {
		return
	}
	loopCtx, cancel := context.WithCancel(runCtx)
	loop := &webTextDiscoveryLoop{ctx: loopCtx, cancel: cancel, done: make(chan struct{}), trigger: make(chan struct{}, 1)}
	st.mu.Lock()
	if st.discovery != nil {
		// A concurrent sync already started a loop.
		st.mu.Unlock()
		cancel()
		return
	}
	st.discovery = loop
	st.discoveryInterval = interval
	s.publishWebTextDiscoveryLocked()
	st.mu.Unlock()
	go func() {
		defer close(loop.done)
		defer s.cancelWebTextDiscoveryRounds(loop)
		s.runWebTextDiscovery(loopCtx, interval, loop)
	}()
}

// stopWebTextDiscovery stops the discovery loop; used at shutdown.
func (s *Service) stopWebTextDiscovery() {
	if s == nil {
		return
	}
	st := s.webText()
	st.mu.Lock()
	current := st.discovery
	st.cancelWebTextDiscoveryRoundsLocked(current)
	st.discovery = nil
	st.discoveryInterval = 0
	st.runCtx = nil
	s.publishWebTextDiscoveryLocked()
	st.mu.Unlock()
	current.stop()
}

func (s *Service) runWebTextDiscovery(ctx context.Context, interval time.Duration, loop *webTextDiscoveryLoop) {
	schedule := &webTextDiscoverySchedule{interval: interval}
	for ctx.Err() == nil {
		round, ok := s.claimWebTextDiscoveryRound(loop)
		if !ok {
			return
		}
		outcome := s.webTextDiscoveryAttempt(ctx)
		if ctx.Err() != nil {
			// The deferred cancellation records the running round as cancelled.
			return
		}
		s.finishWebTextDiscoveryRound(loop, round, outcome)
		if !webTextDiscoveryWait(ctx, schedule.next(outcome), loop.trigger) {
			return
		}
	}
}

// triggerWebTextDiscovery queues a manual discovery round and wakes the loop.
// It returns the id of the queued or running round; ok is false when no loop
// runs.
func (s *Service) triggerWebTextDiscovery() (uint64, bool) {
	if s == nil {
		return 0, false
	}
	st := s.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	loop := st.discovery
	if loop == nil || loop.ctx.Err() != nil {
		return 0, false
	}
	if loop.queuedRound != 0 {
		return loop.queuedRound, true
	}
	if loop.runningRound != 0 {
		return loop.runningRound, true
	}
	st.roundSeq++
	loop.queuedRound = st.roundSeq
	// The signal is sent under st.mu, so a pending signal always belongs to the
	// queued round or to a round that has already been claimed.
	select {
	case loop.trigger <- struct{}{}:
	default:
	}
	s.publishWebTextDiscoveryLocked()
	return loop.queuedRound, true
}

// claimWebTextDiscoveryRound marks the round loop is about to run: its queued
// manual round when there is one, otherwise a new id. ok is false when loop
// was already detached from the service.
func (s *Service) claimWebTextDiscoveryRound(loop *webTextDiscoveryLoop) (uint64, bool) {
	st := s.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.discovery != loop || loop.ctx.Err() != nil {
		return 0, false
	}
	round := loop.queuedRound
	if round == 0 {
		st.roundSeq++
		round = st.roundSeq
	}
	loop.queuedRound = 0
	loop.runningRound = round
	s.publishWebTextDiscoveryLocked()
	return round, true
}

// finishWebTextDiscoveryRound records the outcome of round and drops a stale
// trigger signal whose round was already claimed.
func (s *Service) finishWebTextDiscoveryRound(loop *webTextDiscoveryLoop, round uint64, outcome webTextDiscoveryOutcome) {
	st := s.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	if loop.runningRound != round {
		// The round was already recorded as cancelled when the loop was detached.
		return
	}
	loop.runningRound = 0
	st.addWebTextRoundLocked(round, webTextDiscoveryOutcomeName(outcome))
	if loop.queuedRound == 0 {
		select {
		case <-loop.trigger:
		default:
		}
	}
	s.publishWebTextDiscoveryLocked()
}

// cancelWebTextDiscoveryRounds records the queued and running rounds of loop
// as cancelled when it stops.
func (s *Service) cancelWebTextDiscoveryRounds(loop *webTextDiscoveryLoop) {
	st := s.webText()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.cancelWebTextDiscoveryRoundsLocked(loop)
	s.publishWebTextDiscoveryLocked()
}

// cancelWebTextDiscoveryRoundsLocked records the queued and running rounds of
// loop (if any) as cancelled; the caller holds st.mu.
func (st *webTextState) cancelWebTextDiscoveryRoundsLocked(loop *webTextDiscoveryLoop) {
	if loop == nil {
		return
	}
	if loop.runningRound != 0 {
		st.addWebTextRoundLocked(loop.runningRound, webtext.DiscoveryOutcomeCancelled)
		loop.runningRound = 0
	}
	if loop.queuedRound != 0 {
		st.addWebTextRoundLocked(loop.queuedRound, webtext.DiscoveryOutcomeCancelled)
		loop.queuedRound = 0
	}
}

func (st *webTextState) addWebTextRoundLocked(round uint64, outcome string) {
	entry := webtext.DiscoveryRound{Round: round, Outcome: outcome, FinishedAt: time.Now().UTC()}
	st.recentRounds = append([]webtext.DiscoveryRound{entry}, st.recentRounds...)
	if len(st.recentRounds) > webtext.DiscoveryRecentLimit {
		st.recentRounds = st.recentRounds[:webtext.DiscoveryRecentLimit]
	}
}

// publishWebTextDiscoveryLocked publishes the discovery progress of the
// current loop; the caller holds webTextState.mu.
func (s *Service) publishWebTextDiscoveryLocked() {
	st := s.webText()
	d := webtext.DiscoveryState{
		State:       webtext.DiscoveryStateIdle,
		LatestRound: st.roundSeq,
		Recent:      append([]webtext.DiscoveryRound{}, st.recentRounds...),
	}
	if loop := st.discovery; loop != nil && loop.ctx.Err() == nil {
		d.LoopRunning = true
		switch {
		case loop.runningRound != 0:
			d.State = webtext.DiscoveryStateRunning
			d.CurrentRound = loop.runningRound
		case loop.queuedRound != 0:
			d.State = webtext.DiscoveryStateQueued
			d.CurrentRound = loop.queuedRound
		}
	}
	webTextSetDiscoveryState(d)
}

func webTextDiscoveryOutcomeName(outcome webTextDiscoveryOutcome) string {
	switch outcome {
	case webTextDiscoverySucceeded:
		return webtext.DiscoveryOutcomeSucceeded
	case webTextDiscoveryFailed:
		return webtext.DiscoveryOutcomeFailed
	default:
		return webtext.DiscoveryOutcomeNoAuth
	}
}

// serviceWebTextControl exposes the service to the management API.
type serviceWebTextControl struct{ s *Service }

// ValidateAliases returns the aliases of cfg that could not be published,
// regardless of whether cfg activates the web text line.
func (c serviceWebTextControl) ValidateAliases(cfg *internalconfig.Config) map[string]string {
	_, dropped := c.s.computeWebTextAliases(cfg)
	return dropped
}

// TriggerDiscovery queues a manual discovery round.
func (c serviceWebTextControl) TriggerDiscovery() (uint64, bool) {
	return c.s.triggerWebTextDiscovery()
}

// publishAppliedWebTextETag publishes the etag of the web-text config whose
// application completed.
func publishAppliedWebTextETag(cfg *config.Config) {
	if cfg == nil {
		return
	}
	webTextSetAppliedETag(internalconfig.WebTextConfigETag(cfg.WebText))
}

// webTextDiscoveryAttempt runs one discovery against a random usable account.
func (s *Service) webTextDiscoveryAttempt(ctx context.Context) webTextDiscoveryOutcome {
	auth := s.pickWebTextDiscoveryAuth(time.Now())
	if auth == nil {
		log.Debug("web-text: discovery skipped, no usable codex OAuth account")
		return webTextDiscoveryNoAuth
	}
	if errDiscover := webTextRunDiscovery(ctx, s.webTextCredentials(auth), auth.ID); errDiscover != nil {
		if ctx.Err() == nil {
			log.Warnf("web-text: discovery via auth %s failed: %v", auth.ID, errDiscover)
		}
		return webTextDiscoveryFailed
	}
	return webTextDiscoverySucceeded
}

// pickWebTextDiscoveryAuth returns a random codex OAuth credential usable by
// the web line: enabled, not revoked or expired, without an active cooldown for
// the web aliases. A codex text-quota cooldown alone does not exclude it.
func (s *Service) pickWebTextDiscoveryAuth(now time.Time) *coreauth.Auth {
	if s == nil || s.coreManager == nil {
		return nil
	}
	models := s.effectiveWebTextAliases()
	if len(models) == 0 {
		models = []string{internalconfig.DefaultWebImageModel}
	}
	var usable []*coreauth.Auth
	for _, auth := range s.coreManager.List() {
		if auth == nil || auth.Disabled {
			continue
		}
		for _, model := range models {
			if coreauth.CodexWebLineAuthUsable(auth, model, now) {
				usable = append(usable, auth)
				break
			}
		}
	}
	if len(usable) == 0 {
		return nil
	}
	sort.Slice(usable, func(i, j int) bool { return usable[i].ID < usable[j].ID })
	return usable[webTextDiscoveryPick(len(usable))]
}

// webTextCredentials builds web credentials for auth the same way the web
// image bridge does, preferring the OAuth access token.
func (s *Service) webTextCredentials(auth *coreauth.Auth) webimage.Credentials {
	creds := webimage.Credentials{}
	if auth == nil {
		return creds
	}
	creds.AuthID = auth.ID
	if auth.Metadata != nil {
		creds.AccessToken, _ = auth.Metadata["access_token"].(string)
		creds.AccountID, _ = auth.Metadata["account_id"].(string)
	}
	if creds.AccessToken == "" && auth.Attributes != nil {
		creds.AccessToken = auth.Attributes["api_key"]
	}
	creds.ProxyURL = strings.TrimSpace(auth.ProxyURL)
	if creds.ProxyURL == "" {
		creds.ProxyURL = s.currentConfig().ProviderProxyURL(auth.Provider)
	}
	return creds
}
