package webtext

import (
	"context"
	"regexp"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// A2: Responses streams carry "event: <type>" before every data frame, as
// the Codex backend sends them; other formats are unchanged.
func TestResponsesStreamEventLines(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, true)
	res, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for chunk := range res.Chunks {
		if chunk.Err != nil {
			t.Fatal(chunk.Err)
		}
		lines := strings.SplitN(string(chunk.Payload), "\n", 2)
		if len(lines) != 2 || !strings.HasPrefix(lines[0], "event: ") || !strings.HasPrefix(lines[1], "data: ") {
			t.Fatalf("chunk %q", chunk.Payload)
		}
		if typ := gjson.Get(strings.TrimPrefix(lines[1], "data: "), "type").String(); lines[0] != "event: "+typ {
			t.Fatalf("event line %q for type %q", lines[0], typ)
		}
		n++
	}
	if n < 6 {
		t.Fatalf("chunks = %d", n)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, chatHello)
	if err != nil || strings.Contains(text, "event:") {
		t.Fatalf("chat stream: %v\n%s", err, text)
	}
}

// A3: Codex-like ids on the executor path (message, function call, call_id).
func TestExecutorCodexIDs(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{{body: toolCallReply("gpt-6-t-mini")}}
	payload := `{"model":"gpt-6-web","input":"weather in Paris?","tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, payload)
	if err != nil {
		t.Fatal(err)
	}
	out := gjson.GetBytes(resp.Payload, "output.0")
	if !regexp.MustCompile(`^fc_[0-9a-f]{16}01[0-9a-f]{8}[0-9a-f]{24}$`).MatchString(out.Get("id").String()) ||
		!regexp.MustCompile(`^call_[0-9a-f]{32}$`).MatchString(out.Get("call_id").String()) ||
		!regexp.MustCompile(`^resp_[0-9a-f]{16}01[0-9a-f]{8}[0-9a-f]{24}$`).MatchString(gjson.GetBytes(resp.Payload, "id").String()) {
		t.Fatalf("ids: %s", resp.Payload)
	}
	h.web.replies = []fakeReply{{body: sseBody(assistantMsg("m1", "Hello world", "gpt-6-t-mini"))}}
	resp, err = h.execute(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if err != nil || !regexp.MustCompile(`^msg_[0-9a-f]{16}01[0-9a-f]{8}[0-9a-f]{24}$`).MatchString(gjson.GetBytes(resp.Payload, "output.0.id").String()) ||
		gjson.GetBytes(resp.Payload, "output.0.phase").String() != "final_answer" || gjson.GetBytes(resp.Payload, "output.0.content.0.logprobs").Raw != "[]" {
		t.Fatalf("message: %v %s", err, resp.Payload)
	}
}

// R3-7: the executor keeps reporting estimated usage to SDK consumers
// (the HTTP handlers drop the header).
func TestCountTokensKeepsEstimatedFlag(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	req, opts := h.request(sdktranslator.FormatClaude, claudeHello, false)
	resp, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
	if err != nil || !resp.UsageEstimated {
		t.Fatalf("CountTokens: %v estimated %v", err, resp.UsageEstimated)
	}
}
