package webtext

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
)

const (
	// catalogRetention bounds the discovery catalog to slugs seen recently.
	catalogRetention = 24 * time.Hour
	// candidateFailureThreshold disables a candidate after this many
	// consecutive explicit model-not-found or model-mismatch results.
	candidateFailureThreshold = 3
	// probeBackoffInitial and probeBackoffMax bound the recovery probe backoff.
	probeBackoffInitial = 10 * time.Minute
	probeBackoffMax     = 6 * time.Hour
)

// Candidate disable reasons.
const (
	ReasonNotFound      = "not_found"
	ReasonModelMismatch = "model_mismatch"
	reasonNotDiscovered = "not_discovered"
)

// nowFunc is the package clock; tests replace it.
var nowFunc = time.Now

// candState is the runtime state of one candidate model of one alias.
type candState struct {
	notFound  int
	mismatch  int
	disabled  bool
	reason    string
	backoff   time.Duration
	nextProbe time.Time
	probing   bool
}

func (c *candState) consecutiveFailures() int {
	if c.notFound > c.mismatch {
		return c.notFound
	}
	return c.mismatch
}

// aliasState holds the configured candidates of one alias and their runtime state.
type aliasState struct {
	name       string
	candidates []config.WebTextCandidate
	// toolProtocol is the alias tool-protocol setting (WebTextModel.ToolProtocol).
	toolProtocol string
	// codexShape is the alias codex-shape block (nil = off); it is replaced
	// as a whole on a config change and never modified.
	codexShape *config.WebTextCodexShape
	// parallelToolCalls is the alias parallel-tool-calls setting.
	parallelToolCalls bool
	states            map[string]*candState // keyed by lower-case candidate model
}

func (a *aliasState) state(model string) *candState {
	key := strings.ToLower(model)
	st, ok := a.states[key]
	if !ok {
		st = &candState{}
		a.states[key] = st
	}
	return st
}

type catalogEntry struct {
	lastSeen time.Time
	authID   string
}

// gatewayState is the process-wide web text state shared by every executor
// instance (it survives executor re-creation on config hot reload).
type gatewayState struct {
	mu             sync.Mutex
	cfg            config.WebTextConfig
	aliases        map[string]*aliasState // keyed by lower-case alias
	order          []string               // effective alias names in publish order
	catalog        map[string]catalogEntry
	lastAttempt    time.Time
	lastSuccess    time.Time
	lastError      string
	inactiveReason string
	img            *webimage.Executor
}

var state = &gatewayState{aliases: map[string]*aliasState{}, catalog: map[string]catalogEntry{}}

func registerImageExecutor(img *webimage.Executor) {
	if img == nil {
		return
	}
	state.mu.Lock()
	state.img = img
	state.mu.Unlock()
}

// SetEffectiveAliases publishes the effective alias set (after conflict
// removal) together with the web-text configuration that defines their
// candidates. The runtime state of an alias is reset when its candidate list
// changed; aliases that are no longer effective are dropped.
func SetEffectiveAliases(cfg config.WebTextConfig, aliases []string) {
	byAlias := make(map[string]config.WebTextModel, len(cfg.Models))
	for _, m := range cfg.Models {
		key := strings.ToLower(strings.TrimSpace(m.Alias))
		if key == "" {
			continue
		}
		if _, exists := byAlias[key]; !exists {
			byAlias[key] = m
		}
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	state.cfg = cfg
	next := make(map[string]*aliasState, len(aliases))
	order := make([]string, 0, len(aliases))
	for _, raw := range aliases {
		name := strings.TrimSpace(raw)
		key := strings.ToLower(name)
		if key == "" {
			continue
		}
		if _, dup := next[key]; dup {
			continue
		}
		model, ok := byAlias[key]
		if !ok || len(model.Candidates) == 0 {
			continue
		}
		candidates := append([]config.WebTextCandidate(nil), model.Candidates...)
		if prev, okPrev := state.aliases[key]; okPrev && sameCandidates(prev.candidates, candidates) {
			prev.name = name
			prev.candidates = candidates
			prev.toolProtocol = model.ToolProtocol
			prev.codexShape = copyCodexShape(model.CodexShape)
			prev.parallelToolCalls = model.ParallelToolCallsEnabled()
			next[key] = prev
		} else {
			next[key] = &aliasState{name: name, candidates: candidates, toolProtocol: model.ToolProtocol, codexShape: copyCodexShape(model.CodexShape), parallelToolCalls: model.ParallelToolCallsEnabled(), states: map[string]*candState{}}
		}
		order = append(order, name)
	}
	state.aliases = next
	state.order = order
}

func sameCandidates(a, b []config.WebTextCandidate) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// IsEffectiveAlias reports whether name (thinking suffix stripped,
// case-insensitive, exact) is a published effective web text alias.
func IsEffectiveAlias(name string) bool {
	key := aliasKey(name)
	if key == "" {
		return false
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	_, ok := state.aliases[key]
	return ok
}

// aliasToolProtocol returns the tool-protocol setting of an effective alias
// ("" = auto, also for unknown aliases).
func aliasToolProtocol(alias string) string {
	key := aliasKey(alias)
	state.mu.Lock()
	defer state.mu.Unlock()
	if a := state.aliases[key]; a != nil {
		return a.toolProtocol
	}
	return ""
}

// aliasParallelToolCalls returns the parallel-tool-calls setting of an alias.
func aliasParallelToolCalls(alias string) bool {
	key := aliasKey(alias)
	state.mu.Lock()
	defer state.mu.Unlock()
	if a := state.aliases[key]; a != nil {
		return a.parallelToolCalls
	}
	return false
}

// aliasCodexShape returns the codex-shape block of an alias (nil = off). The
// returned block is never modified.
func aliasCodexShape(alias string) *config.WebTextCodexShape {
	key := aliasKey(alias)
	state.mu.Lock()
	defer state.mu.Unlock()
	if a := state.aliases[key]; a != nil {
		return a.codexShape
	}
	return nil
}

// copyCodexShape returns an enabled codex-shape block as a private copy.
func copyCodexShape(shape *config.WebTextCodexShape) *config.WebTextCodexShape {
	if shape == nil || !shape.Enabled {
		return nil
	}
	copied := *shape
	return &copied
}

// EffectiveAliases returns the published effective alias names.
func EffectiveAliases() []string {
	state.mu.Lock()
	defer state.mu.Unlock()
	return append([]string(nil), state.order...)
}

// SetInactiveReason records why the web text line is not active ("" when it is).
func SetInactiveReason(reason string) {
	state.mu.Lock()
	state.inactiveReason = strings.TrimSpace(reason)
	state.mu.Unlock()
}

func aliasKey(name string) string {
	base := thinking.ParseSuffix(strings.TrimSpace(name)).ModelName
	return strings.ToLower(strings.TrimSpace(base))
}

// gateNumber returns the number after "_gate_" (-1 when absent or not numeric).
func gateNumber(slug string) int {
	// Match on the original string: offsets from a lowered copy are invalid
	// when lowercasing changes the byte length of a character.
	idx := -1
	for i := len(slug) - len("_gate_"); i >= 0; i-- {
		if strings.EqualFold(slug[i:i+len("_gate_")], "_gate_") {
			idx = i
			break
		}
	}
	if idx < 0 {
		return -1
	}
	n, errParse := strconv.Atoi(slug[idx+len("_gate_"):])
	if errParse != nil {
		return -1
	}
	return n
}

func isWildcard(model string) bool { return strings.Contains(model, "*") }

// expandedCandidate is one concrete candidate after wildcard expansion.
type expandedCandidate struct {
	cfg          config.WebTextCandidate
	expandedFrom string
}

// expandLocked expands wildcard candidates against the catalog (gate number
// descending), dedups case-insensitively keeping the first occurrence, and
// keeps unmatched wildcards out. The caller holds state.mu.
func (g *gatewayState) expandLocked(a *aliasState, now time.Time) []expandedCandidate {
	seen := map[string]struct{}{}
	var out []expandedCandidate
	add := func(c config.WebTextCandidate, from string) {
		key := strings.ToLower(c.Model)
		if _, dup := seen[key]; dup {
			return
		}
		seen[key] = struct{}{}
		out = append(out, expandedCandidate{cfg: c, expandedFrom: from})
	}
	slugs := g.catalogSlugsLocked(now)
	for _, c := range a.candidates {
		if !isWildcard(c.Model) {
			add(c, "")
			continue
		}
		pattern := strings.ToLower(c.Model)
		var matches []string
		for _, slug := range slugs {
			if ok, errMatch := path.Match(pattern, strings.ToLower(slug)); errMatch == nil && ok {
				matches = append(matches, slug)
			}
		}
		sort.SliceStable(matches, func(i, j int) bool {
			gi, gj := gateNumber(matches[i]), gateNumber(matches[j])
			if gi != gj {
				return gi > gj
			}
			return matches[i] < matches[j]
		})
		for _, slug := range matches {
			expanded := c
			expanded.Model = slug
			add(expanded, c.Model)
		}
	}
	return out
}

func (g *gatewayState) catalogSlugsLocked(now time.Time) []string {
	out := make([]string, 0, len(g.catalog))
	for slug, entry := range g.catalog {
		if now.Sub(entry.lastSeen) > catalogRetention {
			delete(g.catalog, slug)
			continue
		}
		out = append(out, slug)
	}
	sort.Strings(out)
	return out
}

// selection is the candidate chosen for one request. finish must be called
// exactly once to release a probe slot and record the result.
type selection struct {
	alias     string
	candidate config.WebTextCandidate
	st        *candState
	probe     bool
	done      atomic.Bool
}

// resolve picks the first usable candidate of alias. A disabled candidate
// whose backoff expired is selected as a probe when no other request holds
// its probe slot.
func resolve(alias string) (*selection, error) {
	key := aliasKey(alias)
	now := nowFunc()
	state.mu.Lock()
	defer state.mu.Unlock()
	a, ok := state.aliases[key]
	if !ok {
		return nil, NewNoAvailableCandidate(alias)
	}
	for _, c := range state.expandLocked(a, now) {
		st := a.state(c.cfg.Model)
		if !st.disabled {
			return &selection{alias: a.name, candidate: c.cfg, st: st}, nil
		}
		if st.probing || now.Before(st.nextProbe) {
			continue
		}
		st.probing = true
		return &selection{alias: a.name, candidate: c.cfg, st: st, probe: true}, nil
	}
	return nil, NewNoAvailableCandidate(a.name)
}

// resultKind classifies the end of one request for candidate bookkeeping.
type resultKind int

const (
	// resultNotSent: nothing reached the upstream conversation (local precheck,
	// validation, busy account, pre-send cancel).
	resultNotSent resultKind = iota
	// resultCancelled: the client cancelled after the request was sent.
	resultCancelled
	// resultNeutral: sent, failed without candidate evidence that should
	// change the state of a regular candidate (account errors, empty reply);
	// a probe treats it as a failed probe.
	resultNeutral
	// resultNotFound: explicit model-not-found.
	resultNotFound
	// resultSuccess: the stream completed; slug is the observed model ("" = unknown).
	resultSuccess
	// resultNoEvidence: sent but the outcome says nothing about the candidate
	// (upstream length rejection); a probe is released without penalty.
	resultNoEvidence
)

// finish records the request result exactly once. It returns true when the
// result counted as a model mismatch.
func (s *selection) finish(kind resultKind, slug string) bool {
	if s == nil || !s.done.CompareAndSwap(false, true) {
		return false
	}
	now := nowFunc()
	state.mu.Lock()
	defer state.mu.Unlock()
	st := s.st
	mismatch := kind == resultSuccess && slug != "" && !strings.EqualFold(slug, s.candidate.Model)
	if s.probe {
		st.probing = false
		switch {
		case kind == resultNotSent, kind == resultCancelled, kind == resultNoEvidence:
			// Keep the backoff level; the next request may probe immediately.
			st.nextProbe = now
		case kind == resultSuccess && slug == "":
			// Unknown model: stay disabled at the current level.
			st.nextProbe = now.Add(st.backoff)
		case kind == resultSuccess && !mismatch:
			*st = candState{}
		default:
			if kind == resultNotFound {
				st.reason = ReasonNotFound
			} else if mismatch {
				st.reason = ReasonModelMismatch
			}
			st.backoff *= 2
			if st.backoff <= 0 {
				st.backoff = probeBackoffInitial
			}
			if st.backoff > probeBackoffMax {
				st.backoff = probeBackoffMax
			}
			st.nextProbe = now.Add(st.backoff)
		}
		return mismatch
	}
	if st.disabled {
		return mismatch
	}
	switch {
	case kind == resultNotFound:
		st.notFound++
		st.mismatch = 0
		if st.notFound >= candidateFailureThreshold {
			st.disable(ReasonNotFound, now)
		}
	case mismatch:
		st.mismatch++
		st.notFound = 0
		if st.mismatch >= candidateFailureThreshold {
			st.disable(ReasonModelMismatch, now)
		}
	case kind == resultSuccess && slug != "":
		st.notFound = 0
		st.mismatch = 0
	}
	return mismatch
}

func (c *candState) disable(reason string, now time.Time) {
	c.disabled = true
	c.reason = reason
	c.backoff = probeBackoffInitial
	c.nextProbe = now.Add(c.backoff)
}

// RunDiscovery fetches the web model list with creds through the executor
// registered by New and merges the slugs into the 24h catalog. Failures
// (request error, non-JSON body, missing or empty models array) keep the
// catalog unchanged and are recorded as last_error.
func RunDiscovery(ctx context.Context, creds webimage.Credentials, authID string) error {
	state.mu.Lock()
	img := state.img
	state.mu.Unlock()
	return Discover(ctx, img, creds, authID)
}

// Discover is RunDiscovery with an explicit web executor.
func Discover(ctx context.Context, img *webimage.Executor, creds webimage.Credentials, authID string) error {
	attempt := nowFunc()
	slugs, errFetch := fetchSlugs(ctx, img, creds)
	state.mu.Lock()
	defer state.mu.Unlock()
	state.lastAttempt = attempt
	if errFetch != nil {
		state.lastError = errFetch.Error()
		return errFetch
	}
	now := nowFunc()
	for _, slug := range slugs {
		state.catalog[slug] = catalogEntry{lastSeen: now, authID: authID}
	}
	state.lastSuccess = now
	state.lastError = ""
	return nil
}

func fetchSlugs(ctx context.Context, img *webimage.Executor, creds webimage.Credentials) ([]string, error) {
	if img == nil {
		return nil, errors.New("web text discovery: web executor is not registered")
	}
	data, errFetch := img.FetchModels(ctx, creds)
	if errFetch != nil {
		return nil, fmt.Errorf("web text discovery: %w", errFetch)
	}
	var payload struct {
		Models *[]struct {
			Slug string `json:"slug"`
		} `json:"models"`
	}
	if errDecode := json.Unmarshal(data, &payload); errDecode != nil {
		return nil, fmt.Errorf("web text discovery: models response is not JSON: %w", errDecode)
	}
	if payload.Models == nil {
		return nil, errors.New("web text discovery: models response has no models array")
	}
	var slugs []string
	for _, m := range *payload.Models {
		if slug := strings.TrimSpace(m.Slug); slug != "" {
			slugs = append(slugs, slug)
		}
	}
	if len(slugs) == 0 {
		return nil, errors.New("web text discovery: models response is empty")
	}
	return slugs, nil
}

// counters aggregates per-request observation counters.
var counters struct {
	requests              atomic.Int64
	emptyResponse         atomic.Int64
	builtinOnly           atomic.Int64
	contextLengthExceeded atomic.Int64
	unsupportedHistory    atomic.Int64
	toolProtocolError     atomic.Int64
	candidateUnavailable  atomic.Int64
	malformedToolCall     atomic.Int64
	extraToolCallDropped  atomic.Int64
	builtinToolCalls      atomic.Int64
	modelMismatch         atomic.Int64
	modelUnknown          atomic.Int64
	hourlyCap             atomic.Int64
	streamLimit           atomic.Int64
	actionRewriteExec     atomic.Int64
	actionRetry           atomic.Int64
	actionRetryOK         atomic.Int64
}

// countError increments the counter matching a gateway error code.
func countError(err error) {
	var gw *GatewayError
	if !errors.As(err, &gw) || gw == nil {
		return
	}
	switch gw.Code {
	case CodeEmptyResponse:
		counters.emptyResponse.Add(1)
		if gw.BuiltinOnly {
			counters.builtinOnly.Add(1)
		}
	case CodeContextLengthExceeded:
		counters.contextLengthExceeded.Add(1)
	case CodeUnsupportedHistory:
		counters.unsupportedHistory.Add(1)
	case CodeToolProtocolError:
		counters.toolProtocolError.Add(1)
	case CodeCandidateUnavailable:
		counters.candidateUnavailable.Add(1)
	}
}

func countOutcome(o *Outcome) {
	if o == nil {
		return
	}
	counters.malformedToolCall.Add(int64(o.Counters.MalformedToolCall))
	counters.extraToolCallDropped.Add(int64(o.Counters.ExtraToolCallDropped))
	counters.builtinToolCalls.Add(int64(o.Counters.BuiltinToolCalls))
	tagStats.add(o.Counters.UITags, o.Counters.UnknownTags)
}

// maxTagStatNames bounds the distinct tag names kept process-wide; further
// names are counted under "(other)".
const maxTagStatNames = 200

// tagStats aggregates the UI cleaner's per-name counts process-wide.
var tagStats = &tagStatsState{removed: map[string]int64{}, unknown: map[string]int64{}}

type tagStatsState struct {
	mu      sync.Mutex
	removed map[string]int64
	unknown map[string]int64
}

func (t *tagStatsState) add(removed, unknown map[string]int) {
	if len(removed) == 0 && len(unknown) == 0 {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	merge := func(dst map[string]int64, src map[string]int) {
		for name, n := range src {
			if _, ok := dst[name]; !ok && len(dst) >= maxTagStatNames {
				name = "(other)"
			}
			dst[name] += int64(n)
		}
	}
	merge(t.removed, removed)
	merge(t.unknown, unknown)
}

func (t *tagStatsState) snapshot() (removed, unknown map[string]int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	removed = make(map[string]int64, len(t.removed))
	for k, v := range t.removed {
		removed[k] = v
	}
	unknown = make(map[string]int64, len(t.unknown))
	for k, v := range t.unknown {
		unknown[k] = v
	}
	return removed, unknown
}

// StatusSnapshot is the management payload of GET /v0/management/web-text/models.
type StatusSnapshot struct {
	Enabled        bool             `json:"enabled"`
	DisabledReason string           `json:"disabled_reason"`
	LastAttemptAt  *time.Time       `json:"last_attempt_at"`
	LastSuccessAt  *time.Time       `json:"last_success_at"`
	DiscoveryStale bool             `json:"discovery_stale"`
	LastError      string           `json:"last_error"`
	Catalog        []CatalogStatus  `json:"catalog"`
	Aliases        []AliasStatus    `json:"aliases"`
	Counters       CountersSnapshot `json:"counters"`
	// Live is the current concurrency and per-minute request rate (§4.6).
	Live LiveSnapshot `json:"live"`
	// BootID is random per process; a change means the service restarted.
	BootID string `json:"boot_id"`
	// AppliedConfigETag is the etag of the web-text config whose application
	// completed ("" before the first full apply).
	AppliedConfigETag string         `json:"applied_config_etag"`
	DroppedAliases    []DroppedAlias `json:"dropped_aliases"`
	Discovery         DiscoveryState `json:"discovery"`
}

// CatalogStatus is one discovered slug.
type CatalogStatus struct {
	Slug       string    `json:"slug"`
	LastSeenAt time.Time `json:"last_seen_at"`
}

// AliasStatus lists the resolved candidates of one alias.
type AliasStatus struct {
	Alias      string            `json:"alias"`
	Candidates []CandidateStatus `json:"candidates"`
}

// CandidateStatus is the runtime state of one (expanded) candidate.
type CandidateStatus struct {
	Model               string     `json:"model"`
	ExpandedFrom        string     `json:"expanded_from"`
	Available           bool       `json:"available"`
	DisabledReason      string     `json:"disabled_reason"`
	ConsecutiveFailures int        `json:"consecutive_failures"`
	NextProbeAt         *time.Time `json:"next_probe_at"`
	ContextLimitTokens  int        `json:"context_limit_tokens"`
	MaxChars            int        `json:"max_chars"`
}

// CountersSnapshot are the aggregated observation counters.
type CountersSnapshot struct {
	Requests              int64 `json:"requests"`
	EmptyResponse         int64 `json:"empty_response"`
	BuiltinOnly           int64 `json:"builtin_only"`
	ContextLengthExceeded int64 `json:"context_length_exceeded"`
	UnsupportedHistory    int64 `json:"unsupported_history"`
	ToolProtocolError     int64 `json:"tool_protocol_error"`
	CandidateUnavailable  int64 `json:"candidate_unavailable"`
	MalformedToolCall     int64 `json:"malformed_tool_call"`
	ExtraToolCallDropped  int64 `json:"extra_tool_call_dropped"`
	BuiltinToolCalls      int64 `json:"builtin_tool_calls"`
	ModelMismatch         int64 `json:"model_mismatch"`
	ModelUnknown          int64 `json:"model_unknown"`
	// HourlyCap counts upstream "limit of messages per hour" 429 responses.
	HourlyCap int64 `json:"hourly_cap"`
	// StreamLimit counts in-stream account usage limits ("你已达到限额").
	StreamLimit int64 `json:"stream_limit"`
	// ActionRewriteExec counts ACTION replies resolved by rewriting a
	// built-in container.exec command into exec_command; ActionRetry counts
	// internal ACTION retries and ActionRetryOK the retries that produced a
	// valid result.
	ActionRewriteExec int64 `json:"action_rewrite_exec"`
	ActionRetry       int64 `json:"action_retry"`
	ActionRetryOK     int64 `json:"action_retry_ok"`
	// UITagsRemoved counts removed UI component tags (and <CodeBlock>
	// components turned into fences) by name; UnknownTags counts kept tag
	// names seen in answer prose, to spot UI components the cleaner misses.
	UITagsRemoved map[string]int64 `json:"ui_tags_removed"`
	UnknownTags   map[string]int64 `json:"ui_tags_unknown"`
}

func timePtr(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	v := t
	return &v
}

// Snapshot returns the current web text status for the management API.
func Snapshot() StatusSnapshot {
	now := nowFunc()
	state.mu.Lock()
	defer state.mu.Unlock()
	snap := StatusSnapshot{
		Enabled:        state.cfg.Enabled && state.inactiveReason == "",
		DisabledReason: state.inactiveReason,
		LastAttemptAt:  timePtr(state.lastAttempt),
		LastSuccessAt:  timePtr(state.lastSuccess),
		LastError:      state.lastError,
		Catalog:        []CatalogStatus{},
		Aliases:        []AliasStatus{},
	}
	if snap.DisabledReason == "" && !state.cfg.Enabled {
		snap.DisabledReason = "web-text.enabled is false"
	}
	interval := state.cfg.DiscoveryIntervalDuration()
	snap.DiscoveryStale = state.lastSuccess.IsZero() || (interval > 0 && now.Sub(state.lastSuccess) > 2*interval)
	for _, slug := range state.catalogSlugsLocked(now) {
		snap.Catalog = append(snap.Catalog, CatalogStatus{Slug: slug, LastSeenAt: state.catalog[slug].lastSeen})
	}
	for _, name := range state.order {
		a := state.aliases[strings.ToLower(name)]
		if a == nil {
			continue
		}
		status := AliasStatus{Alias: a.name, Candidates: []CandidateStatus{}}
		expanded := state.expandLocked(a, now)
		matched := map[string]bool{}
		for _, c := range expanded {
			status.Candidates = append(status.Candidates, candidateStatus(a, c))
			if c.expandedFrom != "" {
				matched[c.expandedFrom] = true
			}
		}
		for _, configured := range a.candidates {
			if isWildcard(configured.Model) && !matched[configured.Model] {
				status.Candidates = append(status.Candidates, CandidateStatus{
					Model: configured.Model, DisabledReason: reasonNotDiscovered,
					ContextLimitTokens: configured.EffectiveContextLimit(), MaxChars: configured.EffectiveMaxChars(),
				})
			}
		}
		snap.Aliases = append(snap.Aliases, status)
	}
	snap.Counters = CountersSnapshot{
		Requests:              counters.requests.Load(),
		EmptyResponse:         counters.emptyResponse.Load(),
		BuiltinOnly:           counters.builtinOnly.Load(),
		ContextLengthExceeded: counters.contextLengthExceeded.Load(),
		UnsupportedHistory:    counters.unsupportedHistory.Load(),
		ToolProtocolError:     counters.toolProtocolError.Load(),
		CandidateUnavailable:  counters.candidateUnavailable.Load(),
		MalformedToolCall:     counters.malformedToolCall.Load(),
		ExtraToolCallDropped:  counters.extraToolCallDropped.Load(),
		BuiltinToolCalls:      counters.builtinToolCalls.Load(),
		ModelMismatch:         counters.modelMismatch.Load(),
		ModelUnknown:          counters.modelUnknown.Load(),
		HourlyCap:             counters.hourlyCap.Load(),
		StreamLimit:           counters.streamLimit.Load(),
		ActionRewriteExec:     counters.actionRewriteExec.Load(),
		ActionRetry:           counters.actionRetry.Load(),
		ActionRetryOK:         counters.actionRetryOK.Load(),
	}
	snap.Counters.UITagsRemoved, snap.Counters.UnknownTags = tagStats.snapshot()
	snap.Live = liveSnapshot(state.cfg.MaxConcurrencyPerAccount)
	fillControlSnapshot(&snap)
	return snap
}

func candidateStatus(a *aliasState, c expandedCandidate) CandidateStatus {
	st := a.states[strings.ToLower(c.cfg.Model)]
	out := CandidateStatus{
		Model:              c.cfg.Model,
		ExpandedFrom:       c.expandedFrom,
		Available:          true,
		ContextLimitTokens: c.cfg.EffectiveContextLimit(),
		MaxChars:           c.cfg.EffectiveMaxChars(),
	}
	if st == nil {
		return out
	}
	out.ConsecutiveFailures = st.consecutiveFailures()
	if st.disabled {
		out.Available = false
		out.DisabledReason = st.reason
		out.NextProbeAt = timePtr(st.nextProbe)
	}
	return out
}
