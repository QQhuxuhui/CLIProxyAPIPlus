package webimage

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// maxUpstreamErrorBodyBytes caps how much of a non-2xx prepare/conversation body
// is read to extract the business error code.
const maxUpstreamErrorBodyBytes = 1 << 20

// ConversationRequest describes one ChatGPT web text turn sent through the
// shared browser session of the web image executor.
type ConversationRequest struct {
	Model            string
	Messages         []map[string]any // full web message objects (id, author, content, create_time, metadata)
	Extra            map[string]any   // merged into both prepare and conversation bodies (e.g. thinking_effort)
	PromptForPrepare string
}

// UpstreamError wraps a non-2xx prepare/conversation response with the
// upstream business code while keeping the classified StatusError reachable.
type UpstreamError struct {
	Stage         string // "prepare" | "conversation"
	Status        int
	Code          string // detail.code / error.code / code from body
	ModelNotFound bool   // explicit model-not-found code/message only
	Err           error  // the StatusError from classifyHTTPError (Unwrap)
}

func (e *UpstreamError) Error() string {
	if e == nil {
		return "web conversation request failed"
	}
	msg := fmt.Sprintf("web conversation %s returned status %d", e.Stage, e.Status)
	if e.Code != "" {
		msg += " (" + e.Code + ")"
	}
	if e.Err != nil {
		msg += ": " + e.Err.Error()
	}
	return msg
}

func (e *UpstreamError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// StatusCode returns the classified status of the wrapped StatusError so the
// conductor keeps the existing web image semantics (for example a Cloudflare
// 403 surfaces as 503). The raw upstream status is available in Status.
func (e *UpstreamError) StatusCode() int {
	if e == nil {
		return http.StatusBadGateway
	}
	var statusErr *StatusError
	if errors.As(e.Err, &statusErr) {
		return statusErr.StatusCode()
	}
	if e.Status > 0 {
		return e.Status
	}
	return http.StatusBadGateway
}

// RetryAfter passes through the backoff hint of the wrapped StatusError.
func (e *UpstreamError) RetryAfter() *time.Duration {
	if e == nil {
		return nil
	}
	var statusErr *StatusError
	if errors.As(e.Err, &statusErr) {
		return statusErr.RetryAfter()
	}
	return nil
}

// OpenConversation runs bootstrap, Sentinel requirements and the conversation
// prepare call, then opens POST /backend-api/f/conversation. On success it
// returns the 200 SSE response; the caller must read and close its body.
func (e *Executor) OpenConversation(ctx context.Context, creds Credentials, req ConversationRequest) (*http.Response, error) {
	if e == nil || e.cfg == nil {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindProtocol, Stage: "config", Msg: "web conversation is not configured"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	model := strings.TrimSpace(req.Model)
	if model == "" || len(req.Messages) == 0 {
		return nil, &StatusError{Status: http.StatusBadRequest, Kind: ErrorKindProtocol, Stage: "request", Msg: "web conversation request has no model or messages"}
	}
	if strings.TrimSpace(creds.AccessToken) == "" {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindAuth, Stage: "auth", Msg: "web conversation credential has no access token"}
	}
	session, errSession := e.sessions.Get(creds)
	if errSession != nil {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindChallenge, Stage: "session", Msg: "web conversation browser session setup failed"}
	}

	// The budget only bounds credential acquisition (bootstrap, Sentinel and
	// prepare); the conversation stream itself is not time limited.
	deadline := time.Now().Add(e.duration(e.cfg.WebImageTotalDeadline, config.DefaultWebImageTotalDeadline))
	state := generationState{prompt: req.PromptForPrepare, turnTraceID: newTurnTraceID(), parentMessageID: uuid.NewString()}
	if errBootstrap := e.bootstrap(ctx, session, creds, &state, deadline); errBootstrap != nil {
		return nil, errBootstrap
	}
	if errRequirements := e.prepareRequirements(ctx, session, creds, &state, deadline); errRequirements != nil {
		return nil, errRequirements
	}
	if errPrepare := e.prepareTextConversation(ctx, session, creds, &state, model, req, deadline); errPrepare != nil {
		return nil, errPrepare
	}
	if errContext := ctx.Err(); errContext != nil {
		return nil, errContext
	}

	body, errBody := json.Marshal(buildTextConversationBody(state.parentMessageID, model, req))
	if errBody != nil {
		return nil, &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindProtocol, Stage: "conversation", Msg: "web conversation body failed"}
	}
	request, errRequest := newAPIRequest(ctx, session, creds, http.MethodPost, e.baseURL, "/backend-api/f/conversation", body)
	if errRequest != nil {
		return nil, &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindProtocol, Stage: "conversation", Msg: "web conversation request failed"}
	}
	request.Header.Set("Accept", "text/event-stream")
	request.Header.Set("X-OAI-Turn-Trace-ID", state.turnTraceID)
	request.Header.Set("OAI-Echo-Logs", "false")
	request.Header.Set("OAI-Telemetry", "{}")
	if state.conduitToken != "" {
		request.Header.Set("X-Conduit-Token", state.conduitToken)
	}
	for name, values := range sentinelHeaders(&state) {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response, errDo := session.Client.Do(request)
	if errDo != nil {
		if errContext := preserveContextError(errDo); errContext != nil {
			return nil, errContext
		}
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindChallenge, Stage: "conversation", Msg: "web conversation transport failed", RequestSent: true}
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		errUpstream := newUpstreamError("conversation", response)
		_ = response.Body.Close()
		return nil, errUpstream
	}
	return response, nil
}

// FetchModels returns the raw body of GET /backend-api/models for creds.
func (e *Executor) FetchModels(ctx context.Context, creds Credentials) ([]byte, error) {
	if e == nil || e.cfg == nil {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindProtocol, Stage: "config", Msg: "web conversation is not configured"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if strings.TrimSpace(creds.AccessToken) == "" {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindAuth, Stage: "auth", Msg: "web conversation credential has no access token"}
	}
	session, errSession := e.sessions.Get(creds)
	if errSession != nil {
		return nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindChallenge, Stage: "session", Msg: "web conversation browser session setup failed"}
	}
	deadline := time.Now().Add(e.duration(e.cfg.WebImageTotalDeadline, config.DefaultWebImageTotalDeadline))
	state := generationState{turnTraceID: newTurnTraceID()}
	if errBootstrap := e.bootstrap(ctx, session, creds, &state, deadline); errBootstrap != nil {
		return nil, errBootstrap
	}
	if errBudget := e.checkBudget(ctx, deadline, "models"); errBudget != nil {
		return nil, errBudget
	}
	_, data, errDo := e.doRaw(ctx, session, creds, http.MethodGet, "/backend-api/models?history_and_training_disabled=false", nil, nil, "models", false)
	if errDo != nil {
		return nil, errDo
	}
	return data, nil
}

func (e *Executor) prepareTextConversation(ctx context.Context, session *Session, creds Credentials, state *generationState, model string, req ConversationRequest, deadline time.Time) error {
	if errBudget := e.checkBudget(ctx, deadline, "conversation prepare"); errBudget != nil {
		return errBudget
	}
	headers := sentinelHeaders(state)
	headers.Set("X-OAI-Turn-Trace-ID", state.turnTraceID)
	body, errBody := json.Marshal(buildTextPrepareBody(state.parentMessageID, model, req))
	if errBody != nil {
		return &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindProtocol, Stage: "conversation prepare", Msg: "web conversation prepare body failed"}
	}
	header, data, errDo := e.doRaw(ctx, session, creds, http.MethodPost, "/backend-api/f/conversation/prepare", body, headers, "prepare", true)
	if errDo != nil {
		return errDo
	}
	if token := strings.TrimSpace(header.Get("X-Conduit-Token")); token != "" {
		state.conduitToken = token
	} else if len(bytes.TrimSpace(data)) > 0 {
		var decoded any
		if errDecode := json.Unmarshal(data, &decoded); errDecode == nil {
			state.conduitToken = findString(decoded, "conduit_token", "conduitToken")
		}
	}
	state.clientPrepareState = "success"
	return nil
}

// doRaw performs one request and returns the raw 2xx body. Non-2xx responses
// become an UpstreamError when wrapUpstream is set, otherwise the plain
// classified StatusError (doJSON semantics).
func (e *Executor) doRaw(ctx context.Context, session *Session, creds Credentials, method, path string, body []byte, extraHeaders http.Header, stage string, wrapUpstream bool) (http.Header, []byte, error) {
	request, errRequest := newAPIRequest(ctx, session, creds, method, e.baseURL, path, body)
	if errRequest != nil {
		return nil, nil, &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindProtocol, Stage: stage, Msg: "web conversation request construction failed"}
	}
	for name, values := range extraHeaders {
		for _, value := range values {
			request.Header.Add(name, value)
		}
	}
	response, errDo := session.Client.Do(request)
	if errDo != nil {
		if errContext := preserveContextError(errDo); errContext != nil {
			return nil, nil, errContext
		}
		return nil, nil, &StatusError{Status: http.StatusServiceUnavailable, Kind: ErrorKindChallenge, Stage: stage, Msg: "web conversation upstream transport failed", RequestSent: true}
	}
	defer func() {
		_ = response.Body.Close()
	}()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		if wrapUpstream {
			return nil, nil, newUpstreamError(stage, response)
		}
		return nil, nil, classifyHTTPError(stage, response)
	}
	data, errRead := io.ReadAll(io.LimitReader(response.Body, maxProtocolResponseBytes+1))
	if errRead != nil {
		if errContext := preserveContextError(errRead); errContext != nil {
			return nil, nil, errContext
		}
		return nil, nil, &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindProtocol, Stage: stage, Msg: "web conversation upstream response read failed", RequestSent: true}
	}
	if len(data) > maxProtocolResponseBytes {
		return nil, nil, &StatusError{Status: http.StatusBadGateway, Kind: ErrorKindOversize, Stage: stage, Msg: "web conversation upstream response exceeded limit", RequestSent: true}
	}
	return response.Header.Clone(), data, nil
}

// newUpstreamError reads the error body once, extracts the business code and
// hands the same bytes to classifyHTTPError so its semantics stay unchanged.
// The original body is left in place for the caller to close.
func newUpstreamError(stage string, response *http.Response) *UpstreamError {
	data, _ := io.ReadAll(io.LimitReader(response.Body, maxUpstreamErrorBodyBytes))
	buffered := *response
	buffered.Body = io.NopCloser(bytes.NewReader(data))
	code, modelNotFound := upstreamBusinessCode(data)
	return &UpstreamError{
		Stage:         stage,
		Status:        response.StatusCode,
		Code:          code,
		ModelNotFound: modelNotFound,
		Err:           classifyHTTPError(stage, &buffered),
	}
}

// upstreamBusinessCode extracts detail.code, error.code or code from a JSON
// error body and reports whether the body explicitly says the model is unknown.
func upstreamBusinessCode(data []byte) (string, bool) {
	code := ""
	var decoded map[string]any
	if errDecode := json.Unmarshal(data, &decoded); errDecode == nil {
		for _, key := range []string{"detail", "error"} {
			if nested, ok := decoded[key].(map[string]any); ok {
				if value, okValue := nested["code"].(string); okValue && strings.TrimSpace(value) != "" {
					code = strings.TrimSpace(value)
					break
				}
			}
		}
		if code == "" {
			if value, ok := decoded["code"].(string); ok {
				code = strings.TrimSpace(value)
			}
		}
	}
	lowerCode := strings.ToLower(code)
	lowerBody := strings.ToLower(string(data))
	modelNotFound := lowerCode == "model_not_found" ||
		strings.Contains(lowerBody, "model_not_found") ||
		strings.Contains(lowerBody, "model not found")
	return code, modelNotFound
}

func buildTextPrepareBody(parentMessageID, model string, req ConversationRequest) map[string]any {
	body := map[string]any{
		"action":                "next",
		"fork_from_shared_post": false,
		"parent_message_id":     parentMessageID,
		"model":                 model,
		"client_prepare_state":  "success",
		"timezone_offset_min":   -480,
		"timezone":              "Asia/Shanghai",
		"conversation_mode":     map[string]any{"kind": "primary_assistant"},
		"system_hints":          []any{},
		"partial_query": map[string]any{
			"id":      uuid.NewString(),
			"author":  map[string]any{"role": "user"},
			"content": map[string]any{"content_type": "text", "parts": []any{req.PromptForPrepare}},
		},
		"supports_buffering":  true,
		"supported_encodings": []any{"v1"},
		// API clients cannot render ChatGPT's model-written UI markup (DIL:
		// <box>, <CodeBlock>, widgets); turning it off makes code come back
		// in Markdown fences.
		"supports_dil_v2": false,
		"client_contextual_info": map[string]any{
			"app_name": "chatgpt.com",
		},
	}
	for key, value := range req.Extra {
		body[key] = value
	}
	return body
}

func buildTextConversationBody(parentMessageID, model string, req ConversationRequest) map[string]any {
	messages := make([]any, 0, len(req.Messages))
	for _, message := range req.Messages {
		messages = append(messages, message)
	}
	body := map[string]any{
		"action":                               "next",
		"parent_message_id":                    parentMessageID,
		"model":                                model,
		"client_prepare_state":                 "sent",
		"timezone":                             "Asia/Shanghai",
		"timezone_offset_min":                  -480,
		"conversation_mode":                    map[string]any{"kind": "primary_assistant"},
		"force_parallel_switch":                "auto",
		"enable_message_followups":             true,
		"paragen_cot_summary_display_override": "allow",
		"supported_encodings":                  []any{"v1"},
		"supports_buffering":                   true,
		"system_hints":                         []any{},
		"local_function_names":                 []any{},
		"history_and_training_disabled":        true,
		"supports_dil_v2":                      false,
		"client_contextual_info": map[string]any{
			"app_name":          "chatgpt.com",
			"is_dark_mode":      false,
			"time_since_loaded": 1200,
			"page_height":       1072,
			"page_width":        1724,
			"pixel_ratio":       1.2,
			"screen_height":     1440,
			"screen_width":      2560,
		},
		"messages": messages,
	}
	for key, value := range req.Extra {
		body[key] = value
	}
	return body
}
