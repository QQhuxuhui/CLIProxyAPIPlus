package helps

import (
	"bytes"
	"encoding/json"
	neturl "net/url"
	"slices"
	"strings"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// codexOfficialIncludes lists the include values of the official OpenAI Responses API besides
// reasoning.encrypted_content, plus Codex's opt-in output.encrypted_content.
var codexOfficialIncludes = []string{
	"web_search_call.action.sources",
	"web_search_call.results",
	"file_search_call.results",
	"message.input_image.image_url",
	"computer_call_output.output.image_url",
	"code_interpreter_call.outputs",
	"message.output_text.logprobs",
	"output.encrypted_content",
}

// IsChatGPTCodexBackendBaseURL reports whether baseURL targets the ChatGPT Codex backend, whose
// include allowlist is narrower than that of the official API. Empty or invalid URLs count as it.
func IsChatGPTCodexBackendBaseURL(baseURL string) bool {
	parsed, errParse := neturl.Parse(strings.TrimSpace(baseURL))
	if errParse != nil || parsed.Host == "" {
		return true
	}
	path := strings.TrimRight(parsed.Path, "/") + "/"
	return strings.EqualFold(strings.TrimRight(parsed.Hostname(), "."), "chatgpt.com") && strings.HasPrefix(path, "/backend-api/codex/")
}

// RestoreCodexOfficialIncludes puts back the official include values the client asked for, which
// the Codex translator removes. Unknown values stay removed.
func RestoreCodexOfficialIncludes(body, source []byte, from sdktranslator.Format) []byte {
	if !strings.EqualFold(strings.TrimSpace(from.String()), sdktranslator.FormatOpenAIResponse.String()) || !bytes.Contains(source, []byte(`"include"`)) {
		return body
	}
	requested := gjson.GetBytes(source, "include")
	if !requested.IsArray() {
		return body
	}
	include := []string{"reasoning.encrypted_content"}
	requested.ForEach(func(_, value gjson.Result) bool {
		if value.Type == gjson.String && slices.Contains(codexOfficialIncludes, value.Str) && !slices.Contains(include, value.Str) {
			include = append(include, value.Str)
		}
		return true
	})
	if len(include) == 1 {
		return body
	}
	encoded, errEncode := json.Marshal(include)
	if errEncode != nil {
		return body
	}
	updated, errSet := sjson.SetRawBytes(body, "include", encoded)
	if errSet != nil {
		return body
	}
	return updated
}
