package cliproxy

import (
	"context"

	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
)

// startCodexFastSessionProber binds the Codex fast Session-Id prober and rollback checks to the
// service lifetime. The prober stays idle unless codex.fast-session-ids enables it.
func (s *Service) startCodexFastSessionProber(ctx context.Context) {
	if s == nil || s.coreManager == nil {
		return
	}
	currentConfig := func() *internalconfig.Config {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		return s.cfg
	}
	helps.StartCodexFastSessionProber(ctx, helps.CodexFastSessionProbeDeps{
		Config: func() internalconfig.CodexFastSessionIDsConfig {
			if cfg := currentConfig(); cfg != nil {
				return cfg.Codex.FastSessionIDs
			}
			return internalconfig.CodexFastSessionIDsConfig{}
		},
		HomeMode:    s.coreManager.HomeEnabled,
		AcquireAuth: s.coreManager.AcquireCodexProbeAuth,
		Probe: func(ctx context.Context, auth *coreauth.Auth, model, sessionID string) (helps.CodexFastSessionProbeTiming, error) {
			defer s.coreManager.ReleaseCodexProbeAuth(auth)
			timing, err := executor.NewCodexExecutor(currentConfig()).ProbeFastSession(ctx, auth, model, sessionID)
			s.coreManager.MarkCodexProbeResult(ctx, auth, model, err)
			return timing, err
		},
	})
}

// startCodexEgressPoolSync keeps the Codex egress pool in step with the service config.
func (s *Service) startCodexEgressPoolSync(ctx context.Context) {
	if s == nil {
		return
	}
	helps.StartCodexEgressPoolSync(ctx, func() internalconfig.CodexEgressPoolConfig {
		s.cfgMu.RLock()
		defer s.cfgMu.RUnlock()
		if s.cfg == nil {
			return internalconfig.CodexEgressPoolConfig{}
		}
		return s.cfg.Codex.EgressPool
	})
}

// startIPv6EgressStats feeds the IPv6 egress comparison with the live config.
func (s *Service) startIPv6EgressStats() {
	if s == nil {
		return
	}
	helps.IPv6EgressStatistics().SetClassifier(func(record usage.Record) (string, string) {
		s.cfgMu.RLock()
		cfg := s.cfg
		s.cfgMu.RUnlock()
		return helps.IPv6EgressClassify(cfg, record.Provider, record.AuthID, record.Model, record.Alias)
	})
}
