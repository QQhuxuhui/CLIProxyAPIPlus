package executor

import (
	"context"
	"fmt"
	"net/http"
	"runtime"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	codexauth "github.com/router-for-me/CLIProxyAPI/v7/internal/auth/codex"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/helps"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/thinking"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	codexChatGPTBaseURL     = "https://chatgpt.com/backend-api/codex"
	defaultCodexSIWCBaseURL = codexauth.SIWCResource
)

var (
	_ cliproxyauth.CodexSIWCRefresher = (*CodexExecutor)(nil)
	_ cliproxyauth.CodexSIWCRefresher = (*CodexAutoExecutor)(nil)
)

// RefreshCodexSIWC renews the SIWC grant of auth over the credential's own outbound route.
func (e *CodexExecutor) RefreshCodexSIWC(ctx context.Context, auth *cliproxyauth.Auth, refreshToken, clientID, deviceID string) (*codexauth.CodexSIWCTokenData, error) {
	service := codexauth.NewCodexAuthWithProxyURL(e.cfg, helps.ResolveProxyURL(e.cfg, auth))
	return service.RefreshSIWCTokens(ctx, refreshToken, clientID, deviceID)
}

// RefreshCodexSIWC forwards to the HTTP executor, like Refresh.
func (e *CodexAutoExecutor) RefreshCodexSIWC(ctx context.Context, auth *cliproxyauth.Auth, refreshToken, clientID, deviceID string) (*codexauth.CodexSIWCTokenData, error) {
	if e == nil || e.httpExec == nil {
		return nil, fmt.Errorf("codex auto executor: http executor is nil")
	}
	return e.httpExec.RefreshCodexSIWC(ctx, auth, refreshToken, clientID, deviceID)
}

func codexUsesSIWC(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) bool {
	return cliproxyauth.UseCodexSIWCForRequest(ctx, auth, opts, thinking.ParseSuffix(req.Model).ModelName)
}

// codexCredsForRequest returns the token and base URL of the partition this request uses. Calls
// that are not /responses requests keep using codexCreds, the outer OAuth token.
func codexCredsForRequest(ctx context.Context, auth *cliproxyauth.Auth, req cliproxyexecutor.Request, opts cliproxyexecutor.Options) (token, baseURL string, useSIWC bool, err error) {
	if !codexUsesSIWC(ctx, auth, req, opts) {
		token, baseURL = codexCreds(auth)
		if baseURL == "" {
			baseURL = codexChatGPTBaseURL
		}
		return token, baseURL, false, nil
	}
	if !cliproxyauth.CodexSIWCUsable(auth, time.Now()) {
		return "", "", true, &cliproxyauth.CodexSIWCPartitionError{Status: http.StatusServiceUnavailable, Err: fmt.Errorf("SIWC access token is missing, expired or rejected")}
	}
	if auth.Attributes != nil {
		baseURL = strings.TrimSpace(auth.Attributes["base_url"])
	}
	if baseURL == "" {
		// Loading a credential file leaves its base_url in Metadata only.
		value, _ := auth.Metadata["base_url"].(string)
		baseURL = strings.TrimSpace(value)
	}
	if baseURL == "" {
		baseURL = defaultCodexSIWCBaseURL
	}
	return cliproxyauth.CodexSIWCToken(auth), baseURL, true, nil
}

type codexSIWCRequestContextKey struct{}

// withCodexSIWCRequest marks the context of a request sent with the SIWC partition.
func withCodexSIWCRequest(ctx context.Context, useSIWC bool) context.Context {
	if !useSIWC {
		return ctx
	}
	return context.WithValue(ctx, codexSIWCRequestContextKey{}, true)
}

func isCodexSIWCRequest(ctx context.Context) bool {
	marked, _ := ctx.Value(codexSIWCRequestContextKey{}).(bool)
	return marked
}

// codexSIWCError attributes an upstream 401 of a SIWC request to the SIWC partition.
func codexSIWCError(err error) error {
	if err == nil {
		return nil
	}
	if statusErr, ok := err.(cliproxyexecutor.StatusError); ok && statusErr.StatusCode() == http.StatusUnauthorized {
		if _, marked := err.(*cliproxyauth.CodexSIWCPartitionError); !marked {
			return &cliproxyauth.CodexSIWCPartitionError{Status: http.StatusUnauthorized, Err: err}
		}
	}
	return err
}

// codexSIWCStream applies codexSIWCError to the errors delivered inside a stream.
func codexSIWCStream(ctx context.Context, result *cliproxyexecutor.StreamResult) *cliproxyexecutor.StreamResult {
	if result == nil || result.Chunks == nil {
		return result
	}
	in := result.Chunks
	out := make(chan cliproxyexecutor.StreamChunk)
	go func() {
		defer close(out)
		for chunk := range in {
			chunk.Err = codexSIWCError(chunk.Err)
			select {
			case out <- chunk:
			case <-ctx.Done():
				// The producer watches the same context; let it finish.
				for range in {
				}
				return
			}
		}
	}()
	wrapped := *result
	wrapped.Chunks = out
	return &wrapped
}

// newCodexRequestClient returns the client for a /responses request. The egress pool serves only
// the ChatGPT backend, so SIWC requests bypass it.
func newCodexRequestClient(ctx context.Context, cfg *config.Config, auth *cliproxyauth.Auth, reporter *helps.UsageReporter, useSIWC bool) *http.Client {
	if useSIWC {
		return helps.NewCodexSIWCHTTPClient(ctx, cfg, auth)
	}
	return helps.NewCodexEgressHTTPClient(ctx, cfg, auth, reporter)
}

type codexSIWCTransport int

const (
	codexSIWCHTTP codexSIWCTransport = iota
	codexSIWCCompact
	codexSIWCWebsocket
)

// applyCodexSIWCBody adapts a translated request to the official Responses API as SIWC accepts it.
func applyCodexSIWCBody(body []byte, transport codexSIWCTransport, req cliproxyexecutor.Request) []byte {
	drop := []string{"prompt_cache_retention", "prompt_cache_options", "max_completion_tokens", "temperature"}
	switch transport {
	case codexSIWCHTTP:
		body = helps.SetBoolIfDifferent(body, "store", false)
		body = helps.SetBoolIfDifferent(body, "stream", true)
	case codexSIWCCompact:
		drop = append(drop, "stream", "store")
	case codexSIWCWebsocket:
		body = helps.SetBoolIfDifferent(body, "store", false)
		drop = append(drop, "stream", "background")
	}
	// A model suffix already set the top-level effort and wins over earlier updates.
	body = thinking.CollapseConfigurationUpdates(body, thinking.ParseSuffix(req.Model).HasSuffix)
	if instructions := gjson.GetBytes(body, "instructions"); instructions.Exists() && strings.TrimSpace(instructions.String()) == "" {
		drop = append(drop, "instructions")
	}
	for _, path := range drop {
		if gjson.GetBytes(body, path).Exists() {
			if updated, errDelete := sjson.DeleteBytes(body, path); errDelete == nil {
				body = updated
			}
		}
	}
	return body
}

func codexSIWCUserAgent(cfg *config.Config) string {
	name := config.DefaultSignInWithChatGPTIdentifier
	if cfg != nil {
		name = cfg.Codex.EffectiveSignInWithChatGPTIdentifier()
	}
	return fmt.Sprintf("%s (%s; %s)", name, runtime.GOOS, runtime.GOARCH)
}

func codexClientHeaders(ctx context.Context, opts cliproxyexecutor.Options) http.Header {
	if opts.Headers != nil {
		return opts.Headers
	}
	if ctx != nil {
		if ginCtx, ok := ctx.Value("gin").(*gin.Context); ok && ginCtx != nil && ginCtx.Request != nil {
			return ginCtx.Request.Header
		}
	}
	return nil
}

// applyCodexSIWCHeaders sets the headers of a SIWC HTTP request. No Codex client identity is sent.
func applyCodexSIWCHeaders(r *http.Request, auth *cliproxyauth.Auth, token string, stream bool, cfg *config.Config, opts cliproxyexecutor.Options) {
	applyCodexSIWCSession(r.Header)
	r.Header.Set("Content-Type", "application/json")
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("User-Agent", codexSIWCUserAgent(cfg))
	r.Header.Set("Connection", "Keep-Alive")
	if stream {
		r.Header.Set("Accept", "text/event-stream")
	} else {
		r.Header.Set("Accept", "application/json")
	}
	util.ApplyCustomHeadersFromAttrs(r, auth.Attributes, codexClientHeaders(r.Context(), opts))
}

// applyCodexSIWCWebsocketHeaders sets the handshake headers of a SIWC websocket. The websocket
// library owns Connection, Upgrade and the like and refuses duplicates.
func applyCodexSIWCWebsocketHeaders(ctx context.Context, headers http.Header, auth *cliproxyauth.Auth, token string, cfg *config.Config, opts cliproxyexecutor.Options) http.Header {
	if headers == nil {
		headers = http.Header{}
	}
	clientHeaders := codexClientHeaders(ctx, opts)
	deleteHeaderCaseInsensitive(headers, "conversation_id")
	ensureCodexWebsocketSessionHeader(headers, clientHeaders, "")
	applyCodexSIWCSession(headers)
	headers.Set("Authorization", "Bearer "+token)
	headers.Set("User-Agent", codexSIWCUserAgent(cfg))
	beta := strings.TrimSpace(clientHeaders.Get("OpenAI-Beta"))
	if !strings.Contains(beta, "responses_websockets=") {
		beta = codexResponsesWebsocketBetaHeaderValue
	}
	headers.Set("OpenAI-Beta", beta)
	util.ApplyCustomHeadersFromAttrs((&http.Request{Header: headers}).WithContext(ctx), auth.Attributes, clientHeaders)
	return headers
}

// applyCodexSIWCSession sends the session ID under the names used by the official API.
func applyCodexSIWCSession(headers http.Header) {
	sessionID := codexSessionHeaderValue(headers)
	if sessionID == "" {
		return
	}
	for _, key := range []string{"Session-Id", "session_id"} {
		deleteHeaderCaseInsensitive(headers, key)
	}
	setHeaderCasePreserved(headers, "session_id", sessionID)
	headers.Set("X-Client-Request-Id", sessionID)
}
