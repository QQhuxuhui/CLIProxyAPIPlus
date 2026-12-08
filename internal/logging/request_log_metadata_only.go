package logging

import "github.com/gin-gonic/gin"

// requestLogMetadataOnlyHookContextKey holds the request-scoped hook installed by the
// request logging middleware that switches the request's log to metadata only.
const requestLogMetadataOnlyHookContextKey = "REQUEST_LOG_METADATA_ONLY_HOOK"

// SetRequestLogMetadataOnlyHook stores hook on the gin context. The hook must be
// idempotent; it drops every captured request/response body of the request log.
func SetRequestLogMetadataOnlyHook(c *gin.Context, hook func()) {
	if c == nil || hook == nil {
		return
	}
	c.Set(requestLogMetadataOnlyHookContextKey, hook)
}

// SwitchRequestLogToMetadataOnly switches the request log of c to metadata only
// (no request or response body, no spooled body parts). Handlers call it once a
// request is routed to a line whose bodies must never be persisted while request
// logging is disabled. It is a no-op when no hook is installed.
func SwitchRequestLogToMetadataOnly(c *gin.Context) {
	if c == nil {
		return
	}
	raw, exists := c.Get(requestLogMetadataOnlyHookContextKey)
	if !exists {
		return
	}
	if hook, ok := raw.(func()); ok && hook != nil {
		hook()
	}
}
