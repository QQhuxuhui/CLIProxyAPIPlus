package diff

import (
	"fmt"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// BuildConfigChangeDetails computes a redacted, human-readable list of config changes.
// Secrets are never printed; only structural or non-sensitive fields are surfaced.
func BuildConfigChangeDetails(oldCfg, newCfg *config.Config) []string {
	changes := make([]string, 0, 16)
	if oldCfg == nil || newCfg == nil {
		return changes
	}

	// Simple scalars
	if oldCfg.Port != newCfg.Port {
		changes = append(changes, fmt.Sprintf("port: %d -> %d", oldCfg.Port, newCfg.Port))
	}
	if oldCfg.AuthDir != newCfg.AuthDir {
		changes = append(changes, fmt.Sprintf("auth-dir: %s -> %s", oldCfg.AuthDir, newCfg.AuthDir))
	}
	if oldCfg.Debug != newCfg.Debug {
		changes = append(changes, fmt.Sprintf("debug: %t -> %t", oldCfg.Debug, newCfg.Debug))
	}
	if oldCfg.Pprof.Enable != newCfg.Pprof.Enable {
		changes = append(changes, fmt.Sprintf("pprof.enable: %t -> %t", oldCfg.Pprof.Enable, newCfg.Pprof.Enable))
	}
	if strings.TrimSpace(oldCfg.Pprof.Addr) != strings.TrimSpace(newCfg.Pprof.Addr) {
		changes = append(changes, fmt.Sprintf("pprof.addr: %s -> %s", strings.TrimSpace(oldCfg.Pprof.Addr), strings.TrimSpace(newCfg.Pprof.Addr)))
	}
	if oldCfg.Pprof.MutexProfileFraction != newCfg.Pprof.MutexProfileFraction {
		changes = append(changes, fmt.Sprintf("pprof.mutex-profile-fraction: %d -> %d", oldCfg.Pprof.MutexProfileFraction, newCfg.Pprof.MutexProfileFraction))
	}
	if oldCfg.LoggingToFile != newCfg.LoggingToFile {
		changes = append(changes, fmt.Sprintf("logging-to-file: %t -> %t", oldCfg.LoggingToFile, newCfg.LoggingToFile))
	}
	if oldCfg.UsageStatisticsEnabled != newCfg.UsageStatisticsEnabled {
		changes = append(changes, fmt.Sprintf("usage-statistics-enabled: %t -> %t", oldCfg.UsageStatisticsEnabled, newCfg.UsageStatisticsEnabled))
	}
	if oldCfg.RedisUsageQueueRetentionSeconds != newCfg.RedisUsageQueueRetentionSeconds {
		changes = append(changes, fmt.Sprintf("redis-usage-queue-retention-seconds: %d -> %d", oldCfg.RedisUsageQueueRetentionSeconds, newCfg.RedisUsageQueueRetentionSeconds))
	}
	if oldCfg.DisableCooling != newCfg.DisableCooling {
		changes = append(changes, fmt.Sprintf("disable-cooling: %t -> %t", oldCfg.DisableCooling, newCfg.DisableCooling))
	}
	if oldCfg.SaveCooldownStatus != newCfg.SaveCooldownStatus {
		changes = append(changes, fmt.Sprintf("save-cooldown-status: %t -> %t", oldCfg.SaveCooldownStatus, newCfg.SaveCooldownStatus))
	}
	if oldCfg.TransientErrorCooldownSeconds != newCfg.TransientErrorCooldownSeconds {
		changes = append(changes, fmt.Sprintf("transient-error-cooldown-seconds: %d -> %d", oldCfg.TransientErrorCooldownSeconds, newCfg.TransientErrorCooldownSeconds))
	}
	if oldCfg.QuotaCooldownBaseSeconds != newCfg.QuotaCooldownBaseSeconds {
		changes = append(changes, fmt.Sprintf("quota-cooldown-base-seconds: %d -> %d", oldCfg.QuotaCooldownBaseSeconds, newCfg.QuotaCooldownBaseSeconds))
	}
	if oldCfg.CooldownProbeGate != newCfg.CooldownProbeGate {
		changes = append(changes, fmt.Sprintf("cooldown-probe-gate: %t -> %t", oldCfg.CooldownProbeGate, newCfg.CooldownProbeGate))
	}
	if oldCfg.DisableClaudeCloakMode != newCfg.DisableClaudeCloakMode {
		changes = append(changes, fmt.Sprintf("disable-claude-cloak-mode: %t -> %t", oldCfg.DisableClaudeCloakMode, newCfg.DisableClaudeCloakMode))
	}
	if oldCfg.ClaudeCode.DisableCloakingModelList != newCfg.ClaudeCode.DisableCloakingModelList {
		changes = append(changes, fmt.Sprintf("claude-code.disable-cloaking-model-list: %t -> %t", oldCfg.ClaudeCode.DisableCloakingModelList, newCfg.ClaudeCode.DisableCloakingModelList))
	}
	if oldCfg.DisableImageGeneration != newCfg.DisableImageGeneration {
		changes = append(changes, fmt.Sprintf("disable-image-generation: %v -> %v", oldCfg.DisableImageGeneration, newCfg.DisableImageGeneration))
	}
	if strings.TrimSpace(oldCfg.GPTImage2BaseModel) != strings.TrimSpace(newCfg.GPTImage2BaseModel) {
		changes = append(changes, fmt.Sprintf("gpt-image-2-base-model: %s -> %s", strings.TrimSpace(oldCfg.GPTImage2BaseModel), strings.TrimSpace(newCfg.GPTImage2BaseModel)))
	}
	if oldCfg.WebImageGeneration != newCfg.WebImageGeneration {
		changes = append(changes, fmt.Sprintf("web-image-generation: %t -> %t", oldCfg.WebImageGeneration, newCfg.WebImageGeneration))
	}
	if oldCfg.WebImageFreeOnly != newCfg.WebImageFreeOnly {
		changes = append(changes, fmt.Sprintf("web-image-free-only: %t -> %t", oldCfg.WebImageFreeOnly, newCfg.WebImageFreeOnly))
	}
	if !reflect.DeepEqual(oldCfg.WebImageModels, newCfg.WebImageModels) {
		changes = append(changes, fmt.Sprintf("web-image-models: %v -> %v", oldCfg.WebImageModels, newCfg.WebImageModels))
	}
	if strings.TrimSpace(oldCfg.WebImageBaseModel) != strings.TrimSpace(newCfg.WebImageBaseModel) {
		changes = append(changes, "web-image-base-model: changed")
	}
	if strings.TrimSpace(oldCfg.WebImagePollTimeout) != strings.TrimSpace(newCfg.WebImagePollTimeout) {
		changes = append(changes, fmt.Sprintf("web-image-poll-timeout: %s -> %s", strings.TrimSpace(oldCfg.WebImagePollTimeout), strings.TrimSpace(newCfg.WebImagePollTimeout)))
	}
	if strings.TrimSpace(oldCfg.WebImageTotalDeadline) != strings.TrimSpace(newCfg.WebImageTotalDeadline) {
		changes = append(changes, fmt.Sprintf("web-image-total-deadline: %s -> %s", strings.TrimSpace(oldCfg.WebImageTotalDeadline), strings.TrimSpace(newCfg.WebImageTotalDeadline)))
	}
	if strings.TrimSpace(oldCfg.WebImagePollInterval) != strings.TrimSpace(newCfg.WebImagePollInterval) {
		changes = append(changes, fmt.Sprintf("web-image-poll-interval: %s -> %s", strings.TrimSpace(oldCfg.WebImagePollInterval), strings.TrimSpace(newCfg.WebImagePollInterval)))
	}
	if strings.TrimSpace(oldCfg.WebImagePoWTimeout) != strings.TrimSpace(newCfg.WebImagePoWTimeout) {
		changes = append(changes, fmt.Sprintf("web-image-pow-timeout: %s -> %s", strings.TrimSpace(oldCfg.WebImagePoWTimeout), strings.TrimSpace(newCfg.WebImagePoWTimeout)))
	}
	if oldCfg.WebImageMaxBytes != newCfg.WebImageMaxBytes {
		changes = append(changes, fmt.Sprintf("web-image-max-bytes: %d -> %d", oldCfg.WebImageMaxBytes, newCfg.WebImageMaxBytes))
	}
	if oldCfg.WebImageMaxConcurrency != newCfg.WebImageMaxConcurrency {
		changes = append(changes, fmt.Sprintf("web-image-max-concurrency: %d -> %d", oldCfg.WebImageMaxConcurrency, newCfg.WebImageMaxConcurrency))
	}
	if oldCfg.WebImageMaxConcurrencyPerAccount != newCfg.WebImageMaxConcurrencyPerAccount {
		changes = append(changes, fmt.Sprintf("web-image-max-concurrency-per-account: %d -> %d", oldCfg.WebImageMaxConcurrencyPerAccount, newCfg.WebImageMaxConcurrencyPerAccount))
	}
	if strings.TrimSpace(oldCfg.WebImageUserAgent) != strings.TrimSpace(newCfg.WebImageUserAgent) {
		changes = append(changes, "web-image-user-agent: changed")
	}
	if strings.TrimSpace(oldCfg.WebImageClientVersion) != strings.TrimSpace(newCfg.WebImageClientVersion) {
		changes = append(changes, "web-image-client-version: changed")
	}
	changes = append(changes, webTextConfigChanges(oldCfg.WebText, newCfg.WebText)...)
	if oldCfg.RequestLog != newCfg.RequestLog {
		changes = append(changes, fmt.Sprintf("request-log: %t -> %t", oldCfg.RequestLog, newCfg.RequestLog))
	}
	if oldCfg.LogsMaxTotalSizeMB != newCfg.LogsMaxTotalSizeMB {
		changes = append(changes, fmt.Sprintf("logs-max-total-size-mb: %d -> %d", oldCfg.LogsMaxTotalSizeMB, newCfg.LogsMaxTotalSizeMB))
	}
	if oldCfg.ErrorLogsMaxFiles != newCfg.ErrorLogsMaxFiles {
		changes = append(changes, fmt.Sprintf("error-logs-max-files: %d -> %d", oldCfg.ErrorLogsMaxFiles, newCfg.ErrorLogsMaxFiles))
	}
	if oldCfg.RequestRetry != newCfg.RequestRetry {
		changes = append(changes, fmt.Sprintf("request-retry: %d -> %d", oldCfg.RequestRetry, newCfg.RequestRetry))
	}
	if oldCfg.MaxRetryCredentials != newCfg.MaxRetryCredentials {
		changes = append(changes, fmt.Sprintf("max-retry-credentials: %d -> %d", oldCfg.MaxRetryCredentials, newCfg.MaxRetryCredentials))
	}
	if oldCfg.MaxRetryInterval != newCfg.MaxRetryInterval {
		changes = append(changes, fmt.Sprintf("max-retry-interval: %d -> %d", oldCfg.MaxRetryInterval, newCfg.MaxRetryInterval))
	}
	if oldCfg.ProxyURL != newCfg.ProxyURL {
		changes = append(changes, fmt.Sprintf("proxy-url: %s -> %s", formatProxyURL(oldCfg.ProxyURL), formatProxyURL(newCfg.ProxyURL)))
	}
	changes = append(changes, providerProxyURLChanges(oldCfg.ProviderProxyURLs, newCfg.ProviderProxyURLs)...)
	if oldV6, newV6 := oldCfg.IPv6Egress, newCfg.IPv6Egress; oldV6.Enable != newV6.Enable || oldV6.Prefix != newV6.Prefix || oldV6.Percent != newV6.Percent || !slices.Equal(oldV6.Providers, newV6.Providers) {
		changes = append(changes, fmt.Sprintf("ipv6-egress: enable %t -> %t, prefix %s -> %s, percent %d -> %d", oldV6.Enable, newV6.Enable, oldV6.Prefix, newV6.Prefix, oldV6.Percent, newV6.Percent))
	}
	if oldCfg.WebsocketAuth != newCfg.WebsocketAuth {
		changes = append(changes, fmt.Sprintf("ws-auth: %t -> %t", oldCfg.WebsocketAuth, newCfg.WebsocketAuth))
	}
	if oldCfg.ForceModelPrefix != newCfg.ForceModelPrefix {
		changes = append(changes, fmt.Sprintf("force-model-prefix: %t -> %t", oldCfg.ForceModelPrefix, newCfg.ForceModelPrefix))
	}
	if oldCfg.NonStreamKeepAliveInterval != newCfg.NonStreamKeepAliveInterval {
		changes = append(changes, fmt.Sprintf("nonstream-keepalive-interval: %d -> %d", oldCfg.NonStreamKeepAliveInterval, newCfg.NonStreamKeepAliveInterval))
	}

	// Quota-exceeded behavior
	if oldCfg.QuotaExceeded.SwitchProject != newCfg.QuotaExceeded.SwitchProject {
		changes = append(changes, fmt.Sprintf("quota-exceeded.switch-project: %t -> %t", oldCfg.QuotaExceeded.SwitchProject, newCfg.QuotaExceeded.SwitchProject))
	}
	if oldCfg.QuotaExceeded.SwitchPreviewModel != newCfg.QuotaExceeded.SwitchPreviewModel {
		changes = append(changes, fmt.Sprintf("quota-exceeded.switch-preview-model: %t -> %t", oldCfg.QuotaExceeded.SwitchPreviewModel, newCfg.QuotaExceeded.SwitchPreviewModel))
	}
	if oldCfg.QuotaExceeded.AntigravityCredits != newCfg.QuotaExceeded.AntigravityCredits {
		changes = append(changes, fmt.Sprintf("quota-exceeded.antigravity-credits: %t -> %t", oldCfg.QuotaExceeded.AntigravityCredits, newCfg.QuotaExceeded.AntigravityCredits))
	}
	if !reflect.DeepEqual(oldCfg.Antigravity.SensitiveWords, newCfg.Antigravity.SensitiveWords) {
		changes = append(changes, fmt.Sprintf("antigravity.sensitive-words: %d -> %d", len(oldCfg.Antigravity.SensitiveWords), len(newCfg.Antigravity.SensitiveWords)))
	}
	if !reflect.DeepEqual(oldCfg.Devin.SensitiveWords, newCfg.Devin.SensitiveWords) {
		changes = append(changes, fmt.Sprintf("devin.sensitive-words: %d -> %d", len(oldCfg.Devin.SensitiveWords), len(newCfg.Devin.SensitiveWords)))
	}
	oldEnabled := "<nil>"
	if oldCfg.Antigravity.ConnectionPool.Enabled != nil {
		oldEnabled = fmt.Sprintf("%t", *oldCfg.Antigravity.ConnectionPool.Enabled)
	}
	newEnabled := "<nil>"
	if newCfg.Antigravity.ConnectionPool.Enabled != nil {
		newEnabled = fmt.Sprintf("%t", *newCfg.Antigravity.ConnectionPool.Enabled)
	}
	if oldEnabled != newEnabled {
		changes = append(changes, fmt.Sprintf("antigravity.connection-pool.enabled: %s -> %s", oldEnabled, newEnabled))
	}
	if oldCfg.Antigravity.ConnectionPool.IdleConnTimeout != newCfg.Antigravity.ConnectionPool.IdleConnTimeout {
		changes = append(changes, fmt.Sprintf("antigravity.connection-pool.idle-conn-timeout: %q -> %q", oldCfg.Antigravity.ConnectionPool.IdleConnTimeout, newCfg.Antigravity.ConnectionPool.IdleConnTimeout))
	}
	oldMaxIdle := "<nil>"
	if oldCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost != nil {
		oldMaxIdle = fmt.Sprintf("%d", *oldCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost)
	}
	newMaxIdle := "<nil>"
	if newCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost != nil {
		newMaxIdle = fmt.Sprintf("%d", *newCfg.Antigravity.ConnectionPool.MaxIdleConnsPerHost)
	}
	if oldMaxIdle != newMaxIdle {
		changes = append(changes, fmt.Sprintf("antigravity.connection-pool.max-idle-conns-per-host: %s -> %s", oldMaxIdle, newMaxIdle))
	}

	if oldCfg.Codex.AccountConcurrency.Enabled != newCfg.Codex.AccountConcurrency.Enabled {
		changes = append(changes, fmt.Sprintf("codex.account-concurrency.enabled: %t -> %t", oldCfg.Codex.AccountConcurrency.Enabled, newCfg.Codex.AccountConcurrency.Enabled))
	}
	if oldLimit, newLimit := oldCfg.Codex.AccountConcurrency.EffectiveDefaultLimit(), newCfg.Codex.AccountConcurrency.EffectiveDefaultLimit(); oldLimit != newLimit {
		changes = append(changes, fmt.Sprintf("codex.account-concurrency.default-limit: %d -> %d", oldLimit, newLimit))
	}
	if oldCfg.Codex.IdentityConfuse != newCfg.Codex.IdentityConfuse {
		changes = append(changes, fmt.Sprintf("codex.identity-confuse: %t -> %t", oldCfg.Codex.IdentityConfuse, newCfg.Codex.IdentityConfuse))
	}
	if oldCfg.Codex.ChromeUpstreamTLS != newCfg.Codex.ChromeUpstreamTLS {
		changes = append(changes, fmt.Sprintf("codex.chrome-upstream-tls: %t -> %t", oldCfg.Codex.ChromeUpstreamTLS, newCfg.Codex.ChromeUpstreamTLS))
	}
	if oldCfg.Codex.DisableCodexCloaking != newCfg.Codex.DisableCodexCloaking {
		changes = append(changes, fmt.Sprintf("codex.disable-codex-cloaking: %t -> %t", oldCfg.Codex.DisableCodexCloaking, newCfg.Codex.DisableCodexCloaking))
	}
	if oldCfg.Codex.StreamBootstrapBuffering != newCfg.Codex.StreamBootstrapBuffering {
		changes = append(changes, fmt.Sprintf("codex.stream-bootstrap-buffering: %t -> %t", oldCfg.Codex.StreamBootstrapBuffering, newCfg.Codex.StreamBootstrapBuffering))
	}
	if strings.TrimSpace(oldCfg.Codex.StreamBootstrapTimeout) != strings.TrimSpace(newCfg.Codex.StreamBootstrapTimeout) {
		changes = append(changes, fmt.Sprintf("codex.stream-bootstrap-timeout: %s -> %s", strings.TrimSpace(oldCfg.Codex.StreamBootstrapTimeout), strings.TrimSpace(newCfg.Codex.StreamBootstrapTimeout)))
	}
	if oldCfg.Codex.OptimizeMultiAgentV2 != newCfg.Codex.OptimizeMultiAgentV2 {
		changes = append(changes, fmt.Sprintf("codex.optimize-multi-agent-v2: %t -> %t", oldCfg.Codex.OptimizeMultiAgentV2, newCfg.Codex.OptimizeMultiAgentV2))
	}
	if oldCfg.Codex.OrphanDelegationCompatibility != newCfg.Codex.OrphanDelegationCompatibility {
		changes = append(changes, fmt.Sprintf("codex.orphan-delegation-compatibility: %t -> %t", oldCfg.Codex.OrphanDelegationCompatibility, newCfg.Codex.OrphanDelegationCompatibility))
	}
	oldSpeed, newSpeed := oldCfg.Codex.SpeedPriority, newCfg.Codex.SpeedPriority
	if oldSpeed.Enable != newSpeed.Enable {
		changes = append(changes, fmt.Sprintf("codex.speed-priority.enable: %t -> %t", oldSpeed.Enable, newSpeed.Enable))
	}
	if oldSpeed.FastPercent != newSpeed.FastPercent {
		changes = append(changes, fmt.Sprintf("codex.speed-priority.fast-percent: %d -> %d", oldSpeed.FastPercent, newSpeed.FastPercent))
	}
	if oldSpeed.Probe != newSpeed.Probe {
		changes = append(changes, fmt.Sprintf("codex.speed-priority.probe: %g%%/min %s -> %g%%/min %s", oldSpeed.Probe.PercentPerMinute, oldSpeed.Probe.Model, newSpeed.Probe.PercentPerMinute, newSpeed.Probe.Model))
	}
	oldScore, newScore := oldSpeed, newSpeed
	oldScore.Enable, oldScore.FastPercent, oldScore.Probe = false, 0, config.CodexSpeedProbeConfig{}
	newScore.Enable, newScore.FastPercent, newScore.Probe = false, 0, config.CodexSpeedProbeConfig{}
	if oldScore != newScore {
		changes = append(changes, "codex.speed-priority: score thresholds updated")
	}
	oldFastSession := oldCfg.Codex.FastSessionIDs
	newFastSession := newCfg.Codex.FastSessionIDs
	if oldFastSession.Enable != newFastSession.Enable {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.enable: %t -> %t", oldFastSession.Enable, newFastSession.Enable))
	}
	if oldFastSession.Percent != newFastSession.Percent {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.percent: %d -> %d", oldFastSession.Percent, newFastSession.Percent))
	}
	if !reflect.DeepEqual(oldFastSession.Seed, newFastSession.Seed) {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.seed: updated (%d -> %d entries)", len(oldFastSession.Seed), len(newFastSession.Seed)))
	}
	if oldFastSession.ProbeIntervalSeconds != newFastSession.ProbeIntervalSeconds {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.probe-interval-seconds: %d -> %d", oldFastSession.ProbeIntervalSeconds, newFastSession.ProbeIntervalSeconds))
	}
	if oldFastSession.ProbeCandidates != newFastSession.ProbeCandidates {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.probe-candidates: %d -> %d", oldFastSession.ProbeCandidates, newFastSession.ProbeCandidates))
	}
	if oldFastSession.ProbeBaselines != newFastSession.ProbeBaselines {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.probe-baselines: %d -> %d", oldFastSession.ProbeBaselines, newFastSession.ProbeBaselines))
	}
	if oldFastSession.PoolSize != newFastSession.PoolSize {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.pool-size: %d -> %d", oldFastSession.PoolSize, newFastSession.PoolSize))
	}
	if oldFastSession.BaselineThresholdMs != newFastSession.BaselineThresholdMs {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.baseline-threshold-ms: %d -> %d", oldFastSession.BaselineThresholdMs, newFastSession.BaselineThresholdMs))
	}
	if oldFastSession.AdmitRatio != newFastSession.AdmitRatio {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.admit-ratio: %g -> %g", oldFastSession.AdmitRatio, newFastSession.AdmitRatio))
	}
	if oldFastSession.Consecutive != newFastSession.Consecutive {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.consecutive: %d -> %d", oldFastSession.Consecutive, newFastSession.Consecutive))
	}
	if strings.TrimSpace(oldFastSession.ProbeModel) != strings.TrimSpace(newFastSession.ProbeModel) {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.probe-model: %s -> %s", displayOptionalValue(oldFastSession.ProbeModel), displayOptionalValue(newFastSession.ProbeModel)))
	}
	oldRollback, newRollback := oldFastSession.Rollback, newFastSession.Rollback
	if oldRollback.Enable != newRollback.Enable {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.rollback.enable: %t -> %t", oldRollback.Enable, newRollback.Enable))
	}
	if oldRollback.WindowMinutes != newRollback.WindowMinutes {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.rollback.window-minutes: %d -> %d", oldRollback.WindowMinutes, newRollback.WindowMinutes))
	}
	if oldRollback.MinSamples != newRollback.MinSamples {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.rollback.min-samples: %d -> %d", oldRollback.MinSamples, newRollback.MinSamples))
	}
	if oldRollback.TTFTWorsePercent != newRollback.TTFTWorsePercent {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.rollback.ttft-worse-percent: %g -> %g", oldRollback.TTFTWorsePercent, newRollback.TTFTWorsePercent))
	}
	if oldRollback.FailureWorsePoints != newRollback.FailureWorsePoints {
		changes = append(changes, fmt.Sprintf("codex.fast-session-ids.rollback.failure-worse-points: %g -> %g", oldRollback.FailureWorsePoints, newRollback.FailureWorsePoints))
	}
	if oldCfg.XAI.InjectXSearch != newCfg.XAI.InjectXSearch {
		changes = append(changes, fmt.Sprintf("xai.inject-x-search: %t -> %t", oldCfg.XAI.InjectXSearch, newCfg.XAI.InjectXSearch))
	}
	oldLiveRelay := oldCfg.Codex.LiveMediaRelay
	newLiveRelay := newCfg.Codex.LiveMediaRelay
	if oldLiveRelay.Enabled != newLiveRelay.Enabled {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.enabled: %t -> %t", oldLiveRelay.Enabled, newLiveRelay.Enabled))
	}
	if oldLiveRelay.MaxSessions != newLiveRelay.MaxSessions {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.max-sessions: %d -> %d", oldLiveRelay.MaxSessions, newLiveRelay.MaxSessions))
	}
	if oldLiveRelay.DisablePrivateRemoteIPs != newLiveRelay.DisablePrivateRemoteIPs {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.disable-private-remote-ips: %t -> %t", oldLiveRelay.DisablePrivateRemoteIPs, newLiveRelay.DisablePrivateRemoteIPs))
	}
	if strings.TrimSpace(oldLiveRelay.PublicIP) != strings.TrimSpace(newLiveRelay.PublicIP) {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.public-ip: %s -> %s", displayOptionalValue(oldLiveRelay.PublicIP), displayOptionalValue(newLiveRelay.PublicIP)))
	}
	if oldLiveRelay.UDPPortMin != newLiveRelay.UDPPortMin {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.udp-port-min: %d -> %d", oldLiveRelay.UDPPortMin, newLiveRelay.UDPPortMin))
	}
	if oldLiveRelay.UDPPortMax != newLiveRelay.UDPPortMax {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.udp-port-max: %d -> %d", oldLiveRelay.UDPPortMax, newLiveRelay.UDPPortMax))
	}
	if !reflect.DeepEqual(oldLiveRelay.ICEServers, newLiveRelay.ICEServers) {
		changes = append(changes, fmt.Sprintf("codex.live-media-relay.ice-servers: updated (%d -> %d entries, credentials redacted)", len(oldLiveRelay.ICEServers), len(newLiveRelay.ICEServers)))
	}

	if oldCfg.Routing.Strategy != newCfg.Routing.Strategy {
		changes = append(changes, fmt.Sprintf("routing.strategy: %s -> %s", oldCfg.Routing.Strategy, newCfg.Routing.Strategy))
	}
	if !reflect.DeepEqual(oldCfg.Payload, newCfg.Payload) {
		changes = appendPayloadConfigChanges(changes, oldCfg.Payload, newCfg.Payload)
	}

	// API keys (redacted) and counts
	if len(oldCfg.APIKeys) != len(newCfg.APIKeys) {
		changes = append(changes, fmt.Sprintf("api-keys count: %d -> %d", len(oldCfg.APIKeys), len(newCfg.APIKeys)))
	} else if !reflect.DeepEqual(trimStrings(oldCfg.APIKeys), trimStrings(newCfg.APIKeys)) {
		changes = append(changes, "api-keys: values updated (count unchanged, redacted)")
	}
	if len(oldCfg.GeminiKey) != len(newCfg.GeminiKey) {
		changes = append(changes, fmt.Sprintf("gemini-api-key count: %d -> %d", len(oldCfg.GeminiKey), len(newCfg.GeminiKey)))
	} else {
		for i := range oldCfg.GeminiKey {
			o := oldCfg.GeminiKey[i]
			n := newCfg.GeminiKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("gemini[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("gemini[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("gemini[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("gemini[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("gemini[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("gemini[%d].headers: updated", i))
			}
			oldModels := SummarizeGeminiModels(o.Models)
			newModels := SummarizeGeminiModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("gemini[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("gemini[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
			changes = appendOptionalIntChange(changes, fmt.Sprintf("gemini[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
		}
	}
	if len(oldCfg.InteractionsKey) != len(newCfg.InteractionsKey) {
		changes = append(changes, fmt.Sprintf("interactions-api-key count: %d -> %d", len(oldCfg.InteractionsKey), len(newCfg.InteractionsKey)))
	} else {
		for i := range oldCfg.InteractionsKey {
			o := oldCfg.InteractionsKey[i]
			n := newCfg.InteractionsKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("interactions[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("interactions[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("interactions[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("interactions[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("interactions[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("interactions[%d].headers: updated", i))
			}
			oldModels := SummarizeGeminiModels(o.Models)
			newModels := SummarizeGeminiModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("interactions[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("interactions[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
			changes = appendOptionalIntChange(changes, fmt.Sprintf("interactions[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
		}
	}

	// Claude keys (do not print key material)
	if len(oldCfg.ClaudeKey) != len(newCfg.ClaudeKey) {
		changes = append(changes, fmt.Sprintf("claude-api-key count: %d -> %d", len(oldCfg.ClaudeKey), len(newCfg.ClaudeKey)))
	} else {
		for i := range oldCfg.ClaudeKey {
			o := oldCfg.ClaudeKey[i]
			n := newCfg.ClaudeKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("claude[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("claude[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("claude[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("claude[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("claude[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("claude[%d].headers: updated", i))
			}
			oldModels := SummarizeClaudeModels(o.Models)
			newModels := SummarizeClaudeModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("claude[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("claude[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
			if o.RebuildMidSystemMessage != n.RebuildMidSystemMessage {
				changes = append(changes, fmt.Sprintf("claude[%d].rebuild-mid-system-message: %t -> %t", i, o.RebuildMidSystemMessage, n.RebuildMidSystemMessage))
			}
			if strings.TrimSpace(o.FingerprintProfile) != strings.TrimSpace(n.FingerprintProfile) {
				changes = append(changes, fmt.Sprintf("claude[%d].fingerprint-profile: %s -> %s", i, strings.TrimSpace(o.FingerprintProfile), strings.TrimSpace(n.FingerprintProfile)))
			}
			changes = appendOptionalIntChange(changes, fmt.Sprintf("claude[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
			if o.Cloak != nil && n.Cloak != nil {
				if strings.TrimSpace(o.Cloak.Mode) != strings.TrimSpace(n.Cloak.Mode) {
					changes = append(changes, fmt.Sprintf("claude[%d].cloak.mode: %s -> %s", i, o.Cloak.Mode, n.Cloak.Mode))
				}
				if o.Cloak.StrictMode != n.Cloak.StrictMode {
					changes = append(changes, fmt.Sprintf("claude[%d].cloak.strict-mode: %t -> %t", i, o.Cloak.StrictMode, n.Cloak.StrictMode))
				}
				if len(o.Cloak.SensitiveWords) != len(n.Cloak.SensitiveWords) {
					changes = append(changes, fmt.Sprintf("claude[%d].cloak.sensitive-words: %d -> %d", i, len(o.Cloak.SensitiveWords), len(n.Cloak.SensitiveWords)))
				}
			}
		}
	}

	// Codex keys (do not print key material)
	if len(oldCfg.CodexKey) != len(newCfg.CodexKey) {
		changes = append(changes, fmt.Sprintf("codex-api-key count: %d -> %d", len(oldCfg.CodexKey), len(newCfg.CodexKey)))
	} else {
		for i := range oldCfg.CodexKey {
			o := oldCfg.CodexKey[i]
			n := newCfg.CodexKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("codex[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("codex[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("codex[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			if o.Websockets != n.Websockets {
				changes = append(changes, fmt.Sprintf("codex[%d].websockets: %t -> %t", i, o.Websockets, n.Websockets))
			}
			if o.AlphaSearch != n.AlphaSearch {
				changes = append(changes, fmt.Sprintf("codex[%d].alpha-search: %t -> %t", i, o.AlphaSearch, n.AlphaSearch))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("codex[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("codex[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("codex[%d].headers: updated", i))
			}
			oldModels := SummarizeCodexModels(o.Models)
			newModels := SummarizeCodexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("codex[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("codex[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
			changes = appendOptionalIntChange(changes, fmt.Sprintf("codex[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
		}
	}

	// xAI keys (do not print key material)
	if len(oldCfg.XAIKey) != len(newCfg.XAIKey) {
		changes = append(changes, fmt.Sprintf("xai-api-key count: %d -> %d", len(oldCfg.XAIKey), len(newCfg.XAIKey)))
	} else {
		for i := range oldCfg.XAIKey {
			o := oldCfg.XAIKey[i]
			n := newCfg.XAIKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("xai[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("xai[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("xai[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("xai[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			if o.Websockets != n.Websockets {
				changes = append(changes, fmt.Sprintf("xai[%d].websockets: %t -> %t", i, o.Websockets, n.Websockets))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("xai[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			changes = appendOptionalIntChange(changes, fmt.Sprintf("xai[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("xai[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("xai[%d].headers: updated", i))
			}
			oldModels := SummarizeCodexModels(o.Models)
			newModels := SummarizeCodexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("xai[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("xai[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
		}
	}

	// Meta keys (do not print key material)
	if len(oldCfg.MetaKey) != len(newCfg.MetaKey) {
		changes = append(changes, fmt.Sprintf("meta-api-key count: %d -> %d", len(oldCfg.MetaKey), len(newCfg.MetaKey)))
	} else {
		for i := range oldCfg.MetaKey {
			o := oldCfg.MetaKey[i]
			n := newCfg.MetaKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("meta[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("meta[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("meta[%d].prefix: %s -> %s", i, o.Prefix, n.Prefix))
			}
			if o.Priority != n.Priority {
				changes = append(changes, fmt.Sprintf("meta[%d].priority: %d -> %d", i, o.Priority, n.Priority))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("meta[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			changes = appendOptionalIntChange(changes, fmt.Sprintf("meta[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("meta[%d].api-key: updated", i))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("meta[%d].headers: updated", i))
			}
			oldModels := SummarizeCodexModels(o.Models)
			newModels := SummarizeCodexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("meta[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("meta[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
		}
	}

	if entries, _ := DiffOAuthExcludedModelChanges(oldCfg.OAuthExcludedModels, newCfg.OAuthExcludedModels); len(entries) > 0 {
		changes = append(changes, entries...)
	}
	if entries, _ := DiffOAuthModelAliasChanges(oldCfg.OAuthModelAlias, newCfg.OAuthModelAlias); len(entries) > 0 {
		changes = append(changes, entries...)
	}
	if entries, _ := DiffOAuthRequestScopedErrorsChanges(oldCfg.OAuthRequestScopedErrors, newCfg.OAuthRequestScopedErrors); len(entries) > 0 {
		changes = append(changes, entries...)
	}

	// Remote management (never print the key)
	if oldCfg.RemoteManagement.AllowRemote != newCfg.RemoteManagement.AllowRemote {
		changes = append(changes, fmt.Sprintf("remote-management.allow-remote: %t -> %t", oldCfg.RemoteManagement.AllowRemote, newCfg.RemoteManagement.AllowRemote))
	}
	if oldCfg.RemoteManagement.DisableControlPanel != newCfg.RemoteManagement.DisableControlPanel {
		changes = append(changes, fmt.Sprintf("remote-management.disable-control-panel: %t -> %t", oldCfg.RemoteManagement.DisableControlPanel, newCfg.RemoteManagement.DisableControlPanel))
	}
	if oldCfg.RemoteManagement.DisableAutoUpdatePanel != newCfg.RemoteManagement.DisableAutoUpdatePanel {
		changes = append(changes, fmt.Sprintf("remote-management.disable-auto-update-panel: %t -> %t", oldCfg.RemoteManagement.DisableAutoUpdatePanel, newCfg.RemoteManagement.DisableAutoUpdatePanel))
	}
	oldPanelRepo := strings.TrimSpace(oldCfg.RemoteManagement.PanelGitHubRepository)
	newPanelRepo := strings.TrimSpace(newCfg.RemoteManagement.PanelGitHubRepository)
	if oldPanelRepo != newPanelRepo {
		changes = append(changes, fmt.Sprintf("remote-management.panel-github-repository: %s -> %s", formatURL(oldPanelRepo), formatURL(newPanelRepo)))
	}
	if oldCfg.RemoteManagement.SecretKey != newCfg.RemoteManagement.SecretKey {
		switch {
		case oldCfg.RemoteManagement.SecretKey == "" && newCfg.RemoteManagement.SecretKey != "":
			changes = append(changes, "remote-management.secret-key: created")
		case oldCfg.RemoteManagement.SecretKey != "" && newCfg.RemoteManagement.SecretKey == "":
			changes = append(changes, "remote-management.secret-key: deleted")
		default:
			changes = append(changes, "remote-management.secret-key: updated")
		}
	}

	// OpenAI compatibility providers (summarized)
	if compat := DiffOpenAICompatibility(oldCfg.OpenAICompatibility, newCfg.OpenAICompatibility); len(compat) > 0 {
		changes = append(changes, "openai-compatibility:")
		for _, c := range compat {
			changes = append(changes, "  "+c)
		}
	}

	// Vertex-compatible API keys
	if len(oldCfg.VertexCompatAPIKey) != len(newCfg.VertexCompatAPIKey) {
		changes = append(changes, fmt.Sprintf("vertex-api-key count: %d -> %d", len(oldCfg.VertexCompatAPIKey), len(newCfg.VertexCompatAPIKey)))
	} else {
		for i := range oldCfg.VertexCompatAPIKey {
			o := oldCfg.VertexCompatAPIKey[i]
			n := newCfg.VertexCompatAPIKey[i]
			if strings.TrimSpace(o.BaseURL) != strings.TrimSpace(n.BaseURL) {
				changes = append(changes, fmt.Sprintf("vertex[%d].base-url: %s -> %s", i, formatURL(o.BaseURL), formatURL(n.BaseURL)))
			}
			if strings.TrimSpace(o.ProxyURL) != strings.TrimSpace(n.ProxyURL) {
				changes = append(changes, fmt.Sprintf("vertex[%d].proxy-url: %s -> %s", i, formatProxyURL(o.ProxyURL), formatProxyURL(n.ProxyURL)))
			}
			if strings.TrimSpace(o.Prefix) != strings.TrimSpace(n.Prefix) {
				changes = append(changes, fmt.Sprintf("vertex[%d].prefix: %s -> %s", i, strings.TrimSpace(o.Prefix), strings.TrimSpace(n.Prefix)))
			}
			changes = appendOptionalBoolChange(changes, fmt.Sprintf("vertex[%d].disable-cooling", i), o.DisableCooling, n.DisableCooling)
			if strings.TrimSpace(o.APIKey) != strings.TrimSpace(n.APIKey) {
				changes = append(changes, fmt.Sprintf("vertex[%d].api-key: updated", i))
			}
			oldModels := SummarizeVertexModels(o.Models)
			newModels := SummarizeVertexModels(n.Models)
			if oldModels.hash != newModels.hash {
				changes = append(changes, fmt.Sprintf("vertex[%d].models: updated (%d -> %d entries)", i, oldModels.count, newModels.count))
			}
			oldExcluded := SummarizeExcludedModels(o.ExcludedModels)
			newExcluded := SummarizeExcludedModels(n.ExcludedModels)
			if oldExcluded.hash != newExcluded.hash {
				changes = append(changes, fmt.Sprintf("vertex[%d].excluded-models: updated (%d -> %d entries)", i, oldExcluded.count, newExcluded.count))
			}
			if !equalStringMap(o.Headers, n.Headers) {
				changes = append(changes, fmt.Sprintf("vertex[%d].headers: updated", i))
			}
			changes = appendOptionalIntChange(changes, fmt.Sprintf("vertex[%d].request-retry", i), o.RequestRetry, n.RequestRetry)
		}
	}

	return changes
}

func trimStrings(in []string) []string {
	out := make([]string, len(in))
	for i := range in {
		out[i] = strings.TrimSpace(in[i])
	}
	return out
}

func appendPayloadConfigChanges(changes []string, oldPayload, newPayload config.PayloadConfig) []string {
	changes = appendPayloadRuleChanges(changes, "default", oldPayload.Default, newPayload.Default)
	changes = appendPayloadRuleChanges(changes, "default-raw", oldPayload.DefaultRaw, newPayload.DefaultRaw)
	changes = appendPayloadRuleChanges(changes, "override", oldPayload.Override, newPayload.Override)
	changes = appendPayloadRuleChanges(changes, "override-raw", oldPayload.OverrideRaw, newPayload.OverrideRaw)
	changes = appendPayloadFilterRuleChanges(changes, "filter", oldPayload.Filter, newPayload.Filter)
	return changes
}

func appendPayloadRuleChanges(changes []string, section string, oldRules, newRules []config.PayloadRule) []string {
	if reflect.DeepEqual(oldRules, newRules) {
		return changes
	}
	return append(changes, fmt.Sprintf("payload.%s: updated (%d -> %d rules)", section, len(oldRules), len(newRules)))
}

func appendPayloadFilterRuleChanges(changes []string, section string, oldRules, newRules []config.PayloadFilterRule) []string {
	if reflect.DeepEqual(oldRules, newRules) {
		return changes
	}
	return append(changes, fmt.Sprintf("payload.%s: updated (%d -> %d rules)", section, len(oldRules), len(newRules)))
}

func appendOptionalIntChange(changes []string, field string, oldVal, newVal *int) []string {
	if optionalIntEqual(oldVal, newVal) {
		return changes
	}
	return append(changes, fmt.Sprintf("%s: %s -> %s", field, formatOptionalInt(oldVal), formatOptionalInt(newVal)))
}

func appendOptionalBoolChange(changes []string, field string, oldVal, newVal *bool) []string {
	if optionalBoolEqual(oldVal, newVal) {
		return changes
	}
	return append(changes, fmt.Sprintf("%s: %s -> %s", field, formatOptionalBool(oldVal), formatOptionalBool(newVal)))
}

func optionalBoolEqual(a, b *bool) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func formatOptionalBool(value *bool) string {
	if value == nil {
		return "inherit"
	}
	return fmt.Sprintf("%t", *value)
}

func optionalIntEqual(a, b *int) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func formatOptionalInt(v *int) string {
	if v == nil {
		return "<unset>"
	}
	return strconv.Itoa(*v)
}

func equalStringMap(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func displayOptionalValue(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "<none>"
	}
	return trimmed
}

func formatProxyURL(raw string) string {
	// provider-proxy-url entries may list several comma-separated proxies.
	if !strings.Contains(raw, ",") {
		return formatURL(raw)
	}
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if strings.TrimSpace(part) != "" {
			out = append(out, formatURL(part))
		}
	}
	return strings.Join(out, ",")
}

func formatURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "<none>"
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "<redacted>"
	}
	host := strings.TrimSpace(parsed.Host)
	scheme := strings.TrimSpace(parsed.Scheme)
	if host == "" {
		// Allow host:port style without scheme.
		parsed2, err2 := url.Parse("http://" + trimmed)
		if err2 == nil {
			host = strings.TrimSpace(parsed2.Host)
		}
		scheme = ""
	}
	if host == "" {
		return "<redacted>"
	}
	if scheme == "" {
		return host
	}
	return scheme + "://" + host
}

// providerProxyURLChanges lists redacted per-provider proxy-url changes in a stable order.
func providerProxyURLChanges(oldMap, newMap map[string]string) []string {
	keys := make(map[string]struct{}, len(oldMap)+len(newMap))
	for k := range oldMap {
		keys[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
	}
	for k := range newMap {
		keys[strings.ToLower(strings.TrimSpace(k))] = struct{}{}
	}
	sorted := make([]string, 0, len(keys))
	for k := range keys {
		sorted = append(sorted, k)
	}
	sort.Strings(sorted)
	lookup := func(m map[string]string, key string) string {
		for k, v := range m {
			if strings.EqualFold(strings.TrimSpace(k), key) {
				return strings.TrimSpace(v)
			}
		}
		return ""
	}
	changes := make([]string, 0)
	for _, k := range sorted {
		o, n := lookup(oldMap, k), lookup(newMap, k)
		if o != n {
			changes = append(changes, fmt.Sprintf("provider-proxy-url[%s]: %s -> %s", k, formatProxyURL(o), formatProxyURL(n)))
		}
	}
	return changes
}

// webTextConfigChanges describes web-text config changes without dumping full candidate lists.
func webTextConfigChanges(oldCfg, newCfg config.WebTextConfig) []string {
	var changes []string
	if oldCfg.Enabled != newCfg.Enabled {
		changes = append(changes, fmt.Sprintf("web-text.enabled: %t -> %t", oldCfg.Enabled, newCfg.Enabled))
	}
	if oldCfg.ErrorStatus != newCfg.ErrorStatus {
		changes = append(changes, fmt.Sprintf("web-text.error-status: %d -> %d", oldCfg.ErrorStatus, newCfg.ErrorStatus))
	}
	if strings.TrimSpace(oldCfg.DiscoveryInterval) != strings.TrimSpace(newCfg.DiscoveryInterval) {
		changes = append(changes, fmt.Sprintf("web-text.discovery-interval: %s -> %s", strings.TrimSpace(oldCfg.DiscoveryInterval), strings.TrimSpace(newCfg.DiscoveryInterval)))
	}
	if oldCfg.MaxConcurrencyPerAccount != newCfg.MaxConcurrencyPerAccount {
		changes = append(changes, fmt.Sprintf("web-text.max-concurrency-per-account: %d -> %d", oldCfg.MaxConcurrencyPerAccount, newCfg.MaxConcurrencyPerAccount))
	}
	if oldCfg.EffectiveZipMaxImages() != newCfg.EffectiveZipMaxImages() {
		changes = append(changes, fmt.Sprintf("web-text.zip-max-images: %d -> %d", oldCfg.EffectiveZipMaxImages(), newCfg.EffectiveZipMaxImages()))
	}
	if oldCfg.EffectiveZipMaxBytes() != newCfg.EffectiveZipMaxBytes() {
		changes = append(changes, fmt.Sprintf("web-text.zip-max-size-mb: %d -> %d", oldCfg.EffectiveZipMaxBytes()>>20, newCfg.EffectiveZipMaxBytes()>>20))
	}
	if oldCfg.MaxImages != newCfg.MaxImages {
		changes = append(changes, fmt.Sprintf("web-text.max-images: %d -> %d", oldCfg.MaxImages, newCfg.MaxImages))
	}
	if oldCfg.EffectiveMessagesPerHour() != newCfg.EffectiveMessagesPerHour() {
		changes = append(changes, fmt.Sprintf("web-text.messages-per-hour: %d -> %d", oldCfg.EffectiveMessagesPerHour(), newCfg.EffectiveMessagesPerHour()))
	}
	if (len(oldCfg.Models) > 0 || len(newCfg.Models) > 0) && !reflect.DeepEqual(oldCfg.Models, newCfg.Models) {
		oldAliases := make([]string, 0, len(oldCfg.Models))
		for _, model := range oldCfg.Models {
			oldAliases = append(oldAliases, model.Alias)
		}
		newAliases := make([]string, 0, len(newCfg.Models))
		for _, model := range newCfg.Models {
			newAliases = append(newAliases, model.Alias)
		}
		if reflect.DeepEqual(oldAliases, newAliases) {
			changes = append(changes, fmt.Sprintf("web-text.models: candidates updated (aliases %v)", newAliases))
		} else {
			changes = append(changes, fmt.Sprintf("web-text.models: %v -> %v", oldAliases, newAliases))
		}
	}
	return changes
}
