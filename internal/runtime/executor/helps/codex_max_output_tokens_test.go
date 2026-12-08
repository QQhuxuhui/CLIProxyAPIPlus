package helps

import (
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func TestRestoreCodexMaxOutputTokens(t *testing.T) {
	const body = `{"model":"gpt-5.5","input":[]}`
	cases := []struct {
		name     string
		from     sdktranslator.Format
		original string
		want     int64 // 0 means the field must stay absent
	}{
		{"chat max_tokens", sdktranslator.FormatOpenAI, `{"max_tokens":256}`, 256},
		{"chat max_completion_tokens", sdktranslator.FormatOpenAI, `{"max_completion_tokens":512}`, 512},
		{"chat max_completion_tokens wins", sdktranslator.FormatOpenAI, `{"max_tokens":256,"max_completion_tokens":512}`, 512},
		{"chat integral float", sdktranslator.FormatOpenAI, `{"max_tokens":100.0}`, 100},
		{"chat zero", sdktranslator.FormatOpenAI, `{"max_tokens":0}`, 0},
		{"chat negative", sdktranslator.FormatOpenAI, `{"max_completion_tokens":-1}`, 0},
		{"chat fractional", sdktranslator.FormatOpenAI, `{"max_tokens":1.5}`, 0},
		{"chat string", sdktranslator.FormatOpenAI, `{"max_tokens":"100"}`, 0},
		{"chat null falls back", sdktranslator.FormatOpenAI, `{"max_completion_tokens":null,"max_tokens":64}`, 64},
		{"chat responses field ignored", sdktranslator.FormatOpenAI, `{"max_output_tokens":64}`, 0},
		{"responses passthrough", sdktranslator.FormatOpenAIResponse, `{"max_output_tokens":1024}`, 1024},
		{"responses zero", sdktranslator.FormatOpenAIResponse, `{"max_output_tokens":0}`, 0},
		{"responses chat field ignored", sdktranslator.FormatOpenAIResponse, `{"max_tokens":64}`, 0},
		{"claude unchanged", sdktranslator.FormatClaude, `{"max_tokens":64}`, 0},
		{"gemini unchanged", sdktranslator.FormatGemini, `{"generationConfig":{"maxOutputTokens":64}}`, 0},
		{"codex unchanged", sdktranslator.FormatCodex, `{"max_output_tokens":64}`, 0},
		{"empty original", sdktranslator.FormatOpenAI, ``, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out := RestoreCodexMaxOutputTokens([]byte(body), tc.from, []byte(tc.original))
			got := gjson.GetBytes(out, "max_output_tokens")
			if tc.want == 0 {
				if got.Exists() {
					t.Fatalf("max_output_tokens = %s, want absent", got.Raw)
				}
				if string(out) != body {
					t.Fatalf("body changed: %s", out)
				}
				return
			}
			if got.Type != gjson.Number || got.Int() != tc.want {
				t.Fatalf("max_output_tokens = %s, want %d", got.Raw, tc.want)
			}
			if gjson.GetBytes(out, "model").String() != "gpt-5.5" {
				t.Fatalf("other fields lost: %s", out)
			}
		})
	}
}
