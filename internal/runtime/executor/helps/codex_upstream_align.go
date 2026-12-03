package helps

import (
	"net/http"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/util"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
	"golang.org/x/net/http/httpguts"
)

// Codex upstream request shape aligned with the official sub2api 0.2.26 gateway and the real
// Codex CLI: parallel_tool_calls follows the client, and ChatGPT (OAuth) requests carry the
// x-codex-beta-features and x-codex-routing-hint headers the Codex client always sends.

const (
	codexBetaFeaturesHeader         = "X-Codex-Beta-Features"
	codexRoutingHintHeader          = "X-Codex-Routing-Hint"
	codexRemoteCompactionV2         = "remote_compaction_v2"
	codexParallelToolCallsField     = "parallel_tool_calls"
	codexSourceFormatOpenAI         = "openai"
	codexSourceFormatOpenAIResponse = "openai-response"
)

// RestoreCodexClientParallelToolCalls puts the client's own parallel_tool_calls back into a
// request the Codex translator produced, for OpenAI Responses and Chat Completions sources.
// A JSON boolean is kept as sent, a missing field (and, for Chat Completions, an explicit
// null) leaves the field out, and any other value keeps the translator output. Other source
// formats are returned unchanged.
func RestoreCodexClientParallelToolCalls(from string, clientPayload, translated []byte) []byte {
	if from != codexSourceFormatOpenAIResponse && from != codexSourceFormatOpenAI {
		return translated
	}
	if len(translated) == 0 || !gjson.ValidBytes(clientPayload) {
		return translated
	}
	client := gjson.GetBytes(clientPayload, codexParallelToolCallsField)
	switch {
	case client.Type == gjson.True:
		return SetBoolIfDifferent(translated, codexParallelToolCallsField, true)
	case client.Type == gjson.False:
		return SetBoolIfDifferent(translated, codexParallelToolCallsField, false)
	case !client.Exists(), from == codexSourceFormatOpenAI && client.Type == gjson.Null:
		if !gjson.GetBytes(translated, codexParallelToolCallsField).Exists() {
			return translated
		}
		out, errDelete := sjson.DeleteBytes(translated, codexParallelToolCallsField)
		if errDelete != nil {
			return translated
		}
		return out
	default:
		return translated
	}
}

// NormalizeCodexParallelToolCalls applies the upstream rule for parallel_tool_calls: Responses
// Lite requests always send false, ChatGPT (OAuth) requests keep the client value even without
// tools, and API key requests drop the field when no tools are present, since third-party
// OpenAI-compatible upstreams reject it there.
func NormalizeCodexParallelToolCalls(body []byte, headers http.Header, apiKey bool) []byte {
	if util.IsCodexResponsesLiteRequest(body, headers) {
		return SetBoolIfDifferent(body, codexParallelToolCallsField, false)
	}
	if !apiKey {
		return body
	}
	if !gjson.GetBytes(body, codexParallelToolCallsField).Exists() || CodexRequestBodyHasTools(body) {
		return body
	}
	out, errDelete := sjson.DeleteBytes(body, codexParallelToolCallsField)
	if errDelete != nil {
		return body
	}
	return out
}

// CodexRequestBodyHasTools reports whether the request declares tools, either as a non-empty
// top-level tools array or as an input item of type additional_tools with a non-empty tools
// array.
func CodexRequestBodyHasTools(body []byte) bool {
	if jsonArrayHasElements(gjson.GetBytes(body, "tools")) {
		return true
	}
	input := gjson.GetBytes(body, "input")
	if !input.IsArray() {
		return false
	}
	found := false
	input.ForEach(func(_, item gjson.Result) bool {
		found = strings.TrimSpace(item.Get("type").String()) == "additional_tools" && jsonArrayHasElements(item.Get("tools"))
		return !found
	})
	return found
}

func jsonArrayHasElements(value gjson.Result) bool {
	if !value.IsArray() {
		return false
	}
	nonEmpty := false
	value.ForEach(func(_, _ gjson.Result) bool {
		nonEmpty = true
		return false
	})
	return nonEmpty
}

// ApplyCodexUpstreamAlignHeaders finalizes x-codex-beta-features and x-codex-routing-hint for
// one upstream request (an HTTP request or a websocket handshake). body is the payload actually
// sent upstream.
//
//   - x-codex-beta-features: a ChatGPT (OAuth) request keeps a non-empty value already present
//     and otherwise gets remote_compaction_v2; any request whose input carries a
//     compaction_trigger item gets remote_compaction_v2 appended when missing.
//   - x-codex-routing-hint: every spelling already present is removed; a ChatGPT (OAuth)
//     request then gets model=<body.model>, plus ;tier=<tier> for priority, flex and ultrafast.
func ApplyCodexUpstreamAlignHeaders(headers http.Header, apiKey bool, body []byte) {
	if headers == nil {
		return
	}
	if !apiKey && strings.TrimSpace(headerValueFold(headers, codexBetaFeaturesHeader)) == "" {
		setHeaderFold(headers, codexBetaFeaturesHeader, codexRemoteCompactionV2)
	}
	if HasResponsesCompactionTrigger(body) {
		ensureCodexBetaFeature(headers, codexRemoteCompactionV2)
	}

	deleteHeaderFold(headers, codexRoutingHintHeader)
	if apiKey {
		return
	}
	if hint := codexRoutingHint(body); hint != "" {
		headers.Set(codexRoutingHintHeader, hint)
	}
}

func codexRoutingHint(body []byte) string {
	fields := gjson.GetManyBytes(body, "model", "service_tier")
	model := strings.TrimSpace(fields[0].String())
	if model == "" || strings.ContainsAny(model, ";=") {
		return ""
	}
	hint := "model=" + model
	tier := strings.ToLower(strings.TrimSpace(fields[1].String()))
	if tier == "fast" {
		tier = "priority"
	}
	switch tier {
	case "priority", "flex", "ultrafast":
		hint += ";tier=" + tier
	}
	if !httpguts.ValidHeaderFieldValue(hint) {
		return ""
	}
	return hint
}

// ensureCodexBetaFeature appends feature to the comma separated beta feature list unless it is
// already listed, collapsing every spelling of the header into one canonical entry.
func ensureCodexBetaFeature(headers http.Header, feature string) {
	tokens := make([]string, 0, 4)
	for key, values := range headers {
		if !strings.EqualFold(strings.TrimSpace(key), codexBetaFeaturesHeader) {
			continue
		}
		for _, value := range values {
			for _, token := range strings.Split(value, ",") {
				token = strings.TrimSpace(token)
				if token == "" {
					continue
				}
				if token == feature {
					return
				}
				tokens = append(tokens, token)
			}
		}
	}
	tokens = append(tokens, feature)
	setHeaderFold(headers, codexBetaFeaturesHeader, strings.Join(tokens, ","))
}

// headerValueFold returns the first non-empty value of name under any key spelling. Websocket
// handshake headers are built with raw lowercase keys, so http.Header.Get alone is not enough.
func headerValueFold(headers http.Header, name string) string {
	if value := strings.TrimSpace(headers.Get(name)); value != "" {
		return value
	}
	for key, values := range headers {
		if !strings.EqualFold(strings.TrimSpace(key), name) {
			continue
		}
		for _, value := range values {
			if strings.TrimSpace(value) != "" {
				return value
			}
		}
	}
	return ""
}

// setHeaderFold replaces every spelling of name with a single canonical entry.
func setHeaderFold(headers http.Header, name, value string) {
	deleteHeaderFold(headers, name)
	headers.Set(name, value)
}

func deleteHeaderFold(headers http.Header, name string) {
	for key := range headers {
		if strings.EqualFold(strings.TrimSpace(key), name) {
			delete(headers, key)
		}
	}
}
