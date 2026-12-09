package webtext

import (
	"context"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// responsesInputTokens returns usage.input_tokens of a Responses output
// (non-stream body or the response.completed event of a stream).
func responsesInputTokens(t *testing.T, out string, stream bool) int64 {
	t.Helper()
	if !stream {
		return gjson.Get(out, "usage.input_tokens").Int()
	}
	for _, p := range dataPayloads(out) {
		if p.Get("type").String() == "response.completed" {
			return p.Get("response.usage.input_tokens").Int()
		}
	}
	t.Fatalf("no response.completed:\n%s", out)
	return 0
}

// R2-7: the reported input tokens are the client's own content. The same
// request reports the same input_tokens whether it succeeds on the first
// attempt or after the reminder retry, and the injected heads do not count.
func TestPublicInputTokensStableAcrossReminder(t *testing.T) {
	giveUp := giveUpSample(t, "positive_codex_py_edge_duration_r2.txt")
	for _, stream := range []bool{false, true} {
		h := actionHarness(t)
		h.web.replies = []fakeReply{actionReply(validLsAction)}
		direct := responsesInputTokens(t, runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory), stream)

		h = actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-give", giveUp), actionReply(validLsAction)}
		retried := responsesInputTokens(t, runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory), stream)
		if h.web.calls() != 2 {
			t.Fatalf("stream=%v: posts %d", stream, h.web.calls())
		}

		req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesToolHistory, stream)
		p, err := h.exec.prepare(context.Background(), req, opts)
		if err != nil {
			t.Fatal(err)
		}
		public, _, _ := Measure(p.web.PublicTexts)
		sent, _, _ := Measure(p.web.Texts())
		head, _ := CountTokens(identityHead)
		if direct == 0 || direct != retried || direct != int64(public) || int64(sent) < direct+int64(head) {
			t.Fatalf("stream=%v: direct %d retried %d public %d sent %d head %d", stream, direct, retried, public, sent, head)
		}
	}
}

// CountTokens reports the client's own content: the identity head and the
// tool protocol texts are not counted.
func TestCountTokensExcludesInjectedHeads(t *testing.T) {
	for _, tc := range []struct {
		name    string
		source  sdktranslator.Format
		payload string
	}{
		{"plain", sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-web","instructions":"Be brief.","input":"hello there"}`},
		{"tool call", sdktranslator.FormatOpenAI, chatToolHistory},
		{"action", sdktranslator.FormatOpenAIResponse, responsesToolHistory},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := actionHarness(t)
			req, opts := h.request(tc.source, tc.payload, false)
			resp, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			p, err := h.exec.prepare(context.Background(), req, opts)
			if err != nil {
				t.Fatal(err)
			}
			public, _, _ := Measure(p.web.PublicTexts)
			head, _ := CountTokens(identityHead)
			var got int64
			for _, path := range []string{"usage.input_tokens", "response.usage.input_tokens", "usage.prompt_tokens", "input_tokens"} {
				if v := gjson.GetBytes(resp.Payload, path); v.Exists() {
					got = v.Int()
					break
				}
			}
			if got == 0 || got != int64(public) || got >= int64(head) {
				t.Fatalf("count %d public %d head %d: %s", got, public, head, resp.Payload)
			}
		})
	}
}
