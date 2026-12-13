// Package config provides configuration management for the CLI Proxy API server.
// It handles loading and parsing YAML configuration files, and provides structured
// access to application settings including server port, authentication directory,
// debug settings, proxy configuration, and API keys.
package config

import (
	"hash/fnv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/sdk/proxyutil"
)

const (
	DefaultWebImageModel                          = "gpt-image-web"
	DefaultWebImagePollTimeout                    = "120s"
	DefaultWebImageTotalDeadline                  = "150s"
	DefaultWebImageFreeLimitCooldown              = "3h"
	DefaultWebImagePollInterval                   = "1s"
	DefaultWebImagePoWTimeout                     = "20s"
	DefaultWebImageMaxBytes                 int64 = 20 * 1024 * 1024
	WebImageMaxInputImages                        = 16
	DefaultWebImageMaxConcurrency                 = 4
	DefaultWebImageMaxConcurrencyPerAccount       = 1
	DefaultWebImageUserAgent                      = "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36"
	DefaultWebImageClientVersion                  = "prod-be885abbfcfe7b1f511e88b3003d9ee44757fbad"
	DefaultWebImageClientBuild                    = "5955942"
)

// SDKConfig represents the application's configuration, loaded from a YAML file.
type SDKConfig struct {
	// ProxyURL is the URL of an optional proxy server to use for outbound requests.
	ProxyURL string `yaml:"proxy-url" json:"proxy-url"`

	// ProviderProxyURLs maps a provider (account type) name such as "codex",
	// "antigravity" or "claude" to a proxy URL. It overrides the global ProxyURL
	// for credentials of that provider only, and is itself overridden by a
	// per-credential proxy_url. Keys are matched case-insensitively.
	ProviderProxyURLs map[string]string `yaml:"provider-proxy-url,omitempty" json:"provider-proxy-url,omitempty"`

	// DisableImageGeneration controls whether the built-in image_generation tool is injected/allowed.
	//
	// Supported values:
	//   - false (default): image_generation is enabled everywhere (normal behavior).
	//   - true: image_generation is disabled everywhere. The server stops injecting it, removes it from request payloads,
	//     and returns 404 for /v1/images/generations and /v1/images/edits.
	//   - "chat": disable image_generation injection for all non-images endpoints (e.g. /v1/responses, /v1/chat/completions),
	//     while keeping /v1/images/generations and /v1/images/edits enabled and preserving image_generation there.
	//   - "passthrough": do not modify the tool list on non-images endpoints — keep image_generation if the client
	//     sent it and do not inject it otherwise; on /v1/images/generations and /v1/images/edits behave like "chat".
	DisableImageGeneration DisableImageGenerationMode `yaml:"disable-image-generation" json:"disable-image-generation"`

	// GPTImage2BaseModel sets the base (mainline) model used by the legacy hosted
	// image_generation tool path when a Codex image request is not proxied directly
	// through the Image API.
	//
	// The value must start with "gpt-" (case-insensitive). If empty or invalid, the
	// default base model ("gpt-5.4-mini") is used.
	GPTImage2BaseModel string `yaml:"gpt-image-2-base-model,omitempty" json:"gpt-image-2-base-model,omitempty"`

	// VideoResultAuthCacheTTL controls how long video IDs stay pinned to the credential
	// that created them. Accepts duration strings like "30m" or "3h".
	// Empty or invalid values use the default 3h.
	VideoResultAuthCacheTTL string `yaml:"video-result-auth-cache-ttl,omitempty" json:"video-result-auth-cache-ttl,omitempty"`

	WebImageConfig `yaml:",inline"`

	// ForceModelPrefix requires explicit model prefixes (e.g., "teamA/gemini-3-pro-preview")
	// to target prefixed credentials. When false, unprefixed model requests may use prefixed
	// credentials as well.
	ForceModelPrefix bool `yaml:"force-model-prefix" json:"force-model-prefix"`

	// RequestLog enables or disables detailed request logging functionality.
	RequestLog bool `yaml:"request-log" json:"request-log"`

	// CodexOptimizeMultiAgentV2 mirrors the provider-wide runtime setting for API handlers.
	CodexOptimizeMultiAgentV2 bool `yaml:"-" json:"-"`

	// CodexOrphanDelegationCompatibility mirrors the provider-wide runtime setting for API handlers.
	CodexOrphanDelegationCompatibility bool `yaml:"-" json:"-"`

	// ClaudeCode configures Claude Code compatibility behavior.
	ClaudeCode ClaudeCodeConfig `yaml:"claude-code" json:"claude-code"`

	// APIKeys is a list of keys for authenticating clients to this proxy server.
	APIKeys []string `yaml:"api-keys" json:"api-keys"`

	// PassthroughHeaders controls whether upstream response headers are forwarded to downstream clients.
	// Default is false (disabled).
	PassthroughHeaders bool `yaml:"passthrough-headers" json:"passthrough-headers"`

	// Streaming configures server-side streaming behavior (keep-alives and safe bootstrap retries).
	Streaming StreamingConfig `yaml:"streaming" json:"streaming"`

	// NonStreamKeepAliveInterval controls how often blank lines are emitted for non-streaming responses.
	// <= 0 disables keep-alives. Value is in seconds.
	NonStreamKeepAliveInterval int `yaml:"nonstream-keepalive-interval,omitempty" json:"nonstream-keepalive-interval,omitempty"`
}

// WebImageConfig controls the opt-in ChatGPT web image generation route.
type WebImageConfig struct {
	WebImageGeneration               bool     `yaml:"web-image-generation" json:"web-image-generation"`
	WebImageFreeOnly                 bool     `yaml:"web-image-free-only" json:"web-image-free-only"`
	WebImageModels                   []string `yaml:"web-image-models,omitempty" json:"web-image-models,omitempty"`
	WebImageBaseModel                string   `yaml:"web-image-base-model,omitempty" json:"web-image-base-model,omitempty"`
	WebImagePollTimeout              string   `yaml:"web-image-poll-timeout,omitempty" json:"web-image-poll-timeout,omitempty"`
	WebImageTotalDeadline            string   `yaml:"web-image-total-deadline,omitempty" json:"web-image-total-deadline,omitempty"`
	WebImageFreeLimitCooldown        string   `yaml:"web-image-free-limit-cooldown,omitempty" json:"web-image-free-limit-cooldown,omitempty"`
	WebImagePollInterval             string   `yaml:"web-image-poll-interval,omitempty" json:"web-image-poll-interval,omitempty"`
	WebImagePoWTimeout               string   `yaml:"web-image-pow-timeout,omitempty" json:"web-image-pow-timeout,omitempty"`
	WebImageMaxBytes                 int64    `yaml:"web-image-max-bytes,omitempty" json:"web-image-max-bytes,omitempty"`
	WebImageMaxConcurrency           int      `yaml:"web-image-max-concurrency,omitempty" json:"web-image-max-concurrency,omitempty"`
	WebImageMaxConcurrencyPerAccount int      `yaml:"web-image-max-concurrency-per-account,omitempty" json:"web-image-max-concurrency-per-account,omitempty"`
	WebImageUserAgent                string   `yaml:"web-image-user-agent,omitempty" json:"web-image-user-agent,omitempty"`
	WebImageClientVersion            string   `yaml:"web-image-client-version,omitempty" json:"web-image-client-version,omitempty"`
	WebImageClientBuild              string   `yaml:"web-image-client-build,omitempty" json:"web-image-client-build,omitempty"`
}

// SetWebImageDefaults applies defaults before unmarshalling so explicit false
// values remain distinguishable from an absent web-image-free-only key.
func (c *SDKConfig) SetWebImageDefaults() {
	if c == nil {
		return
	}
	c.WebImageFreeOnly = true
	c.WebImageModels = []string{DefaultWebImageModel}
	c.WebImagePollTimeout = DefaultWebImagePollTimeout
	c.WebImageTotalDeadline = DefaultWebImageTotalDeadline
	c.WebImageFreeLimitCooldown = DefaultWebImageFreeLimitCooldown
	c.WebImagePollInterval = DefaultWebImagePollInterval
	c.WebImagePoWTimeout = DefaultWebImagePoWTimeout
	c.WebImageMaxBytes = DefaultWebImageMaxBytes
	c.WebImageMaxConcurrency = DefaultWebImageMaxConcurrency
	c.WebImageMaxConcurrencyPerAccount = DefaultWebImageMaxConcurrencyPerAccount
	c.WebImageUserAgent = DefaultWebImageUserAgent
	c.WebImageClientVersion = DefaultWebImageClientVersion
	c.WebImageClientBuild = DefaultWebImageClientBuild
}

// NormalizeWebImageConfig removes duplicate aliases and repairs invalid limits.
func (c *SDKConfig) NormalizeWebImageConfig() {
	if c == nil {
		return
	}

	models := make([]string, 0, len(c.WebImageModels))
	seen := make(map[string]struct{}, len(c.WebImageModels))
	for _, model := range c.WebImageModels {
		model = strings.TrimSpace(model)
		if model == "" {
			continue
		}
		key := strings.ToLower(model)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		models = append(models, model)
	}
	if len(models) == 0 {
		models = []string{DefaultWebImageModel}
	}
	c.WebImageModels = models
	c.WebImageBaseModel = strings.TrimSpace(c.WebImageBaseModel)
	c.WebImagePollTimeout = positiveDurationOrDefault(c.WebImagePollTimeout, DefaultWebImagePollTimeout)
	c.WebImageTotalDeadline = positiveDurationOrDefault(c.WebImageTotalDeadline, DefaultWebImageTotalDeadline)
	c.WebImageFreeLimitCooldown = positiveDurationOrDefault(c.WebImageFreeLimitCooldown, DefaultWebImageFreeLimitCooldown)
	c.WebImagePollInterval = positiveDurationOrDefault(c.WebImagePollInterval, DefaultWebImagePollInterval)
	c.WebImagePoWTimeout = positiveDurationOrDefault(c.WebImagePoWTimeout, DefaultWebImagePoWTimeout)
	if c.WebImageMaxBytes <= 0 {
		c.WebImageMaxBytes = DefaultWebImageMaxBytes
	}
	if c.WebImageMaxConcurrency <= 0 {
		c.WebImageMaxConcurrency = DefaultWebImageMaxConcurrency
	}
	if c.WebImageMaxConcurrencyPerAccount <= 0 {
		c.WebImageMaxConcurrencyPerAccount = DefaultWebImageMaxConcurrencyPerAccount
	}
	c.WebImageUserAgent = strings.TrimSpace(c.WebImageUserAgent)
	if c.WebImageUserAgent == "" {
		c.WebImageUserAgent = DefaultWebImageUserAgent
	}
	c.WebImageClientVersion = strings.TrimSpace(c.WebImageClientVersion)
	c.WebImageClientBuild = strings.TrimSpace(c.WebImageClientBuild)
}

func positiveDurationOrDefault(value, fallback string) string {
	value = strings.TrimSpace(value)
	duration, errParse := time.ParseDuration(value)
	if errParse != nil || duration <= 0 {
		return fallback
	}
	return value
}

// ClaudeCodeConfig configures Claude Code compatibility behavior.
type ClaudeCodeConfig struct {
	// DisableCloakingModelList disables model ID cloaking in Anthropic model list responses.
	DisableCloakingModelList bool `yaml:"disable-cloaking-model-list" json:"disable-cloaking-model-list"`
}

// StreamingConfig holds server streaming behavior configuration.
type StreamingConfig struct {
	// KeepAliveSeconds controls how often the server emits SSE heartbeats (": keep-alive\n\n")
	// or WebSocket Ping control frames.
	// <= 0 disables keep-alives. Default is 0.
	KeepAliveSeconds int `yaml:"keepalive-seconds,omitempty" json:"keepalive-seconds,omitempty"`

	// BootstrapRetries controls how many times the server may retry a streaming request before any bytes are sent,
	// to allow auth rotation / transient recovery.
	// <= 0 disables bootstrap retries. Default is 0.
	BootstrapRetries int `yaml:"bootstrap-retries,omitempty" json:"bootstrap-retries,omitempty"`
}

// NormalizeProviderProxyURLs trims and lowercases provider keys and drops empty entries.
func (c *SDKConfig) NormalizeProviderProxyURLs() {
	if c == nil {
		return
	}
	if len(c.ProviderProxyURLs) == 0 {
		c.ProviderProxyURLs = nil
		return
	}
	out := make(map[string]string, len(c.ProviderProxyURLs))
	for k, v := range c.ProviderProxyURLs {
		key := strings.ToLower(strings.TrimSpace(k))
		value := strings.TrimSpace(v)
		if key == "" || value == "" {
			continue
		}
		out[key] = value
	}
	if len(out) == 0 {
		c.ProviderProxyURLs = nil
		return
	}
	c.ProviderProxyURLs = out
}

// providerProxyURLList returns every proxy configured for the given provider.
// A provider entry may hold several comma-separated proxy URLs.
func (c *SDKConfig) providerProxyURLList(provider string) []string {
	if c == nil || len(c.ProviderProxyURLs) == 0 {
		return nil
	}
	key := strings.ToLower(strings.TrimSpace(provider))
	if key == "" {
		return nil
	}
	raw, ok := c.ProviderProxyURLs[key]
	if !ok {
		// Tolerate maps that were not normalized (e.g. set programmatically).
		for k, v := range c.ProviderProxyURLs {
			if strings.EqualFold(strings.TrimSpace(k), key) {
				raw, ok = v, true
				break
			}
		}
	}
	if !ok {
		return nil
	}
	parts := strings.Split(raw, ",")
	out := parts[:0]
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

// ProviderProxyURL returns the proxy configured for the given provider, or "" when none is set.
// When the provider lists several proxies, the first one is returned.
func (c *SDKConfig) ProviderProxyURL(provider string) string {
	return c.ProviderProxyURLFor(provider, "")
}

// ProviderProxyURLFor returns the proxy a credential of the given provider should use.
// When the provider lists several proxies, stickyKey (normally the credential ID) is
// hashed to pick one, so a credential always leaves through the same proxy while the
// provider's credentials spread evenly across the list. An empty stickyKey picks the first.
// A bind6 prefix entry is narrowed to the credential's own source address, or to "" when the
// credential falls outside the entry's percent.
func (c *SDKConfig) ProviderProxyURLFor(provider, stickyKey string) string {
	list := c.providerProxyURLList(provider)
	if len(list) == 0 {
		return ""
	}
	if len(list) == 1 || stickyKey == "" {
		return proxyutil.ExpandBind6(list[0], stickyKey)
	}
	h := fnv.New32a()
	_, _ = h.Write([]byte(stickyKey))
	return proxyutil.ExpandBind6(list[int(h.Sum32()%uint32(len(list)))], stickyKey)
}

// ResolveProxyURL picks the effective proxy for a credential using the priority
// per-credential proxy_url > provider-proxy-url[provider] > global proxy-url.
// An empty result means "inherit" (environment proxies or direct connection).
func (c *SDKConfig) ResolveProxyURL(authProxyURL, provider string) string {
	return c.ResolveProxyURLFor(authProxyURL, provider, "")
}

// ResolveProxyURLFor is ResolveProxyURL with a sticky key that selects among several
// provider proxies; see ProviderProxyURLFor.
func (c *SDKConfig) ResolveProxyURLFor(authProxyURL, provider, stickyKey string) string {
	if p := strings.TrimSpace(authProxyURL); p != "" {
		return p
	}
	if c == nil {
		return ""
	}
	if p := c.ProviderProxyURLFor(provider, stickyKey); p != "" {
		return p
	}
	return proxyutil.ExpandBind6(strings.TrimSpace(c.ProxyURL), stickyKey)
}
