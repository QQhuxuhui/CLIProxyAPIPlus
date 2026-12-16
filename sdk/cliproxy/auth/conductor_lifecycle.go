package auth

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	internalconfig "github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
)

// SetRetryConfig updates additional credential retry rounds, the per-round credential limit, and the cooldown wait interval.
func (m *Manager) SetRetryConfig(retry int, maxRetryInterval time.Duration, maxRetryCredentials int) {
	if m == nil {
		return
	}
	if retry < 0 {
		retry = 0
	}
	if maxRetryCredentials < 0 {
		maxRetryCredentials = 0
	}
	if maxRetryInterval < 0 {
		maxRetryInterval = 0
	}
	m.requestRetry.Store(int32(retry))
	m.maxRetryCredentials.Store(int32(maxRetryCredentials))
	m.maxRetryInterval.Store(maxRetryInterval.Nanoseconds())
}

// RegisterExecutor registers a provider executor with the manager.
func (m *Manager) RegisterExecutor(executor ProviderExecutor) {
	if executor == nil {
		return
	}
	provider := strings.TrimSpace(executor.Identifier())
	if provider == "" {
		return
	}

	var replaced ProviderExecutor
	var toReschedule []string
	m.mu.Lock()
	replaced = m.executors[provider]
	m.executors[provider] = executor
	m.publishSharedLocked()
	for id, auth := range m.auths {
		if auth != nil && strings.EqualFold(executorKeyFromAuth(auth), provider) {
			toReschedule = append(toReschedule, id)
		}
	}
	m.mu.Unlock()

	if m.codexPools.Load() != nil {
		for _, a := range m.pooledAuthSnapshots() {
			if strings.EqualFold(executorKeyFromAuth(a), provider) {
				toReschedule = append(toReschedule, a.ID)
			}
		}
	}

	for _, id := range toReschedule {
		m.queueRefreshReschedule(id)
	}

	if replaced == nil || replaced == executor {
		return
	}
	if closer, ok := replaced.(ExecutionSessionCloser); ok && closer != nil {
		closer.CloseExecutionSession(CloseAllExecutionSessionsID)
	}
}

// UnregisterExecutor removes the executor associated with the provider key.
func (m *Manager) UnregisterExecutor(provider string) {
	provider = strings.ToLower(strings.TrimSpace(provider))
	if provider == "" {
		return
	}
	m.mu.Lock()
	delete(m.executors, provider)
	m.publishSharedLocked()
	m.mu.Unlock()
}

// Register inserts a new auth entry into the manager.
func (m *Manager) Register(ctx context.Context, auth *Auth) (*Auth, error) {
	if auth == nil {
		return nil, nil
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return nil, fmt.Errorf("register auth: %w", errWeight)
	}
	if auth.ID == "" {
		auth.ID = uuid.NewString()
	}
	now := time.Now()
	if auth.Generation == 0 {
		auth.Generation = 1
	}
	if auth.CreatedAt.IsZero() {
		auth.CreatedAt = now
	}
	auth.UpdatedAt = now
	cooldownStateChanged := normalizeModelStates(auth)
	if m.cooldownDisabledForAuth(auth) || auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	}
	auth.EnsureIndex()
	if m.codexPools.Load() != nil {
		tx, err := m.codexPools.Load().owners.begin(context.WithoutCancel(nonNilContext(ctx)), auth.ID)
		if err != nil {
			return nil, err
		}
		defer tx.abort()
		saved, err := m.registerPooledStorageTransition(context.WithoutCancel(nonNilContext(ctx)), auth, tx)
		if err != nil {
			return nil, err
		}
		if auth.Provider != "codex" || IsConfigAPIKeyAuth(auth) {
			if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
				m.rebuildAPIKeyModelAliasFromRuntimeConfig()
			}
		}
		if auth.Provider == "codex" && tx.previous.kind == codexOwnerLegacy && m.scheduler != nil {
			m.scheduler.RecordRemovalTombstone(auth.ID, saved.RegistrationEpoch)
		}
		if auth.Provider != "codex" && m.scheduler != nil {
			m.scheduler.upsertAuth(saved.Clone())
		}
		m.queueRefreshReschedule(auth.ID)
		_ = m.persist(ctx, auth)
		saved = auth.Clone()
		tx.release()
		m.hook.OnAuthRegistered(ctx, saved.Clone())
		return saved, nil
	}
	m.mu.Lock()
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing, exists := m.auths[auth.ID]; exists && existing != nil && existing.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = existing.RegistrationEpoch
	}
	if auth.RegistrationEpoch > m.authEpochs[auth.ID] {
		m.authEpochs[auth.ID] = auth.RegistrationEpoch
	}
	m.authEpochs[auth.ID]++
	auth.RegistrationEpoch = m.authEpochs[auth.ID]
	auth.Generation = 1
	authClone := auth.Clone()
	m.auths[auth.ID] = authClone
	m.mu.Unlock()
	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.upsertAuth(authClone.Clone())
	}
	m.queueRefreshReschedule(auth.ID)
	_ = m.persist(ctx, auth)
	m.hook.OnAuthRegistered(ctx, auth.Clone())
	if cooldownStateChanged {
		m.persistCooldownStates(context.Background())
	}
	return auth.Clone(), nil
}

type updateAuthMode int

const (
	updateModeReplace updateAuthMode = iota
	updateModeRefresh
	updateModePrepare
)

// UpdatePreparedAuth atomically merges request preparation results into the latest runtime auth
// under the manager lock, preserving concurrent modifications without modifying refresh lifecycle fields.
func (m *Manager) UpdatePreparedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModePrepare)
}

// UpdateRefreshedAuth atomically merges refresh results into the latest runtime auth
// under the manager lock, preserving concurrent modifications (proxy_url, notes, weights, etc.).
func (m *Manager) UpdateRefreshedAuth(ctx context.Context, base, updated *Auth) (*Auth, error) {
	return m.updateInternal(ctx, base, updated, updateModeRefresh)
}

// Update replaces an existing auth entry and notifies hooks.
func (m *Manager) Update(ctx context.Context, auth *Auth) (*Auth, error) {
	return m.updateInternal(ctx, nil, auth, updateModeReplace)
}

func (m *Manager) updateInternal(ctx context.Context, base, auth *Auth, mode updateAuthMode) (*Auth, error) {
	if auth == nil || auth.ID == "" {
		return nil, nil
	}
	if m.codexPools.Load() != nil {
		auth.Provider = strings.ToLower(strings.TrimSpace(auth.Provider))
	}
	NormalizeCredentialMetadata(auth.Metadata)
	if err := ValidateAuthWeight(auth); err != nil {
		return nil, fmt.Errorf("update auth: %w", err)
	}
	guard, err := m.lockAuth(context.WithoutCancel(nonNilContext(ctx)), auth.ID)
	if err != nil {
		if errors.Is(err, errCodexOwnerMissing) {
			return nil, nil
		}
		return nil, err
	}
	existing := guard.auths[auth.ID]
	if existing == nil {
		guard.unlock()
		return nil, nil
	}
	var tx *codexOwnerTransition
	var window *rateAccount
	pools := m.codexPools.Load()
	if pools != nil && (codexAuthOwnerKind(existing) != codexAuthOwnerKind(auth) || auth.RegistrationEpoch > existing.RegistrationEpoch) {
		guard.unlock()
		tx, err = pools.owners.begin(context.WithoutCancel(nonNilContext(ctx)), auth.ID)
		if err != nil {
			return nil, err
		}
		defer tx.abort()
		guard, err = m.lockAuthCategory(context.WithoutCancel(nonNilContext(ctx)), auth.ID, tx.previous.kind)
		if err != nil {
			return nil, err
		}
		// Waiting for the lifecycle gate may have allowed another update or removal.
		existing = guard.auths[auth.ID]
	}
	snapshot, changed, persisted, err := m.prepareAuthUpdateLocked(ctx, base, auth, mode, guard)
	if err != nil || snapshot == nil {
		guard.unlock()
		return snapshot, err
	}
	routingChanged := existing.Provider != snapshot.Provider || existing.Prefix != snapshot.Prefix || existing.ProxyURL != snapshot.ProxyURL || !reflect.DeepEqual(existing.Attributes, snapshot.Attributes)
	if tx != nil {
		window = m.takeRateWindowLocked(guard, auth.ID)
		delete(guard.auths, auth.ID)
		if guard.pool != nil {
			guard.pool.clearProjectionLocked(auth.ID)
		}
		snapshot.RegistrationEpoch = max(snapshot.RegistrationEpoch, tx.previous.authEpoch) + 1
		tx.authEpoch = snapshot.RegistrationEpoch
		snapshot.Generation = 1
		guard.unlock()
		guard, err = m.lockAuthCategory(context.WithoutCancel(nonNilContext(ctx)), auth.ID, codexAuthOwnerKind(snapshot))
		if err != nil {
			return nil, err
		}
	}
	if guard.pool != nil && tx != nil {
		guard.pool.clearProjectionLocked(snapshot.ID)
	}
	guard.auths[snapshot.ID] = snapshot.Clone()
	if window != nil {
		m.putRateWindowLocked(guard, snapshot.ID, window)
	}
	if pools != nil {
		m.adjustProviderPresence(existing, snapshot)
	}
	guard.epochs[snapshot.ID] = snapshot.RegistrationEpoch
	if guard.pool != nil {
		guard.pool.markDirtyLocked(snapshot.ID)
		if routingChanged || existing.Disabled != snapshot.Disabled || existing.Status == StatusDisabled || snapshot.Status == StatusDisabled {
			guard.pool.catalogDirty.Store(true)
		}
	}
	guard.unlock()
	if tx != nil && tx.previous.kind == codexOwnerLegacy && snapshot.Provider == "codex" && m.scheduler != nil {
		m.scheduler.RecordRemovalTombstone(snapshot.ID, snapshot.RegistrationEpoch)
	}
	if tx != nil {
		registry.GetGlobalRegistry().TrackClientAuthEpoch(snapshot.ID, snapshot.RegistrationEpoch)
		tx.publish(codexAuthOwnerKind(snapshot))
	}
	if (pools == nil || routingChanged) && !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil && (pools == nil || snapshot.Provider != "codex") {
		m.scheduler.upsertAuth(snapshot.Clone())
	}
	m.queueRefreshReschedule(snapshot.ID)
	if !persisted {
		_ = m.persist(ctx, snapshot)
	}
	if tx != nil {
		tx.release()
	}
	m.hook.OnAuthUpdated(ctx, snapshot.Clone())
	if changed {
		m.persistCooldownStates(context.Background())
	}
	return snapshot.Clone(), nil
}

func (m *Manager) prepareAuthUpdateLocked(ctx context.Context, base, auth *Auth, mode updateAuthMode, guard authStorageGuard) (*Auth, bool, bool, error) {
	existing, ok := guard.auths[auth.ID]
	if !ok || existing == nil {
		return nil, false, false, nil
	}
	if guard.epochs == nil {
		guard.epochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > guard.epochs[auth.ID] {
		guard.epochs[auth.ID] = existing.RegistrationEpoch
	}
	if (mode == updateModeRefresh || mode == updateModePrepare) && base != nil && existing.RegistrationEpoch != base.RegistrationEpoch {
		return nil, false, false, fmt.Errorf("update auth %s: stale registration epoch %d != %d", auth.ID, base.RegistrationEpoch, existing.RegistrationEpoch)
	}
	if mode == updateModeRefresh {
		merged := MergeRefreshedAuth(base, existing, auth)
		if merged != nil {
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	} else if mode == updateModePrepare {
		merged := MergePreparedAuth(base, existing, auth)
		if merged != nil {
			auth = merged
			NormalizeCredentialMetadata(auth.Metadata)
		}
	}
	if errSIWC := reconcileCodexSIWCUpdate(base, existing, auth, mode); errSIWC != nil {
		return nil, false, false, errSIWC
	}
	if auth.RegistrationEpoch != 0 && auth.RegistrationEpoch < guard.epochs[auth.ID] {
		return nil, false, false, fmt.Errorf("update auth %s: stale registration epoch %d < %d", auth.ID, auth.RegistrationEpoch, guard.epochs[auth.ID])
	}
	if auth.RegistrationEpoch >= guard.epochs[auth.ID] {
		guard.epochs[auth.ID] = auth.RegistrationEpoch
	} else if auth.RegistrationEpoch == 0 {
		auth.RegistrationEpoch = guard.epochs[auth.ID]
	}
	if !auth.indexAssigned && auth.Index == "" {
		auth.Index = existing.Index
		auth.indexAssigned = existing.indexAssigned
	}
	auth.Success = existing.Success
	auth.Failed = existing.Failed
	auth.recentRequests = existing.recentRequests
	invalidatedCredentialsChanged := false
	if CredentialsChanged(existing, auth) {
		// Fresh credential material resets the consecutive-401 counter and lifts
		// a codex credential-invalidated park so the new tokens get probed.
		auth.AuthFailures = 0
		auth.CredentialRevoked = false
		if codexCredentialInvalidated(existing) || existing.CredentialRevoked {
			invalidatedCredentialsChanged = true
			auth.Unavailable = false
			auth.NextRetryAfter = time.Time{}
			auth.LastError = nil
			auth.StatusMessage = ""
			auth.Status = StatusActive
			auth.Quota = QuotaState{}
			// Drop the per-model 401 states that parked the credential; other
			// model states (quota cooldowns etc.) are unrelated to the login and
			// are kept.
			source := auth.ModelStates
			if len(source) == 0 {
				source = existing.ModelStates
			}
			auth.ModelStates = codexModelStatesWithoutUnauthorized(source)
			clearUnauthorizedModelStates(auth, time.Now())
		}
	} else {
		auth.AuthFailures = existing.AuthFailures
		auth.CredentialRevoked = existing.CredentialRevoked
		if codexAuthFailureParkActive(existing, time.Now()) {
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			auth.LastError = cloneError(existing.LastError)
			auth.StatusMessage = existing.StatusMessage
			auth.Status = existing.Status
		}
	}
	if auth.Generation <= existing.Generation {
		auth.Generation = existing.Generation + 1
	} else {
		auth.Generation++
	}
	cooldownStateChanged := invalidatedCredentialsChanged
	if !invalidatedCredentialsChanged && !existing.Disabled && existing.Status != StatusDisabled && !auth.Disabled && auth.Status != StatusDisabled {
		if len(auth.ModelStates) == 0 && len(existing.ModelStates) > 0 {
			auth.ModelStates = existing.ModelStates
		}
		credChanged := CredentialsChanged(existing, auth)
		if credChanged {
			if hasUnauthorizedAuthFailure(existing) || (auth.LastError != nil && isUnauthorizedError(auth.LastError)) {
				auth.Unavailable = false
				auth.LastError = nil
				auth.StatusMessage = ""
				auth.Status = StatusActive
			}
			resumed := clearUnauthorizedModelStates(auth, time.Now())
			if len(resumed) > 0 {
				cooldownStateChanged = true
			}
		}
		if existing.Quota.Exceeded && existing.Quota.Reason == "credential_quota" && existing.Quota.NextRecoverAt.After(time.Now()) {
			auth.Unavailable = existing.Unavailable
			auth.NextRetryAfter = existing.NextRetryAfter
			auth.Quota = existing.Quota
			if auth.Status == StatusActive {
				auth.Status = existing.Status
			}
		}
	}
	now := time.Now()
	auth.UpdatedAt = now
	cooldownStateChanged = normalizeModelStates(auth) || cooldownStateChanged
	if m.cooldownDisabledForAuth(auth) || auth.Disabled || auth.Status == StatusDisabled {
		cooldownStateChanged = clearCooldownStateForAuth(auth, now) || cooldownStateChanged
	}
	auth.EnsureIndex()
	// A minted Meta key must reach the configured store before requests can use it.
	// Keep the epoch check, save and installation together so a concurrent reload
	// or removal cannot let an obsolete mint overwrite the credential on disk.
	persistMetaMint := (mode == updateModePrepare || mode == updateModeRefresh) && strings.EqualFold(strings.TrimSpace(auth.Provider), "meta")
	if persistMetaMint {
		if guard.pool != nil {
			return nil, false, false, fmt.Errorf("provider changes during credential preparation require Update")
		}
		if errPersist := m.persist(ctx, auth); errPersist != nil {
			return nil, false, false, fmt.Errorf("persist meta auth: %w", errPersist)
		}
	}
	return auth.Clone(), cooldownStateChanged, persistMetaMint, nil
}

// Remove deletes an auth from runtime state without persisting.
// Disk and token-store deletion must be handled by the caller.
func (m *Manager) Remove(ctx context.Context, id string) {
	if m == nil {
		return
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return
	}
	if m.codexPools.Load() != nil {
		tx, err := m.codexPools.Load().owners.begin(context.WithoutCancel(nonNilContext(ctx)), id)
		if err != nil {
			return
		}
		defer tx.abort()
		existing, epoch, err := m.removePooledStorage(context.WithoutCancel(nonNilContext(ctx)), id, tx)
		if err != nil || existing == nil {
			return
		}
		if existing.Provider != "codex" && m.scheduler != nil {
			m.scheduler.RecordRemovalTombstone(id, epoch)
		}
		if IsConfigAPIKeyAuth(existing) && !shouldDeferAPIKeyModelAliasRebuild(ctx) {
			m.rebuildAPIKeyModelAliasFromRuntimeConfig()
		}
		m.queueRefreshUnschedule(id)
		if strings.EqualFold(existing.Provider, "antigravity") {
			DeleteAntigravityAuthState(id)
		}
		if executor, ok := m.Executor(existing.Provider); ok {
			if closer, ok := executor.(ExecutionSessionCloser); ok {
				closer.CloseExecutionSession(CloseAllExecutionSessionsID)
			}
		}
		m.invalidateSessionAffinity(id)
		m.persistCooldownStates(context.Background())
		return
	}
	m.mu.Lock()
	existing := m.auths[id]
	if existing == nil {
		m.mu.Unlock()
		return
	}
	provider := strings.TrimSpace(existing.Provider)
	delete(m.auths, id)
	m.codexOverloads.Range(func(key, value any) bool {
		if key.(codexOverloadMetricKey).authID == id {
			m.codexOverloads.Delete(key)
		}
		return true
	})
	m.schedulerCandidateMu.Lock()
	delete(m.schedulerCandidates, id)
	m.schedulerCandidateMu.Unlock()
	if m.modelPoolOffsets != nil {
		delete(m.modelPoolOffsets, id)
	}
	for sessionID, sessionAuths := range m.homeRuntimeAuths {
		if sessionAuths == nil {
			continue
		}
		delete(sessionAuths, id)
		if len(sessionAuths) == 0 {
			delete(m.homeRuntimeAuths, sessionID)
		}
	}
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64)
	}
	if existing.RegistrationEpoch > m.authEpochs[id] {
		m.authEpochs[id] = existing.RegistrationEpoch
	}
	m.authEpochs[id]++
	tombstoneEpoch := m.authEpochs[id]
	m.mu.Unlock()
	if strings.EqualFold(provider, "antigravity") {
		DeleteAntigravityAuthState(id)
	}

	if !shouldDeferAPIKeyModelAliasRebuild(ctx) {
		m.rebuildAPIKeyModelAliasFromRuntimeConfig()
	}
	if m.scheduler != nil {
		m.scheduler.RecordRemovalTombstone(id, tombstoneEpoch)
	}
	m.queueRefreshUnschedule(id)
	m.invalidateSessionAffinity(id)

	if provider != "" {
		if exec, ok := m.Executor(provider); ok && exec != nil {
			if closer, okCloser := exec.(ExecutionSessionCloser); okCloser {
				closer.CloseExecutionSession(CloseAllExecutionSessionsID)
			}
		}
	}
	m.persistCooldownStates(context.Background())
}

func (m *Manager) invalidateSessionAffinity(authID string) {
	if m == nil || authID == "" {
		return
	}
	sel := m.Selector()
	if invalidator, ok := sel.(interface{ InvalidateAuth(string) }); ok && invalidator != nil {
		invalidator.InvalidateAuth(authID)
	}
}

// Load resets manager state from the backing store.
func (m *Manager) Load(ctx context.Context) error {
	if m.codexPools.Load() != nil {
		return m.loadPooledStorage(ctx)
	}
	m.mu.Lock()
	if m.store == nil {
		m.mu.Unlock()
		return nil
	}
	items, err := m.store.List(ctx)
	if err != nil {
		m.mu.Unlock()
		return err
	}
	previousAuths := m.auths
	m.auths = make(map[string]*Auth, len(items))
	if m.authEpochs == nil {
		m.authEpochs = make(map[string]uint64, len(items))
	}
	for _, auth := range items {
		if auth == nil || auth.ID == "" {
			continue
		}
		NormalizeCredentialMetadata(auth.Metadata)
		if errWeight := ValidateAuthWeight(auth); errWeight != nil {
			continue
		}
		auth.EnsureIndex()
		m.authEpochs[auth.ID] = max(m.authEpochs[auth.ID], auth.RegistrationEpoch) + 1
		auth.RegistrationEpoch = m.authEpochs[auth.ID]
		auth.Generation = 1
		m.auths[auth.ID] = auth.Clone()
	}

	type removalTombstone struct {
		id    string
		epoch uint64
	}
	var removedTombstones []removalTombstone
	for prevID := range previousAuths {
		if _, exists := m.auths[prevID]; !exists {
			m.authEpochs[prevID]++
			removedTombstones = append(removedTombstones, removalTombstone{
				id:    prevID,
				epoch: m.authEpochs[prevID],
			})
		}
	}

	cfg, _ := m.runtimeConfig.Load().(*internalconfig.Config)
	if cfg == nil {
		cfg = &internalconfig.Config{}
	}
	m.rebuildAPIKeyModelAliasLocked(cfg)
	m.mu.Unlock()

	if m.scheduler != nil {
		for _, rt := range removedTombstones {
			m.scheduler.RecordRemovalTombstone(rt.id, rt.epoch)
		}
	}
	m.syncScheduler()
	return nil
}

type authPersistLock struct {
	mu             sync.Mutex
	lastEpoch      uint64
	lastGeneration uint64
	// savedReplace is the latest account-changing refresh whose save went through.
	savedReplace uint64
}

func (m *Manager) persist(ctx context.Context, auth *Auth) error {
	var store Store
	if m.codexPools.Load() != nil {
		store = m.shared.Load().store
	} else {
		store = m.store
	}
	if store == nil || auth == nil {
		return nil
	}
	if errWeight := ValidateAuthWeight(auth); errWeight != nil {
		return fmt.Errorf("persist auth: %w", errWeight)
	}
	if IsConfigAPIKeyAuth(auth) {
		return nil
	}
	if auth.Attributes != nil {
		if v := strings.ToLower(strings.TrimSpace(auth.Attributes["runtime_only"])); v == "true" {
			return nil
		}
	}
	if IsPluginVirtualAuth(auth) {
		return nil
	}
	// Skip persistence when metadata is absent (e.g., runtime-only auths).
	if auth.Metadata == nil {
		return nil
	}

	lockVal, _ := m.persistLocks.LoadOrStore(auth.ID, &authPersistLock{})
	pLock, _ := lockVal.(*authPersistLock)
	if pLock != nil {
		pLock.mu.Lock()
		defer pLock.mu.Unlock()
		if auth.RegistrationEpoch < pLock.lastEpoch || (auth.RegistrationEpoch == pLock.lastEpoch && auth.Generation < pLock.lastGeneration) {
			return nil
		}
		pLock.lastEpoch = auth.RegistrationEpoch
		pLock.lastGeneration = auth.Generation
		if shouldSkipPersist(ctx) {
			return nil
		}
		if auth.siwc.replaceSeq <= pLock.savedReplace {
			_, err := store.Save(ctx, auth)
			return err
		}
		_, err := store.Save(withAccountReplaceIntent(ctx, auth.siwc.replacedAccount), auth)
		if err == nil {
			// Saved, or dropped because the file was replaced. Either way the permission is used up.
			pLock.savedReplace = auth.siwc.replaceSeq
		}
		return err
	}

	if shouldSkipPersist(ctx) {
		return nil
	}
	_, err := store.Save(ctx, auth)
	return err
}
