package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/interfaces"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	coreexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/pluginapi"
)

// UsageEstimatedHeader is the header that used to mark responses whose usage
// was estimated locally (web text line, o200k). It is never sent: the web
// text line must look like Codex (R3-7), and an upstream-provided header of
// the same name is always dropped. The executor result keeps its
// UsageEstimated flag for SDK consumers.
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
	ginCtx.Set(webTextRouteGinKey, true)
	logging.SwitchRequestLogToMetadataOnly(ginCtx)
	if !logging.RequestLogBodyCaptureActiveAtEntry(ginCtx) {
		return ctx, nil
	}
	return ctx, webTextConfigChangedError()
}

// beginWebTextLogicalRequest creates the logical request state of a request
// the handler routed to the web text line, once the route is decided and
// before the first selection (spec D7). The state carries the send budget,
// the ACTION fallback mark, the tool-protocol pin and the live metrics through
// the handler's first-byte retries and the Manager's account switching.
// owned reports whether this call created it; the handler then settles it.
func beginWebTextLogicalRequest(ctx context.Context, model string) (_ context.Context, owned bool) {
	if ctx == nil || !routedAsWebText(ctx) {
		return ctx, false
	}
	return coreauth.WithWebTextLogicalRequest(ctx, model)
}

// settleWebTextLogicalRequest settles the logical request of ctx with the
// final outcome of the handler.
func settleWebTextLogicalRequest(ctx context.Context, outcome pluginapi.RequestCompletionOutcome, err error) {
	switch outcome {
	case pluginapi.RequestCompletionSucceeded:
		err = nil
	case pluginapi.RequestCompletionCanceled:
		err = context.Canceled
	default:
		if err == nil {
			err = errors.New("web text request failed")
		}
	}
	coreexecutor.SettleWebTextLogicalRequest(ctx, err)
}

// settleWebTextHandlerError settles an owned logical request that ends with a
// handler error before the lifecycle tracker exists (validation failures).
func settleWebTextHandlerError(ctx context.Context, owned bool, msg *interfaces.ErrorMessage) {
	if !owned {
		return
	}
	var err error
	if msg != nil {
		err = msg.Error
	}
	settleWebTextLogicalRequest(ctx, pluginapi.RequestCompletionFailed, err)
}

// webTextConfigChangedError is the public error of the web_text_config_changed
// race: the request is rejected as model_unavailable with the configured status.
func webTextConfigChangedError() *interfaces.ErrorMessage {
	return webTextPublicCodeError(webtextclient.CodeModelUnavailable)
}

// webTextRouteGinKey marks a gin context whose request was routed to the web
// text line, so terminal stream errors written later are mapped as well.
const webTextRouteGinKey = "cpa_web_text_route"

// webTextClientCode is a local error that only carries a public class.
type webTextClientCode string

func (c webTextClientCode) Error() string             { return string(c) }
func (c webTextClientCode) WebTextClientCode() string { return string(c) }

// webTextPublicCodeError builds the public web-text error of code with the
// configured web-text error status.
func webTextPublicCodeError(code string) *interfaces.ErrorMessage {
	return webTextErrorMessage(webtextclient.Map(webTextClientCode(code), WebTextErrorStatus(), nil))
}

func webTextErrorMessage(mapped *webtextclient.Error) *interfaces.ErrorMessage {
	return &interfaces.ErrorMessage{StatusCode: mapped.StatusCode(), Error: mapped, Addon: mapped.Headers()}
}

// WebTextPublicErrorMessage converts msg to the public, source-neutral error of
// the web text line (spec §4.8). Direct plugin responses, cancellations and
// already mapped errors are returned unchanged, so the call is idempotent.
func WebTextPublicErrorMessage(msg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if msg == nil || msg.DirectResponse {
		return msg
	}
	cause := msg.Error
	if cause == nil {
		cause = webTextClientCode(webtextclient.CodeModelUnavailable)
	}
	if !coreauth.WebTextPublicMappable(cause) {
		return msg
	}
	var mapped *webtextclient.Error
	if errors.As(cause, &mapped) && mapped != nil && msg.StatusCode == mapped.StatusCode() {
		return msg
	}
	return webTextErrorMessage(coreauth.PublicWebTextError(cause, WebTextErrorStatus()))
}

// routedAsWebText reports whether the handler routed the request of ctx to the
// web text line.
func routedAsWebText(ctx context.Context) bool {
	routed, decided := coreexecutor.WebTextRouting(ctx)
	return decided && routed
}

// webTextSelfClassified reports whether the error of msg identifies itself as a
// web text error, so it is mapped even when the request was routed as normal
// (a reload published the alias after routing, e.g. web_text_config_changed).
func webTextSelfClassified(msg *interfaces.ErrorMessage) bool {
	return msg != nil && coreauth.IsWebTextError(msg.Error)
}

// webTextPublicErrorForContext maps msg when ctx was routed to the web text
// line or the error is itself a web text error.
func webTextPublicErrorForContext(ctx context.Context, msg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if !routedAsWebText(ctx) && !webTextSelfClassified(msg) {
		return msg
	}
	return WebTextPublicErrorMessage(msg)
}

// webTextPublicErrorForGin maps msg when the request of c was routed to the web
// text line or the error is itself a web text error. Stream forwarders use it
// for terminal errors written in-stream.
func webTextPublicErrorForGin(c *gin.Context, msg *interfaces.ErrorMessage) *interfaces.ErrorMessage {
	if (c == nil || !c.GetBool(webTextRouteGinKey)) && !webTextSelfClassified(msg) {
		return msg
	}
	return WebTextPublicErrorMessage(msg)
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

// withUsageEstimatedHeader removes any X-CPA-Usage-Estimated header. Only the
// web text executor reports estimated usage, and its HTTP responses (stream,
// non-stream and count_tokens) carry no marker (R3-7); the flag stays on the
// executor result.
func withUsageEstimatedHeader(headers http.Header, _ bool) http.Header {
	if headers != nil {
		headers.Del(UsageEstimatedHeader)
	}
	return headers
}

// WebTextUnsupportedTransportError builds the public unsupported_request error
// for a web-text alias requested over a downstream WebSocket, using the
// configured web-text error status.
func WebTextUnsupportedTransportError() *interfaces.ErrorMessage {
	return webTextPublicCodeError(webtextclient.CodeUnsupportedRequest)
}

// IsTextEntryImageOnlyModel reports whether text entry points reject model as
// an image-only model. Web-text aliases must not use such names.
func IsTextEntryImageOnlyModel(model string) bool {
	return isOpenAIImageOnlyModel(model)
}
