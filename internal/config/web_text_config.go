package config

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	log "github.com/sirupsen/logrus"
)

const (
	// DefaultWebTextErrorStatus is the HTTP status used for web-text gateway errors
	// (oversized requests, empty replies) when error-status is unset or invalid.
	DefaultWebTextErrorStatus = 529
	// DefaultWebTextDiscoveryInterval is the default hidden-model discovery period.
	DefaultWebTextDiscoveryInterval = "30m"
	// DefaultWebTextMaxConcurrencyPerAccount is the default number of concurrent
	// web-text requests allowed on one account.
	DefaultWebTextMaxConcurrencyPerAccount = 2
	// DefaultWebTextContextLimitTokens is the default context limit for regular candidates.
	DefaultWebTextContextLimitTokens = 22000
	// DefaultWebTextGateContextLimitTokens is the default context limit for the
	// large-context gate models (_gate_12 / _gate_13).
	DefaultWebTextGateContextLimitTokens = 100000
	// DefaultWebTextMaxChars is the default request character cap for non-gate candidates.
	DefaultWebTextMaxChars = 118000
	// DefaultWebTextMessagesPerHour is the default per-account hourly message
	// budget of the ChatGPT web text line (all web text models share it).
	DefaultWebTextMessagesPerHour = 75
	// maxWebTextMessagesPerHour bounds a configured messages-per-hour value.
	maxWebTextMessagesPerHour = 10000
	// maxWebTextMaxImages bounds max-images (upstream per-message limit).
	maxWebTextMaxImages = 20
	// DefaultWebTextZipMaxImages is the default number of distinct images a
	// request may carry when they are sent as one zip attachment.
	DefaultWebTextZipMaxImages = 300
	// maxWebTextZipMaxImages bounds zip-max-images.
	maxWebTextZipMaxImages = 1000
	// DefaultWebTextZipMaxSizeMB is the default size limit of the zip
	// attachment in MiB.
	DefaultWebTextZipMaxSizeMB = 50
	// maxWebTextZipMaxSizeMB bounds zip-max-size-mb.
	maxWebTextZipMaxSizeMB = 200

	minWebTextDiscoveryInterval = time.Minute
)

// Web-text tool protocols (WebTextModel.ToolProtocol). An empty value means auto.
const (
	WebTextToolProtocolAuto     = "auto"
	WebTextToolProtocolToolCall = "tool_call"
	WebTextToolProtocolAction   = "action"
)

// normalizeWebTextToolProtocol trims and lowercases a tool protocol value and
// reports whether it is valid ("" means auto).
func normalizeWebTextToolProtocol(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	switch value {
	case "", WebTextToolProtocolAuto, WebTextToolProtocolToolCall, WebTextToolProtocolAction:
		return value, true
	default:
		return "", false
	}
}

// WebTextCandidate is one upstream ChatGPT web model that can serve a web-text alias.
type WebTextCandidate struct {
	Model          string `yaml:"model" json:"model"`
	ThinkingEffort bool   `yaml:"thinking-effort,omitempty" json:"thinking-effort,omitempty"`
	// ThinkingEffortMax marks a candidate whose accounts accept the upstream
	// thinking effort "max" (Pro and Business plans). Without it a request
	// for the max level is served with the highest other effort ("extended").
	// It only matters when ThinkingEffort is set.
	ThinkingEffortMax  bool `yaml:"thinking-effort-max,omitempty" json:"thinking-effort-max,omitempty"`
	ContextLimitTokens int  `yaml:"context-limit-tokens,omitempty" json:"context-limit-tokens,omitempty"` // 0 = default
	MaxChars           int  `yaml:"max-chars,omitempty" json:"max-chars,omitempty"`                       // 0 = default, -1 = unlimited
}

// WebTextModel maps a client-visible alias to an ordered list of web candidates.
type WebTextModel struct {
	Alias      string             `yaml:"alias" json:"alias"`
	Candidates []WebTextCandidate `yaml:"candidates" json:"candidates"`
	// ToolProtocol selects the tool calling protocol for requests with active
	// tools: "auto" (default when empty), "tool_call" or "action".
	ToolProtocol string `yaml:"tool-protocol,omitempty" json:"tool-protocol,omitempty"`
	// CodexShape reports usage and response fields in the shape of a Codex
	// OAuth reverse proxy (nil or disabled = unchanged).
	CodexShape *WebTextCodexShape `yaml:"codex-shape,omitempty" json:"codex-shape,omitempty"`
	// ParallelToolCalls lets a reply carry several tool calls when the
	// client allows parallel tool calls: the ACTION protocol accepts several
	// independent ACTION blocks per reply, and codex-shape no longer forces
	// parallel_tool_calls false. nil (default) or true = on; false = one
	// call per reply under ACTION and under codex-shape (the old behaviour).
	ParallelToolCalls *bool `yaml:"parallel-tool-calls,omitempty" json:"parallel-tool-calls,omitempty"`
}

// ParallelToolCallsEnabled reports the effective parallel-tool-calls
// setting: on unless explicitly false.
func (m WebTextModel) ParallelToolCallsEnabled() bool {
	return m.ParallelToolCalls == nil || *m.ParallelToolCalls
}

// WebTextConfig configures the ChatGPT web text line (/backend-api/f/conversation).
type WebTextConfig struct {
	Enabled                  bool   `yaml:"enabled" json:"enabled"`
	ErrorStatus              int    `yaml:"error-status,omitempty" json:"error-status,omitempty"`                               // default 529, valid 400-599
	DiscoveryInterval        string `yaml:"discovery-interval,omitempty" json:"discovery-interval,omitempty"`                   // duration string, default "30m", min 1m
	MaxConcurrencyPerAccount int    `yaml:"max-concurrency-per-account,omitempty" json:"max-concurrency-per-account,omitempty"` // default 2
	// MessagesPerHour is the local per-account hourly message budget: nil =
	// default 75, 0 = local counting and reservation off, valid 0-10000.
	MessagesPerHour *int `yaml:"messages-per-hour,omitempty" json:"messages-per-hour,omitempty"`
	// MaxImages is the number of distinct base64 input images a request may
	// carry (uploaded to the selected account): 0 = image inputs are
	// rejected, valid 0-20 (the upstream per-message limit).
	MaxImages int `yaml:"max-images,omitempty" json:"max-images,omitempty"`
	// ZipMaxImages is the number of distinct images a request above
	// MaxImages may carry; they are sent as one zip attachment on a paid
	// account: nil = default 300, 0 = off (such requests are rejected),
	// valid 0-1000.
	ZipMaxImages *int `yaml:"zip-max-images,omitempty" json:"zip-max-images,omitempty"`
	// ZipMaxSizeMB is the size limit of the zip attachment in MiB: nil =
	// default 50, valid 1-200.
	ZipMaxSizeMB *int           `yaml:"zip-max-size-mb,omitempty" json:"zip-max-size-mb,omitempty"`
	Models       []WebTextModel `yaml:"models,omitempty" json:"models,omitempty"`
}

// EffectiveZipMaxImages returns the zip image limit in effect: 300 when
// unset or invalid, 0 when zip attachments are turned off.
func (c WebTextConfig) EffectiveZipMaxImages() int {
	if c.ZipMaxImages == nil {
		return DefaultWebTextZipMaxImages
	}
	value := *c.ZipMaxImages
	if value < 0 || value > maxWebTextZipMaxImages {
		return DefaultWebTextZipMaxImages
	}
	return value
}

// EffectiveZipMaxBytes returns the zip size limit in bytes: 50 MiB when
// unset or invalid.
func (c WebTextConfig) EffectiveZipMaxBytes() int {
	value := DefaultWebTextZipMaxSizeMB
	if c.ZipMaxSizeMB != nil && *c.ZipMaxSizeMB >= 1 && *c.ZipMaxSizeMB <= maxWebTextZipMaxSizeMB {
		value = *c.ZipMaxSizeMB
	}
	return value << 20
}

// ZipImagesEnabled reports whether requests above MaxImages are sent as a
// zip attachment: images are on and the zip limit is above the inline limit.
func (c WebTextConfig) ZipImagesEnabled() bool {
	return c.MaxImages > 0 && c.EffectiveZipMaxImages() > c.MaxImages
}

// EffectiveMessagesPerHour returns the hourly message budget in effect: 75
// when unset or invalid, 0 when local counting is turned off.
func (c WebTextConfig) EffectiveMessagesPerHour() int {
	if c.MessagesPerHour == nil {
		return DefaultWebTextMessagesPerHour
	}
	value := *c.MessagesPerHour
	if value < 0 || value > maxWebTextMessagesPerHour {
		return DefaultWebTextMessagesPerHour
	}
	return value
}

// Normalize trims values, drops empty aliases and candidates, drops aliases
// containing '/' or carrying a thinking suffix, removes duplicate aliases (first wins, case-insensitive) and
// repairs invalid limits. It returns human-readable warnings describing every
// repair that changed a configured value.
func (c *WebTextConfig) Normalize() []string {
	if c == nil {
		return nil
	}
	var warnings []string

	if c.ErrorStatus == 0 {
		c.ErrorStatus = DefaultWebTextErrorStatus
	} else if c.ErrorStatus < 400 || c.ErrorStatus > 599 {
		warnings = append(warnings, fmt.Sprintf("web-text.error-status %d is outside 400-599; using %d", c.ErrorStatus, DefaultWebTextErrorStatus))
		c.ErrorStatus = DefaultWebTextErrorStatus
	}

	interval := strings.TrimSpace(c.DiscoveryInterval)
	if interval == "" {
		c.DiscoveryInterval = DefaultWebTextDiscoveryInterval
	} else if d, errParse := time.ParseDuration(interval); errParse != nil || d < minWebTextDiscoveryInterval {
		warnings = append(warnings, fmt.Sprintf("web-text.discovery-interval %q is invalid or below 1m; using %s", interval, DefaultWebTextDiscoveryInterval))
		c.DiscoveryInterval = DefaultWebTextDiscoveryInterval
	} else {
		c.DiscoveryInterval = interval
	}

	if c.MaxConcurrencyPerAccount == 0 {
		c.MaxConcurrencyPerAccount = DefaultWebTextMaxConcurrencyPerAccount
	} else if c.MaxConcurrencyPerAccount < 1 {
		warnings = append(warnings, fmt.Sprintf("web-text.max-concurrency-per-account %d is below 1; using %d", c.MaxConcurrencyPerAccount, DefaultWebTextMaxConcurrencyPerAccount))
		c.MaxConcurrencyPerAccount = DefaultWebTextMaxConcurrencyPerAccount
	}

	if c.MaxImages < 0 || c.MaxImages > maxWebTextMaxImages {
		fixed := min(max(c.MaxImages, 0), maxWebTextMaxImages)
		warnings = append(warnings, fmt.Sprintf("web-text.max-images %d is outside 0-%d; using %d", c.MaxImages, maxWebTextMaxImages, fixed))
		c.MaxImages = fixed
	}

	if c.ZipMaxImages != nil {
		value := *c.ZipMaxImages
		if value < 0 || value > maxWebTextZipMaxImages {
			warnings = append(warnings, fmt.Sprintf("web-text.zip-max-images %d is outside 0-%d; using %d", value, maxWebTextZipMaxImages, DefaultWebTextZipMaxImages))
			value = DefaultWebTextZipMaxImages
		}
		// Copy so a normalized copy never shares the pointer with its source.
		c.ZipMaxImages = &value
	}
	if c.ZipMaxSizeMB != nil {
		value := *c.ZipMaxSizeMB
		if value < 1 || value > maxWebTextZipMaxSizeMB {
			warnings = append(warnings, fmt.Sprintf("web-text.zip-max-size-mb %d is outside 1-%d; using %d", value, maxWebTextZipMaxSizeMB, DefaultWebTextZipMaxSizeMB))
			value = DefaultWebTextZipMaxSizeMB
		}
		c.ZipMaxSizeMB = &value
	}

	if c.MessagesPerHour != nil {
		if value := *c.MessagesPerHour; value < 0 || value > maxWebTextMessagesPerHour {
			warnings = append(warnings, fmt.Sprintf("web-text.messages-per-hour %d is outside 0-%d; using %d", value, maxWebTextMessagesPerHour, DefaultWebTextMessagesPerHour))
			fixed := DefaultWebTextMessagesPerHour
			c.MessagesPerHour = &fixed
		} else {
			// Copy so a normalized copy never shares the pointer with its source.
			copied := value
			c.MessagesPerHour = &copied
		}
	}

	models := make([]WebTextModel, 0, len(c.Models))
	seen := make(map[string]struct{}, len(c.Models))
	for i, model := range c.Models {
		alias := strings.TrimSpace(model.Alias)
		if alias == "" {
			warnings = append(warnings, fmt.Sprintf("web-text.models[%d] has an empty alias; dropped", i))
			continue
		}
		if strings.Contains(alias, "/") {
			// Web aliases are accessed only by their plain base name; a '/' would
			// collide with provider/account prefix routing.
			warnings = append(warnings, fmt.Sprintf("web-text.models[%d] alias %q contains '/'; dropped", i, alias))
			continue
		}
		if thinking.ParseSuffix(alias).HasSuffix {
			// Web aliases are accessed only by their plain base name; clients
			// append a thinking suffix at request time instead.
			warnings = append(warnings, fmt.Sprintf("web-text.models[%d] alias %q carries a thinking suffix; dropped", i, alias))
			continue
		}
		key := strings.ToLower(alias)
		if _, ok := seen[key]; ok {
			warnings = append(warnings, fmt.Sprintf("web-text.models[%d] alias %q is a duplicate; dropped", i, alias))
			continue
		}
		candidates := make([]WebTextCandidate, 0, len(model.Candidates))
		for j, candidate := range model.Candidates {
			candidate.Model = strings.TrimSpace(candidate.Model)
			if candidate.Model == "" {
				warnings = append(warnings, fmt.Sprintf("web-text alias %q candidate[%d] has an empty model; dropped", alias, j))
				continue
			}
			if candidate.ContextLimitTokens < 0 {
				warnings = append(warnings, fmt.Sprintf("web-text alias %q candidate %q context-limit-tokens %d is negative; using default", alias, candidate.Model, candidate.ContextLimitTokens))
				candidate.ContextLimitTokens = 0
			}
			if candidate.MaxChars < -1 {
				warnings = append(warnings, fmt.Sprintf("web-text alias %q candidate %q max-chars %d is invalid; using default", alias, candidate.Model, candidate.MaxChars))
				candidate.MaxChars = 0
			}
			candidates = append(candidates, candidate)
		}
		if len(candidates) == 0 {
			warnings = append(warnings, fmt.Sprintf("web-text alias %q has no candidates; dropped", alias))
			continue
		}
		toolProtocol, validProtocol := normalizeWebTextToolProtocol(model.ToolProtocol)
		if !validProtocol {
			warnings = append(warnings, fmt.Sprintf("web-text alias %q tool-protocol %q is invalid (auto, tool_call or action); using auto", alias, model.ToolProtocol))
		}
		shape, shapeWarnings := normalizeWebTextCodexShape(alias, model.CodexShape)
		warnings = append(warnings, shapeWarnings...)
		seen[key] = struct{}{}
		models = append(models, WebTextModel{Alias: alias, Candidates: candidates, ToolProtocol: toolProtocol, CodexShape: shape, ParallelToolCalls: model.ParallelToolCalls})
	}
	c.Models = models
	return warnings
}

// DiscoveryIntervalDuration returns the parsed discovery interval, falling back
// to the default when the value is missing or below the minimum.
func (c WebTextConfig) DiscoveryIntervalDuration() time.Duration {
	d, errParse := time.ParseDuration(strings.TrimSpace(c.DiscoveryInterval))
	if errParse != nil || d < minWebTextDiscoveryInterval {
		d, _ = time.ParseDuration(DefaultWebTextDiscoveryInterval)
	}
	return d
}

// EffectiveContextLimit returns the token limit for this candidate: an explicit
// positive value wins, the _gate_12/_gate_13 models default to 100000 and all
// other models default to 22000.
func (c WebTextCandidate) EffectiveContextLimit() int {
	if c.ContextLimitTokens > 0 {
		return c.ContextLimitTokens
	}
	name := strings.ToLower(strings.TrimSpace(c.Model))
	if strings.HasSuffix(name, "_gate_12") || strings.HasSuffix(name, "_gate_13") {
		return DefaultWebTextGateContextLimitTokens
	}
	return DefaultWebTextContextLimitTokens
}

// EffectiveMaxChars returns the request character cap for this candidate.
// Zero means unlimited: explicit -1, or any model whose name contains "_gate_".
func (c WebTextCandidate) EffectiveMaxChars() int {
	if c.MaxChars == -1 {
		return 0
	}
	if c.MaxChars > 0 {
		return c.MaxChars
	}
	if strings.Contains(strings.ToLower(c.Model), "_gate_") {
		return 0
	}
	return DefaultWebTextMaxChars
}

// WebTextActive reports whether the web-text line may run under cfg. When it
// may not, the returned reason explains why.
func WebTextActive(cfg *Config) (bool, string) {
	if cfg == nil {
		return false, "config is nil"
	}
	if !cfg.WebText.Enabled {
		return false, "web-text.enabled is false"
	}
	if cfg.NonStreamKeepAliveInterval > 0 {
		return false, "nonstream-keepalive-interval > 0 is incompatible with web-text (gateway errors need real status codes)"
	}
	if cfg.Home.Enabled {
		return false, "home control plane is enabled; web-text is not supported in home mode"
	}
	return true, ""
}

// NormalizeWebTextConfig normalizes the web-text section and logs any warnings.
func (cfg *Config) NormalizeWebTextConfig() []string {
	if cfg == nil {
		return nil
	}
	warnings := cfg.WebText.Normalize()
	for _, warning := range warnings {
		log.Warn(warning)
	}
	return warnings
}

// webTextConfigDocument is the JSON shape of a WebTextConfig in the management
// API and in the etag input: every global field is explicit and models is
// always an array.
type webTextConfigDocument struct {
	Enabled                  bool           `json:"enabled"`
	ErrorStatus              int            `json:"error-status"`
	DiscoveryInterval        string         `json:"discovery-interval"`
	MaxConcurrencyPerAccount int            `json:"max-concurrency-per-account"`
	MessagesPerHour          int            `json:"messages-per-hour"`
	MaxImages                int            `json:"max-images"`
	ZipMaxImages             int            `json:"zip-max-images"`
	ZipMaxSizeMB             int            `json:"zip-max-size-mb"`
	Models                   []WebTextModel `json:"models"`
}

// NormalizedWebTextConfig returns a normalized copy of wt (defaults filled)
// with a non-nil Models slice. wt itself is not modified.
func NormalizedWebTextConfig(wt WebTextConfig) WebTextConfig {
	out := wt
	out.Models = append([]WebTextModel(nil), wt.Models...)
	out.Normalize()
	if out.Models == nil {
		out.Models = []WebTextModel{}
	}
	return out
}

// WebTextConfigJSON returns the canonical JSON of the normalized copy of wt.
// models is always an array ("[]" when empty).
func WebTextConfigJSON(wt WebTextConfig) []byte {
	n := NormalizedWebTextConfig(wt)
	data, errMarshal := json.Marshal(webTextConfigDocument{
		Enabled:                  n.Enabled,
		ErrorStatus:              n.ErrorStatus,
		DiscoveryInterval:        n.DiscoveryInterval,
		MaxConcurrencyPerAccount: n.MaxConcurrencyPerAccount,
		MessagesPerHour:          n.EffectiveMessagesPerHour(),
		MaxImages:                n.MaxImages,
		ZipMaxImages:             n.EffectiveZipMaxImages(),
		ZipMaxSizeMB:             n.EffectiveZipMaxBytes() >> 20,
		Models:                   n.Models,
	})
	if errMarshal != nil {
		// The document holds only strings, numbers and booleans.
		return []byte("{}")
	}
	return data
}

// WebTextConfigETag returns the version tag of wt: the first 16 bytes of the
// SHA-256 of its canonical JSON, hex encoded. The management API and the
// service use it to compare the saved and the applied web-text config.
func WebTextConfigETag(wt WebTextConfig) string {
	sum := sha256.Sum256(WebTextConfigJSON(wt))
	return hex.EncodeToString(sum[:16])
}
