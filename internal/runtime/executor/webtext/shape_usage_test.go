package webtext

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"regexp"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/usage"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// Values measured on the reverse proxy path (spec 4.1): the prefix of a
// request without instructions and the cached tokens reported with it.
const (
	shapePrefix = 4147
	shapeCached = 3968
)

const shapeQuestion = "What is 7+5? Answer with the number only."

// shapeHarness is a harness whose alias has codex-shape on with the measured
// values; images are allowed.
func shapeHarness(t *testing.T, edit func(*config.WebTextCodexShape)) *harness {
	t.Helper()
	wt := webTextConfig(defaultCandidate())
	wt.MaxImages = 4
	shape := &config.WebTextCodexShape{Enabled: true, PrefixTokens: shapePrefix, PrefixCachedTokens: shapeCached, AccessPrograms: `{"cyber":"standard"}`}
	if edit != nil {
		edit(shape)
	}
	wt.Models[0].CodexShape = shape
	wt.Normalize()
	return newHarness(t, wt)
}

func sizedImageURL(t *testing.T, width, height int) string {
	t.Helper()
	var buf bytes.Buffer
	if errEncode := png.Encode(&buf, image.NewGray(image.Rect(0, 0, width, height))); errEncode != nil {
		t.Fatal(errEncode)
	}
	return "data:image/png;base64," + base64.StdEncoding.EncodeToString(buf.Bytes())
}

func userText(text string) map[string]any {
	return map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": text}}}
}

func shapeBody(t *testing.T, fields map[string]any) string {
	t.Helper()
	fields["model"] = testAlias
	raw, errMarshal := json.Marshal(fields)
	if errMarshal != nil {
		t.Fatal(errMarshal)
	}
	return string(raw)
}

func preparedShape(t *testing.T, h *harness, source sdktranslator.Format, payload string) *prepared {
	t.Helper()
	req, opts := h.request(source, payload, false)
	p, errPrepare := h.exec.prepare(context.Background(), req, opts)
	if errPrepare != nil {
		t.Fatalf("prepare: %v", errPrepare)
	}
	return p
}

// The rows of spec 4.1 without tools: the configured values reproduce the
// input and cached tokens of the reverse proxy path.
func TestShapeInputMatchesMeasuredRows(t *testing.T) {
	h := shapeHarness(t, nil)
	image := map[string]any{"type": "input_image", "image_url": sizedImageURL(t, 1024, 768)}
	cases := []struct {
		name          string
		fields        map[string]any
		input, cached int
	}{
		{"text", map[string]any{"input": []any{userText(shapeQuestion)}}, 4166, shapeCached},
		{"instructions", map[string]any{"input": []any{userText(shapeQuestion)}, "instructions": "You are a careful math assistant."}, 30, 0},
		{"system message", map[string]any{"input": []any{
			map[string]any{"type": "message", "role": "system", "content": []any{map[string]any{"type": "input_text", "text": "You are a careful math assistant."}}},
			userText(shapeQuestion),
		}}, 30, 0},
		{"image", map[string]any{"input": []any{map[string]any{"type": "message", "role": "user", "content": []any{
			map[string]any{"type": "input_text", "text": "Look at the image. " + shapeQuestion}, image,
		}}}}, 5093, shapeCached},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, shapeBody(t, tc.fields))
			if p.inputTokens != tc.input || p.cachedTokens != tc.cached {
				t.Fatalf("input %d cached %d, want %d %d", p.inputTokens, p.cachedTokens, tc.input, tc.cached)
			}
		})
	}
}

// shapeToolJSON renders a tool with its properties in declaration order
// (encoding/json would sort p10 before p2).
func shapeToolJSON(name string, properties int, description string) string {
	var props strings.Builder
	for i := 0; i < properties; i++ {
		if i > 0 {
			props.WriteString(",")
		}
		fmt.Fprintf(&props, `"p%d":{"type":"string","description":"parameter number %d of the call"}`, i, i)
	}
	desc, _ := json.Marshal(description)
	return fmt.Sprintf(`{"type":"function","name":%q,"description":%s,"parameters":{"type":"object","properties":{%s},"required":["p0"]},"strict":false}`, name, desc, props.String())
}

// The five tool measurements of 2026-12-14: the input grows by exactly the
// measured amount over the request without tools.
func TestShapeToolTokensMatchMeasured(t *testing.T) {
	h := shapeHarness(t, nil)
	long := strings.Repeat("A long description ", 10)
	cases := []struct {
		name  string
		tools []string
		extra int
	}{
		{"one", []string{shapeToolJSON("get_weather", 1, "Get data")}, 121},
		{"two", []string{shapeToolJSON("get_weather", 1, "Get data"), shapeToolJSON("get_time", 1, "Get data")}, 148},
		{"three", []string{shapeToolJSON("get_weather", 1, "Get data"), shapeToolJSON("get_time", 1, "Get data"), shapeToolJSON("get_news", 1, "Get data")}, 175},
		{"big", []string{shapeToolJSON("search_records", 12, "Search the records database with many filters and return matching rows")}, 273},
		{"mixed", []string{shapeToolJSON("a_tool", 1, "Get data"), shapeToolJSON("b_tool", 3, "Get data"), shapeToolJSON("c_tool", 6, "Get data"), shapeToolJSON("d_tool", 2, "Get data"), shapeToolJSON("e_tool", 12, long)}, 504},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			payload := fmt.Sprintf(`{"model":%q,"input":[{"type":"message","role":"user","content":[{"type":"input_text","text":%q}]}],"tools":[%s]}`, testAlias, shapeQuestion, strings.Join(tc.tools, ","))
			p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload)
			if want := 4166 + tc.extra; p.inputTokens != want {
				t.Fatalf("input %d, want %d", p.inputTokens, want)
			}
		})
	}
}

func TestRenderToolDeclarations(t *testing.T) {
	decl := `[{"type":"function","name":"f","description":"Line one\n\n  line two","parameters":{"type":"object","required":["a"],"properties":{
		"a":{"type":"string","enum":["x","y"]},
		"b":{"type":"integer"},
		"c":{"type":"array","items":{"type":"boolean"}},
		"d":{"type":["string","null"]},
		"e":{"type":"object","properties":{"n":{"type":"number","description":"inner"}},"required":["n"]},
		"f":{"type":"object"},
		"g":{"anyOf":[{"type":"string"},{"type":"number"}]},
		"h":{}
	}}},{"type":"custom","name":"apply","description":"Apply it"},{"type":"web_search"},{"type":"function","name":"bare"}]`
	text, count := renderToolDeclarations([]string{decl, `[]`, `not json`})
	want := "// Line one\n// line two\ntype f = (_: {\na: \"x\" | \"y\",\nb?: number,\nc?: boolean[],\nd?: string | null,\ne?: {\n// inner\nn: number,\n},\nf?: object,\ng?: string | number,\nh?: any,\n}) => any;\n\n" +
		"// Apply it\ntype apply = (FREEFORM) => any;\n\n" +
		"{\"type\":\"web_search\"}\n\n" +
		"type bare = (_: {\n}) => any;\n\n"
	if count != 4 || text != want {
		t.Fatalf("count %d text:\n%s\nwant:\n%s", count, text, want)
	}
}

// The shaped input leaves no trace of the image blocks in the text, counts
// every image block and reads tools of additional_tools items.
func TestClientShapeInputContent(t *testing.T) {
	small := sizedImageURL(t, 64, 64)
	block := func(url, detail string) map[string]any {
		b := map[string]any{"type": "input_image", "image_url": url}
		if detail != "" {
			b["detail"] = detail
		}
		return b
	}
	text := map[string]any{"type": "input_text", "text": "hello"}
	hello, _ := CountTokens("hello")
	cases := []struct {
		name   string
		input  []any
		tokens int
		images int64
	}{
		{"image only", []any{map[string]any{"type": "message", "role": "user", "content": []any{block(small, "")}}}, 0, 5},
		{"two images", []any{map[string]any{"type": "message", "role": "user", "content": []any{block(small, ""), block(small, "")}}}, 0, 10},
		{"mixed", []any{map[string]any{"type": "message", "role": "user", "content": []any{block(small, ""), text, block(sizedImageURL(t, 640, 480), "low")}}}, hello, 5 + 231},
		{"tool output", []any{
			map[string]any{"type": "function_call", "call_id": "c1", "name": "view", "arguments": "{}"},
			map[string]any{"type": "function_call_output", "call_id": "c1", "output": []any{block(small, "")}},
		}, -1, 5},
		{"unreadable", []any{map[string]any{"type": "message", "role": "user", "content": []any{block("https://example.com/a.png", ""), text}}}, hello, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := shapeBody(t, map[string]any{"input": tc.input})
			got, errInput := ClientShapeInput([]byte(body), formatResponses, []byte(body), 529)
			if errInput != nil {
				t.Fatal(errInput)
			}
			tokens, _, _ := Measure(got.Texts)
			if strings.Contains(strings.Join(got.Texts, "|"), "[Image") || strings.Contains(strings.Join(got.Texts, "|"), "\n") {
				t.Fatalf("texts keep image traces: %q", got.Texts)
			}
			if got.ImageTokens != tc.images || (tc.tokens >= 0 && tokens != tc.tokens) {
				t.Fatalf("tokens %d images %d, want %d %d (%q)", tokens, got.ImageTokens, tc.tokens, tc.images, got.Texts)
			}
		})
	}
	withTools := `{"model":"gpt-6-web","input":[{"type":"additional_tools","tools":[` + shapeToolJSON("get_time", 1, "Get data") + `]},{"type":"message","role":"user","content":"hi"}],"tools":[` + shapeToolJSON("get_weather", 1, "Get data") + `]}`
	got, errInput := ClientShapeInput([]byte(withTools), formatResponses, []byte(withTools), 529)
	if errInput != nil {
		t.Fatal(errInput)
	}
	if got.ToolCount != 2 || !strings.Contains(got.ToolText, "type get_weather") || !strings.Contains(got.ToolText, "type get_time") || strings.Contains(strings.Join(got.Texts, "|"), "get_weather") {
		t.Fatalf("tools: %+v", got)
	}
}

// recapTimed adds a reasoning_recap message with its timing metadata.
func recapTimed(id string, seconds float64, kind string) string {
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content":  map[string]any{"content_type": "reasoning_recap", "content": "Thought"},
		"status":   "finished_successfully",
		"metadata": map[string]any{"finished_duration_sec": seconds, "reasoning_start_time": 1000.0, "reasoning_end_time": 1000.0 + seconds, "reasoning_recap_type": kind},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

func shapeResponse(t *testing.T, h *harness, stream bool, payload string, lines ...string) gjson.Result {
	t.Helper()
	h.web.replies = []fakeReply{{body: sseBody(lines...)}}
	if !stream {
		resp, errExec := h.execute(t, sdktranslator.FormatOpenAIResponse, payload)
		if errExec != nil {
			t.Fatalf("Execute: %v", errExec)
		}
		return gjson.ParseBytes(resp.Payload)
	}
	text, errStream, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, payload)
	if errStream != nil {
		t.Fatalf("stream: %v", errStream)
	}
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.completed" {
			return p.Get("response")
		}
	}
	t.Fatalf("no response.completed:\n%s", text)
	return gjson.Result{}
}

func outputTypes(resp gjson.Result) string {
	var types []string
	for _, item := range resp.Get("output").Array() {
		types = append(types, item.Get("type").String())
	}
	return strings.Join(types, ",")
}

var safetyIDPattern = regexp.MustCompile(`^user-[A-Za-z0-9]{24}$`)

// The response fields and the usage of a shaped response, stream and
// non-stream: fields from the block, no reasoning item without real
// reasoning, the output overhead and the cached prefix.
func TestShapeResponseFieldsAndUsage(t *testing.T) {
	payload := shapeBody(t, map[string]any{"input": []any{userText(shapeQuestion)}, "parallel_tool_calls": true})
	visible, _ := CountTokens("12")
	for _, stream := range []bool{false, true} {
		h := shapeHarness(t, nil)
		resp := shapeResponse(t, h, stream, payload, recapLine("r1"), recapTimed("r2", 1.5, "hide_all"), assistantMsg("m1", "12", "gpt-6-t-mini"))
		if got := resp.Get("access_programs").Raw; got != `{"cyber":"standard"}` {
			t.Fatalf("stream=%v access_programs %s", stream, got)
		}
		if resp.Get("parallel_tool_calls").Raw != "false" {
			t.Fatalf("stream=%v parallel_tool_calls %s", stream, resp.Get("parallel_tool_calls").Raw)
		}
		id := resp.Get("safety_identifier").String()
		if !safetyIDPattern.MatchString(id) {
			t.Fatalf("stream=%v safety_identifier %q", stream, id)
		}
		var keys []string
		resp.ForEach(func(key, _ gjson.Result) bool { keys = append(keys, key.String()); return true })
		joined := strings.Join(keys, ",")
		if !strings.Contains(joined, "tool_usage,safety_identifier,store") {
			t.Fatalf("stream=%v key order %s", stream, joined)
		}
		if types := outputTypes(resp); types != "message" {
			t.Fatalf("stream=%v output %s", stream, types)
		}
		usage := resp.Get("usage")
		if usage.Get("input_tokens").Int() != 4166 || usage.Get("input_tokens_details.cached_tokens").Int() != shapeCached ||
			usage.Get("output_tokens_details.reasoning_tokens").Int() != 0 || usage.Get("output_tokens").Int() != int64(visible+4) ||
			usage.Get("total_tokens").Int() != int64(4166+visible+4) {
			t.Fatalf("stream=%v usage %s", stream, usage.Raw)
		}
	}
}

// Reasoning of a shaped response: a counted recap opens one reasoning item
// and is estimated from its time once, whatever is sent again for the same
// message; reasoning text is the floor of the estimate.
func TestShapeReasoningTokens(t *testing.T) {
	payload := shapeBody(t, map[string]any{"input": []any{userText(shapeQuestion)}})
	visible, _ := CountTokens("12")
	answer := assistantMsg("m1", "12", "gpt-6-t-mini")
	thought := strings.Repeat("Considering the sum carefully. ", 40)
	thoughtTokens, _ := CountTokens(thought)
	cases := []struct {
		name      string
		lines     []string
		reasoning int
		types     string
	}{
		{"recap", []string{recapTimed("r1", 2, "collapse"), answer}, 60, "reasoning,message"},
		{"repeated", []string{recapTimed("r1", 2, "collapse"), recapTimed("r1", 2, "collapse"), answer}, 60, "reasoning,message"},
		{"revised later", []string{recapTimed("r1", 2, "collapse"), recapTimed("r1", 9, "collapse"), recapTimed("r1", 9, "hide_all"), answer}, 60, "reasoning,message"},
		{"counted after hidden", []string{recapTimed("r1", 2, "hide_all"), recapTimed("r1", 3, "collapse"), answer}, 90, "reasoning,message"},
		{"two recaps", []string{recapTimed("r1", 2, "collapse"), recapTimed("r2", 1, "collapse"), answer}, 90, "reasoning,message"},
		{"hidden", []string{recapTimed("r1", 2, "hide_all"), answer}, 0, "message"},
		{"status only", []string{thoughtsLine("t1"), recapLine("r1"), answer}, 0, "message"},
		{"text floor", []string{thoughtsLine("t1", [2]string{"Sum", thought}), recapTimed("r1", 1, "collapse"), answer}, thoughtTokens, "reasoning,message"},
		{"tiny time", []string{recapTimed("r1", 0.001, "collapse"), answer}, 1, "reasoning,message"},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s stream=%v", tc.name, stream), func(t *testing.T) {
				h := shapeHarness(t, nil)
				resp := shapeResponse(t, h, stream, payload, tc.lines...)
				usage := resp.Get("usage")
				if got := usage.Get("output_tokens_details.reasoning_tokens").Int(); got != int64(tc.reasoning) {
					t.Fatalf("reasoning %d, want %d (%s)", got, tc.reasoning, usage.Raw)
				}
				if got := usage.Get("output_tokens").Int(); got != int64(visible+tc.reasoning+4) {
					t.Fatalf("output %d, want %d", got, visible+tc.reasoning+4)
				}
				if types := outputTypes(resp); types != tc.types {
					t.Fatalf("output %s, want %s", types, tc.types)
				}
				if strings.Contains(resp.Get("output").Raw, "encrypted_content") {
					t.Fatalf("encrypted_content present: %s", resp.Get("output").Raw)
				}
			})
		}
	}
	t.Run("hidden counted when configured", func(t *testing.T) {
		h := shapeHarness(t, func(s *config.WebTextCodexShape) { s.ReasoningCountHidden = true; s.ReasoningMinSeconds = 1.5 })
		resp := shapeResponse(t, h, false, payload, recapTimed("r1", 2, "hide_all"), answer)
		if outputTypes(resp) != "reasoning,message" || resp.Get("usage.output_tokens_details.reasoning_tokens").Int() != 60 {
			t.Fatalf("hidden recap above the minimum: %s", resp.Raw)
		}
		h = shapeHarness(t, func(s *config.WebTextCodexShape) { s.ReasoningCountHidden = true; s.ReasoningMinSeconds = 1.5 })
		resp = shapeResponse(t, h, false, payload, recapTimed("r1", 1, "hide_all"), answer)
		if outputTypes(resp) != "message" || resp.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 {
			t.Fatalf("hidden recap below the minimum: %s", resp.Raw)
		}
	})
	t.Run("zero rate", func(t *testing.T) {
		zero := 0
		h := shapeHarness(t, func(s *config.WebTextCodexShape) { s.ReasoningTokensPerSecond = &zero })
		resp := shapeResponse(t, h, false, payload, recapTimed("r1", 2, "collapse"), answer)
		if resp.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 {
			t.Fatalf("zero rate: %s", resp.Get("usage").Raw)
		}
	})
	t.Run("min seconds", func(t *testing.T) {
		h := shapeHarness(t, func(s *config.WebTextCodexShape) { s.ReasoningMinSeconds = 3 })
		resp := shapeResponse(t, h, false, payload, recapTimed("r1", 2, "collapse"), answer)
		if outputTypes(resp) != "message" || resp.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 {
			t.Fatalf("below the minimum: %s", resp.Raw)
		}
	})
}

// Without the block nothing of the shape appears.
func TestShapeOffUnchanged(t *testing.T) {
	payload := shapeBody(t, map[string]any{"input": []any{userText(shapeQuestion)}, "parallel_tool_calls": true})
	text, _ := CountTokens(shapeQuestion)
	for _, stream := range []bool{false, true} {
		wt := webTextConfig(defaultCandidate())
		wt.Models[0].CodexShape = &config.WebTextCodexShape{Enabled: false, PrefixTokens: shapePrefix, AccessPrograms: `{"cyber":"standard"}`}
		wt.Normalize()
		h := newHarness(t, wt)
		resp := shapeResponse(t, h, stream, payload, recapTimed("r1", 2, "collapse"), assistantMsg("m1", "12", "gpt-6-t-mini"))
		usage := resp.Get("usage")
		if resp.Get("safety_identifier").Exists() || resp.Get("access_programs").Raw != "null" || resp.Get("parallel_tool_calls").Raw != "true" ||
			outputTypes(resp) != "reasoning,message" || usage.Get("input_tokens").Int() != int64(text) ||
			usage.Get("input_tokens_details.cached_tokens").Int() != 0 || usage.Get("output_tokens_details.reasoning_tokens").Int() != 0 || usage.Get("output_tokens").Int() != 1 {
			t.Fatalf("stream=%v: %s", stream, resp.Raw)
		}
	}
}

// A shaped response declares no parallel tool calls and runs that way: a
// client that asked for parallel calls gets one call per response.
func TestShapeDisablesParallelToolCalls(t *testing.T) {
	h := shapeHarness(t, nil)
	payload := `{"model":"gpt-6-web","parallel_tool_calls":true,"input":[{"type":"message","role":"user","content":"weather in Paris and Rome?"}],"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	if p := preparedShape(t, h, sdktranslator.FormatOpenAIResponse, payload); p.web.Tools.Parallel {
		t.Fatal("the shaped request keeps parallel tool calls")
	}
	two := `<tool_call>{"name":"get_weather","arguments":{"city":"Paris"}}</tool_call>` + "\n" + `<tool_call>{"name":"get_weather","arguments":{"city":"Rome"}}</tool_call>`
	resp := shapeResponse(t, h, false, payload, assistantMsg("m1", two, "gpt-6-t-mini"))
	if resp.Get("parallel_tool_calls").Raw != "false" || outputTypes(resp) != "function_call" {
		t.Fatalf("parallel %s output %s", resp.Get("parallel_tool_calls").Raw, outputTypes(resp))
	}
}

// Claude reports the input without the cached tokens in the terminal usage,
// so message_start, message_delta and the non-stream response agree.
func TestShapeClaudeInputConsistent(t *testing.T) {
	h := shapeHarness(t, nil)
	payload := `{"model":"gpt-6-web","max_tokens":64,"messages":[{"role":"user","content":"What is 7+5? Answer with the number only."}]}`
	p := preparedShape(t, h, sdktranslator.FormatClaude, payload)
	if p.cachedTokens != shapeCached || p.inputTokens <= p.cachedTokens {
		t.Fatalf("input %d cached %d", p.inputTokens, p.cachedTokens)
	}
	want := int64(p.inputTokens - p.cachedTokens)
	h.web.replies = []fakeReply{textReply("m1", "12"), textReply("m2", "12")}
	text, errStream, _ := h.stream(t, sdktranslator.FormatClaude, payload)
	if errStream != nil {
		t.Fatalf("stream: %v", errStream)
	}
	seen := 0
	for _, payload := range dataPayloads(text) {
		switch payload.Get("type").String() {
		case "message_start":
			seen++
			if got := payload.Get("message.usage.input_tokens").Int(); got != want {
				t.Fatalf("message_start input %d, want %d", got, want)
			}
		case "message_delta":
			seen++
			if got := payload.Get("usage.input_tokens").Int(); got != want {
				t.Fatalf("message_delta input %d, want %d", got, want)
			}
			if got := payload.Get("usage.cache_read_input_tokens").Int(); got != shapeCached {
				t.Fatalf("message_delta cache read %d", got)
			}
		}
	}
	if seen != 2 {
		t.Fatalf("events seen %d:\n%s", seen, text)
	}
	resp, errExec := h.execute(t, sdktranslator.FormatClaude, payload)
	if errExec != nil {
		t.Fatalf("Execute: %v", errExec)
	}
	if got := gjson.GetBytes(resp.Payload, "usage.input_tokens").Int(); got != want {
		t.Fatalf("non-stream input %d, want %d", got, want)
	}
}

// CountTokens reports the shaped input.
func TestShapeCountTokens(t *testing.T) {
	h := shapeHarness(t, nil)
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, shapeBody(t, map[string]any{"input": []any{userText(shapeQuestion)}}), false)
	resp, errCount := h.exec.CountTokens(context.Background(), h.auth, req, opts)
	if errCount != nil {
		t.Fatal(errCount)
	}
	if !strings.Contains(string(resp.Payload), "4166") {
		t.Fatalf("count payload %s", resp.Payload)
	}
}

func TestShapeInputTokensBounds(t *testing.T) {
	shape := &config.WebTextCodexShape{Enabled: true, PrefixTokens: 10, PrefixCachedTokens: 500}
	tokens, cached, errCount := shapeInputTokens(shape, ShapeInput{})
	if errCount != nil || tokens != 16 || cached != 16 {
		t.Fatalf("tokens %d cached %d err %v", tokens, cached, errCount)
	}
	tokens, cached, _ = shapeInputTokens(shape, ShapeInput{ImageTokens: 1 << 40})
	if tokens != 1<<31-1 || cached != 500 {
		t.Fatalf("clamped tokens %d cached %d", tokens, cached)
	}
	if a, b := safetyIdentifier("acc-1"), safetyIdentifier("acc-2"); a == b || a != safetyIdentifier("acc-1") || !safetyIDPattern.MatchString(a) {
		t.Fatalf("safety ids %q %q", a, b)
	}
}

// The published usage carries the cached input in the bucket the usage
// accounting reads, so the internal split matches the response.
func TestShapeUsageDetailBuckets(t *testing.T) {
	detail := usage.EnsureTokenBreakdownForProvider(usageDetail(Usage{InputTokens: 4166, OutputTokens: 69, TotalTokens: 4235, CachedTokens: shapeCached, ReasoningTokens: 60}), "codex", "")
	input := detail.TokenBreakdown.Input
	if !detail.TokenBreakdown.Valid() || input.TotalTokens != 4166 || input.CacheReadTokens != shapeCached || input.UncachedTokens != 4166-shapeCached || detail.TokenBreakdown.TotalTokens != 4235 || detail.ReasoningTokens != 60 {
		t.Fatalf("breakdown %+v", detail.TokenBreakdown)
	}
	plain := usage.EnsureTokenBreakdownForProvider(usageDetail(Usage{InputTokens: 13, OutputTokens: 1, TotalTokens: 14}), "codex", "")
	if plain.CacheReadTokens != 0 || plain.TokenBreakdown.Input.UncachedTokens != 13 {
		t.Fatalf("plain breakdown %+v", plain.TokenBreakdown)
	}
}
