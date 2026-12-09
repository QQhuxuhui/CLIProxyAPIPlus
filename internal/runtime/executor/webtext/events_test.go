package webtext

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	chattranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/openai/chat-completions"
	"github.com/tidwall/gjson"
)

func eventData(line []byte) gjson.Result {
	return gjson.ParseBytes(bytes.TrimPrefix(line, []byte("data: ")))
}

func sampleOps(t *testing.T) []Op {
	t.Helper()
	body := `{"input":"x","tools":[{"type":"namespace","name":"ns","tools":[{"type":"function","name":"f","strict":false}]},{"type":"custom","name":"patch"}]}`
	req := reqFor(t, body)
	fn, err := req.Tools.ParseCall(`{"name":"ns.f","arguments":{"a":1}}`, func() string { return "call_fn" })
	if err != nil {
		t.Fatal(err)
	}
	custom, err := req.Tools.ParseCall(`{"name":"patch","input":"diff"}`, func() string { return "call_custom" })
	if err != nil {
		t.Fatal(err)
	}
	return []Op{{Kind: OpText, Text: "E"}, {Kind: OpCall, Call: fn}, {Kind: OpText, Text: "\n\n"}, {Kind: OpCall, Call: custom}, {Kind: OpText, Text: "ND"}}
}

func TestResponseBuilderEventSequence(t *testing.T) {
	b := NewResponseBuilder("gpt-6-web", 42)
	var lines [][]byte
	lines = append(lines, b.Start()...)
	lines = append(lines, b.Apply(sampleOps(t))...)
	lines = append(lines, b.Finish(false)...)

	var types []string
	for i, line := range lines {
		if !bytes.HasPrefix(line, []byte("data: {")) {
			t.Fatalf("line %d not a data line: %s", i, line)
		}
		ev := eventData(line)
		types = append(types, ev.Get("type").String())
		if ev.Get("sequence_number").Int() != int64(i) {
			t.Fatalf("sequence_number %d at %d", ev.Get("sequence_number").Int(), i)
		}
	}
	want := []string{
		"response.created", "response.in_progress",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.output_item.added", "response.function_call_arguments.delta", "response.function_call_arguments.done", "response.output_item.done",
		"response.output_item.added", "response.custom_tool_call_input.delta", "response.custom_tool_call_input.done", "response.output_item.done",
		"response.output_item.added", "response.content_part.added", "response.output_text.delta",
		"response.output_text.done", "response.content_part.done", "response.output_item.done",
		"response.completed",
	}
	if strings.Join(types, ",") != strings.Join(want, ",") {
		t.Fatalf("types:\n%s\nwant:\n%s", strings.Join(types, ","), strings.Join(want, ","))
	}
	created := eventData(lines[0])
	if !strings.HasPrefix(created.Get("response.id").String(), "resp_") || created.Get("response.model").String() != "gpt-6-web" || created.Get("response.status").String() != "in_progress" {
		t.Fatalf("created = %s", created.Raw)
	}
	terminal := eventData(lines[len(lines)-1])
	out := terminal.Get("response.output").Array()
	if len(out) != 4 {
		t.Fatalf("output = %s", terminal.Get("response.output").Raw)
	}
	if out[0].Get("type").String() != "message" || out[0].Get("content.0.text").String() != "E" {
		t.Fatalf("item0 = %s", out[0].Raw)
	}
	if out[1].Get("type").String() != "function_call" || out[1].Get("name").String() != "f" || out[1].Get("namespace").String() != "ns" ||
		out[1].Get("arguments").String() != `{"a":1}` || out[1].Get("call_id").String() != "call_fn" {
		t.Fatalf("item1 = %s", out[1].Raw)
	}
	if out[2].Get("type").String() != "custom_tool_call" || out[2].Get("input").String() != "diff" || out[2].Get("namespace").Exists() {
		t.Fatalf("item2 = %s", out[2].Raw)
	}
	if out[3].Get("content.0.text").String() != "ND" {
		t.Fatalf("whitespace between calls must not open an item: %s", out[3].Raw)
	}
	usage := terminal.Get("response.usage")
	if usage.Get("input_tokens").Int() != 42 || usage.Get("output_tokens").Int() <= 0 ||
		usage.Get("total_tokens").Int() != 42+usage.Get("output_tokens").Int() || usage.Get("output_tokens_details.reasoning_tokens").Int() != 0 {
		t.Fatalf("usage = %s", usage.Raw)
	}
	for i := range out {
		if out[i].Get("status").String() != "completed" {
			t.Fatalf("item %d status = %s", i, out[i].Get("status").String())
		}
	}
	if !bytes.Equal(b.TerminalEvent(), bytes.TrimPrefix(lines[len(lines)-1], []byte("data: "))) {
		t.Fatalf("terminal event mismatch")
	}
}

func TestResponseBuilderIncomplete(t *testing.T) {
	b := NewResponseBuilder("alias", 1)
	b.Start()
	b.Apply([]Op{{Kind: OpText, Text: "cut"}})
	lines := b.Finish(true)
	ev := eventData(lines[len(lines)-1])
	if ev.Get("type").String() != "response.incomplete" || ev.Get("response.status").String() != "incomplete" ||
		ev.Get("response.incomplete_details.reason").String() != "max_output_tokens" {
		t.Fatalf("terminal = %s", ev.Raw)
	}
	empty := NewResponseBuilder("alias", 1)
	empty.Start()
	lines = empty.Finish(true)
	if len(lines) != 1 || eventData(lines[0]).Get("response.output.#").Int() != 0 {
		t.Fatalf("zero-text incomplete = %s", lines)
	}
}

func TestBuildNonStreamMatchesStream(t *testing.T) {
	ops := sampleOps(t)
	payload, usage := BuildNonStream("alias", 5, ops, false)
	root := gjson.ParseBytes(payload)
	if root.Get("type").String() != "response.completed" || root.Get("response.output.#").Int() != 4 || usage.InputTokens != 5 {
		t.Fatalf("payload = %s", payload)
	}
}

func TestEventsThroughChatTranslator(t *testing.T) {
	original := []byte(`{"model":"gpt-6-web","messages":[{"role":"user","content":"x"}],"tools":[{"type":"function","function":{"name":"ns_f"}}],"stream":true}`)
	body := `{"input":"x","tools":[{"type":"function","name":"lookup","strict":false}]}`
	req := reqFor(t, body)
	call, err := req.Tools.ParseCall(`{"name":"lookup","arguments":{"q":"a"}}`, func() string { return "call_1" })
	if err != nil {
		t.Fatal(err)
	}
	b := NewResponseBuilder("gpt-6-web", 3)
	lines := b.Start()
	lines = append(lines, b.Apply([]Op{{Kind: OpText, Text: "hello"}, {Kind: OpCall, Call: call}})...)
	lines = append(lines, b.Finish(false)...)
	var param any
	var chunks [][]byte
	for _, line := range lines {
		chunks = append(chunks, chattranslator.ConvertCodexResponseToOpenAI(context.Background(), "gpt-6-web", original, original, line, &param)...)
	}
	joined := string(bytes.Join(chunks, []byte("\n")))
	if !strings.Contains(joined, `"content":"hello"`) || !strings.Contains(joined, `"name":"lookup"`) || !strings.Contains(joined, `"finish_reason":"tool_calls"`) {
		t.Fatalf("chat chunks = %s", joined)
	}
	var rewritten []string
	for _, c := range chunks {
		rewritten = append(rewritten, string(RewriteChatFinishReason(c)))
	}
	all := strings.Join(rewritten, "\n")
	if strings.Contains(all, `"finish_reason":"tool_calls"`) || !strings.Contains(all, `"finish_reason":"stop"`) {
		t.Fatalf("rewritten = %s", all)
	}
	nonStream := chattranslator.ConvertCodexResponseToOpenAINonStream(context.Background(), "gpt-6-web", original, original, b.TerminalEvent(), nil)
	if gjson.GetBytes(nonStream, "choices.0.message.tool_calls.0.function.name").String() != "lookup" {
		t.Fatalf("non-stream = %s", nonStream)
	}
	fixed := RewriteChatFinishReason(nonStream)
	if gjson.GetBytes(fixed, "choices.0.finish_reason").String() != "stop" || !gjson.GetBytes(fixed, "choices.0.message.tool_calls").Exists() {
		t.Fatalf("fixed = %s", fixed)
	}
	prefixed := RewriteChatFinishReason([]byte(`data: {"choices":[{"finish_reason":"tool_calls"}]}`))
	if string(prefixed) != `data: {"choices":[{"finish_reason":"stop"}]}` {
		t.Fatalf("prefixed = %s", prefixed)
	}
}

func TestCheckLimitsBoundary(t *testing.T) {
	texts := []string{"hello world", "你好"}
	tokens, chars, err := Measure(texts)
	if err != nil || chars != 13 || tokens <= 0 {
		t.Fatalf("tokens=%d chars=%d err=%v", tokens, chars, err)
	}
	cases := []struct {
		cand config.WebTextCandidate
		fail bool
	}{
		{config.WebTextCandidate{Model: "m", ContextLimitTokens: tokens, MaxChars: chars}, false},
		{config.WebTextCandidate{Model: "m", ContextLimitTokens: tokens - 1, MaxChars: chars}, true},
		{config.WebTextCandidate{Model: "m", ContextLimitTokens: tokens, MaxChars: chars - 1}, true},
		{config.WebTextCandidate{Model: "m", ContextLimitTokens: tokens, MaxChars: -1}, false},
		{config.WebTextCandidate{Model: "x_gate_5", ContextLimitTokens: tokens}, false},
	}
	for i, tc := range cases {
		got, errLimit := CheckLimits(texts, tc.cand, 529)
		if got != tokens {
			t.Fatalf("case %d: tokens %d", i, got)
		}
		if (errLimit != nil) != tc.fail {
			t.Fatalf("case %d: err=%v", i, errLimit)
		}
		if errLimit != nil {
			if code, status := gatewayCode(errLimit); code != CodeContextLengthExceeded || status != 529 {
				t.Fatalf("case %d: %v", i, errLimit)
			}
		}
	}
}

func TestGatewayErrorShape(t *testing.T) {
	err := NewEmptyResponse(0, false)
	if err.StatusCode() != 529 || !err.IsRequestScoped() || !err.IsLocalTerminal() {
		t.Fatalf("err = %+v", err)
	}
	root := gjson.Parse(err.Error())
	if root.Get("error.type").String() != "invalid_request_error" || root.Get("error.code").String() != CodeEmptyResponse || root.Get("error.message").String() == "" {
		t.Fatalf("json = %s", err.Error())
	}
	custom := NewUnsupportedHistory(401, "server_is_overloaded and Overloaded, please slow_down")
	lower := strings.ToLower(custom.Error())
	for _, banned := range []string{"overloaded", "server_is_overloaded", "slow_down"} {
		if strings.Contains(lower, banned) {
			t.Fatalf("message contains %q: %s", banned, custom.Error())
		}
	}
	if custom.StatusCode() != 401 {
		t.Fatalf("status = %d", custom.StatusCode())
	}
	fixed := []struct {
		err    *GatewayError
		status int
	}{
		{NewToolProtocolError(529, ""), 529},
		{NewToolProtocolError(0, ""), 529},
		{NewSendBudgetExhausted(503), 503},
		{NewCandidateUnavailable("m"), http.StatusBadGateway},
		{NewNoAvailableCandidate("a"), http.StatusServiceUnavailable},
		{NewInvalidToolSchema("t", errors.New("bad")), http.StatusBadRequest},
		{NewUnsupportedInput(""), http.StatusBadRequest},
		{NewCompactUnsupported(), http.StatusBadRequest},
		{NewUnsupportedTransport(529), 529},
		{NewContextLengthExceeded(999, ""), 529},
	}
	for _, tc := range fixed {
		if tc.err.StatusCode() != tc.status || !gjson.Valid(tc.err.Error()) {
			t.Fatalf("%s: status %d", tc.err.Code, tc.err.StatusCode())
		}
	}
	if !strings.Contains(NewCompactUnsupported().Error(), "compact is not supported on web-text models") {
		t.Fatalf("compact message")
	}
}

func TestThinkingEffortExtra(t *testing.T) {
	on := config.WebTextCandidate{Model: "m", ThinkingEffort: true}
	off := config.WebTextCandidate{Model: "m"}
	cases := []struct {
		effort string
		want   any
	}{
		{"none", "zero"}, {"minimal", "zero"}, {"low", nil}, {"medium", nil}, {"", nil}, {"high", "extended"}, {"XHIGH", "extended"},
	}
	for _, tc := range cases {
		got := ThinkingEffortExtra(tc.effort, on)
		if tc.want == nil {
			if got != nil {
				t.Fatalf("%s: %v", tc.effort, got)
			}
			continue
		}
		if got["thinking_effort"] != tc.want {
			t.Fatalf("%s: %v", tc.effort, got)
		}
		if ThinkingEffortExtra(tc.effort, off) != nil {
			t.Fatalf("%s: candidate without thinking-effort must omit", tc.effort)
		}
	}
}
