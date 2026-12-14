package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"strings"
	"syscall"

	log "github.com/sirupsen/logrus"
	"gopkg.in/yaml.v3"
)

// LoadConfig reads a YAML configuration file from the given path,
// unmarshals it into a Config struct, applies environment variable overrides,
// and returns it.
//
// Parameters:
//   - configFile: The path to the YAML configuration file
//
// Returns:
//   - *Config: The loaded configuration
//   - error: An error if the configuration could not be loaded
func LoadConfig(configFile string) (*Config, error) {
	return LoadConfigOptional(configFile, false)
}

// LoadConfigOptional reads YAML from configFile.
// If optional is true and the file is missing, it returns an empty Config.
// If optional is true and the file is empty or invalid, it returns an empty Config.
func LoadConfigOptional(configFile string, optional bool) (*Config, error) {
	// Read the entire configuration file into memory.
	data, err := os.ReadFile(configFile)
	if err != nil {
		if optional {
			if os.IsNotExist(err) || errors.Is(err, syscall.EISDIR) {
				// Missing and optional: return empty config (cloud deploy standby).
				cfg := &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}
				cfg.NormalizePluginsConfig()
				return cfg, nil
			}
		}
		return nil, fmt.Errorf("failed to read config file: %w", err)
	}

	// In cloud deploy mode (optional=true), if file is empty or contains only whitespace, return empty config.
	if optional && len(bytes.TrimSpace(data)) == 0 {
		cfg := &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}
		cfg.NormalizePluginsConfig()
		return cfg, nil
	}

	cfg, errDecode := decodeConfigYAML(data)
	if errDecode != nil {
		if optional {
			// In cloud deploy mode, an invalid payload yields an empty config instead of an error.
			cfgOptional := &Config{CredentialInFlight: DefaultCredentialInFlightConfig()}
			cfgOptional.NormalizePluginsConfig()
			return cfgOptional, nil
		}
		return nil, errDecode
	}
	errFinish := finishLoadedConfig(cfg, func(hashed string) {
		// Persist the hashed value back to the config file to avoid re-hashing on next startup.
		// Preserve YAML comments and ordering; update only the nested key.
		_ = SaveConfigPreserveCommentsUpdateNestedScalar(configFile, []string{"remote-management", "secret-key"}, hashed)
	})
	if errFinish != nil {
		return nil, errFinish
	}
	return cfg, nil
}

// LoadConfigBytes parses a config file payload with exactly the parsing,
// normalization and validation rules of LoadConfig (used by the config file
// watcher), without touching the file system. A plaintext remote management
// key is hashed in memory only.
// LoadConfigData loads the config from data that was read from configFile,
// with the same rules as LoadConfig (including the secret-key hash write-back
// to configFile). Callers that hash the bytes they load use it so the hash
// always describes the applied config.
func LoadConfigData(configFile string, data []byte) (*Config, error) {
	cfg, errDecode := decodeConfigYAML(data)
	if errDecode != nil {
		return nil, errDecode
	}
	errFinish := finishLoadedConfig(cfg, func(hashed string) {
		_ = SaveConfigPreserveCommentsUpdateNestedScalar(configFile, []string{"remote-management", "secret-key"}, hashed)
	})
	if errFinish != nil {
		return nil, errFinish
	}
	return cfg, nil
}

func LoadConfigBytes(data []byte) (*Config, error) {
	cfg, errDecode := decodeConfigYAML(data)
	if errDecode != nil {
		return nil, errDecode
	}
	if errFinish := finishLoadedConfig(cfg, nil); errFinish != nil {
		return nil, errFinish
	}
	return cfg, nil
}

// decodeConfigYAML validates the raw credential weights and unmarshals data
// over the load defaults.
func decodeConfigYAML(data []byte) (*Config, error) {
	if errValidate := validateCredentialWeightYAML(data); errValidate != nil {
		return nil, errValidate
	}
	// Unmarshal the YAML data into the Config struct.
	var cfg Config
	// Set defaults before unmarshal so that absent keys keep defaults.
	cfg.Host = "" // Default empty: binds to all interfaces (IPv4 + IPv6)
	cfg.LoggingToFile = false
	cfg.LogsMaxTotalSizeMB = 0
	cfg.ErrorLogsMaxFiles = 10
	cfg.UsageStatisticsEnabled = false
	cfg.UsageStatsEnabled = false
	cfg.UsageStatsRetentionDays = 90
	cfg.RedisUsageQueueRetentionSeconds = 60
	cfg.DisableCooling = false
	cfg.SaveCooldownStatus = true
	cfg.TransientErrorCooldownSeconds = 0
	cfg.QuotaCooldownBaseSeconds = 0
	cfg.DisableImageGeneration = DisableImageGenerationOff
	cfg.SetWebImageDefaults()
	cfg.WebsocketAuth = true
	cfg.Pprof.Enable = false
	cfg.Pprof.Addr = DefaultPprofAddr
	cfg.Discovery.Enabled = false
	cfg.Discovery.ServiceType = DefaultDiscoveryServiceType
	cfg.Discovery.Subtypes = []string{"_chat-completions", "_responses", "_messages", "_generate-content", "_interactions"}
	cfg.RemoteManagement.PanelGitHubRepository = DefaultPanelGitHubRepository
	cfg.CredentialInFlight = DefaultCredentialInFlightConfig()
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		return nil, fmt.Errorf("failed to parse config file: %w", err)
	}
	return &cfg, nil
}

// finishLoadedConfig applies the post-unmarshal validation and normalization
// of LoadConfig. onSecretHashed, when set, receives the bcrypt hash of a
// plaintext remote management key.
func finishLoadedConfig(cfg *Config, onSecretHashed func(hashed string)) error {
	for provider, rate := range cfg.ProviderRequestRateCap {
		if errValidate := rate.Validate(); errValidate != nil {
			return fmt.Errorf("provider-request-rate-cap.%s: %w", provider, errValidate)
		}
		cfg.ProviderRequestRateCap[provider] = rate.WithDefaults()
	}
	cfg.CredentialConcurrency = cfg.CredentialConcurrency.WithDefaults()
	if errValidate := cfg.CredentialInFlight.Validate(); errValidate != nil {
		return errValidate
	}
	if cfg.Discovery.ServiceType == "" {
		cfg.Discovery.ServiceType = DefaultDiscoveryServiceType
	}
	if len(cfg.Discovery.Subtypes) == 0 {
		cfg.Discovery.Subtypes = []string{"_chat-completions", "_responses", "_messages", "_generate-content", "_interactions"}
	}
	if errValidate := cfg.Codex.LiveMediaRelay.Validate(); errValidate != nil {
		return errValidate
	}
	if errValidate := cfg.Codex.AccountConcurrency.Validate(); errValidate != nil {
		return errValidate
	}
	cfg.Codex.FastSessionIDs.Normalize()
	cfg.Codex.SpeedPriority.Normalize()
	cfg.Codex.EgressPool.Normalize()
	cfg.IPv6Egress.Normalize()
	if errValidate := cfg.ValidateCredentialWeights(); errValidate != nil {
		return errValidate
	}

	// Hash remote management key if plaintext is detected (nested)
	// We consider a value to be already hashed if it looks like a bcrypt hash ($2a$, $2b$, or $2y$ prefix).
	if cfg.RemoteManagement.SecretKey != "" && !looksLikeBcrypt(cfg.RemoteManagement.SecretKey) {
		hashed, errHash := hashSecret(cfg.RemoteManagement.SecretKey)
		if errHash != nil {
			return fmt.Errorf("failed to hash remote management key: %w", errHash)
		}
		cfg.RemoteManagement.SecretKey = hashed
		if onSecretHashed != nil {
			onSecretHashed(hashed)
		}
	}

	cfg.RemoteManagement.PanelGitHubRepository = strings.TrimSpace(cfg.RemoteManagement.PanelGitHubRepository)
	if cfg.RemoteManagement.PanelGitHubRepository == "" {
		cfg.RemoteManagement.PanelGitHubRepository = DefaultPanelGitHubRepository
	}

	cfg.Pprof.Addr = strings.TrimSpace(cfg.Pprof.Addr)
	if cfg.Pprof.Addr == "" {
		cfg.Pprof.Addr = DefaultPprofAddr
	}

	if cfg.LogsMaxTotalSizeMB < 0 {
		cfg.LogsMaxTotalSizeMB = 0
	}

	if cfg.ErrorLogsMaxFiles < 0 {
		cfg.ErrorLogsMaxFiles = 10
	}

	if cfg.RedisUsageQueueRetentionSeconds <= 0 {
		cfg.RedisUsageQueueRetentionSeconds = 60
	} else if cfg.RedisUsageQueueRetentionSeconds > 3600 {
		log.WithField("value", cfg.RedisUsageQueueRetentionSeconds).Warn("redis-usage-queue-retention-seconds too large; clamping to 3600")
		cfg.RedisUsageQueueRetentionSeconds = 3600
	}

	if cfg.MaxRetryCredentials < 0 {
		cfg.MaxRetryCredentials = 0
	}
	if cfg.MaxConcurrentRequests < 0 {
		cfg.MaxConcurrentRequests = 0
	}
	if cfg.MaxConcurrentRequestBodyMB < 0 {
		cfg.MaxConcurrentRequestBodyMB = 0
	}
	cfg.NormalizeWebImageConfig()
	cfg.NormalizeWebTextConfig()
	cfg.NormalizeProviderProxyURLs()

	cfg.NormalizePluginsConfig()
	if errResolvePluginsDir := cfg.ResolvePluginsDir(); errResolvePluginsDir != nil && cfg.Plugins.Enabled {
		return errResolvePluginsDir
	}

	// Sanitize Gemini API key configuration and migrate legacy entries.
	cfg.SanitizeGeminiKeys()

	// Sanitize native Interactions API key configuration.
	cfg.SanitizeInteractionsKeys()

	// Sanitize Vertex-compatible API keys.
	cfg.SanitizeVertexCompatKeys()

	// Sanitize Codex keys: drop entries without base-url
	cfg.SanitizeCodexKeys()

	// Sanitize xAI keys: drop entries without base-url
	cfg.SanitizeXAIKeys()

	// Sanitize Meta keys.
	cfg.SanitizeMetaKeys()

	// Sanitize Codex header defaults.
	cfg.SanitizeCodexHeaderDefaults()

	// Sanitize Claude header defaults.
	cfg.SanitizeClaudeHeaderDefaults()

	// Sanitize Claude key headers
	cfg.SanitizeClaudeKeys()

	// Sanitize OpenAI compatibility providers: drop entries without base-url
	cfg.SanitizeOpenAICompatibility()

	// Normalize OAuth provider model exclusion map.
	cfg.OAuthExcludedModels = NormalizeOAuthExcludedModels(cfg.OAuthExcludedModels)

	// Normalize global OAuth model name aliases.
	cfg.SanitizeOAuthModelAlias()

	// Normalize global OAuth request-scoped error rules.
	cfg.SanitizeOAuthRequestScopedErrors()

	// Validate raw payload rules and drop invalid entries.
	cfg.SanitizePayloadRules()

	return nil
}
