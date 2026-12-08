package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webtext"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
)

// UsageEstimatedHeader marks responses whose usage was estimated locally (web
// text line, o200k). Only CPA sets it, from the trusted executor result flag;
// an upstream-provided header of the same name is always dropped.
const UsageEstimatedHeader = "X-Cpa-Usage-Estimated"

// clientRequestBodyContextKey stores the pre-rewrite client body of a web-text
// request on the gin context.
const clientRequestBodyContextKey = "cpa_web_text_client_request_body"

// webTextErrorStatus is the configured web-text gateway status (web-text.error-status).
var webTextErrorStatus atomic.Int64

// SetWebTextErrorStatus publishes the configured web-text gateway error status.
// Values outside 400-599 fall back to the default.
func SetWebTextErrorStatus(status int) {
	if status < 400 || status > 599 {
		status = config.DefaultWebTextErrorStatus
	}
	webTextErrorStatus.Store(int64(status))
}

// WebTextErrorStatus returns the configured web-text gateway error status.
func WebTextErrorStatus() int {
	if status := int(webTextErrorStatus.Load()); status >= 400 && status <= 599 {
		return status
	}
	return config.DefaultWebTextErrorStatus
}

// IsWebTextModel reports whether model is an effective web-text alias (base
// name, thinking suffix stripped, case-insensitive, exact).
func IsWebTextModel(model string) bool {
	model = strings.TrimSpace(model)
	if model == "" {
		return false
	}
	return coreauth.IsCodexWebTextModel(model)
}

// CaptureClientRequestBody saves body as the original client request of a
// web-text request. Entry points call it right after reading the body and
// before any CPA rewrite. It is a no-op for other models.
func CaptureClientRequestBody(c *gin.Context, model string, body []byte) {
	if c == nil || len(body) == 0 || !IsWebTextModel(model) {
		return
	}
	logging.SwitchRequestLogToMetadataOnly(c)
	c.Set(clientRequestBodyContextKey, cloneBytes(body))
}

// markWebTextRequestLog switches the request log to metadata only once routing
// sends a request to the web line: the request-log middleware classified the
// request at entry, and a config reload may have published the alias since (G33).
// When the middleware already captured or spooled the body at entry, the body may
// have touched disk, so the request is rejected with web_text_config_changed
// instead of being executed on the web line.
//
// The returned context records the routing decision so the Codex executor can
// refuse a request routed as normal whose model became a web alias later.
func markWebTextRequestLog(ctx context.Context, model string) (context.Context, *interfaces.ErrorMessage) {
	if ctx == nil {
		return ctx, nil
	}
	if !IsWebTextModel(model) {
		return coreexecutor.WithWebTextRouting(ctx, false), nil
	}
	ctx = coreexecutor.WithWebTextRouting(ctx, true)
	ginCtx, ok := ctx.Value("gin").(*gin.Context)
	if !ok || ginCtx == nil {
		return ctx, nil
	}
	logging.SwitchRequestLogToMetadataOnly(ginCtx)
	if !logging.RequestLogBodyCaptureActiveAtEntry(ginCtx) {
		return ctx, nil
	}
	return ctx, webTextConfigChangedError()
}

// webTextConfigChangedError is the web_text_config_changed gateway error.
func webTextConfigChangedError() *interfaces.ErrorMessage {
	status := WebTextErrorStatus()
	return &interfaces.ErrorMessage{StatusCode: status, Error: &webtext.GatewayError{
		Status:  status,
		Code:    "web_text_config_changed",
		Message: "web text configuration changed while the request was in flight; retry the request",
	}}
}

// webTextClientRequestBody returns the client body snapshot for a web-text
// request: the copy captured by the entry point when present, otherwise
// fallback (the body handed to execution, which precedes request interceptors).
func webTextClientRequestBody(ctx context.Context, model string, fallback []byte) []byte {
	if !IsWebTextModel(model) {
		return nil
	}
	if ctx != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil {
			if raw, exists := ginCtx.Get(clientRequestBodyContextKey); exists {
				if body, okBody := raw.([]byte); okBody && len(body) > 0 {
					return cloneBytes(body)
				}
			}
		}
	}
	return cloneBytes(fallback)
}

// withUsageEstimatedHeader removes any X-CPA-Usage-Estimated header that did not
// come from CPA and sets it when the executor reported estimated usage.
func withUsageEstimatedHeader(headers http.Header, estimated bool) http.Header {
	if headers != nil {
		headers.Del(UsageEstimatedHeader)
	}
	if !estimated {
		return headers
	}
	if headers == nil {
		headers = make(http.Header)
	}
	headers.Set(UsageEstimatedHeader, "true")
	return headers
}

// webTextTransportError is the local-terminal gateway error returned when a
// web-text alias is requested over a downstream WebSocket.
type webTextTransportError struct {
	status int
}

func (e webTextTransportError) Error() string {
	payload := map[string]any{
		"error": map[string]any{
			"message": "web text models are not available over WebSocket",
			"type":    "invalid_request_error",
			"code":    "unsupported_transport",
		},
	}
	out, _ := json.Marshal(payload)
	return string(out)
}

func (e webTextTransportError) StatusCode() int       { return e.status }
func (e webTextTransportError) IsRequestScoped() bool { return true }
func (e webTextTransportError) IsLocalTerminal() bool { return true }

// WebTextUnsupportedTransportError builds the unsupported_transport error for a
// web-text alias requested over a downstream WebSocket, using the configured
// web-text error status.
func WebTextUnsupportedTransportError() *interfaces.ErrorMessage {
	status := WebTextErrorStatus()
	return &interfaces.ErrorMessage{StatusCode: status, Error: webTextTransportError{status: status}}
}

// IsTextEntryImageOnlyModel reports whether text entry points reject model as
// an image-only model. Web-text aliases must not use such names.
func IsTextEntryImageOnlyModel(model string) bool {
	return isOpenAIImageOnlyModel(model)
}
