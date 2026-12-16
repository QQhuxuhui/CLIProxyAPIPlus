package auth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/clienterror"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	internallogging "github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

var quotaCooldownDisabled atomic.Bool

var transientErrorCooldownSeconds atomic.Int64

// SetQuotaCooldownDisabled toggles auth/model cooldown scheduling globally.
func SetQuotaCooldownDisabled(disable bool) {
	quotaCooldownDisabled.Store(disable)
}

// SetTransientErrorCooldownSeconds configures cooldowns for 408/500/502/503/504.
// 0 keeps the legacy default; negative values disable transient error cooldowns.
func SetTransientErrorCooldownSeconds(seconds int) {
	transientErrorCooldownSeconds.Store(int64(seconds))
}

var quotaCooldownBaseSeconds atomic.Int64

var (
	providerTransientCooldownMu      sync.RWMutex
	providerTransientCooldownSeconds map[string]int
)

// SetProviderTransientErrorCooldownSeconds configures per-provider transient error cooldowns
// that take precedence over the global setting. Negative values disable the cooldown for the
// provider; a missing provider falls back to the global setting.
func SetProviderTransientErrorCooldownSeconds(overrides map[string]int) {
	normalized := make(map[string]int, len(overrides))
	for provider, seconds := range overrides {
		key := strings.ToLower(strings.TrimSpace(provider))
		if key == "" {
			continue
		}
		normalized[key] = seconds
	}
	providerTransientCooldownMu.Lock()
	providerTransientCooldownSeconds = normalized
	providerTransientCooldownMu.Unlock()
}

func providerTransientCooldownFor(auth *Auth) (int, bool) {
	if auth == nil {
		return 0, false
	}
	providerTransientCooldownMu.RLock()
	defer providerTransientCooldownMu.RUnlock()
	if len(providerTransientCooldownSeconds) == 0 {
		return 0, false
	}
	seconds, ok := providerTransientCooldownSeconds[strings.ToLower(strings.TrimSpace(auth.Provider))]
	return seconds, ok
}

// transientRetryAfterForAuth is recoverableFailureRetryAfterWithHint with the per-provider override
// applied. An upstream retry hint still wins when present.
func transientRetryAfterForAuth(auth *Auth, now time.Time, retryAfter *time.Duration, disableCooling bool) time.Time {
	if disableCooling {
		return time.Time{}
	}
	seconds, ok := providerTransientCooldownFor(auth)
	if !ok {
		return recoverableFailureRetryAfterWithHint(now, retryAfter, disableCooling)
	}
	if seconds < 0 {
		return time.Time{}
	}
	if retryAfter != nil && *retryAfter > 0 {
		return now.Add(*retryAfter)
	}
	if seconds == 0 {
		return recoverableFailureRetryAfterWithHint(now, nil, disableCooling)
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

// SetQuotaCooldownBaseSeconds configures the starting cooldown for quota (429)
// errors that carry no upstream retry hint. The cooldown doubles per repeated
// failure up to quotaBackoffMax. Values <= 0 keep the legacy one second base.
func SetQuotaCooldownBaseSeconds(seconds int) {
	quotaCooldownBaseSeconds.Store(int64(seconds))
}

const (
	// codexAuthFailureThreshold is the number of consecutive 401 results after
	// which a codex credential is parked for codexAuthFailureCooldown so the
	// selector skips it until the account is re-authenticated.
	codexAuthFailureThreshold = 3
	codexAuthFailureCooldown  = 24 * time.Hour
)

// QuotaCooldownDisabledForAuth returns whether cooling is disabled for the auth under global settings.
func QuotaCooldownDisabledForAuth(auth *Auth) bool {
	return quotaCooldownDisabledForAuth(auth)
}

// QuotaCooldownDisabledForAuthWithConfig returns whether cooling is disabled for the auth with the given config.
func QuotaCooldownDisabledForAuthWithConfig(auth *Auth, cfg *internalconfig.Config) bool {
	return quotaCooldownDisabledForAuthWithConfig(auth, cfg)
}

func quotaCooldownDisabledForAuth(auth *Auth) bool {
	return quotaCooldownDisabledForAuthWithConfig(auth, nil)
}

func quotaCooldownDisabledForAuthWithConfig(auth *Auth, cfg *internalconfig.Config) bool {
	// Home owns cooldown state, so downstream instances must not schedule local cooldowns.
	if cfg != nil && cfg.Home.Enabled {
		return true
	}
	if auth != nil {
		if override, ok := auth.DisableCoolingOverride(); ok {
			return override
		}
		if override, ok := providerCoolingOverrideForAuth(auth, cfg); ok {
			return override
		}
	}
	if cfg != nil && cfg.DisableCooling {
		return true
	}
	return quotaCooldownDisabled.Load()
}

func providerCoolingOverrideForAuth(auth *Auth, cfg *internalconfig.Config) (bool, bool) {
	if auth == nil || cfg == nil {
		return false, false
	}
	provider := strings.ToLower(strings.TrimSpace(auth.Provider))
	if provider == "" {
		return false, false
	}
	providerKey := ""
	compatName := ""
	if auth.Attributes != nil {
		providerKey = strings.TrimSpace(auth.Attributes["provider_key"])
		compatName = strings.TrimSpace(auth.Attributes["compat_name"])
	}
	if providerKey == "" && compatName == "" && provider != "openai-compatibility" {
		return false, false
	}
	if providerKey == "" {
		providerKey = provider
	}
	entry := resolveOpenAICompatConfig(cfg, providerKey, compatName, provider)
	if entry == nil || entry.DisableCooling == nil {
		return false, false
	}
	return *entry.DisableCooling, true
}

func nextTransientErrorRetryAfter(now time.Time) time.Time {
	return recoverableFailureRetryAfterWithHint(now, nil, false)
}

func recoverableFailureRetryAfter(now time.Time, disableCooling bool) time.Time {
	return recoverableFailureRetryAfterWithHint(now, nil, disableCooling)
}

func recoverableFailureRetryAfterWithHint(now time.Time, retryAfter *time.Duration, disableCooling bool) time.Time {
	if disableCooling {
		return time.Time{}
	}
	seconds := transientErrorCooldownSeconds.Load()
	if seconds < 0 {
		return time.Time{}
	}
	if retryAfter != nil && *retryAfter > 0 {
		return now.Add(*retryAfter)
	}
	if seconds == 0 {
		return now.Add(transientErrorCooldown)
	}
	return now.Add(time.Duration(seconds) * time.Second)
}

// SetConfig updates the runtime config snapshot used by request-time helpers.
// Callers should provide the latest config on reload so per-credential alias mapping stays in sync.
func (m *Manager) SetConfig(cfg *internalconfig.Config) {
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	if m.setConfigSnapshotLocked(cfg) {
		m.persistCooldownStatesLocked(context.Background())
	}
}

// SetConfigSnapshot updates only in-memory configuration state. It reports whether
// a caller must persist cleared cooldown state after its commit critical section.
func (m *Manager) SetConfigSnapshot(cfg *internalconfig.Config) bool {
	if m == nil {
		return false
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	return m.setConfigSnapshotLocked(cfg)
}

func (m *Manager) setConfigSnapshotLocked(cfg *internalconfig.Config) bool {
	if cfg == nil {
		cfg = &internalconfig.Config{}
	} else {
		cfg = cfg.CloneForRuntime()
	}
	setCodexRetryBudgetLimits(cfg.Codex.RetryBudget.MaxAccounts, cfg.Codex.RetryBudget.WindowSeconds)
	m.mu.RLock()
	oldCooldownStore := m.cooldownStore
	m.mu.RUnlock()
	previousCfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if homeSessionAliasTTL(previousCfg) != homeSessionAliasTTL(cfg) {
		m.homeSessionAliases.clear()
	}
	m.runtimeConfig.Store(cfg)
	m.configureCodexPools(cfg)
	m.rateCap.configure(cfg.ProviderRequestRateCap["codex"])
	m.rateCap.mu.Lock()
	m.rateCap.home = cfg.Home.Enabled
	m.rateCap.mu.Unlock()
	m.configureAccountConcurrency(cfg)
	clearedCooldowns := m.clearDisabledCooldownStates(cfg)
	if clearedCooldowns && oldCooldownStore != nil {
		m.mu.Lock()
		if m.cooldownStore == oldCooldownStore {
			m.pendingCooldownStateStore = oldCooldownStore
		}
		m.mu.Unlock()
	}
	if !cfg.Home.Enabled {
		m.clearHomeRuntimeAuths()
	}
	m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	return clearedCooldowns
}

// ApplyConfigWithCooldownStateStore serializes a config update with its cooldown
// store transition. It persists the resulting state to the captured old store before
// exposing the resolved replacement store.
func (m *Manager) ApplyConfigWithCooldownStateStore(ctx context.Context, cfg *internalconfig.Config, store CooldownStateStore) bool {
	if m == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}

	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.RLock()
	oldStore := m.cooldownStore
	m.mu.RUnlock()
	m.setConfigSnapshotLocked(cfg)
	if oldStore != nil && !m.persistCooldownStatesToLocked(ctx, oldStore) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cooldownStore != oldStore {
		return false
	}
	if m.pendingCooldownStateStore == oldStore {
		m.pendingCooldownStateStore = nil
	}
	m.cooldownStore = store
	m.publishSharedLocked()
	return true
}

// PersistCooldownStates writes the current cooldown snapshot using ctx.
func (m *Manager) PersistCooldownStates(ctx context.Context) {
	if m.codexPools.Load() != nil {
		m.configCooldownMu.Lock()
		defer m.configCooldownMu.Unlock()
		m.persistCooldownStatesLocked(ctx)
		return
	}
	m.persistCooldownStates(ctx)
}

// SwapCooldownStateStore persists cleared state to the old store before replacing it.
// Persistence is deliberately performed without holding the manager lock.
func (m *Manager) SwapCooldownStateStore(ctx context.Context, store CooldownStateStore, persistOld bool) bool {
	if m == nil {
		return false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.mu.RLock()
	oldStore := m.cooldownStore
	pendingStore := m.pendingCooldownStateStore
	m.mu.RUnlock()
	storeToPersist := pendingStore
	if storeToPersist == nil && persistOld {
		storeToPersist = oldStore
	}
	if storeToPersist != nil && !m.persistCooldownStatesToLocked(ctx, storeToPersist) {
		return false
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.cooldownStore != oldStore {
		return false
	}
	if m.pendingCooldownStateStore == storeToPersist {
		m.pendingCooldownStateStore = nil
	}
	m.cooldownStore = store
	m.publishSharedLocked()
	return true
}

func (m *Manager) cooldownDisabledForAuth(auth *Auth) bool {
	if m == nil {
		return quotaCooldownDisabledForAuth(auth)
	}
	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	return quotaCooldownDisabledForAuthWithConfig(auth, cfg)
}

func (m *Manager) clearDisabledCooldownStates(cfg *internalconfig.Config) bool {
	if m == nil {
		return false
	}
	// Legacy auths stay in m.auths even with pools enabled; clear them under one
	// manager write lock instead of one lock per auth.
	legacyCleared := m.clearLegacyDisabledCooldownStates(cfg)
	if m.codexPools.Load() == nil {
		return legacyCleared
	}
	now := time.Now()
	snapshots := make([]*Auth, 0)
	for _, snapshot := range m.pooledAuthSnapshots() {
		guard, err := m.lockAuth(context.Background(), snapshot.ID)
		if err != nil {
			continue
		}
		auth := guard.auths[snapshot.ID]
		if auth == nil {
			guard.unlock()
			continue
		}
		if !quotaCooldownDisabledForAuthWithConfig(auth, cfg) && !auth.Disabled && auth.Status != StatusDisabled {
			guard.unlock()
			continue
		}
		credentialParkUntil := auth.NextRetryAfter
		credentialParked := codexAuthFailureParkActive(auth, now) && !auth.Disabled && auth.Status != StatusDisabled
		if clearCooldownStateForAuth(auth, now) {
			if credentialParked {
				auth.Unavailable = true
				auth.NextRetryAfter = credentialParkUntil
			}
			snapshots = append(snapshots, auth.Clone())
		}
		if guard.pool != nil {
			guard.pool.markDirtyLocked(auth.ID)
		}
		guard.unlock()
	}

	if m.scheduler != nil {
		for _, snapshot := range snapshots {
			if !m.poolOwnsAuth(snapshot.ID) {
				m.scheduler.upsertAuth(snapshot)
			}
		}
	}
	return legacyCleared || len(snapshots) > 0
}

// RestoreCooldownStates restores unexpired persisted cooldown records into registered auths.
func (m *Manager) RestoreCooldownStates(ctx context.Context) error {
	if m == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	m.mu.RLock()
	store := m.cooldownStore
	m.mu.RUnlock()
	if store == nil {
		return nil
	}
	records, errLoad := store.Load(ctx)
	if errLoad != nil {
		return errLoad
	}
	if len(records) == 0 {
		return nil
	}

	now := time.Now()
	authLevelRecords := make([]CooldownStateRecord, 0)
	snapshotsByID := make(map[string]*Auth)

	apply := func(record CooldownStateRecord) {
		guard, err := m.lockAuth(ctx, strings.TrimSpace(record.AuthID))
		if err != nil {
			return
		}
		auth := guard.auths[strings.TrimSpace(record.AuthID)]
		if m.restoreAuthCooldownRecordLocked(auth, record, now) {
			snapshotsByID[auth.ID] = auth.Clone()
			if guard.pool != nil {
				guard.pool.markDirtyLocked(auth.ID)
			}
		}
		guard.unlock()
	}
	for _, record := range records {
		if strings.TrimSpace(record.Model) == "" {
			authLevelRecords = append(authLevelRecords, record)
		} else {
			apply(record)
		}
	}
	for _, record := range authLevelRecords {
		apply(record)
	}

	if m.scheduler != nil {
		for _, snapshot := range snapshotsByID {
			if !m.poolOwnsAuth(snapshot.ID) {
				m.scheduler.upsertAuth(snapshot)
			}
		}
	}
	m.persistCooldownStates(context.Background())
	return nil
}

func (m *Manager) restoreCooldownRecordLocked(record CooldownStateRecord, now time.Time) bool {
	return m.restoreAuthCooldownRecordLocked(m.auths[strings.TrimSpace(record.AuthID)], record, now)
}
func (m *Manager) restoreAuthCooldownRecordLocked(auth *Auth, record CooldownStateRecord, now time.Time) bool {
	authID := strings.TrimSpace(record.AuthID)
	if authID == "" || record.NextRetryAfter.IsZero() || !record.NextRetryAfter.After(now) {
		return false
	}
	mandatoryCodexInvalidation := strings.TrimSpace(record.Model) == "" &&
		record.AuthFailures >= codexAuthFailureThreshold &&
		auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
	if auth == nil || auth.Disabled || auth.Status == StatusDisabled || (m.cooldownDisabledForAuth(auth) && !mandatoryCodexInvalidation) {
		return false
	}
	updatedAt := record.UpdatedAt
	if updatedAt.IsZero() {
		updatedAt = now
	}
	reason := strings.TrimSpace(record.Reason)
	model := strings.TrimSpace(record.Model)
	quota := record.Quota
	if quota.Exceeded && quota.NextRecoverAt.IsZero() {
		quota.NextRecoverAt = record.NextRetryAfter
	}

	if model == "" {
		auth.Unavailable = true
		auth.Status = StatusError
		auth.AuthFailures = record.AuthFailures
		auth.NextRetryAfter = record.NextRetryAfter
		applyCooldownFields(&auth.Quota, quota)
		auth.Quota = mergeQuotaObservation(auth.Quota, quota)
		auth.Generation++
		auth.UpdatedAt = updatedAt
		if reason != "" {
			auth.StatusMessage = reason
		}
		auth.LastError = cloneError(record.LastError)
		return true
	}

	state := ensureModelState(auth, model)
	mergeModelState(state, &ModelState{
		Unavailable:    true,
		Status:         StatusError,
		StatusMessage:  reason,
		NextRetryAfter: record.NextRetryAfter,
		Quota:          quota,
		LastError:      cloneError(record.LastError),
		UpdatedAt:      updatedAt,
	})
	auth.Generation++
	auth.UpdatedAt = updatedAt
	updateAggregatedAvailability(auth, now)
	return true
}

func clearCooldownStateForAuth(auth *Auth, now time.Time) bool {
	if auth == nil {
		return false
	}
	changed := false
	if auth.Unavailable || !auth.NextRetryAfter.IsZero() || auth.Quota.Exceeded || !auth.Quota.NextRecoverAt.IsZero() {
		auth.Unavailable = false
		auth.NextRetryAfter = time.Time{}
		applyCooldownFields(&auth.Quota, QuotaState{})
		auth.UpdatedAt = now
		changed = true
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if state.Unavailable || !state.NextRetryAfter.IsZero() || state.Quota.Exceeded || !state.Quota.NextRecoverAt.IsZero() {
			state.Unavailable = false
			state.NextRetryAfter = time.Time{}
			applyCooldownFields(&state.Quota, QuotaState{})
			state.UpdatedAt = now
			changed = true
		}
	}
	if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}
	if changed {
		auth.Generation++
		auth.UpdatedAt = now
	}
	return changed
}

func dedupeStrings(values []string) []string {
	if len(values) < 2 {
		return values
	}
	seen := make(map[string]struct{}, len(values))
	out := values[:0]
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}

// ResetQuota clears quota/cooldown state for an auth and resumes registry routing.
func (m *Manager) ResetQuota(ctx context.Context, authID string) (*Auth, []string, error) {
	if m == nil {
		return nil, nil, nil
	}
	authID = strings.TrimSpace(authID)
	if authID == "" {
		return nil, nil, fmt.Errorf("auth id is required")
	}

	now := time.Now()
	var snapshot *Auth
	models := make([]string, 0)
	registeredModels := modelsForRegisteredAuth(authID)
	cooldownStateChanged := false

	guard, errLock := m.lockAuth(ctx, authID)
	if errLock != nil {
		if errors.Is(errLock, errCodexOwnerMissing) {
			return nil, nil, nil
		}
		return nil, nil, errLock
	}
	auth, ok := guard.auths[authID]
	if !ok || auth == nil {
		guard.unlock()
		return nil, nil, nil
	}

	var cooldownRecordsBefore []CooldownStateRecord
	trackCooldownState := m.cooldownStoreSnapshot() != nil
	if trackCooldownState {
		cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
	}

	for modelKey, state := range auth.ModelStates {
		if strings.TrimSpace(modelKey) == "" {
			continue
		}
		models = append(models, modelKey)
		if state != nil {
			resetModelState(state, now)
		}
	}
	if clearCooldownStateForAuth(auth, now) {
		if len(models) == 0 {
			models = append(models, registeredModels...)
		}
	} else if len(auth.ModelStates) > 0 {
		updateAggregatedAvailability(auth, now)
	}

	if len(models) == 0 {
		models = append(models, registeredModels...)
	}
	models = dedupeStrings(models)

	if !auth.Disabled && auth.Status != StatusDisabled && !hasModelError(auth, now) {
		auth.LastError = nil
		auth.StatusMessage = ""
		auth.Status = StatusActive
	}
	auth.Generation++
	auth.UpdatedAt = now
	snapshot = auth.Clone()
	if trackCooldownState {
		cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
		cooldownStateChanged = !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
	}
	if guard.pool != nil {
		guard.pool.markDirtyLocked(authID)
	}
	guard.unlock()
	errPersist := m.persist(ctx, snapshot)

	defer func() {
		if cooldownStateChanged {
			m.persistCooldownStates(context.Background())
		}
	}()

	if guard.pool != nil {
		if errPersist != nil {
			return nil, nil, errPersist
		}
		return snapshot, models, nil
	}
	supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(authID)
	projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
	for _, sm := range supportedModels {
		if sm == nil || strings.TrimSpace(sm.ID) == "" {
			continue
		}
		projections = append(projections, m.clientModelProjectionForAuth(snapshot, sm.ID, now))
	}
	if snapshot != nil {
		m.applyRegistryProjection(snapshot, regEpoch, projections)
	}
	if m.scheduler != nil && snapshot != nil {
		m.scheduler.upsertAuth(snapshot)
	}
	if errPersist != nil {
		return nil, nil, errPersist
	}
	return snapshot, models, nil
}

func modelsForRegisteredAuth(authID string) []string {
	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(authID)
	models := make([]string, 0, len(supportedModels))
	for _, supportedModel := range supportedModels {
		if supportedModel == nil || strings.TrimSpace(supportedModel.ID) == "" {
			continue
		}
		models = append(models, canonicalModelKey(supportedModel.ID))
	}
	return models
}

func (m *Manager) persistCooldownStates(ctx context.Context) {
	if m != nil && m.codexPools.Load() != nil {
		if cfg := m.runtimeConfigSnapshot(); cfg != nil && !cfg.SaveCooldownStatus {
			return
		}
		m.codexPools.Load().cooldownDirty.Store(true)
		return
	}
	if m == nil {
		return
	}
	m.configCooldownMu.Lock()
	defer m.configCooldownMu.Unlock()
	m.persistCooldownStatesLocked(ctx)
}

func (m *Manager) persistCooldownStatesLocked(ctx context.Context) {
	m.mu.RLock()
	store := m.cooldownStore
	m.mu.RUnlock()
	if m.persistCooldownStatesToLocked(ctx, store) {
		m.mu.Lock()
		if m.pendingCooldownStateStore == store {
			m.pendingCooldownStateStore = nil
		}
		m.mu.Unlock()
	}
}

func (m *Manager) persistCooldownStatesToLocked(ctx context.Context, store CooldownStateStore) bool {
	if m == nil || store == nil {
		return true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if errContext := ctx.Err(); errContext != nil {
		return false
	}
	records, errSnapshot := m.cooldownStateRecordsSnapshotContext(ctx)
	if errSnapshot != nil {
		return false
	}
	if errSave := store.Save(ctx, records); errSave != nil {
		logEntryWithRequestID(ctx).Warnf("failed to persist cooldown state: %v", errSave)
		return false
	}
	return ctx.Err() == nil
}

func (m *Manager) cooldownStateRecordsSnapshot() []CooldownStateRecord {
	records, _ := m.cooldownStateRecordsSnapshotContext(context.Background())
	return records
}
func (m *Manager) cooldownStateRecordsSnapshotContext(ctx context.Context) ([]CooldownStateRecord, error) {
	now := time.Now()
	records := make([]CooldownStateRecord, 0)

	auths, err := m.persistenceAuthSnapshot(ctx)
	if err != nil {
		return nil, err
	}
	for _, auth := range auths {
		records = append(records, m.cooldownStateRecordsForAuthLocked(auth, now)...)
	}

	sort.Slice(records, func(i, j int) bool {
		if records[i].Provider != records[j].Provider {
			return records[i].Provider < records[j].Provider
		}
		if records[i].AuthID != records[j].AuthID {
			return records[i].AuthID < records[j].AuthID
		}
		return records[i].Model < records[j].Model
	})
	return records, nil
}

func (m *Manager) cooldownStateRecordsForAuthLocked(auth *Auth, now time.Time) []CooldownStateRecord {
	if auth == nil || auth.ID == "" || auth.Disabled || auth.Status == StatusDisabled {
		return nil
	}
	coolingDisabled := m.cooldownDisabledForAuth(auth)
	if coolingDisabled && !codexAuthFailureParkActive(auth, now) {
		return nil
	}
	records := make([]CooldownStateRecord, 0, 1+len(auth.ModelStates))
	if record, ok := authCooldownStateRecord(auth, now); ok {
		records = append(records, record)
	}
	if coolingDisabled {
		return records
	}
	for model, state := range auth.ModelStates {
		if record, ok := modelCooldownStateRecord(auth, model, state, now); ok {
			records = append(records, record)
		}
	}
	sort.Slice(records, func(i, j int) bool {
		return records[i].Model < records[j].Model
	})
	return records
}

func cooldownStateRecordsEqual(a, b []CooldownStateRecord) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if !cooldownStateRecordEqual(a[i], b[i]) {
			return false
		}
	}
	return true
}

func cooldownStateRecordEqual(a, b CooldownStateRecord) bool {
	if a.Provider != b.Provider ||
		a.AuthID != b.AuthID ||
		a.AuthFile != b.AuthFile ||
		a.Model != b.Model ||
		a.Status != b.Status ||
		a.Reason != b.Reason ||
		!a.NextRetryAfter.Equal(b.NextRetryAfter) ||
		a.AuthFailures != b.AuthFailures ||
		!a.UpdatedAt.Equal(b.UpdatedAt) ||
		!cooldownQuotaEqual(a.Quota, b.Quota) {
		return false
	}
	return cooldownErrorEqual(a.LastError, b.LastError)
}

func cooldownQuotaEqual(a, b QuotaState) bool {
	return a.Exceeded == b.Exceeded &&
		a.Reason == b.Reason &&
		a.BackoffLevel == b.BackoffLevel &&
		a.NextRecoverAt.Equal(b.NextRecoverAt) &&
		a.ResetAt.Equal(b.ResetAt) &&
		a.ReasonCode == b.ReasonCode &&
		a.UpstreamModel == b.UpstreamModel
}

func cooldownErrorEqual(a, b *Error) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.Code == b.Code &&
		a.Message == b.Message &&
		a.Retryable == b.Retryable &&
		a.HTTPStatus == b.HTTPStatus
}

func authCooldownStateRecord(auth *Auth, now time.Time) (CooldownStateRecord, bool) {
	if auth == nil || !auth.Unavailable || auth.NextRetryAfter.IsZero() || !auth.NextRetryAfter.After(now) {
		return CooldownStateRecord{}, false
	}
	return CooldownStateRecord{
		Provider:       strings.TrimSpace(auth.Provider),
		AuthID:         auth.ID,
		AuthFile:       cooldownAuthFile(auth),
		Status:         "cooling",
		AuthFailures:   auth.AuthFailures,
		NextRetryAfter: auth.NextRetryAfter,
		Reason:         cooldownReason(auth.StatusMessage, auth.Quota, auth.LastError),
		Quota:          cooldownFieldsOf(auth.Quota),
		LastError:      cloneError(auth.LastError),
		UpdatedAt:      auth.UpdatedAt,
	}, true
}

func modelCooldownStateRecord(auth *Auth, model string, state *ModelState, now time.Time) (CooldownStateRecord, bool) {
	model = strings.TrimSpace(model)
	if auth == nil || state == nil || model == "" || !state.Unavailable || state.NextRetryAfter.IsZero() || !state.NextRetryAfter.After(now) {
		return CooldownStateRecord{}, false
	}
	return CooldownStateRecord{
		Provider:       strings.TrimSpace(auth.Provider),
		AuthID:         auth.ID,
		AuthFile:       cooldownAuthFile(auth),
		Model:          model,
		Status:         "cooling",
		NextRetryAfter: state.NextRetryAfter,
		Reason:         cooldownReason(state.StatusMessage, state.Quota, state.LastError),
		Quota:          cooldownFieldsOf(state.Quota),
		LastError:      cloneError(state.LastError),
		UpdatedAt:      state.UpdatedAt,
	}, true
}

func cooldownReason(statusMessage string, quota QuotaState, lastErr *Error) string {
	if reason := strings.TrimSpace(quota.Reason); reason != "" {
		return reason
	}
	if statusMessage = strings.TrimSpace(statusMessage); statusMessage != "" {
		return statusMessage
	}
	if lastErr != nil {
		if code := strings.TrimSpace(lastErr.Code); code != "" {
			return code
		}
		if message := strings.TrimSpace(lastErr.Message); message != "" {
			return message
		}
	}
	return ""
}

// MarkResult records an execution result and notifies hooks.
func (m *Manager) MarkResult(ctx context.Context, result Result) {
	// Local-terminal errors are CPA's own rejections, not credential outcomes.
	if isLocalTerminalResult(result) {
		return
	}
	m.markResult(ctx, result, false)
}

// markResult shares availability updates with background probes while keeping
// probe outcomes out of business counters, hooks, and session affinity.
func (m *Manager) markResult(ctx context.Context, result Result, probe bool) {
	// The web-text cap is keyed by the account that sent the request, so it is
	// applied before (and independently of) the credential-level update.
	webTextFallbackPending := result.webTextCap != nil && !result.webTextCap.applied
	if webTextFallbackPending && result.webTextCap.key != "" {
		m.applyWebTextCapFallback(ctx, result, "")
		webTextFallbackPending = false
	}
	ctx, result, ok := m.prepareMarkResult(ctx, result, probe)
	if !ok {
		return
	}
	guard, err := m.lockAuth(context.WithoutCancel(nonNilContext(ctx)), result.AuthID)
	if err != nil {
		return
	}
	if expected, ok := ctx.Value(poolResultEpochKey{}).(uint64); ok && expected != 0 {
		if current := guard.auths[result.AuthID]; current == nil || current.RegistrationEpoch != expected {
			guard.unlock()
			return
		}
	}
	update := m.markAuthResultLocked(ctx, result, canonicalModelKey(result.Model), probe, guard.auths[result.AuthID])
	update.pooled = guard.pool != nil
	if guard.pool != nil {
		guard.pool.markDirtyLocked(result.AuthID)
	}
	fallbackKey := ""
	if webTextFallbackPending {
		fallbackKey = CodexWebTextAccountKey(guard.auths[result.AuthID])
	}
	guard.unlock()
	if fallbackKey != "" {
		m.applyWebTextCapFallback(ctx, result, fallbackKey)
		if update.authSnapshot != nil {
			// The snapshot was taken before the cap existed; re-evaluate all shards.
			update.credentialWide = true
		}
	}
	m.finishMarkResult(ctx, result, probe, update)
}

// prepareMarkResult runs the lock-free steps before a result is applied. It reports false
// when the result must be dropped.
func (m *Manager) prepareMarkResult(ctx context.Context, result Result, probe bool) (context.Context, Result, bool) {
	if isSIWCPartitionResult(result.Error) {
		// The SIWC partition keeps its own state; the outer credential did not fail.
		if !probe {
			m.hook.OnResult(ctx, result)
		}
		return ctx, result, false
	}
	if m.codexRetryEnabled() && result.Provider == "codex" && !result.Success && result.Error != nil {

		switch codexFailureClass(result.Error) {
		case "overload":
			if !probe {
				m.recordCodexOverload(result)
			}
			// Capacity rejections say nothing about the credential's health.
			// Preserve observability without touching counters, cooldown or affinity.
			if !probe {
				m.hook.OnResult(ctx, result)
			}
			return ctx, result, false
		case "quota":
			result.Error = cloneError(result.Error)
			result.Error.HTTPStatus = http.StatusTooManyRequests
		}
	}
	m.observeRateResult(ctx, result)
	if result.AuthID == "" {
		return ctx, result, false
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if m != nil && !probe {
		if policy := m.ResultPolicy(); policy != nil {
			result = policy.ApplyResultPolicy(ctx, result)
			if result.AuthID == "" {
				return ctx, result, false
			}
		}
	}
	return ctx, result, true
}

// finishMarkResult runs the steps after the in-memory update: persistence, scheduler and
// registry projections, hooks and session affinity.
func (m *Manager) finishMarkResult(ctx context.Context, result Result, probe bool, update markResultUpdate) {
	authSnapshot, cooldownStateChanged, modelKey, now := update.authSnapshot, update.cooldownStateChanged, update.modelKey, update.now
	// Persist the snapshot outside the manager lock: every finished request lands here, and
	// file I/O under m.mu serializes all of them. persist orders writes by Generation.
	if authSnapshot != nil {
		_ = m.persist(ctx, authSnapshot)
	}
	if m.scheduler != nil && authSnapshot != nil && !update.pooled {
		var targetModels []string
		credentialScoped := result.CredentialScope || update.credentialWide
		if !credentialScoped && modelKey != "" {
			targetModels = append(targetModels, modelKey)
			if routeKey := canonicalModelKey(result.RouteModel); routeKey != "" && routeKey != modelKey {
				targetModels = append(targetModels, routeKey)
			}
		}
		m.scheduler.upsertAuthResult(authSnapshot, targetModels, credentialScoped)
	}
	if authSnapshot != nil && cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}

	if !update.pooled {
		supportedModels, regEpoch := registry.GetGlobalRegistry().GetModelsAndEpochForClient(result.AuthID)
		projections := make([]registry.ClientModelProjection, 0, len(supportedModels))
		for _, sm := range supportedModels {
			if sm == nil || strings.TrimSpace(sm.ID) == "" {
				continue
			}
			projections = append(projections, m.clientModelProjectionForAuth(authSnapshot, sm.ID, now))
		}
		if authSnapshot != nil && len(projections) > 0 {
			m.applyRegistryProjection(authSnapshot, regEpoch, projections)
		}

	}

	if !probe {
		m.hook.OnResult(ctx, result)
		m.publishErrorEvent(result, authSnapshot)
		m.updateSessionAffinityWithEpoch(result, authSnapshot)
	}
}

// markResultUpdate carries what the post-lock part of markResult needs.
type markResultUpdate struct {
	pooled               bool
	authSnapshot         *Auth
	cooldownStateChanged bool
	modelKey             string
	now                  time.Time
	// credentialWide is set when the result changed availability shared by every
	// model (revocation or credential park), so all scheduler shards must follow.
	credentialWide bool
}

// markResultLocked applies one result to the in-memory auth state. The caller holds m.mu.
func (m *Manager) markResultLocked(ctx context.Context, result Result, modelKey string, probe bool) markResultUpdate {
	return m.markAuthResultLocked(ctx, result, modelKey, probe, m.auths[result.AuthID])
}
func (m *Manager) markAuthResultLocked(ctx context.Context, result Result, modelKey string, probe bool, auth *Auth) markResultUpdate {
	var authSnapshot *Auth
	cooldownStateChanged := false
	now := time.Now()
	var credentialParkUntil time.Time
	explicitQuotaReset := false
	credentialWide := false
	if auth != nil && m.markRevokedCredentialResultLocked(ctx, result, probe, auth, now) {
		return markResultUpdate{authSnapshot: auth.Clone(), modelKey: modelKey, now: now}
	}
	if auth != nil {
		if modelKey == "" && strings.TrimSpace(result.RouteModel) != "" {
			if m != nil {
				modelKey = m.selectionModelKeyForAuth(auth, result.RouteModel)
			}
			if modelKey == "" {
				modelKey = canonicalModelKey(result.RouteModel)
			}
		}
		now = time.Now()
		responseHeaders := internallogging.GetResponseHeaders(ctx)
		modelState := existingModelState(auth, modelKey)
		var cooldownRecordsBefore []CooldownStateRecord
		trackCooldownState := m.cooldownStoreSnapshot() != nil
		if trackCooldownState {
			cooldownRecordsBefore = m.cooldownStateRecordsForAuthLocked(auth, now)
		}
		statusCode := statusCodeFromResult(result.Error)
		if codexCredentialInvalidated(auth) && (result.Success || statusCode != http.StatusUnauthorized) {
			credentialWide = clearCodexCredentialInvalidation(auth, now)
		}
		revoked := isCodexAuth(auth) && codexRevocationResult(result.Error)
		if revoked {
			auth.CredentialRevoked = true
			credentialWide = true
		}
		// While the text quota cooldown is active the auth-level error fields
		// describe the text line; a web-line failure must not replace them.
		keepAuthError := !revoked && isCodexWebLineModel(auth, modelKey) && codexTextQuotaActive(auth, now)
		if !probe {
			auth.recordRecentRequest(now, result.Success)
			if result.Success {
				auth.Success++
			} else {
				auth.Failed++
			}
		}
		if !result.Success {
			auth.lastFailureAt = now
		}
		if result.Success {
			auth.AuthFailures = 0
		} else {
			if statusCode == http.StatusUnauthorized {
				auth.AuthFailures++
			} else {
				auth.AuthFailures = 0
			}
		}

		if result.Success {
			if auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
				// Retain active credential-scoped cooldown. A codex web-line
				// success still recovers its own state: the cooldown is the text line's.
				if isCodexWebLineModel(auth, modelKey) {
					if state := existingModelState(auth, modelKey); state != nil {
						modelState = state
						resetModelState(state, now)
					}
				}
			} else if modelKey != "" {
				state := ensureModelState(auth, modelKey)
				modelState = state
				resetModelState(state, now)
				updateAggregatedAvailability(auth, now)
				if !hasModelError(auth, now) {
					auth.LastError = nil
					auth.StatusMessage = ""
					auth.Status = StatusActive
				}
			} else {
				clearAuthStateOnSuccess(auth, now)
			}
		} else if !webTextCapResult(auth, modelKey, result) {
			if modelKey != "" {
				if !shouldSkipCredentialCooldown(result.Error) {
					disableCooling := m.cooldownDisabledForAuth(auth)
					if result.Error != nil && result.Error.Code == ErrorCodeForceCooldown {
						disableCooling = false
					}
					state := ensureModelState(auth, modelKey)
					modelState = state
					state.Unavailable = true
					state.Status = StatusError
					state.UpdatedAt = now
					prevModelRetryAfter := state.NextRetryAfter
					if result.Error != nil {
						state.LastError = cloneError(result.Error)
						state.StatusMessage = result.Error.Message
						if !keepAuthError {
							auth.LastError = cloneError(result.Error)
							auth.StatusMessage = result.Error.Message
						}
					}

					if isModelSupportResultError(result.Error) {
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else {
							next := now.Add(12 * time.Hour)
							state.NextRetryAfter = next
						}
					} else if isCloudflareChallengeResultError(result.Error) {
						next, backoffLevel := nextCloudflareCooldown(state.Quota.BackoffLevel, disableCooling, now)
						state.NextRetryAfter = next
						state.StatusMessage = "cloudflare challenge"
						if auth.LastError != nil && !keepAuthError {
							auth.StatusMessage = "cloudflare challenge"
						}
						applyCooldownFields(&state.Quota, QuotaState{
							Exceeded:      true,
							Reason:        "cloudflare challenge",
							NextRecoverAt: next,
							BackoffLevel:  backoffLevel,
						})
					} else if isInvalidGrantResultError(result.Error) && statusCode != http.StatusUnauthorized {
						if disableCooling {
							state.NextRetryAfter = time.Time{}
						} else {
							state.NextRetryAfter = now.Add(30 * time.Minute)
						}
					} else {
						switch statusCode {
						case 401:
							next := time.Time{}
							if parked, until := codexAuthFailureParkUntil(auth, now); parked {
								next = until
								credentialParkUntil = until
								state.StatusMessage = auth.StatusMessage
							} else if !disableCooling {
								next = now.Add(30 * time.Minute)
							}
							state.NextRetryAfter = next
						case 402, 403:
							if disableCooling {
								state.NextRetryAfter = time.Time{}
							} else {
								next := now.Add(30 * time.Minute)
								state.NextRetryAfter = next
							}
						case 404:
							if disableCooling {
								state.NextRetryAfter = time.Time{}
							} else {
								next := now.Add(12 * time.Hour)
								state.NextRetryAfter = next
							}
						case 429:
							var next time.Time
							prevQuota := state.Quota
							backoffLevel := prevQuota.BackoffLevel
							reasonCode := ""
							upstreamModel := ""
							var resetAt time.Time
							if result.QuotaDetail != nil {
								reasonCode = strings.TrimSpace(result.QuotaDetail.ReasonCode)
								upstreamModel = strings.TrimSpace(result.QuotaDetail.Model)
								resetAt = result.QuotaDetail.ResetAt
							}
							// Merge with previously learned quota facts: upstream only
							// includes the absolute reset timestamp on some 429s, so a
							// detail-less 429 must not erase what an earlier one taught us.
							explicitReset := !resetAt.IsZero()
							explicitQuotaReset = explicitReset
							if reasonCode == "" {
								reasonCode = prevQuota.ReasonCode
							}
							if upstreamModel == "" {
								upstreamModel = prevQuota.UpstreamModel
							}
							if !explicitReset {
								resetAt = prevQuota.ResetAt
							}
							if !disableCooling {
								if result.QuotaDetail != nil {
									if r := result.QuotaDetail.RecoverAt(now); !r.IsZero() {
										next = r
									}
								}
								if next.IsZero() {
									if result.RetryAfter != nil {
										cooldown := *result.RetryAfter
										if cooldown < minQuotaCooldownFloor {
											cooldown = minQuotaCooldownFloor
										}
										next = now.Add(cooldown).Round(0)
									} else {
										next, backoffLevel = quotaCooldownAfterFailure(state.Quota, now)
									}
								}
								// Zero-probe policy: never shorten a known recovery time
								// unless this 429 carried its own explicit reset timestamp.
								if !explicitReset && prevQuota.Exceeded && prevQuota.NextRecoverAt.After(next) {
									next = prevQuota.NextRecoverAt
								}
							}
							state.NextRetryAfter = next
							applyCooldownFields(&state.Quota, QuotaState{
								Exceeded:      true,
								Reason:        "quota",
								NextRecoverAt: next,
								BackoffLevel:  backoffLevel,
								ResetAt:       resetAt,
								ReasonCode:    reasonCode,
								UpstreamModel: upstreamModel,
							})
							if result.CredentialScope && !disableCooling {
								for otherKey, otherState := range auth.ModelStates {
									// The web line (image and text) has its own quota.
									if otherState != nil && otherState != state && !isCodexWebLineModel(auth, otherKey) {
										otherState.Unavailable = true
										otherState.Status = StatusError
										otherQuotaNext := next
										replaceRateReset := auth.Provider == "codex" && explicitReset && reasonCode == "RATE_LIMIT_EXCEEDED" && otherState.Quota.ReasonCode == "RATE_LIMIT_EXCEEDED"
										if !replaceRateReset && otherState.Quota.Exceeded && otherState.Quota.NextRecoverAt.After(otherQuotaNext) {
											otherQuotaNext = otherState.Quota.NextRecoverAt
										}
										otherRetryAfter := otherQuotaNext
										// An explicit rate reset replaces the previous rate window,
										// but independent per-model restrictions retain their deadlines.
										if (!replaceRateReset || otherState.NextRetryAfter.After(otherState.Quota.NextRecoverAt)) && otherState.NextRetryAfter.After(otherRetryAfter) {
											otherRetryAfter = otherState.NextRetryAfter
										}
										if auth.Provider == "codex" && (!otherState.Quota.NextRecoverAt.After(next) || replaceRateReset) {
											otherState.Quota.ReasonCode = reasonCode
											otherState.Quota.ResetAt = resetAt
										}
										otherState.NextRetryAfter = otherRetryAfter
										var propagatedReason string
										var propagatedReset time.Time
										if auth.Provider == "codex" {
											propagatedReason = otherState.Quota.ReasonCode
											propagatedReset = otherState.Quota.ResetAt
										}
										applyCooldownFields(&otherState.Quota, QuotaState{
											Exceeded:      true,
											Reason:        "credential_quota",
											ReasonCode:    propagatedReason,
											ResetAt:       propagatedReset,
											NextRecoverAt: otherQuotaNext,
											BackoffLevel:  backoffLevel,
										})
									}
								}
								prevAuthRecover := auth.Quota.NextRecoverAt
								if isCodexAuth(auth) && auth.Quota.Reason != "credential_quota" {
									// The previous value aggregates per-model states and may
									// come from the web line; inherit text states only.
									prevAuthRecover = time.Time{}
									for otherKey, otherState := range auth.ModelStates {
										if otherState == nil || isCodexWebLineModel(auth, otherKey) {
											continue
										}
										if otherState.Quota.Exceeded && otherState.Quota.NextRecoverAt.After(prevAuthRecover) {
											prevAuthRecover = otherState.Quota.NextRecoverAt
										}
									}
								}
								auth.Unavailable = true
								auth.Quota.Exceeded = true
								auth.Quota.Reason = "credential_quota"
								authNext := next
								if !(auth.Provider == "codex" && explicitReset && reasonCode == "RATE_LIMIT_EXCEEDED" && auth.Quota.ReasonCode == "RATE_LIMIT_EXCEEDED") && prevAuthRecover.After(authNext) {
									authNext = prevAuthRecover
								}
								if auth.Provider == "codex" && authNext.Equal(next) {
									auth.Quota.ReasonCode = reasonCode
									auth.Quota.ResetAt = resetAt
								}
								auth.Quota.NextRecoverAt = authNext
								auth.NextRetryAfter = authNext
							}
						case 408, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526:
							state.NextRetryAfter = transientRetryAfterForAuth(auth, now, result.RetryAfter, disableCooling)
							state.Unavailable = !state.NextRetryAfter.IsZero()
						case 0:
							// Status-less transport failures are benched like any other
							// transient upstream fault, except when the downstream client
							// simply went away: a canceled request says nothing about the
							// credential's health.
							if isCanceledResultError(result.Error) {
								state.NextRetryAfter = time.Time{}
								state.Unavailable = false
							} else {
								state.NextRetryAfter = recoverableFailureRetryAfter(now, disableCooling)
								state.Unavailable = !state.NextRetryAfter.IsZero()
							}
						default:
							state.NextRetryAfter = recoverableFailureRetryAfter(now, disableCooling)
							state.Unavailable = !state.NextRetryAfter.IsZero()
						}
					}

					if disableCooling && state.NextRetryAfter.IsZero() && state.Quota.NextRecoverAt.IsZero() {
						state.Unavailable = false
						state.Quota.Exceeded = false
					}
					if result.Error != nil && result.Error.Code == ErrorCodeForceCooldown && state.NextRetryAfter.IsZero() {
						state.NextRetryAfter = now.Add(transientErrorCooldown)
						state.Unavailable = true
					}
					// A later failure only extends a still-live cooldown; it never
					// shortens one. A deliberate zero write (disableCooling) still
					// clears the deadline.
					if !explicitQuotaReset && !state.NextRetryAfter.IsZero() && prevModelRetryAfter.After(state.NextRetryAfter) && prevModelRetryAfter.After(now) {
						state.NextRetryAfter = prevModelRetryAfter
					}
					auth.Status = StatusError
					updateAggregatedAvailability(auth, now)
				}
			} else {
				disableCooling := m.cooldownDisabledForAuth(auth)
				if result.Error != nil && result.Error.Code == ErrorCodeForceCooldown {
					disableCooling = false
				}
				applyAuthFailureState(auth, result.Error, result.RetryAfter, now, disableCooling)
			}
		}

		if !credentialParkUntil.IsZero() {
			credentialWide = true
			auth.Unavailable = true
			auth.NextRetryAfter = credentialParkUntil
			auth.Status = StatusError
		}
		if isAntigravityTermsViolation(auth, statusCode, result.Error) {
			before := &Auth{Provider: auth.Provider, Disabled: auth.Disabled, Status: auth.Status}
			disableTermsViolatedAuth(auth)
			if m.codexPools.Load() != nil {
				m.adjustProviderPresence(before, auth)
			}
		}

		auth.Generation++
		auth.UpdatedAt = now

		if !result.SkipQuotaObservation {
			auth.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
			if modelState != nil {
				modelState.Quota.ObserveResponseHeadersForProvider(result.Provider, responseHeaders, now)
			}
		}

		authSnapshot = auth.Clone()
		if trackCooldownState {
			cooldownRecordsAfter := m.cooldownStateRecordsForAuthLocked(auth, now)
			cooldownStateChanged = !cooldownStateRecordsEqual(cooldownRecordsBefore, cooldownRecordsAfter)
		}
	}
	return markResultUpdate{authSnapshot: authSnapshot, cooldownStateChanged: cooldownStateChanged, modelKey: modelKey, now: now, credentialWide: credentialWide}
}

// markRevokedCredentialResultLocked handles results that must not change
// availability: any result while the credential is revoked (requests that were
// in flight cannot release or relabel it), and a revocation answer for an
// access token that has been replaced since. Only request counters are
// updated. It reports whether the result was consumed.
func (m *Manager) markRevokedCredentialResultLocked(ctx context.Context, result Result, probe bool, auth *Auth, now time.Time) bool {
	if !isCodexAuth(auth) {
		return false
	}
	if !auth.CredentialRevoked && !(codexRevocationResult(result.Error) && resultFromReplacedToken(ctx, auth)) {
		return false
	}
	if !probe {
		auth.recordRecentRequest(now, result.Success)
		if result.Success {
			auth.Success++
		} else {
			auth.Failed++
		}
	}
	if !result.Success {
		auth.lastFailureAt = now
	}
	auth.Generation++
	auth.UpdatedAt = now
	return true
}

func isCodexAuth(auth *Auth) bool {
	return auth != nil && strings.EqualFold(strings.TrimSpace(auth.Provider), "codex")
}

func (m *Manager) updateSessionAffinityWithEpoch(result Result, snapshot *Auth) {
	if m.codexPools.Load() != nil && result.Provider == "codex" {
		var epoch uint64
		if snapshot != nil {
			epoch = snapshot.RegistrationEpoch
		}
		m.updatePoolAffinity(result, epoch)
		return
	}
	m.updateSessionAffinity(result)
}
func (m *Manager) updateSessionAffinity(result Result) {
	if m != nil && m.codexPools.Load() != nil && result.Provider == "codex" {
		m.updatePoolAffinity(result, 0)
		return
	}
	if m == nil {
		return
	}
	sel := m.Selector()
	if affinity, ok := sel.(interface {
		OnResult(Result)
	}); ok && affinity != nil {
		affinity.OnResult(result)
	}
}

func (m *Manager) recordExecutionResult(ctx context.Context, result Result, auth *Auth, ephemeral bool) {
	if isLocalTerminalResult(result) {
		noteWebTextAttempt(ctx, result, auth)
		return
	}
	if !ephemeral {
		// Successes only refresh counters and clear recovered state, so they may be applied
		// a moment later in a batch; failures update cooldowns that the next pick must see.
		if result.Success && m.enqueueSuccessResult(ctx, result, auth) {
			noteWebTextAttempt(ctx, result, auth)
			return
		}
		// markExecutionResult notes the web-text attempt.
		m.markExecutionResult(ctx, result, auth)
		return
	}
	noteWebTextAttempt(ctx, result, auth)
	m.reportHomeResult(ctx, result, auth)
}

// reportHomeResult only observes a Home dispatch result and never updates local auth state.
func (m *Manager) reportHomeResult(ctx context.Context, result Result, auth *Auth) {
	if m == nil || result.AuthID == "" {
		return
	}
	var snapshot *Auth
	if auth != nil {
		snapshot = auth.Clone()
	}
	m.hook.OnResult(ctx, result)
	m.publishErrorEvent(result, snapshot)
}

func (m *Manager) recordAvailabilityNeutralResult(ctx context.Context, result Result) {
	if result.AuthID == "" {
		return
	}

	var authSnapshot *Auth
	guard, err := m.lockAuth(context.WithoutCancel(nonNilContext(ctx)), result.AuthID)
	if err != nil {
		return
	}
	if expected, ok := ctx.Value(poolResultEpochKey{}).(uint64); ok && expected != 0 {
		if current := guard.auths[result.AuthID]; current == nil || current.RegistrationEpoch != expected {
			guard.unlock()
			return
		}
	}
	if auth, ok := guard.auths[result.AuthID]; ok && auth != nil {
		now := time.Now()
		auth.recordRecentRequest(now, result.Success)
		if result.Success {
			auth.Success++
		} else {
			auth.Failed++
		}
		auth.Generation++
		auth.UpdatedAt = now
		authSnapshot = auth.Clone()
	}
	guard.unlock()
	if authSnapshot != nil {
		_ = m.persist(ctx, authSnapshot)
	}

	m.hook.OnResult(ctx, result)
	m.publishErrorEvent(result, authSnapshot)
}

func existingModelState(auth *Auth, model string) *ModelState {
	model = canonicalModelKey(model)
	if auth == nil || model == "" {
		return nil
	}
	return auth.ModelStates[model]
}

func ensureModelState(auth *Auth, model string) *ModelState {
	model = canonicalModelKey(model)
	if auth == nil || model == "" {
		return nil
	}
	normalizeModelStates(auth)
	if auth.ModelStates == nil {
		auth.ModelStates = make(map[string]*ModelState)
	}
	if state, ok := auth.ModelStates[model]; ok && state != nil {
		return state
	}
	state := &ModelState{Status: StatusActive}
	auth.ModelStates[model] = state
	return state
}

func normalizeModelStates(auth *Auth) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return false
	}
	normalized := make(map[string]*ModelState, len(auth.ModelStates))
	changed := false
	for model, state := range auth.ModelStates {
		modelKey := canonicalModelKey(model)
		if modelKey == "" {
			modelKey = strings.TrimSpace(model)
		}
		if modelKey != model {
			changed = true
		}
		if existing, ok := normalized[modelKey]; ok {
			normalized[modelKey] = mergeModelState(existing, state)
			changed = true
			continue
		}
		normalized[modelKey] = state
	}
	if changed {
		auth.ModelStates = normalized
	}
	return changed
}

func mergeModelState(target, source *ModelState) *ModelState {
	if target == nil {
		return source
	}
	if source == nil {
		return target
	}

	preferred := target
	fallback := source
	if source.UpdatedAt.After(target.UpdatedAt) {
		preferred = source
		fallback = target
	}
	merged := ModelState{
		Status:         preferred.Status,
		StatusMessage:  preferred.StatusMessage,
		Unavailable:    target.Unavailable || source.Unavailable,
		NextRetryAfter: target.NextRetryAfter,
		LastError:      cloneError(preferred.LastError),
		Quota: QuotaState{
			Exceeded:      target.Quota.Exceeded || source.Quota.Exceeded,
			Reason:        preferred.Quota.Reason,
			NextRecoverAt: target.Quota.NextRecoverAt,
			BackoffLevel:  target.Quota.BackoffLevel,
			ResetAt:       preferred.Quota.ResetAt,
			ReasonCode:    preferred.Quota.ReasonCode,
			UpstreamModel: preferred.Quota.UpstreamModel,
		},
		UpdatedAt: target.UpdatedAt,
	}
	merged.Quota = mergeQuotaObservation(merged.Quota, fallback.Quota)
	merged.Quota = mergeQuotaObservation(merged.Quota, preferred.Quota)
	if source.NextRetryAfter.After(merged.NextRetryAfter) {
		merged.NextRetryAfter = source.NextRetryAfter
	}
	if source.Quota.NextRecoverAt.After(merged.Quota.NextRecoverAt) {
		merged.Quota.NextRecoverAt = source.Quota.NextRecoverAt
	}
	if source.Quota.BackoffLevel > merged.Quota.BackoffLevel {
		merged.Quota.BackoffLevel = source.Quota.BackoffLevel
	}
	if source.UpdatedAt.After(merged.UpdatedAt) {
		merged.UpdatedAt = source.UpdatedAt
	}
	if merged.StatusMessage == "" {
		merged.StatusMessage = fallback.StatusMessage
	}
	if merged.LastError == nil {
		merged.LastError = cloneError(fallback.LastError)
	}
	if merged.Quota.Reason == "" {
		merged.Quota.Reason = fallback.Quota.Reason
	}
	if target.Status == StatusDisabled || source.Status == StatusDisabled {
		merged.Status = StatusDisabled
	} else if merged.Unavailable || merged.Quota.Exceeded {
		merged.Status = StatusError
	}
	*target = merged
	return target
}

func resetModelState(state *ModelState, now time.Time) {
	if state == nil {
		return
	}
	state.Unavailable = false
	state.Status = StatusActive
	state.StatusMessage = ""
	state.NextRetryAfter = time.Time{}
	state.LastError = nil
	applyCooldownFields(&state.Quota, QuotaState{})
	state.UpdatedAt = now
}

func isModelStateActiveCooldown(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	if state.Status == StatusDisabled {
		return true
	}
	if !state.NextRetryAfter.IsZero() && state.NextRetryAfter.After(now) {
		return true
	}
	if !state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.After(now) {
		return true
	}
	if state.Quota.Exceeded && state.Quota.NextRecoverAt.IsZero() {
		return true
	}
	return false
}

func (m *Manager) registryModelsForAuthAndModel(auth *Auth, authID, modelKey string) []string {
	authID = strings.TrimSpace(authID)
	modelKey = strings.TrimSpace(modelKey)
	if authID == "" && auth != nil {
		authID = auth.ID
	}
	if auth == nil && m != nil && authID != "" {
		auth, _ = m.GetByID(authID)
	}
	if authID == "" || modelKey == "" {
		return nil
	}

	targetCanonical := canonicalModelKey(modelKey)
	supportedModels := registry.GetGlobalRegistry().GetModelsForClient(authID)
	if len(supportedModels) == 0 {
		return nil
	}

	out := make([]string, 0, len(supportedModels))
	seen := make(map[string]struct{}, len(supportedModels))

	for _, model := range supportedModels {
		if model == nil || strings.TrimSpace(model.ID) == "" {
			continue
		}
		regModelID := strings.TrimSpace(model.ID)
		stateKey := ""
		if m != nil {
			stateKey = m.selectionModelKeyForAuth(auth, regModelID)
		}
		if stateKey == "" {
			stateKey = canonicalModelKey(regModelID)
		}
		if stateKey == targetCanonical {
			if _, exists := seen[regModelID]; !exists {
				seen[regModelID] = struct{}{}
				out = append(out, regModelID)
			}
		}
	}

	if len(out) == 0 {
		return nil
	}
	return out
}

func modelStateIsClean(state *ModelState) bool {
	if state == nil {
		return true
	}
	if state.Status != StatusActive {
		return false
	}
	if state.Unavailable || state.StatusMessage != "" || !state.NextRetryAfter.IsZero() || state.LastError != nil {
		return false
	}
	if state.Quota.Exceeded || state.Quota.Reason != "" || !state.Quota.NextRecoverAt.IsZero() || state.Quota.BackoffLevel != 0 {
		return false
	}
	return true
}

func updateAggregatedAvailability(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	credentialParkUntil := auth.NextRetryAfter
	credentialParked := codexAuthFailureParkActive(auth, now)
	defer func() {
		if credentialParked {
			auth.Unavailable = true
			auth.NextRetryAfter = credentialParkUntil
		}
	}()
	if auth.Quota.Exceeded && auth.Quota.Reason == "credential_quota" && auth.Quota.NextRecoverAt.After(now) {
		auth.Unavailable = true
		return
	}
	if len(auth.ModelStates) == 0 {
		clearAggregatedAvailability(auth)
		return
	}
	allUnavailable := true
	earliestRetry := time.Time{}
	quotaExceeded := false
	quotaRecover := time.Time{}
	maxBackoffLevel := 0
	hasState := false
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		hasState = true
		stateUnavailable := false
		if state.Status == StatusDisabled {
			stateUnavailable = true
		} else if state.Unavailable {
			if state.NextRetryAfter.IsZero() {
				stateUnavailable = false
			} else if state.NextRetryAfter.After(now) {
				stateUnavailable = true
				if earliestRetry.IsZero() || state.NextRetryAfter.Before(earliestRetry) {
					earliestRetry = state.NextRetryAfter
				}
			} else {
				state.Unavailable = false
				state.NextRetryAfter = time.Time{}
			}
		}
		if !stateUnavailable {
			allUnavailable = false
		}
		if state.Quota.Exceeded {
			quotaExceeded = true
			if quotaRecover.IsZero() || (!state.Quota.NextRecoverAt.IsZero() && state.Quota.NextRecoverAt.Before(quotaRecover)) {
				quotaRecover = state.Quota.NextRecoverAt
			}
			if state.Quota.BackoffLevel > maxBackoffLevel {
				maxBackoffLevel = state.Quota.BackoffLevel
			}
		}
	}
	if !hasState {
		clearAggregatedAvailability(auth)
		return
	}
	auth.Unavailable = allUnavailable
	if allUnavailable {
		auth.NextRetryAfter = earliestRetry
	} else {
		auth.NextRetryAfter = time.Time{}
	}
	if quotaExceeded {
		auth.Quota.Exceeded = true
		auth.Quota.Reason = "quota"
		if auth.Quota.NextRecoverAt.After(quotaRecover) {
			quotaRecover = auth.Quota.NextRecoverAt
		}
		auth.Quota.NextRecoverAt = quotaRecover
		auth.Quota.BackoffLevel = maxBackoffLevel
	} else if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(now) {
		// Retain active auth-level quota cooldown
	} else {
		auth.Quota.Exceeded = false
		auth.Quota.Reason = ""
		auth.Quota.NextRecoverAt = time.Time{}
		auth.Quota.BackoffLevel = 0
	}
}

func clearAggregatedAvailability(auth *Auth) {
	if auth == nil {
		return
	}
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	applyCooldownFields(&auth.Quota, QuotaState{})
}

func hasModelError(auth *Auth, now time.Time) bool {
	if auth == nil || len(auth.ModelStates) == 0 {
		return codexAuthFailureParkActive(auth, now)
	}
	if codexAuthFailureParkActive(auth, now) {
		return true
	}
	for _, state := range auth.ModelStates {
		if state == nil {
			continue
		}
		if state.LastError != nil {
			return true
		}
		if state.Status == StatusError {
			if state.Unavailable && (state.NextRetryAfter.IsZero() || state.NextRetryAfter.After(now)) {
				return true
			}
		}
	}
	return false
}

func clearAuthStateOnSuccess(auth *Auth, now time.Time) {
	if auth == nil {
		return
	}
	auth.Unavailable = false
	auth.Status = StatusActive
	auth.StatusMessage = ""
	auth.Quota.Exceeded = false
	auth.Quota.Reason = ""
	auth.Quota.NextRecoverAt = time.Time{}
	auth.Quota.BackoffLevel = 0
	auth.LastError = nil
	auth.NextRetryAfter = time.Time{}
	auth.UpdatedAt = now
}

func cloneError(err *Error) *Error {
	if err == nil {
		return nil
	}
	return &Error{
		Code:       err.Code,
		Message:    err.Message,
		Retryable:  err.Retryable,
		HTTPStatus: err.HTTPStatus,
	}
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func statusCodeFromError(err error) int {
	if err == nil {
		return 0
	}
	type statusCoder interface {
		StatusCode() int
	}
	var sc statusCoder
	if errors.As(err, &sc) && sc != nil {
		return sc.StatusCode()
	}
	return 0
}

func isRequestScopedError(err error) bool {
	if err == nil {
		return false
	}
	requestErr, ok := errors.AsType[cliproxyexecutor.RequestScopedError](err)
	return ok && requestErr != nil && requestErr.IsRequestScoped()
}

// isLocalTerminalError reports whether err (or any error in its chain) is a
// local-terminal error that must be returned to the client without recording a
// credential result or applying request-scoped error rules.
func isLocalTerminalError(err error) bool {
	if err == nil {
		return false
	}
	localErr, ok := errors.AsType[cliproxyexecutor.LocalTerminalError](err)
	return ok && localErr != nil && localErr.IsLocalTerminal()
}

// isAccountBusyError reports whether err signals that the selected credential is
// at its per-account concurrency limit (healthy but busy).
func isAccountBusyError(err error) bool {
	if err == nil {
		return false
	}
	ce, ok := errors.AsType[cliproxyexecutor.CapacityError](err)
	return ok && ce != nil && ce.AccountBusy()
}

// isLocalTerminalResult reports whether a result carries a local-terminal error.
func isLocalTerminalResult(result Result) bool {
	return result.Error.IsLocalTerminal()
}

func resultErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	var sourceErr *Error
	var resultErr *Error
	if errors.As(err, &sourceErr) && sourceErr != nil {
		resultErr = cloneError(sourceErr)
	} else {
		resultErr = &Error{Message: err.Error()}
	}
	if resultErr.HTTPStatus == 0 {
		resultErr.HTTPStatus = statusCodeFromError(err)
	}
	switch {
	case isExplicitModelNotFoundError(err, ""):
		if resultErr.Code == "" || resultErr.Code == requestScopedErrorCode {
			resultErr.Code = "model_not_found"
		}
	case isRequestScopedError(err) || isRequestInvalidError(err):
		// Prefer true request-scoped faults (including Claude OAuth cancellation)
		// over the broader connection-lifecycle classification.
		resultErr.Code = requestScopedErrorCode
	case isConnectionLifecycleError(err):
		// Preserve lifecycle classification for MarkResult without making the error
		// request-scoped (which would also stop credential fallback).
		if resultErr.Code == "" || resultErr.Code == connectionLifecycleErrorCode {
			resultErr.Code = connectionLifecycleErrorCode
		}
	case isTransientTransportError(err):
		if resultErr.Code == "" || resultErr.Code == transientTransportErrorCode {
			resultErr.Code = transientTransportErrorCode
		}
	}
	if partitionErr, ok := siwcPartitionError(err); ok {
		resultErr.Code = ErrorCodeSIWCPartition
		resultErr.HTTPStatus = partitionErr.Status
	}
	if isLocalTerminalError(err) {
		// The local-terminal marker wins over every other classification.
		resultErr.Code = ErrorCodeLocalTerminal
	}
	return resultErr
}

// shouldSkipCredentialCooldown reports failures that must not mark auth/model cooling.
// Connection lifecycle is intentionally separate from request_scoped so transport
// drops do not also stop credential rotation via isRequestInvalidError.
func shouldSkipCredentialCooldown(err *Error) bool {
	if err != nil && err.Code == ErrorCodeForceCooldown {
		return false
	}
	return isRequestScopedResultError(err) || isConnectionLifecycleResultError(err) || isTransientTransportResultError(err)
}

// isConnectionLifecycleError reports transport/session lifecycle failures that must
// not cool credentials: client cancellation and WebSocket close/EOF disconnects.
func isConnectionLifecycleError(err error) bool {
	if err == nil {
		return false
	}
	// Typed WebSocket close codes are an unambiguous connection lifecycle signal.
	var closeErr *websocket.CloseError
	if errors.As(err, &closeErr) && closeErr != nil {
		switch closeErr.Code {
		case websocket.CloseNormalClosure, websocket.CloseGoingAway, websocket.CloseAbnormalClosure:
			return true
		}
	}
	// Credential/auth/quota statuses must never be reclassified from response text.
	if statusCodeFromError(err) != 0 {
		return false
	}
	// Client abort and request-scoped timeouts are not credential faults.
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return isConnectionLifecycleMessage(err.Error())
}

func isConnectionLifecycleResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if err.Code == connectionLifecycleErrorCode {
		return true
	}
	// Message fallback only when no HTTP status is attached, so 401/429/5xx
	// response bodies cannot suppress credential cooldown.
	if statusCodeFromResult(err) != 0 {
		return false
	}
	return isConnectionLifecycleMessage(err.Message)
}

func isConnectionLifecycleMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	switch lower {
	case "context canceled", "context deadline exceeded", "eof", "unexpected eof":
		return true
	}
	// gorilla/websocket CloseError.Error() and common wrappers.
	if strings.Contains(lower, "websocket: close 1000") ||
		strings.Contains(lower, "websocket: close 1001") ||
		strings.Contains(lower, "websocket: close 1006") {
		return true
	}
	// Wrapped transport EOF phrasing (e.g. "read tcp ...: unexpected EOF").
	if strings.Contains(lower, "unexpected eof") {
		return true
	}
	return false
}

// isTransientTransportError reports pre-HTTP dial/TLS/DNS/reset failures that
// should retry under request-retry without cooling the selected credential.
func isTransientTransportError(err error) bool {
	if err == nil {
		return false
	}
	// HTTP-status failures stay on the credential/status retry path.
	if statusCodeFromError(err) != 0 {
		return false
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) && dnsErr != nil && (dnsErr.IsTimeout || dnsErr.IsTemporary || dnsErr.Timeout()) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr != nil && netErr.Timeout() {
		return true
	}
	if isTransientSyscallError(err) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr != nil {
		return true
	}
	return isTransientTransportMessage(err.Error())
}

func isTransientTransportResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if err.Code == transientTransportErrorCode {
		return true
	}
	if statusCodeFromResult(err) != 0 {
		return false
	}
	return isTransientTransportMessage(err.Message)
}

func isTransientSyscallError(err error) bool {
	var errno syscall.Errno
	if !errors.As(err, &errno) {
		return false
	}
	switch errno {
	case syscall.ECONNREFUSED, syscall.ECONNRESET, syscall.ECONNABORTED,
		syscall.ETIMEDOUT, syscall.EHOSTUNREACH, syscall.ENETUNREACH, syscall.EPIPE:
		return true
	default:
		return false
	}
}

func isTransientTransportMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	switch {
	case strings.Contains(lower, "tls: tls handshake"),
		strings.Contains(lower, "tls handshake timeout"),
		strings.Contains(lower, "wsarecv"),
		strings.Contains(lower, "wsasend"),
		strings.Contains(lower, "a connection attempt failed"),
		strings.Contains(lower, "connection refused"),
		strings.Contains(lower, "connection reset"),
		strings.Contains(lower, "i/o timeout"),
		strings.Contains(lower, "no such host"),
		strings.Contains(lower, "server misbehaving"),
		strings.Contains(lower, "network is unreachable"),
		strings.Contains(lower, "no route to host"),
		strings.Contains(lower, "broken pipe"),
		strings.Contains(lower, "connection aborted"),
		strings.Contains(lower, "use of closed network connection"),
		strings.Contains(lower, "unexpected eof"):
		return true
	default:
		return false
	}
}

func isUnauthorizedError(err error) bool {
	if err == nil {
		return false
	}
	if statusCodeFromError(err) == http.StatusUnauthorized {
		return true
	}
	raw := strings.ToLower(err.Error())
	return strings.Contains(raw, "status 401") || strings.Contains(raw, "401 unauthorized")
}

func hasUnauthorizedAuthFailure(auth *Auth) bool {
	if auth != nil && auth.CredentialRevoked {
		return true
	}
	if auth == nil || auth.LastError == nil {
		return false
	}
	if auth.Unavailable && auth.Status == StatusError && auth.NextRefreshAfter.IsZero() &&
		(auth.LastError.StatusCode() == http.StatusUnauthorized || strings.EqualFold(auth.LastError.Code, "unauthorized")) {
		return true
	}
	return false
}

func refreshErrorFromError(err error) *Error {
	if err == nil {
		return nil
	}
	statusCode := statusCodeFromError(err)
	if statusCode == 0 && isUnauthorizedError(err) {
		statusCode = http.StatusUnauthorized
	}
	authErr := &Error{Message: err.Error(), HTTPStatus: statusCode}
	if statusCode == http.StatusUnauthorized {
		authErr.Code = "unauthorized"
		authErr.Retryable = false
	}
	return authErr
}

func retryAfterFromError(err error) *time.Duration {
	if err == nil {
		return nil
	}
	type retryAfterProvider interface {
		RetryAfter() *time.Duration
	}
	var rap retryAfterProvider
	if !errors.As(err, &rap) || rap == nil {
		return nil
	}
	retryAfter := rap.RetryAfter()
	if retryAfter == nil {
		return nil
	}
	value := *retryAfter
	return &value
}

func isCredentialScopedError(err error) bool {
	if err == nil {
		return false
	}
	type credentialScopedProvider interface {
		IsCredentialScoped() bool
	}
	var csp credentialScopedProvider
	return errors.As(err, &csp) && csp != nil && csp.IsCredentialScoped()
}

func statusCodeFromResult(err *Error) int {
	if err == nil {
		return 0
	}
	return err.StatusCode()
}

func isModelSupportErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	if lower == "" {
		return false
	}
	patterns := [...]string{
		"model_not_supported",
		"requested model is not supported",
		"requested model is unsupported",
		"requested model is unavailable",
		"model is not supported",
		"model not supported",
		"unsupported model",
		"model unavailable",
		"not available for your plan",
		"not available for your account",
	}
	for _, pattern := range patterns {
		if strings.Contains(lower, pattern) {
			return true
		}
	}
	return false
}

func isModelSupportError(err error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err, "") {
		return true
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Error())
}

func isInvalidGrantErrorMessage(message string) bool {
	return strings.Contains(strings.ToLower(message), "invalid_grant")
}

func isInvalidGrantError(err error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromError(err)
	if status != http.StatusBadRequest && status != http.StatusUnauthorized {
		return false
	}
	return isInvalidGrantErrorMessage(err.Error())
}

func isInvalidGrantResultError(err *Error) bool {
	if err == nil {
		return false
	}
	status := statusCodeFromResult(err)
	if status != http.StatusBadRequest && status != http.StatusUnauthorized {
		return false
	}
	return isInvalidGrantErrorMessage(err.Code) || isInvalidGrantErrorMessage(err.Message)
}

func isModelSupportResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if isExplicitModelNotFoundError(err, "") {
		return true
	}
	status := statusCodeFromResult(err)
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusNotFound {
		return false
	}
	return isModelSupportErrorMessage(err.Message)
}

func isCloudflareChallengeErrorMessage(message string) bool {
	lower := strings.ToLower(strings.TrimSpace(message))
	return strings.Contains(lower, "challenge-platform") ||
		strings.Contains(lower, "cf-mitigated") ||
		strings.Contains(lower, "cloudflare challenge") ||
		(strings.Contains(lower, "just a moment") && strings.Contains(lower, "cloudflare"))
}

// isCloudflareChallengeError checks whether err is a Cloudflare bot/waf challenge.
// Cloudflare challenges are served with HTTP 403. HTTP status >= 500 indicates an
// upstream gateway/origin failure (such as 520-526 origin errors) and takes precedence
// over challenge classification.
func isCloudflareChallengeError(err error) bool {
	if err == nil {
		return false
	}
	if status := statusCodeFromError(err); status >= 500 {
		return false
	}
	return isCloudflareChallengeErrorMessage(err.Error())
}

// isCloudflareChallengeResultError checks whether err is a Cloudflare bot/waf challenge.
// Responses with HTTP status >= 500 represent upstream gateway/origin failures
// (such as Cloudflare 520-526) and are excluded from challenge classification.
func isCloudflareChallengeResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if status := statusCodeFromResult(err); status >= 500 {
		return false
	}
	return isCloudflareChallengeErrorMessage(err.Message)
}

func nextCloudflareCooldown(backoffLevel int, disableCooling bool, now time.Time) (time.Time, int) {
	var next time.Time
	if !disableCooling {
		cooldown, nextLevel := nextQuotaCooldownWithBase(backoffLevel, disableCooling, quotaBackoffBase)
		if cooldown < 10*time.Second {
			cooldown = 10 * time.Second
		}
		if cooldown > 0 {
			next = now.Add(cooldown)
		}
		backoffLevel = nextLevel
	}
	return next, backoffLevel
}

func isRequestScopedNotFoundResultError(err *Error) bool {
	if err == nil || statusCodeFromResult(err) != http.StatusNotFound {
		return false
	}
	return clienterror.IsItemNotPersisted(err.Message)
}

func isRequestScopedResultError(err *Error) bool {
	if err == nil {
		return false
	}
	if err.IsRequestScoped() || isRequestScopedNotFoundResultError(err) {
		return true
	}
	return isRequestInvalidError(err)
}

func isCountTokensEndpointNotFoundError(err error, requestedModel string) bool {
	if err == nil || statusCodeFromError(err) != http.StatusNotFound {
		return false
	}
	baseModel := thinking.ParseSuffix(requestedModel).ModelName
	return !isExplicitModelNotFoundError(err, baseModel)
}

func isResponsesCompactRequest(opts cliproxyexecutor.Options) bool {
	return opts.Alt == "responses/compact"
}

func isResponsesCompactRequestFaultError(opts cliproxyexecutor.Options, err error) bool {
	if !isResponsesCompactRequest(opts) || err == nil {
		return false
	}
	if isCredentialScopedError(err) || isCloudflareChallengeError(err) || isInvalidGrantError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if clienterror.IsRequestFault(status, err) {
		return true
	}
	switch status {
	case http.StatusBadRequest,
		http.StatusNotFound,
		http.StatusMethodNotAllowed,
		http.StatusConflict,
		http.StatusRequestEntityTooLarge,
		http.StatusUnprocessableEntity,
		http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func isResponsesCompactAvailabilityNeutralError(opts cliproxyexecutor.Options, err error, resultErr *Error) bool {
	if !isResponsesCompactRequest(opts) {
		return false
	}
	if resultErr != nil && resultErr.Code == ErrorCodeForceCooldown {
		return false
	}
	if isCredentialScopedError(err) || isCloudflareChallengeError(err) || isInvalidGrantError(err) {
		return false
	}
	if resultErr != nil && (isCloudflareChallengeResultError(resultErr) || isInvalidGrantResultError(resultErr)) {
		return false
	}
	status := statusCodeFromError(err)
	if status == 0 && resultErr != nil {
		status = statusCodeFromResult(resultErr)
	}
	if status == http.StatusUnauthorized || status == http.StatusPaymentRequired || status == http.StatusForbidden || status == http.StatusTooManyRequests {
		return false
	}
	return true
}

func isExplicitModelNotFoundError(err error, requestedModel string) bool {
	if err == nil {
		return false
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil {
		if isModelNotFoundIdentifier(authErr.Code) || isStructuredModelNotFoundError(authErr.Message, requestedModel) || isStructuredModelNotFoundError(authErr.Error(), requestedModel) {
			return true
		}
	} else if isStructuredModelNotFoundError(err.Error(), requestedModel) {
		return true
	}

	switch wrapped := err.(type) {
	case interface{ Unwrap() []error }:
		for _, nested := range wrapped.Unwrap() {
			if isExplicitModelNotFoundError(nested, requestedModel) {
				return true
			}
		}
	case interface{ Unwrap() error }:
		return isExplicitModelNotFoundError(wrapped.Unwrap(), requestedModel)
	}
	return false
}

func isStructuredModelNotFoundError(message, requestedModel string) bool {
	var payload any
	if errJSON := json.Unmarshal([]byte(strings.TrimSpace(message)), &payload); errJSON != nil {
		return false
	}
	return containsStructuredModelNotFound(payload, requestedModel)
}

func containsStructuredModelNotFound(value any, requestedModel string) bool {
	switch typed := value.(type) {
	case map[string]any:
		notFoundType := false
		exactModelReference := false
		for key, item := range typed {
			text, isString := item.(string)
			if isString {
				switch strings.ToLower(strings.TrimSpace(key)) {
				case "code":
					if isModelNotFoundIdentifier(text) {
						return true
					}
				case "type":
					if isModelNotFoundIdentifier(text) {
						return true
					}
					notFoundType = notFoundType || isNotFoundErrorIdentifier(text)
				case "error", "message", "detail", "error_description", "title":
					if isExplicitModelNotFoundMessage(text, requestedModel) {
						return true
					}
					exactModelReference = exactModelReference || isExactRequestedModelReference(text, requestedModel)
				}
			}
			switch item.(type) {
			case map[string]any, []any:
				if containsStructuredModelNotFound(item, requestedModel) {
					return true
				}
			}
		}
		return notFoundType && exactModelReference
	case []any:
		for _, item := range typed {
			if text, isString := item.(string); isString && isExplicitModelNotFoundMessage(text, requestedModel) {
				return true
			}
			if containsStructuredModelNotFound(item, requestedModel) {
				return true
			}
		}
	}
	return false
}

func isModelNotFoundIdentifier(value string) bool {
	candidate := strings.ToLower(strings.TrimSpace(value))
	if fragment := strings.LastIndex(candidate, "#"); fragment >= 0 && fragment+1 < len(candidate) {
		candidate = candidate[fragment+1:]
	} else {
		if query := strings.Index(candidate, "?"); query >= 0 {
			candidate = candidate[:query]
		}
		candidate = strings.TrimRight(candidate, "/")
		if separator := strings.LastIndexAny(candidate, "/:"); separator >= 0 {
			candidate = candidate[separator+1:]
		}
	}
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(candidate)
	switch normalized {
	case "model_not_found", "model_not_found_error", "unknown_model", "model_does_not_exist", "model_not_exist":
		return true
	default:
		return false
	}
}

func isNotFoundErrorIdentifier(value string) bool {
	normalized := strings.NewReplacer("-", "_", " ", "_").Replace(strings.ToLower(strings.TrimSpace(value)))
	return normalized == "not_found" || normalized == "not_found_error"
}

func isExplicitModelNotFoundMessage(message, requestedModel string) bool {
	lower := strings.Trim(strings.ToLower(strings.TrimSpace(message)), " .!;\t\r\n")
	if lower == "" {
		return false
	}
	if strings.Contains(lower, "in request") || strings.Contains(lower, "in body") || strings.Contains(lower, "request body") {
		return false
	}
	normalized := strings.NewReplacer("-", "_").Replace(lower)
	if strings.Contains(normalized, "model_not_found") || strings.Contains(normalized, "unknown_model") {
		return true
	}
	for _, prefix := range []string{"no such model", "unknown model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		if remainder == "" {
			return true
		}
		missingSuffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && missingSuffix == ""
	}
	for _, prefix := range []string{"the requested model", "requested model", "the model", "model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		if isMissingModelPhrase(remainder) {
			return true
		}
		missingSuffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && isMissingModelPhrase(missingSuffix)
	}
	return false
}

func isExactRequestedModelReference(message, requestedModel string) bool {
	lower := strings.Trim(strings.ToLower(strings.TrimSpace(message)), " .!;\t\r\n")
	for _, prefix := range []string{"the requested model", "requested model", "the model", "model"} {
		if lower != prefix && !strings.HasPrefix(lower, prefix+" ") && !strings.HasPrefix(lower, prefix+":") {
			continue
		}
		remainder := strings.TrimSpace(strings.TrimPrefix(lower, prefix))
		remainder = strings.TrimSpace(strings.TrimPrefix(remainder, ":"))
		suffix, matches := trimRequestedModelReference(remainder, requestedModel)
		return matches && suffix == ""
	}
	return false
}

func trimRequestedModelReference(value, requestedModel string) (string, bool) {
	model := strings.ToLower(strings.TrimSpace(requestedModel))
	if model == "" {
		return "", false
	}
	for _, candidate := range []string{model, "'" + model + "'", `"` + model + `"`, "`" + model + "`"} {
		if value == candidate {
			return "", true
		}
		if !strings.HasPrefix(value, candidate) {
			continue
		}
		remainder := value[len(candidate):]
		if remainder == "" || strings.ContainsRune(" :,", rune(remainder[0])) {
			return strings.TrimLeft(remainder, " :,"), true
		}
	}
	return "", false
}

func isMissingModelPhrase(value string) bool {
	switch strings.Trim(value, " .!;\t\r\n") {
	case "not found", "was not found", "could not be found", "does not exist", "doesn't exist", "not exist", "is unknown", "does not exist or you do not have access to it":
		return true
	default:
		return false
	}
}

// isRequestInvalidError returns true if the error represents a client request
// error that should neither rotate nor penalize credentials. Model-support
// errors remain eligible for alternate routing and keep their model-level state.
func isRequestInvalidError(err error) bool {
	if err == nil {
		return false
	}
	if isRequestScopedError(err) || isLocalTerminalError(err) {
		return true
	}
	if isCloudflareChallengeError(err) {
		return false
	}
	if isInvalidGrantError(err) {
		return false
	}
	if isModelSupportError(err) {
		return false
	}
	status := statusCodeFromError(err)
	if clienterror.IsRequestFault(status, err) {
		return true
	}
	var authErr *Error
	if errors.As(err, &authErr) && authErr != nil && authErr.Message != "" {
		// When authErr.Code is non-empty, Error() formats as "Code: Message" which
		// breaks JSON parsing in clienterror. Re-evaluate against the raw Message body.
		if clienterror.IsRequestFault(status, errors.New(authErr.Message)) {
			return true
		}
	}
	return false
}

func applyAuthFailureState(auth *Auth, resultErr *Error, retryAfter *time.Duration, now time.Time, disableCooling bool) {
	if auth == nil {
		return
	}
	prevAuthRetryAfter := auth.NextRetryAfter
	if shouldSkipCredentialCooldown(resultErr) {
		return
	}
	defer func() {
		if disableCooling && auth.NextRetryAfter.IsZero() && auth.Quota.NextRecoverAt.IsZero() {
			auth.Unavailable = false
			auth.Quota.Exceeded = false
		}
	}()
	auth.Unavailable = true
	auth.Status = StatusError
	auth.UpdatedAt = now
	if resultErr != nil {
		auth.LastError = cloneError(resultErr)
		if resultErr.Message != "" {
			auth.StatusMessage = resultErr.Message
		}
	}
	statusCode := statusCodeFromResult(resultErr)
	if isCloudflareChallengeResultError(resultErr) {
		auth.StatusMessage = "cloudflare challenge"
		next, backoffLevel := nextCloudflareCooldown(auth.Quota.BackoffLevel, disableCooling, now)
		applyCooldownFields(&auth.Quota, QuotaState{
			Exceeded:      true,
			Reason:        "cloudflare challenge",
			NextRecoverAt: next,
			BackoffLevel:  backoffLevel,
		})
		auth.NextRetryAfter = next
	} else if isInvalidGrantResultError(resultErr) && statusCode != http.StatusUnauthorized {
		auth.StatusMessage = "invalid_grant"
		if disableCooling {
			auth.NextRetryAfter = time.Time{}
		} else {
			auth.NextRetryAfter = now.Add(30 * time.Minute)
		}
	} else {
		switch statusCode {
		case 401:
			auth.StatusMessage = "unauthorized"
			next := time.Time{}
			if parked, until := codexAuthFailureParkUntil(auth, now); parked {
				next = until
			} else if !disableCooling {
				next = now.Add(30 * time.Minute)
			}
			auth.NextRetryAfter = next
		case 402, 403:
			auth.StatusMessage = "payment_required"
			if disableCooling {
				auth.NextRetryAfter = time.Time{}
			} else {
				auth.NextRetryAfter = now.Add(30 * time.Minute)
			}
		case 404:
			auth.StatusMessage = "not_found"
			if disableCooling {
				auth.NextRetryAfter = time.Time{}
			} else {
				auth.NextRetryAfter = now.Add(12 * time.Hour)
			}
		case 429:
			auth.StatusMessage = "quota exhausted"
			auth.Quota.Exceeded = true
			auth.Quota.Reason = "quota"
			var next time.Time
			if !disableCooling {
				if retryAfter != nil {
					cooldown := *retryAfter
					if cooldown < minQuotaCooldownFloor {
						cooldown = minQuotaCooldownFloor
					}
					next = now.Add(cooldown).Round(0)
				} else {
					next, auth.Quota.BackoffLevel = quotaCooldownAfterFailure(auth.Quota, now)
				}
				if auth.Quota.Exceeded && auth.Quota.NextRecoverAt.After(next) {
					next = auth.Quota.NextRecoverAt
				}
			}
			auth.Quota.NextRecoverAt = next
			auth.NextRetryAfter = next
		case 408, 500, 502, 503, 504, 520, 521, 522, 523, 524, 525, 526:
			auth.StatusMessage = "transient upstream error"
			auth.NextRetryAfter = transientRetryAfterForAuth(auth, now, retryAfter, disableCooling)
			auth.Unavailable = !auth.NextRetryAfter.IsZero()
		default:
			if auth.StatusMessage == "" {
				auth.StatusMessage = "request failed"
			}
			auth.NextRetryAfter = recoverableFailureRetryAfter(now, disableCooling)
			auth.Unavailable = !auth.NextRetryAfter.IsZero()
		}
	}
	// A later failure only extends a still-live credential cooldown; a
	// deliberate zero write (disableCooling) still clears it.
	if !auth.NextRetryAfter.IsZero() && prevAuthRetryAfter.After(auth.NextRetryAfter) && prevAuthRetryAfter.After(now) {
		auth.NextRetryAfter = prevAuthRetryAfter
	}
	if resultErr != nil && resultErr.Code == ErrorCodeForceCooldown && auth.NextRetryAfter.IsZero() {
		auth.NextRetryAfter = now.Add(transientErrorCooldown)
		auth.Unavailable = true
	}
}

// quotaCooldownAfterFailure returns the recovery deadline and backoff level for
// a quota failure observed at now. Failures that land while a previous quota
// window is still open reuse that window instead of escalating, so a burst of
// concurrent in-flight failures advances the backoff ladder at most once per
// window.
func quotaCooldownAfterFailure(quota QuotaState, now time.Time) (time.Time, int) {
	if quota.NextRecoverAt.After(now) {
		return quota.NextRecoverAt, quota.BackoffLevel
	}
	cooldown, nextLevel := nextQuotaCooldown(quota.BackoffLevel, false)
	var next time.Time
	if cooldown > 0 {
		next = now.Add(cooldown).Round(0)
	}
	return next, nextLevel
}

// nextQuotaCooldown returns the next cooldown duration and updated backoff level for repeated quota errors.
func nextQuotaCooldown(prevLevel int, disableCooling bool) (time.Duration, int) {
	base := quotaBackoffBase
	if secs := quotaCooldownBaseSeconds.Load(); secs > 0 {
		maxSeconds := int64(quotaBackoffMax / time.Second)
		if secs >= maxSeconds {
			base = quotaBackoffMax
		} else {
			base = time.Duration(secs) * time.Second
		}
	}
	return nextQuotaCooldownWithBase(prevLevel, disableCooling, base)
}

func nextQuotaCooldownWithBase(prevLevel int, disableCooling bool, base time.Duration) (time.Duration, int) {
	if prevLevel < 0 {
		prevLevel = 0
	}
	if disableCooling {
		return 0, prevLevel
	}
	if base <= 0 {
		base = quotaBackoffBase
	}
	if base >= quotaBackoffMax {
		return quotaBackoffMax, prevLevel
	}
	cooldown := base
	for level := 0; level < prevLevel; level++ {
		if cooldown >= quotaBackoffMax/2 {
			return quotaBackoffMax, prevLevel
		}
		cooldown *= 2
	}
	if cooldown >= quotaBackoffMax {
		return quotaBackoffMax, prevLevel
	}
	return cooldown, prevLevel + 1
}

// modelStateHasActiveCooldown reports whether the state carries a cooldown
// or quota block whose recovery time has not yet elapsed.
func modelStateHasActiveCooldown(state *ModelState, now time.Time) bool {
	if state == nil {
		return false
	}
	return state.NextRetryAfter.After(now) || state.Quota.NextRecoverAt.After(now)
}

// codexAuthFailureParkUntil reports whether a codex credential has crossed the
// consecutive-401 threshold and, if so, until when it should be skipped. It
// rewrites the auth status message so operators can tell a dead credential
// (re-login required) apart from a transient rejection.
func codexAuthFailureParkUntil(auth *Auth, now time.Time) (bool, time.Time) {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") || auth.AuthFailures < codexAuthFailureThreshold {
		return false, time.Time{}
	}
	auth.StatusMessage = fmt.Sprintf("credential invalidated: %d consecutive 401 responses, re-login required (%s)", auth.AuthFailures, auth.StatusMessage)
	return true, now.Add(codexAuthFailureCooldown)
}

func codexAuthFailureParkActive(auth *Auth, now time.Time) bool {
	return auth != nil &&
		strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") &&
		codexCredentialInvalidated(auth) &&
		auth.Unavailable &&
		auth.NextRetryAfter.After(now)
}

func codexCredentialInvalidated(auth *Auth) bool {
	if auth == nil || !strings.EqualFold(strings.TrimSpace(auth.Provider), "codex") {
		return false
	}
	return auth.AuthFailures >= codexAuthFailureThreshold ||
		strings.HasPrefix(strings.TrimSpace(auth.StatusMessage), "credential invalidated:")
}

func codexCredentialMaterialChanged(existing, incoming *Auth) bool {
	if existing == nil || incoming == nil ||
		!strings.EqualFold(strings.TrimSpace(existing.Provider), "codex") ||
		!strings.EqualFold(strings.TrimSpace(incoming.Provider), "codex") {
		return false
	}
	for _, key := range []string{"access_token", "refresh_token", "id_token"} {
		previous := authMetadataString(existing, key)
		next := authMetadataString(incoming, key)
		if next != "" && next != previous {
			return true
		}
	}
	return false
}

func codexModelStatesWithoutUnauthorized(states map[string]*ModelState) map[string]*ModelState {
	if len(states) == 0 {
		return nil
	}
	filtered := make(map[string]*ModelState, len(states))
	for model, state := range states {
		if state != nil && state.LastError != nil && state.LastError.StatusCode() == http.StatusUnauthorized {
			continue
		}
		filtered[model] = state
	}
	if len(filtered) == 0 {
		return nil
	}
	return filtered
}

func clearCodexCredentialInvalidation(auth *Auth, now time.Time) bool {
	if auth == nil || !codexCredentialInvalidated(auth) {
		return false
	}
	auth.AuthFailures = 0
	auth.Unavailable = false
	auth.NextRetryAfter = time.Time{}
	if strings.HasPrefix(strings.TrimSpace(auth.StatusMessage), "credential invalidated:") {
		auth.StatusMessage = ""
	}
	if auth.LastError != nil && auth.LastError.StatusCode() == http.StatusUnauthorized {
		auth.LastError = nil
	}
	auth.ModelStates = codexModelStatesWithoutUnauthorized(auth.ModelStates)
	updateAggregatedAvailability(auth, now)
	if !hasModelError(auth, now) {
		auth.Status = StatusActive
	}
	auth.UpdatedAt = now
	return true
}

func quotaDetailFromError(err error) (cliproxyexecutor.QuotaDetail, bool) {
	if err == nil {
		return cliproxyexecutor.QuotaDetail{}, false
	}
	type quotaDetailProvider interface {
		QuotaDetail() (cliproxyexecutor.QuotaDetail, bool)
	}
	var qdp quotaDetailProvider
	if !errors.As(err, &qdp) || qdp == nil {
		return cliproxyexecutor.QuotaDetail{}, false
	}
	return qdp.QuotaDetail()
}

// fillQuotaHints copies the retry-after and structured quota detail from an
// executor error into a Result, mirroring the bootstrap/non-stream paths.
func fillQuotaHints(result *Result, err error) {
	if result == nil {
		return
	}
	if ra := retryAfterFromError(err); ra != nil {
		result.RetryAfter = ra
	}
	if qd, ok := quotaDetailFromError(err); ok {
		detail := qd
		result.QuotaDetail = &detail
	}
	result.webTextCap = webTextCapHintFromError(err)
}

// webTextCapResult reports whether a failed result is the web-text hourly cap
// of a codex web-text alias. Such results never write per-model backoff,
// auth.Quota or LastError: the cap lives in the account-keyed cap table.
func webTextCapResult(auth *Auth, modelKey string, result Result) bool {
	if result.Success || auth == nil {
		return false
	}
	if result.webTextCap == nil && (result.QuotaDetail == nil || strings.TrimSpace(result.QuotaDetail.ReasonCode) != WebTextHourlyCapReason) {
		return false
	}
	for _, model := range []string{modelKey, result.RouteModel} {
		if isCodexWebLineModel(auth, model) && IsCodexWebTextModel(model) {
			return true
		}
	}
	return false
}

// applyWebTextCapFallback applies the cap carried by a result when the quota
// hook did not (service not started), with the source of the signal. Nothing
// is counted here.
func (m *Manager) applyWebTextCapFallback(ctx context.Context, result Result, key string) {
	hint := result.webTextCap
	if hint == nil || hint.applied || result.Success || !strings.EqualFold(strings.TrimSpace(result.Provider), "codex") {
		return
	}
	if !IsCodexWebTextModel(result.Model) && !IsCodexWebTextModel(result.RouteModel) {
		return
	}
	if hint.key != "" {
		key = hint.key
	}
	if key == "" {
		return
	}
	until := hint.resetAt
	if !until.After(webTextCapNow()) {
		until = webTextCapNow().Add(time.Hour)
	}
	// The signal names its source: an in-stream usage limit keeps its stream
	// hold even when the quota hook is not registered.
	source := hint.source
	if source == "" {
		source = WebTextCapSource429
	}
	m.ApplyCodexWebTextCap(ctx, key, WebTextCapUpdate{Until: until, Source: source})
}

// isCanceledResultError reports whether a status-less failure was caused by
// context cancellation (downstream client hung up, server shutting down) rather
// than by an upstream transport fault. Those must not bench the credential: the
// auth is healthy, the caller simply went away. Deadline/timeout errors are
// deliberately NOT matched here: an upstream that stops responding is exactly
// the condition a cooldown exists for.
func isCanceledResultError(err *Error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Message)
	if lower == "" {
		return false
	}
	return strings.Contains(lower, "context canceled") ||
		strings.Contains(lower, "context cancelled") ||
		strings.Contains(lower, "request canceled") ||
		strings.Contains(lower, "operation was canceled")
}

// antigravityTermsViolationMessage is the upstream 403 text for an Antigravity account whose
// service was disabled for a Terms of Service violation. Such a ban is permanent and covers
// every model, unlike other 403s, which only cool the failing model down for a while.
const antigravityTermsViolationMessage = "violation of terms of service"

// isAntigravityTermsViolation reports whether a failed result means the Antigravity account
// was banned. It never matches other providers.
func isAntigravityTermsViolation(auth *Auth, statusCode int, err *Error) bool {
	if auth == nil || err == nil || statusCode != http.StatusForbidden {
		return false
	}
	if !strings.EqualFold(strings.TrimSpace(auth.Provider), "antigravity") {
		return false
	}
	return strings.Contains(strings.ToLower(err.Message), antigravityTermsViolationMessage)
}

// disableTermsViolatedAuth disables a banned credential the same way the management API does,
// so it leaves selection for every model and stays disabled after a restart.
func disableTermsViolatedAuth(auth *Auth) {
	auth.Disabled = true
	auth.Status = StatusDisabled
	auth.StatusMessage = "disabled: upstream terms of service violation"
	if auth.Metadata == nil {
		auth.Metadata = make(map[string]any)
	}
	auth.Metadata["disabled"] = true
	log.WithField("auth_id", auth.ID).Warn("antigravity account banned for terms of service violation; disabled")
}

func (m *Manager) clearLegacyDisabledCooldownStates(cfg *internalconfig.Config) bool {
	if m == nil {
		return false
	}
	now := time.Now()
	snapshots := make([]*Auth, 0)
	m.mu.Lock()
	for _, auth := range m.auths {
		if auth == nil {
			continue
		}
		if !quotaCooldownDisabledForAuthWithConfig(auth, cfg) && !auth.Disabled && auth.Status != StatusDisabled {
			continue
		}
		credentialParkUntil := auth.NextRetryAfter
		credentialParked := codexAuthFailureParkActive(auth, now) && !auth.Disabled && auth.Status != StatusDisabled
		if clearCooldownStateForAuth(auth, now) {
			if credentialParked {
				auth.Unavailable = true
				auth.NextRetryAfter = credentialParkUntil
			}
			snapshots = append(snapshots, auth.Clone())
		}
	}
	m.mu.Unlock()

	if m.scheduler != nil {
		for _, snapshot := range snapshots {
			m.scheduler.upsertAuth(snapshot)
		}
	}
	return len(snapshots) > 0
}
