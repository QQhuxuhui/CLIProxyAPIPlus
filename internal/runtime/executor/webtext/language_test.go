package webtext

import (
	"context"
	"net/http"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func TestRequestLanguageTable(t *testing.T) {
	cases := []struct {
		name   string
		texts  []string
		accept string
		want   string
	}{
		{"chinese text", []string{"帮我修一下这个函数的边界问题"}, "", "zh-CN"},
		{"chinese text beats accept", []string{"帮我修一下这个函数的边界问题"}, "en-US,en;q=0.9", "zh-CN"},
		{"japanese kana", []string{"この関数のバグを直してください"}, "", "ja-JP"},
		{"korean hangul", []string{"이 함수의 버그를 고쳐 주세요"}, "", "ko-KR"},
		{"english text no header", []string{"Please fix the parser bug"}, "", "en-US"},
		{"latin text uses accept", []string{"Réponds en français."}, "fr-FR", "fr-FR"},
		{"latin text uses top q accept", []string{"Bitte repariere den Parser."}, "en;q=0.5, de-de;q=0.9, *;q=0.1", "de-DE"},
		{"explicit english in chinese", []string{"帮我解释这段代码，用英文回答"}, "zh-CN", "en-US"},
		{"explicit chinese in english", []string{"Explain this code and answer in Chinese please"}, "", "zh-CN"},
		{"explicit japanese", []string{"Explain the stack trace. Reply in Japanese."}, "", "ja-JP"},
		{"explicit korean", []string{"이 코드를 설명해 주세요. 한국어로"}, "", "ko-KR"},
		{"explicit only in last message", []string{"用英文回答", "帮我看看这个报错是什么意思"}, "", "zh-CN"},
		{"short text skipped", []string{"帮我修复路由的优先级问题", "ok"}, "", "zh-CN"},
		{"code ignored", []string{"修复这个：\n```go\nfunc main() { fmt.Println(\"hello world\") }\n```"}, "", "zh-CN"},
		{"mostly latin with few han", []string{"Fix the router: 中 priority order for static and dynamic segments"}, "ja", "ja"},
		{"no user text uses accept", nil, "ko-KR,ko;q=0.9", "ko-KR"},
		{"nothing", nil, "", "en-US"},
		{"invalid accept", nil, "*, ;q=1, x_y", "en-US"},
	}
	for _, tc := range cases {
		if got := RequestLanguage(tc.texts, tc.accept); got != tc.want {
			t.Errorf("%s: RequestLanguage = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// The language comes from the last real user text: a tool result after the
// user's instruction is not user text (R2-8), and client context blocks
// (Codex environment context) are skipped.
func TestRequestLanguagePrepare(t *testing.T) {
	cases := []struct {
		name    string
		source  sdktranslator.Format
		payload string
		accept  string
		want    string
	}{
		{"chat tool result tail", sdktranslator.FormatOpenAI, `{"model":"gpt-6-web","messages":[{"role":"user","content":"帮我修复这个 bug"},` +
			`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},` +
			`{"role":"tool","tool_call_id":"call_1","content":"Traceback (most recent call last): File main.py, line 3, in module"}],` + chatBashTool + `}`, "en-US", "zh-CN"},
		{"responses environment context", sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-web","input":[{"role":"user","content":"Fix the failing test in the parser module"},` +
			`{"role":"user","content":"<environment_context>\n  <cwd>/tmp/项目目录</cwd>\n</environment_context>"}]}`, "", "en-US"},
		{"french via accept", sdktranslator.FormatOpenAI, `{"model":"gpt-6-web","messages":[{"role":"user","content":"Réponds en français."}]}`, "fr-FR,fr;q=0.9", "fr-FR"},
		{"tool only history", sdktranslator.FormatOpenAIResponse, responsesToolHistory, "", "en-US"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			req, opts := h.request(tc.source, tc.payload, false)
			if tc.accept != "" {
				opts.Headers = http.Header{"Accept-Language": {tc.accept}}
			}
			p, err := h.exec.prepare(context.Background(), req, opts)
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			if p.web.Language != tc.want {
				t.Fatalf("language %q, want %q", p.web.Language, tc.want)
			}
			if retry := p.web.RetryRequest(); retry != nil && retry.Language != tc.want {
				t.Fatalf("retry language %q", retry.Language)
			}
		})
	}
}
