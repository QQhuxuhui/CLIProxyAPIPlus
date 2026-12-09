// Package webtext implements the ChatGPT web text line: it converts a codex
// Responses request into web conversation messages, decodes the web v1 delta
// stream and rebuilds codex Responses SSE events from it.
package webtext

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
)

// Gateway error codes returned to clients.
const (
	CodeContextLengthExceeded = "context_length_exceeded"
	CodeEmptyResponse         = "empty_response"
	CodeUnsupportedHistory    = "unsupported_history"
	CodeUnsupportedTransport  = "unsupported_transport"
	CodeToolProtocolError     = "tool_protocol_error"
	CodeCandidateUnavailable  = "candidate_unavailable"
	CodeNoAvailableCandidate  = "no_available_candidate"
	CodeInvalidToolSchema     = "invalid_tool_schema"
	CodeInvalidToolChoice     = "invalid_tool_choice"
	CodeUnsupportedInput      = "unsupported_input"
	CodeUnsupportedOperation  = "unsupported_operation"
	CodeUpstreamStreamFailed  = "upstream_stream_failed"
	// CodeSendBudgetExhausted: the logical request already sent the maximum
	// number of ACTION conversations (D14).
	CodeSendBudgetExhausted = "send_budget_exhausted"
	// CodeUnsupportedReasoning: the client asked for a reasoning level
	// outside the alias's registered range (for example max).
	CodeUnsupportedReasoning = "unsupported_reasoning"
)

// unsupportedReasoningStatus is the fixed public status of an unsupported
// reasoning level (U2): downstream gateways fail over on 529 whatever web
// text error status is configured.
const unsupportedReasoningStatus = webtextclient.DefaultStatus

// Compile-time checks: every internal error that can reach a client knows
// its public class.
var (
	_ webtextclient.Classifier = (*GatewayError)(nil)
	_ webtextclient.Classifier = (*UpstreamFailure)(nil)
	_ webtextclient.Classifier = (*HourlyCapError)(nil)
	_ webtextclient.Classifier = (*AccountBusyError)(nil)
	_ webtextclient.Classifier = (*actionUnresolvedError)(nil)

	_ webtextclient.StatusClassifier = (*GatewayError)(nil)
)

// WebTextClientCode maps the gateway code to the public error class.
func (e *GatewayError) WebTextClientCode() string {
	if e == nil {
		return webtextclient.CodeModelUnavailable
	}
	switch e.Code {
	case CodeContextLengthExceeded:
		return webtextclient.CodeContextLength
	case CodeUnsupportedInput:
		return webtextclient.CodeUnsupportedInput
	case CodeUnsupportedHistory, CodeUnsupportedTransport, CodeUnsupportedOperation:
		return webtextclient.CodeUnsupportedRequest
	case CodeInvalidToolSchema, CodeInvalidToolChoice, CodeUnsupportedReasoning:
		return webtextclient.CodeInvalidRequest
	default:
		// empty_response, tool_protocol_error, candidate_unavailable,
		// no_available_candidate, upstream_stream_failed,
		// send_budget_exhausted and anything unknown.
		return webtextclient.CodeModelUnavailable
	}
}

// WebTextClientStatus reports the fixed public status of an unsupported
// reasoning level (0 = use the configured status).
func (e *GatewayError) WebTextClientStatus() int {
	if e != nil && e.Code == CodeUnsupportedReasoning {
		return unsupportedReasoningStatus
	}
	return 0
}

// WebTextClientCode classifies upstream stream failures as unavailable.
func (e *UpstreamFailure) WebTextClientCode() string { return webtextclient.CodeModelUnavailable }

// WebTextClientCode classifies the hourly message cap as rate limited.
func (e *HourlyCapError) WebTextClientCode() string { return webtextclient.CodeRateLimited }

// WebTextClientCode classifies a busy account as rate limited.
func (e *AccountBusyError) WebTextClientCode() string { return webtextclient.CodeRateLimited }

// GatewayError is a request-scoped, locally terminal error of the web text
// line. The conductor must not record it as an account result, must not match
// request-scoped-errors rules against it and must hand it to the client as is.
type GatewayError struct {
	Status  int
	Code    string
	Message string
	// BuiltinOnly marks an empty_response caused by a reply that only invoked
	// built-in upstream tools (counted separately as builtin_only).
	BuiltinOnly bool
}

// StatusCode returns the HTTP status for the client.
func (e *GatewayError) StatusCode() int {
	if e == nil || e.Status <= 0 {
		return config.DefaultWebTextErrorStatus
	}
	return e.Status
}

// IsRequestScoped reports that the error belongs to this request only.
func (e *GatewayError) IsRequestScoped() bool { return true }

// IsLocalTerminal reports that the error must not be retried on another
// account nor recorded against the selected account.
func (e *GatewayError) IsLocalTerminal() bool { return true }

// Error renders an OpenAI-style error body.
func (e *GatewayError) Error() string {
	if e == nil {
		return `{"error":{"message":"web text request failed","type":"invalid_request_error","code":"unknown"}}`
	}
	payload := map[string]any{
		"error": map[string]any{
			"message": sanitizeErrorMessage(e.Message),
			"type":    "invalid_request_error",
			"code":    e.Code,
		},
	}
	out, errMarshal := json.Marshal(payload)
	if errMarshal != nil {
		return fmt.Sprintf(`{"error":{"message":"web text request failed","type":"invalid_request_error","code":%q}}`, e.Code)
	}
	return string(out)
}

// bannedMessageFragments must never appear in gateway error messages, because
// downstream gateways treat them as account overload signals.
var bannedMessageFragments = []string{"server_is_overloaded", "overloaded", "slow_down"}

// bannedMessageRe matches the banned fragments case-insensitively on the
// original string, so match offsets stay valid for any Unicode input.
var bannedMessageRe = func() *regexp.Regexp {
	quoted := make([]string, len(bannedMessageFragments))
	for i, fragment := range bannedMessageFragments {
		quoted[i] = regexp.QuoteMeta(fragment)
	}
	return regexp.MustCompile(`(?i)(?:` + strings.Join(quoted, "|") + `)`)
}()

func sanitizeErrorMessage(msg string) string {
	msg = strings.TrimSpace(msg)
	if msg == "" {
		return "web text request failed"
	}
	return bannedMessageRe.ReplaceAllLiteralString(msg, "unavailable")
}

func gatewayStatus(status int) int {
	if status < 400 || status > 599 {
		return config.DefaultWebTextErrorStatus
	}
	return status
}

// NewContextLengthExceeded reports a request that exceeds the candidate limits
// or that upstream rejected as too long.
func NewContextLengthExceeded(status int, detail string) *GatewayError {
	msg := "the request exceeds the context window of this web model"
	if detail != "" {
		msg += ": " + detail
	}
	return &GatewayError{Status: gatewayStatus(status), Code: CodeContextLengthExceeded, Message: msg}
}

// NewEmptyResponse reports an upstream reply without visible text or valid
// tool calls. builtinOnly marks replies that only used built-in tools.
func NewEmptyResponse(status int, builtinOnly bool) *GatewayError {
	msg := "the web model returned an empty response"
	if builtinOnly {
		msg = "the web model only invoked built-in tools and returned no usable output"
	}
	return &GatewayError{Status: gatewayStatus(status), Code: CodeEmptyResponse, Message: msg, BuiltinOnly: builtinOnly}
}

// NewUnsupportedHistory reports history the web line cannot reproduce.
func NewUnsupportedHistory(status int, detail string) *GatewayError {
	msg := "the conversation history is not supported by web text models"
	if detail != "" {
		msg += ": " + detail
	}
	return &GatewayError{Status: gatewayStatus(status), Code: CodeUnsupportedHistory, Message: msg}
}

// NewUnsupportedTransport reports a downstream WebSocket request for a web alias.
func NewUnsupportedTransport(status int) *GatewayError {
	return &GatewayError{Status: gatewayStatus(status), Code: CodeUnsupportedTransport, Message: "web text models are not available over WebSocket"}
}

// NewToolProtocolError reports a reply that does not satisfy the forced tool
// choice, or an ACTION reply still without a valid action after the
// fallback. It uses the configured gateway status.
func NewToolProtocolError(status int, detail string) *GatewayError {
	msg := "the web model did not return a valid tool call"
	if detail != "" {
		msg += ": " + detail
	}
	return &GatewayError{Status: gatewayStatus(status), Code: CodeToolProtocolError, Message: msg}
}

// NewSendBudgetExhausted reports that the logical request may not send
// another conversation (D14). It is locally terminal, so the conductor does
// not try another account.
func NewSendBudgetExhausted(status int) *GatewayError {
	return &GatewayError{Status: gatewayStatus(status), Code: CodeSendBudgetExhausted, Message: "the request reached its upstream send budget"}
}

// reasoningLevelNameRe matches a level name that may be echoed in the error
// message; anything else is client text that never reaches logs.
var reasoningLevelNameRe = regexp.MustCompile(`^[a-z0-9_-]{1,16}$`)

// NewUnsupportedReasoning reports a reasoning level outside the alias's
// registered range. It is request scoped and locally terminal, and its public
// status is always 529 (U2). The message names the level only when it is a
// short plain level name, so client-supplied text is never logged.
func NewUnsupportedReasoning(level string) *GatewayError {
	msg := "the requested reasoning level is not supported by this model"
	if reasoningLevelNameRe.MatchString(level) {
		msg = fmt.Sprintf("reasoning level %q is not supported by this model", level)
	}
	return &GatewayError{Status: unsupportedReasoningStatus, Code: CodeUnsupportedReasoning, Message: msg}
}

// NewCandidateUnavailable reports an upstream model-not-found for one candidate.
func NewCandidateUnavailable(model string) *GatewayError {
	return &GatewayError{Status: http.StatusBadGateway, Code: CodeCandidateUnavailable, Message: fmt.Sprintf("web model %q is not available", model)}
}

// NewNoAvailableCandidate reports that every candidate of an alias is disabled.
func NewNoAvailableCandidate(alias string) *GatewayError {
	return &GatewayError{Status: http.StatusServiceUnavailable, Code: CodeNoAvailableCandidate, Message: fmt.Sprintf("no available web model for alias %s", alias)}
}

// NewInvalidToolSchema reports a strict tool whose JSON Schema cannot be compiled.
func NewInvalidToolSchema(name string, err error) *GatewayError {
	msg := fmt.Sprintf("invalid JSON schema for strict tool %q", name)
	if err != nil {
		msg += ": " + err.Error()
	}
	return &GatewayError{Status: http.StatusBadRequest, Code: CodeInvalidToolSchema, Message: msg}
}

// NewInvalidToolChoice reports a tool_choice that cannot be honored: an
// undeclared tool, or a forced call without an emulatable tool.
func NewInvalidToolChoice(detail string) *GatewayError {
	return &GatewayError{Status: http.StatusBadRequest, Code: CodeInvalidToolChoice, Message: "invalid tool_choice: " + detail}
}

// NewUnsupportedInput reports image, file or audio input.
func NewUnsupportedInput(detail string) *GatewayError {
	msg := "image, file and audio inputs are not supported by web text models"
	if detail != "" {
		msg += ": " + detail
	}
	return &GatewayError{Status: http.StatusBadRequest, Code: CodeUnsupportedInput, Message: msg}
}

// NewCompactUnsupported reports a /responses/compact request for a web alias.
func NewCompactUnsupported() *GatewayError {
	return &GatewayError{Status: http.StatusBadRequest, Code: CodeUnsupportedOperation, Message: "compact is not supported on web-text models"}
}

// UpstreamFailure is a retryable upstream stream failure (abnormal EOF,
// generic in-stream error). It is neither request scoped nor locally terminal,
// so the conductor may try another account before the stream is committed.
type UpstreamFailure struct {
	Status  int
	Code    string
	Message string
}

// StatusCode returns the HTTP status (502 by default).
func (e *UpstreamFailure) StatusCode() int {
	if e == nil || e.Status <= 0 {
		return http.StatusBadGateway
	}
	return e.Status
}

// Error renders an OpenAI-style error body.
func (e *UpstreamFailure) Error() string {
	code := CodeUpstreamStreamFailed
	msg := "web upstream stream failed"
	if e != nil {
		if e.Code != "" {
			code = e.Code
		}
		if e.Message != "" {
			msg = e.Message
		}
	}
	out, _ := json.Marshal(map[string]any{"error": map[string]any{"message": sanitizeErrorMessage(msg), "type": "server_error", "code": code}})
	return string(out)
}
