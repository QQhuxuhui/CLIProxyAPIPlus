package auth

import "context"

type skipPersistContextKey struct{}
type deferAPIKeyModelAliasRebuildContextKey struct{}
type authCreationIntentContextKey struct{}

// WithAuthCreationIntent returns a derived context that allows a token store to
// create a missing disabled credential. It is intended only for the immediate
// persistence performed by login and credential migration flows.
func WithAuthCreationIntent(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, authCreationIntentContextKey{}, true)
}

// HasAuthCreationIntent reports whether the current save is part of a login or
// credential migration flow that may intentionally create a disabled record.
func HasAuthCreationIntent(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(authCreationIntentContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

// WithSkipPersist returns a derived context that disables persistence for Manager Update/Register calls.
// It is intended for code paths that are reacting to file watcher events, where the file on disk is
// already the source of truth and persisting again would create a write-back loop.
func WithSkipPersist(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, skipPersistContextKey{}, true)
}

func shouldSkipPersist(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(skipPersistContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

// WithDeferredAPIKeyModelAliasRebuild returns a derived context that defers API-key model alias table rebuilds.
// Callers that use this for a batch of Register/Update/Remove operations must call RefreshAPIKeyModelAlias once.
func WithDeferredAPIKeyModelAliasRebuild(ctx context.Context) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, deferAPIKeyModelAliasRebuildContextKey{}, true)
}

func shouldDeferAPIKeyModelAliasRebuild(ctx context.Context) bool {
	if ctx == nil {
		return false
	}
	v := ctx.Value(deferAPIKeyModelAliasRebuildContextKey{})
	enabled, ok := v.(bool)
	return ok && enabled
}

type accountReplaceContextKey struct{}

// withAccountReplaceIntent marks the save of a refresh that changed the account of a credential. The
// file may be replaced only while it still holds from, the account the refresh started with.
func withAccountReplaceIntent(ctx context.Context, from string) context.Context {
	return context.WithValue(nonNilContext(ctx), accountReplaceContextKey{}, from)
}

// AccountReplaceIntent returns the account a save expects in the file it replaces with another
// account, and whether the save has that intent at all.
func AccountReplaceIntent(ctx context.Context) (string, bool) {
	if ctx == nil {
		return "", false
	}
	from, ok := ctx.Value(accountReplaceContextKey{}).(string)
	return from, ok
}
