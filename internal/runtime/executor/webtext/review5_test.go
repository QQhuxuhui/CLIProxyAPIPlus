package webtext

import (
	"context"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const weatherResponsesReq = `{"model":"gpt-6-web","input":"weather?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}},{"type":"function","name":"get","parameters":{"type":"object","properties":{}}}]}`

// bytePerChunkBody renders text as one SSE event per byte.
func bytePerChunkBody(text string) string {
	split := []string{assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:1])}
	for i := 1; i < len(text); i++ {
		split = append(split, contLine(text[i:i+1]))
	}
	return sseBody(split...)
}

// runTextModes runs text as the upstream answer (whole and one byte per
// chunk), non-stream and stream, and returns per mode the visible text and
// the number of function calls.
func runTextModes(t *testing.T, text string, check func(mode string, gotText string, calls []gjson.Result)) {
	t.Helper()
	runTextBodies(t, map[string]string{
		"one chunk":      sseBody(assistantMsg("m1", text, "gpt-6-t-mini")),
		"byte per chunk": bytePerChunkBody(text),
	}, check)
}

// runTextBodies runs each SSE body as the upstream answer, non-stream and stream.
func runTextBodies(t *testing.T, bodies map[string]string, check func(mode string, gotText string, calls []gjson.Result)) {
	t.Helper()
	for mode, body := range bodies {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
		resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, weatherResponsesReq)
		if err != nil {
			t.Fatalf("%s non-stream: %v", mode, err)
		}
		var gotText strings.Builder
		var calls []gjson.Result
		for _, item := range gjson.GetBytes(resp.Payload, "output").Array() {
			switch item.Get("type").String() {
			case "message":
				for _, c := range item.Get("content").Array() {
					gotText.WriteString(c.Get("text").String())
				}
			case "function_call":
				calls = append(calls, item)
			}
		}
		check(mode+" non-stream", gotText.String(), calls)

		streamText, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, weatherResponsesReq)
		if err != nil {
			t.Fatalf("%s stream: %v", mode, err)
		}
		gotText.Reset()
		calls = nil
		for _, p := range dataPayloads(streamText) {
			switch p.Get("type").String() {
			case "response.output_text.delta":
				gotText.WriteString(p.Get("delta").String())
			case "response.output_item.done":
				if p.Get("item.type").String() == "function_call" {
					calls = append(calls, p.Get("item"))
				}
			}
		}
		check(mode+" stream", gotText.String(), calls)
	}
}

func TestBlockquoteFenceKeepsToolCallAsText(t *testing.T) {
	cases := []string{
		"> ~~~xml\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> ~~~",
		"Quoted:\n\n> ```xml\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> ```\n\ndone",
		">~~~\n><tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n>~~~\n",
		"> > ~~~\n> > <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> > ~~~\n",
		">   ~~~\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> ~~~\n",
	}
	for _, text := range cases {
		runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

func TestCallAfterBlockquoteFenceRecognized(t *testing.T) {
	quoted := "> ~~~xml\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> ~~~\n"
	text := quoted + "<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
	runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 1 || calls[0].Get("name").String() != "get_weather" {
			t.Fatalf("%s: calls %v text %q", mode, calls, got)
		}
		if strings.TrimSpace(got) != strings.TrimSpace(quoted) {
			t.Fatalf("%s: text %q", mode, got)
		}
	})
}

func TestBlockquoteBlankLineEndsInlineSpan(t *testing.T) {
	// The quoted paragraph break (a line with only ">") ends the unmatched
	// inline span, so the later call is real.
	text := "> Example: `\n>\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
	runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 1 {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

func TestGeminiAttachmentOnlyAtPartLevel(t *testing.T) {
	reject := []string{
		`{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"x"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"file_data":{"mime_type":"image/png","file_uri":"gs://x"}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"f","response":{},"parts":[{"inlineData":{"mimeType":"image/png","data":"x"}}]}}]}]}`,
	}
	for _, body := range reject {
		err := ValidateOriginal(formatGemini, []byte(body), 529)
		if code, status := gwCode(t, err); code != CodeUnsupportedInput || status != 400 {
			t.Fatalf("%s: %s %d", body, code, status)
		}
	}
	allow := []string{
		`{"contents":[{"role":"model","parts":[{"functionCall":{"name":"upload","args":{"fileData":{"name":"a.txt"},"inlineData":"x"}}}]}]}`,
		`{"contents":[{"role":"user","parts":[{"functionResponse":{"name":"upload","response":{"file_data":{"id":1},"inline_data":"y"}}}]}]}`,
	}
	for _, body := range allow {
		if err := ValidateOriginal(formatGemini, []byte(body), 529); err != nil {
			t.Fatalf("%s: %v", body, err)
		}
	}
}

func TestGeminiBusinessFileDataFieldsContinue(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	body := `{"contents":[{"role":"user","parts":[{"text":"upload it"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"upload","args":{"fileData":{"name":"a.txt"}}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"upload","response":{"inlineData":{"id":1}}}}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"upload","parameters":{"type":"object","properties":{}}}]}]}`
	if _, err := h.execute(t, sdktranslator.FormatGemini, body); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if h.web.calls() != 1 {
		t.Fatalf("upstream calls = %d", h.web.calls())
	}
}

func overrideRule(params map[string]any) config.PayloadConfig {
	return config.PayloadConfig{Override: []config.PayloadRule{{
		Models: []config.PayloadModelRule{{Name: testAlias, Protocol: "codex"}},
		Params: params,
	}}}
}

func TestPayloadRuleWinsOverClientMaxTokens(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.cfg.Payload = overrideRule(map[string]any{"max_output_tokens": 2})
	h.web.reply = func(int, string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", "one two three four five six seven eight nine ten", "gpt-6-t-mini"))}
	}
	req := `{"model":"gpt-6-web","max_tokens":4096,"messages":[{"role":"user","content":"count"}]}`
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, req)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String(); got != "length" {
		t.Fatalf("non-stream finish_reason %q: %s", got, resp.Payload)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, req)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(text, `"finish_reason":"length"`) {
		t.Fatalf("stream finish_reason not length:\n%s", text)
	}
}

func TestPayloadRuleWinsOverClientParallelToolCalls(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.cfg.Payload = overrideRule(map[string]any{"parallel_tool_calls": false})
	two := `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call><tool_call>{"name":"get_weather","arguments":{"city":"Rome"}}</tool_call>`
	h.web.reply = func(int, string) fakeReply { return fakeReply{body: sseBody(assistantMsg("m1", two, "gpt-6-t-mini"))} }
	req := `{"model":"gpt-6-web","parallel_tool_calls":true,"messages":[{"role":"user","content":"weather?"}],"tools":[{"type":"function","function":{"name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}}}}}]}`
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, req)
	if err != nil {
		t.Fatal(err)
	}
	if n := len(gjson.GetBytes(resp.Payload, "choices.0.message.tool_calls").Array()); n != 1 {
		t.Fatalf("non-stream tool calls = %d: %s", n, resp.Payload)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, req)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, "Rome") || !strings.Contains(text, "Paris") {
		t.Fatalf("stream delivered a second call:\n%s", text)
	}
}

func TestProbeDisconnectAfterSendRedisables(t *testing.T) {
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	disableCandidate(t, h)
	h.web.reply = func(_ int, model string) fakeReply {
		if model == "model-a" {
			return fakeReply{drop: true}
		}
		return fakeReply{body: sseBody(assistantMsg("m1", "from b", model))}
	}
	if _, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello); err == nil {
		t.Fatal("expected a transport error from the dropped probe")
	}
	if got := h.web.models(); got[len(got)-1] != "model-a" {
		t.Fatalf("probe not sent to A: %v", got)
	}
	cand := Snapshot().Aliases[0].Candidates[0]
	if cand.Available || cand.NextProbeAt == nil || !cand.NextProbeAt.After(h.clock.Now()) {
		t.Fatalf("dropped probe must re-disable with backoff: %+v", cand)
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if err != nil {
		t.Fatal(err)
	}
	if got := h.web.models(); got[len(got)-1] != "model-b" {
		t.Fatalf("next request did not select B: %v", got)
	}
	if got := gjson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "from b" {
		t.Fatalf("text %q", got)
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatalf("slots leaked: %d", slotsHeld(h.auth.ID))
	}
}

func TestProbeBootstrapFailureReleasesWithoutPenalty(t *testing.T) {
	// A failure before the prepare/conversation request keeps the release rule.
	h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
	disableCandidate(t, h)
	noToken := *h.auth
	noToken.Metadata = map[string]any{}
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, false)
	if _, err := h.exec.Execute(context.Background(), &noToken, req, opts); err == nil {
		t.Fatal("expected a credential error")
	}
	cand := Snapshot().Aliases[0].Candidates[0]
	if cand.NextProbeAt == nil || cand.NextProbeAt.After(h.clock.Now()) {
		t.Fatalf("pre-send failure must release the probe: %+v", cand)
	}
}

func TestPayloadRuleSessionReferenceRejected(t *testing.T) {
	for name, params := range map[string]map[string]any{
		"previous_response_id": {"previous_response_id": "resp_1"},
		"conversation string":  {"conversation": "conv_1"},
		"conversation object":  {"conversation": map[string]any{"id": "conv_1"}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.cfg.Payload = overrideRule(params)
			for _, source := range []struct {
				format sdktranslator.Format
				body   string
			}{{sdktranslator.FormatOpenAI, chatHello}, {sdktranslator.FormatOpenAIResponse, responsesHello}} {
				_, err := h.execute(t, source.format, source.body)
				if code, _ := gwCode(t, err); code != CodeUnsupportedHistory {
					t.Fatalf("%s non-stream code %q", source.format, code)
				}
				_, err, _ = h.stream(t, source.format, source.body)
				if code, _ := gwCode(t, err); code != CodeUnsupportedHistory {
					t.Fatalf("%s stream code %q", source.format, code)
				}
			}
			if h.web.calls() != 0 {
				t.Fatalf("upstream calls = %d", h.web.calls())
			}
		})
	}
}
