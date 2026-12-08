package helps

import (
	"math"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// RestoreCodexMaxOutputTokens writes the client's output budget into a
// translated codex request body as max_output_tokens. The shared Responses
// translator drops the field, so the codex executor restores it from the
// original client request:
//   - chat completions source: max_completion_tokens first, else max_tokens;
//   - responses source: max_output_tokens.
//
// Only positive integers are used. Other source formats and invalid values
// leave body unchanged.
func RestoreCodexMaxOutputTokens(body []byte, from sdktranslator.Format, original []byte) []byte {
	if len(body) == 0 || len(original) == 0 {
		return body
	}
	var fields []string
	switch from {
	case sdktranslator.FormatOpenAI:
		fields = []string{"max_completion_tokens", "max_tokens"}
	case sdktranslator.FormatOpenAIResponse:
		fields = []string{"max_output_tokens"}
	default:
		return body
	}
	for _, field := range fields {
		value := gjson.GetBytes(original, field)
		if !value.Exists() || value.Type == gjson.Null {
			continue
		}
		tokens, ok := positiveIntegerTokens(value)
		if !ok {
			// A present but invalid value does not fall back to a lower-priority field.
			return body
		}
		updated, errSet := sjson.SetBytes(body, "max_output_tokens", tokens)
		if errSet != nil {
			return body
		}
		return updated
	}
	return body
}

func positiveIntegerTokens(value gjson.Result) (int64, bool) {
	if value.Type != gjson.Number {
		return 0, false
	}
	f := value.Float()
	if f <= 0 || f != math.Trunc(f) || f > math.MaxInt64 {
		return 0, false
	}
	return int64(f), true
}
