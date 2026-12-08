package webtext

import (
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

type runResult struct {
	ops            []Op
	outcome        *Outcome
	err            error
	committedAfter int // number of lines fed before commit (-1 = never)
}

func (r runResult) text() string {
	var b strings.Builder
	for _, op := range r.ops {
		if op.Kind == OpText {
			b.WriteString(op.Text)
		}
	}
	return b.String()
}

func (r runResult) calls() []*ToolCall {
	var out []*ToolCall
	for _, op := range r.ops {
		if op.Kind == OpCall {
			out = append(out, op.Call)
		}
	}
	return out
}

func callIDs() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("call_%d", n)
	}
}

func run(req *Request, readErr error, lines ...string) runResult {
	p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, CandidateModel: "cand", NewCallID: callIDs()})
	d := NewDecoder()
	res := runResult{committedAfter: -1}
	for i, line := range lines {
		stop := false
		for _, ev := range d.FeedLine(line) {
			ops, done := p.Handle(ev)
			res.ops = append(res.ops, ops...)
			if done {
				stop = true
				break
			}
		}
		if p.Committed() && res.committedAfter < 0 {
			res.committedAfter = i + 1
		}
		if stop {
			break
		}
	}
	ops, outcome, err := p.Finish(readErr)
	res.ops = append(res.ops, ops...)
	res.outcome, res.err = outcome, err
	return res
}

func reqFor(t *testing.T, body string) *Request {
	t.Helper()
	return mustBuild(t, formatResponses, body, body)
}

const toolsAuto = `{"input":"hi","tools":[{"type":"function","name":"get","strict":false,"parameters":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}},{"type":"custom","name":"patch"}]}`

func TestPipelineToolTagSplitAcrossChunks(t *testing.T) {
	req := reqFor(t, toolsAuto)
	res := run(req, nil,
		assistantMsg("m1", "", "gpt-6"),
		appendLine("Let me check. <tool_"),
		contLine(`call>{"name":"get","argu`),
		contLine(`ments":{"k":"a</tool_call> \"q\""}}</tool`),
		contLine(`_call>`),
		`data: [DONE]`,
	)
	if res.err != nil {
		t.Fatal(res.err)
	}
	calls := res.calls()
	if len(calls) != 1 || calls[0].Arguments != `{"k":"a</tool_call> \"q\""}` || calls[0].CallID != "call_1" {
		t.Fatalf("calls = %+v", calls)
	}
	if res.text() != "Let me check. " {
		t.Fatalf("text = %q", res.text())
	}
	if res.ops[0].Kind != OpText || res.ops[1].Kind != OpCall {
		t.Fatalf("order = %+v", res.ops)
	}
	if res.outcome.ModelSlug != "gpt-6" || res.outcome.ToolCalls != 1 {
		t.Fatalf("outcome = %+v", res.outcome)
	}
}

func TestPipelineCustomCallWithEscapes(t *testing.T) {
	req := reqFor(t, toolsAuto)
	res := run(req, nil,
		assistantMsg("m1", "", ""),
		appendLine(`<tool_call>{"name":"patch","input":"line \"1\"\n</tool_call>`),
		contLine(` end"}</tool_call>`),
		`data: [DONE]`,
	)
	calls := res.calls()
	if res.err != nil || len(calls) != 1 || calls[0].Input != "line \"1\"\n</tool_call> end" {
		t.Fatalf("calls=%+v err=%v", calls, res.err)
	}
}

func TestPipelineCodeFenceExampleKept(t *testing.T) {
	req := reqFor(t, toolsAuto)
	text := "Example:\n```\n<tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"x\"}}</tool_call>\n```\nand `<tool_call>` inline."
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine(text[:20]), contLine(text[20:]), `data: [DONE]`)
	if res.err != nil || len(res.calls()) != 0 || res.text() != text {
		t.Fatalf("text=%q calls=%d err=%v", res.text(), len(res.calls()), res.err)
	}
}

func TestPipelineUITagsAcrossChunks(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	res := run(req, nil,
		assistantMsg("m1", "", ""),
		appendLine("Hello <ba"),
		contLine(`dge type="x">new</badge> <div>keep</div> <file> `),
		contLine("<icon name=\"a\"/> `<badge>` <foo>paired</foo> <cite>"),
		contLine("x</cite>"),
		`data: [DONE]`,
	)
	// A bare <cite> in prose is a generic HTML element name and is kept;
	// with attributes or inside a UI component it would be removed.
	want := "Hello new <div>keep</div> <file>  `<badge>` <foo>paired</foo> <cite>x</cite>"
	if res.err != nil || res.text() != want {
		t.Fatalf("text=%q err=%v", res.text(), res.err)
	}
	if res.outcome.Counters.UITagsRemoved != 3 {
		t.Fatalf("removed = %d", res.outcome.Counters.UITagsRemoved)
	}
}

func TestPipelineUITagsInsideToolArgumentsKept(t *testing.T) {
	req := reqFor(t, toolsAuto)
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine(`<tool_call>{"name":"get","arguments":{"k":"<badge>v</badge>"}}</tool_call>`), `data: [DONE]`)
	calls := res.calls()
	if len(calls) != 1 || calls[0].Arguments != `{"k":"<badge>v</badge>"}` {
		t.Fatalf("calls = %+v err=%v", calls, res.err)
	}
}

func TestPipelineEchoByIDOnly(t *testing.T) {
	body := `{"input":[{"role":"user","content":"q1"},{"role":"assistant","content":"This is the earlier long answer text."},{"role":"user","content":"q2"}]}`
	req := reqFor(t, body)
	var assistantID string
	for _, m := range req.Messages {
		if m.Role == RoleAssistant {
			assistantID = m.ID
		}
	}
	res := run(req, nil,
		assistantMsg(assistantID, "This is the earlier long answer text.", ""),
		assistantMsg("new1", "This is the earlier long answer text. Plus more.", "gpt-6"),
		`data: [DONE]`,
	)
	if res.err != nil || res.text() != "This is the earlier long answer text. Plus more." {
		t.Fatalf("text=%q err=%v", res.text(), res.err)
	}
	if res.outcome.Counters.EchoMessagesDropped != 1 || res.outcome.Counters.PossibleEcho != 1 {
		t.Fatalf("counters = %+v", res.outcome.Counters)
	}
}

func TestPipelineMultipleAssistantMessagesJoined(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	res := run(req, nil, assistantMsg("a", "first", "s1"), assistantMsg("b", "", "s2"), appendLine("second"), `data: [DONE]`)
	if res.text() != "first\n\nsecond" || res.outcome.ModelSlug != "s2" {
		t.Fatalf("text=%q outcome=%+v", res.text(), res.outcome)
	}
}

func chatReq(t *testing.T, stop string, extra string) *Request {
	t.Helper()
	original := `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":` + stop + `}`
	body := `{"input":"x"` + extra + `}`
	req, err := Build(BuildOptions{SourceFormat: formatOpenAI, Original: []byte(original), Body: []byte(body), Parallel: ParallelToolCalls([]byte(body)), GatewayStatus: 529})
	if err != nil {
		t.Fatal(err)
	}
	return req
}

func TestPipelineStopAtFirstCharAcrossChunks(t *testing.T) {
	req := chatReq(t, `"END"`, "")
	res := run(req, nil, assistantMsg("m", "", ""), appendLine("E"), contLine("ND and more"), `data: [DONE]`)
	if res.err != nil || res.text() != "" || res.outcome.End != EndProxyStop {
		t.Fatalf("text=%q outcome=%+v err=%v", res.text(), res.outcome, res.err)
	}
}

func TestPipelineStopTextBeforeStop(t *testing.T) {
	req := chatReq(t, `["\n\n","STOP"]`, "")
	res := run(req, nil, assistantMsg("m", "", ""), appendLine("hello S"), contLine("TOP tail"))
	if res.err != nil || res.text() != "hello " || res.outcome.End != EndProxyStop {
		t.Fatalf("text=%q outcome=%+v err=%v", res.text(), res.outcome, res.err)
	}
}

func TestPipelineStopDoesNotSpanToolBoundary(t *testing.T) {
	req := chatReq(t, `"END"`, `,"tools":[{"type":"function","name":"f","strict":false}]`)
	res := run(req, nil,
		assistantMsg("m", "", ""),
		appendLine(`E<tool_call>{"name":"f","arguments":{}}</tool_call>ND`),
		`data: [DONE]`,
	)
	if res.err != nil || res.outcome.End != EndUpstreamComplete {
		t.Fatalf("outcome=%+v err=%v", res.outcome, res.err)
	}
	if len(res.ops) != 3 || res.ops[0].Text != "E" || res.ops[1].Kind != OpCall || res.ops[2].Text != "ND" {
		t.Fatalf("ops = %+v", res.ops)
	}
}

func TestPipelineStopAfterCallKeepsCall(t *testing.T) {
	req := chatReq(t, `"END"`, `,"tools":[{"type":"function","name":"f","strict":false}]`)
	res := run(req, nil, assistantMsg("m", "", ""), appendLine(`<tool_call>{"name":"f","arguments":{}}</tool_call> then END x`))
	if res.err != nil || res.outcome.End != EndProxyStop || len(res.calls()) != 1 || res.text() != " then " {
		t.Fatalf("ops=%+v outcome=%+v err=%v", res.ops, res.outcome, res.err)
	}
}

func TestPipelineBudgetMultiTokenCharZeroText(t *testing.T) {
	req := reqFor(t, `{"input":"x","max_output_tokens":1}`)
	res := run(req, nil, assistantMsg("m", "", ""), appendLine("🚀🚀 launch"))
	if res.err != nil || res.outcome.End != EndProxyBudget || !res.outcome.Incomplete || res.text() != "" {
		t.Fatalf("text=%q outcome=%+v err=%v", res.text(), res.outcome, res.err)
	}
}

func TestPipelineBudgetTruncates(t *testing.T) {
	req := reqFor(t, `{"input":"x","max_output_tokens":3}`)
	res := run(req, nil, assistantMsg("m", "", ""), appendLine("one two"), contLine(" three four five six"), `data: [DONE]`)
	n, _ := CountTokens(res.text())
	if res.err != nil || res.outcome.End != EndProxyBudget || n != 3 || !strings.HasPrefix("one two three four five six", res.text()) {
		t.Fatalf("text=%q tokens=%d outcome=%+v err=%v", res.text(), n, res.outcome, res.err)
	}
}

func TestPipelineRequiredOnlyText(t *testing.T) {
	body := `{"input":"x","tool_choice":"required","tools":[{"type":"function","name":"f","strict":false}]}`
	res := run(reqFor(t, body), nil, assistantMsg("m", "just text", ""), `data: [DONE]`)
	if code, _ := gatewayCode(res.err); code != CodeToolProtocolError || res.committedAfter != -1 || len(res.ops) != 0 {
		t.Fatalf("err=%v ops=%+v", res.err, res.ops)
	}
}

func TestPipelineRequiredOnlyInvalidCall(t *testing.T) {
	body := `{"input":"x","tool_choice":{"type":"function","name":"A"},"tools":[{"type":"function","name":"A","strict":false},{"type":"function","name":"B","strict":false}]}`
	res := run(reqFor(t, body), nil, assistantMsg("m", `<tool_call>{"name":"B","arguments":{}}</tool_call>`, ""), `data: [DONE]`)
	if code, _ := gatewayCode(res.err); code != CodeToolProtocolError {
		t.Fatalf("err=%v", res.err)
	}
	if res.outcome.Counters.MalformedToolCall != 1 {
		t.Fatalf("counters = %+v", res.outcome.Counters)
	}
}

func TestPipelineRequiredTextThenCallCommitsInOrder(t *testing.T) {
	body := `{"input":"x","tool_choice":"required","tools":[{"type":"function","name":"f","strict":false}]}`
	res := run(reqFor(t, body), nil,
		assistantMsg("m", "", ""),
		appendLine("thinking aloud "),
		contLine(`<tool_call>{"name":"f","arguments":{}}</tool_call>`),
		`data: [DONE]`,
	)
	if res.err != nil || len(res.ops) != 2 || res.ops[0].Text != "thinking aloud " || res.ops[1].Kind != OpCall {
		t.Fatalf("ops=%+v err=%v", res.ops, res.err)
	}
	if res.committedAfter != 3 {
		t.Fatalf("committed after line %d", res.committedAfter)
	}
}

func TestPipelineForcedStopOrBudgetBeforeCall(t *testing.T) {
	original := `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":"END"}`
	body := `{"input":"x","tool_choice":{"type":"function","name":"A"},"tools":[{"type":"function","name":"A","strict":false}]}`
	req, err := Build(BuildOptions{SourceFormat: formatOpenAI, Original: []byte(original), Body: []byte(body), GatewayStatus: 529})
	if err != nil {
		t.Fatal(err)
	}
	res := run(req, nil, assistantMsg("m", "", ""), appendLine("some text END more"))
	if code, _ := gatewayCode(res.err); code != CodeToolProtocolError || len(res.ops) != 0 {
		t.Fatalf("stop: err=%v ops=%+v", res.err, res.ops)
	}
	budget := reqFor(t, `{"input":"x","max_output_tokens":1,"tool_choice":"required","tools":[{"type":"function","name":"A","strict":false}]}`)
	res = run(budget, nil, assistantMsg("m", "", ""), appendLine("lots of words here"))
	if code, _ := gatewayCode(res.err); code != CodeToolProtocolError || len(res.ops) != 0 {
		t.Fatalf("budget: err=%v ops=%+v", res.err, res.ops)
	}
	empty := run(req, nil, assistantMsg("m", "", ""), appendLine("END"))
	if code, _ := gatewayCode(empty.err); code != CodeEmptyResponse {
		t.Fatalf("empty stop: err=%v", empty.err)
	}
}

func TestPipelineEmptyResponses(t *testing.T) {
	plain := reqFor(t, `{"input":"x"}`)
	cases := []struct {
		name    string
		lines   []string
		builtin bool
	}{
		{"whitespace", []string{assistantMsg("m", "  \n ", ""), `data: [DONE]`}, false},
		{"ui only", []string{assistantMsg("m", `<badge x="1"/> <icon/>`, ""), `data: [DONE]`}, false},
		{"builtin only", []string{msgLine("b", "assistant", "web.run", "code", "{}", ""), `data: [DONE]`}, true},
		{"nothing", []string{`data: [DONE]`}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			res := run(plain, nil, tc.lines...)
			var gw *GatewayError
			if !errors.As(res.err, &gw) || gw.Code != CodeEmptyResponse || gw.Status != 529 || gw.BuiltinOnly != tc.builtin {
				t.Fatalf("err=%v", res.err)
			}
		})
	}
	forced := reqFor(t, `{"input":"x","tool_choice":"required","tools":[{"type":"function","name":"f","strict":false}]}`)
	res := run(forced, nil, assistantMsg("m", "   ", ""), `data: [DONE]`)
	if code, _ := gatewayCode(res.err); code != CodeEmptyResponse {
		t.Fatalf("forced whitespace: %v", res.err)
	}
}

func TestPipelineParallelFalseDropsSecondCall(t *testing.T) {
	body := `{"input":"x","parallel_tool_calls":false,"tools":[{"type":"function","name":"f","strict":false}]}`
	res := run(reqFor(t, body), nil, assistantMsg("m", `<tool_call>{"name":"f","arguments":{"a":1}}</tool_call><tool_call>{"name":"f","arguments":{"a":2}}</tool_call>`, ""), `data: [DONE]`)
	if res.err != nil || len(res.calls()) != 1 || res.calls()[0].Arguments != `{"a":1}` || res.outcome.Counters.ExtraToolCallDropped != 1 {
		t.Fatalf("calls=%+v outcome=%+v err=%v", res.calls(), res.outcome, res.err)
	}
}

func TestPipelineAutoMalformedBecomesText(t *testing.T) {
	res := run(reqFor(t, toolsAuto), nil, assistantMsg("m", `<tool_call>not json</tool_call> ok <tool_call>{"name":"nope","arguments":{}}</tool_call>`, ""), `data: [DONE]`)
	want := `<tool_call>not json</tool_call> ok <tool_call>{"name":"nope","arguments":{}}</tool_call>`
	if res.err != nil || res.text() != want || res.outcome.Counters.MalformedToolCall != 2 {
		t.Fatalf("text=%q outcome=%+v err=%v", res.text(), res.outcome, res.err)
	}
}

func TestPipelineUnterminatedCallAtEOF(t *testing.T) {
	res := run(reqFor(t, toolsAuto), nil, assistantMsg("m", `answer <tool_call>{"name":"get"`, ""), `data: [DONE]`)
	if res.err != nil || res.text() != `answer <tool_call>{"name":"get"` {
		t.Fatalf("text=%q err=%v", res.text(), res.err)
	}
}

func TestPipelineEndStates(t *testing.T) {
	plain := reqFor(t, `{"input":"x"}`)
	res := run(plain, nil, assistantMsg("m", "partial", ""))
	var uf *UpstreamFailure
	if !errors.As(res.err, &uf) || uf.StatusCode() != 502 || res.outcome.End != EndAbnormalEOF {
		t.Fatalf("eof: err=%v outcome=%+v", res.err, res.outcome)
	}
	res = run(plain, nil, assistantMsg("m", "full", ""), `data: {"type":"message_stream_complete"}`)
	if res.err != nil || res.text() != "full" {
		t.Fatalf("complete+eof: err=%v", res.err)
	}
	res = run(plain, io.ErrUnexpectedEOF, assistantMsg("m", "full", ""), `data: {"type":"message_stream_complete"}`)
	if !errors.As(res.err, &uf) {
		t.Fatalf("complete+read error: err=%v", res.err)
	}
}

func TestPipelineStreamErrors(t *testing.T) {
	plain := reqFor(t, `{"input":"x"}`)
	res := run(plain, nil, `data: {"type":"error","error":{"code":"message_length_exceeds_limit"}}`, `data: [DONE]`)
	if code, status := gatewayCode(res.err); code != CodeContextLengthExceeded || status != 529 || res.committedAfter != -1 {
		t.Fatalf("length: err=%v", res.err)
	}
	res = run(plain, nil, assistantMsg("m", "partial answer", ""), `data: {"error":"Model not found","error_code":"model_not_found"}`, `data: [DONE]`)
	if code, status := gatewayCode(res.err); code != CodeCandidateUnavailable || status != 502 || !res.outcome.ModelNotFound {
		t.Fatalf("model not found: err=%v outcome=%+v", res.err, res.outcome)
	}
	if res.committedAfter != 1 || res.text() != "partial answer" {
		t.Fatalf("partial text must be committed before the error: %+v", res)
	}
	res = run(plain, nil, assistantMsg("m", "x", ""), `data: {"o":"patch","v":[{"p":"/message/status","o":"replace","v":"failed"}]}`, `data: [DONE]`)
	var uf *UpstreamFailure
	if !errors.As(res.err, &uf) || res.outcome.End != EndStreamError {
		t.Fatalf("failed status then DONE: err=%v outcome=%+v", res.err, res.outcome)
	}
}

func TestPipelineModelSlugFromCallMessage(t *testing.T) {
	res := run(reqFor(t, toolsAuto), nil, assistantMsg("m", `<tool_call>{"name":"get","arguments":{"k":"v"}}</tool_call>`, "slug-call"), `data: [DONE]`)
	if res.outcome.ModelSlug != "slug-call" || res.outcome.ModelUnknown {
		t.Fatalf("outcome = %+v", res.outcome)
	}
	res = run(reqFor(t, `{"input":"x"}`), nil, assistantMsg("m", "text", ""), `data: [DONE]`)
	if !res.outcome.ModelUnknown {
		t.Fatalf("missing slug must be unknown: %+v", res.outcome)
	}
}

func TestPipelineFenceVariantsExampleKept(t *testing.T) {
	call := "<tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"x\"}}</tool_call>"
	cases := map[string]string{
		"tilde":            "Example:\n~~~\n" + call + "\n~~~\nand `<tool_call>` inline.",
		"tilde info":       "Example:\n~~~xml\n" + call + "\n```\n" + call + "\n~~~\ndone",
		"four backticks":   "Example:\n````md\n```\n" + call + "\n```\n" + call + "\n````\ndone",
		"long tilde":       "Example:\n~~~~\n~~~\n" + call + "\n~~~~\ndone",
		"indented":         "Example:\n   ~~~\n" + call + "\n   ~~~\ndone",
		"inline triple":    "Use ```" + call + "``` inline.",
		"tilde not fence":  "a ~~~ b " + call,
		"backticks closer": "Example:\n````\n" + call + "\n`````\n" + call,
		"double inline":    "Use `` ` " + call + " `` inline.",
		"double closed":    "Use `` ` `` then " + call,
	}
	wantCalls := map[string]int{"tilde not fence": 1, "backticks closer": 1, "double closed": 1}
	for name, text := range cases {
		t.Run(name, func(t *testing.T) {
			// Feed one byte per chunk so fences and tags are split across chunks.
			lines := []string{assistantMsg("m1", "", "")}
			for i := 0; i < len(text); i++ {
				lines = append(lines, contLine(text[i:i+1]))
			}
			lines[1] = appendLine(text[:1])
			lines = append(lines, `data: [DONE]`)
			for _, ls := range [][]string{lines, {assistantMsg("m1", "", ""), appendLine(text), `data: [DONE]`}} {
				res := run(reqFor(t, toolsAuto), nil, ls...)
				want := wantCalls[name]
				if res.err != nil || len(res.calls()) != want {
					t.Fatalf("calls=%d want %d err=%v text=%q", len(res.calls()), want, res.err, res.text())
				}
				if want == 0 && res.text() != text {
					t.Fatalf("text=%q want %q", res.text(), text)
				}
			}
		})
	}
}

func TestPipelineUICleanInsideTildeFenceKept(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	text := "x\n~~~\n<badge type=\"x\">v</badge>\n~~~\n<icon name=\"a\"/>y"
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine(text[:4]), contLine(text[4:]), `data: [DONE]`)
	want := "x\n~~~\n<badge type=\"x\">v</badge>\n~~~\ny"
	if res.err != nil || res.text() != want {
		t.Fatalf("text=%q err=%v", res.text(), res.err)
	}
}

func replaceLine(text string) string {
	return jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": text})
}

func TestPipelineReplaceBeforeCommitRebuilds(t *testing.T) {
	// Forced tool choice: text is held until the call commits.
	req := reqFor(t, `{"input":"hi","tool_choice":"required","tools":[{"type":"function","name":"get","strict":false,"parameters":{"type":"object","properties":{"k":{"type":"string"}},"required":["k"]}}]}`)
	res := run(req, nil,
		assistantMsg("m1", "", ""),
		appendLine("stale <tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"old\"}"),
		replaceLine("fresh "),
		contLine("<tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"new\"}}</tool_call>"),
		`data: [DONE]`,
	)
	calls := res.calls()
	if res.err != nil || len(calls) != 1 || calls[0].Arguments != `{"k":"new"}` || res.text() != "fresh " {
		t.Fatalf("text=%q calls=%+v err=%v", res.text(), calls, res.err)
	}
}

func TestPipelineReplaceAfterDeliveryFails(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine("Stale answer"), replaceLine("Corrected"), appendLine(" more"), `data: [DONE]`)
	if res.err == nil {
		t.Fatalf("expected error, text=%q", res.text())
	}
	if strings.Contains(res.text(), "Corrected") || strings.Contains(res.text(), "more") {
		t.Fatalf("replaced text delivered: %q", res.text())
	}
}

func TestPipelineReplaceBufferedRebuilds(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	for _, ls := range [][]string{
		{assistantMsg("m1", "", ""), appendLine("Stale answer"), replaceLine("Corrected"), appendLine(" more"), `data: [DONE]`},
		// Full re-add of the same message id with different content.
		{assistantMsg("m1", "", ""), appendLine("Stale answer"), assistantMsg("m1", "Corrected", ""), appendLine(" more"), `data: [DONE]`},
	} {
		p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, Buffered: true})
		d := NewDecoder()
		var ops []Op
		for _, line := range ls {
			for _, ev := range d.FeedLine(line) {
				released, _ := p.Handle(ev)
				ops = append(ops, released...)
			}
		}
		more, _, err := p.Finish(nil)
		res := runResult{ops: append(ops, more...)}
		if err != nil || res.text() != "Corrected more" {
			t.Fatalf("text=%q err=%v", res.text(), err)
		}
	}
}

func TestPipelineReplaceWithPrefixAppends(t *testing.T) {
	req := reqFor(t, `{"input":"hi"}`)
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine("Hello"), replaceLine("Hello world"), assistantMsg("m1", "Hello world!", ""), `data: [DONE]`)
	if res.err != nil || res.text() != "Hello world!" {
		t.Fatalf("text=%q err=%v", res.text(), res.err)
	}
}

// chunkRuns feeds text as an SSE append followed by continuation chunks cut at
// the given byte offsets.
func chunkRuns(text string, cuts ...int) []string {
	lines := []string{assistantMsg("m1", "", "")}
	prev := 0
	for _, cut := range append(cuts, len(text)) {
		part := text[prev:cut]
		if prev == 0 {
			lines = append(lines, appendLine(part))
		} else {
			lines = append(lines, contLine(part))
		}
		prev = cut
	}
	return append(lines, `data: [DONE]`)
}

func TestPipelineMultiLineInlineSpan(t *testing.T) {
	call := "<tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"x\"}}</tool_call>"
	cases := []struct {
		name  string
		text  string
		calls int
	}{
		{"span over soft breaks", "Example: `\n" + call + "\n` done", 0},
		{"double span over soft break", "Use `` a\n" + call + " `` done", 0},
		{"unmatched backtick then paragraph break", "It costs `5 dollars\n\n" + call, 1},
		{"unmatched backtick then whitespace-only line", "It costs `5 dollars\n  \t\n" + call, 1},
		{"unmatched backtick then CRLF paragraph break", "It costs `5 dollars\r\n\r\n" + call, 1},
		{"fence interrupts open span", "a `b\n```\n" + call + "\n```\n", 0},
		{"call after fence that interrupted span", "a `b\n```\nx\n```\n" + call, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			feeds := map[string][]string{"one chunk": chunkRuns(tc.text)}
			// Cut exactly before and after every newline.
			for i := 0; i < len(tc.text); i++ {
				if tc.text[i] == '\n' && i > 0 {
					feeds[fmt.Sprintf("cut before newline %d", i)] = chunkRuns(tc.text, i)
					feeds[fmt.Sprintf("cut after newline %d", i)] = chunkRuns(tc.text, i+1)
				}
			}
			bytewise := make([]int, 0, len(tc.text))
			for i := 1; i < len(tc.text); i++ {
				bytewise = append(bytewise, i)
			}
			feeds["byte per chunk"] = chunkRuns(tc.text, bytewise...)
			for mode, lines := range feeds {
				res := run(reqFor(t, toolsAuto), nil, lines...)
				if res.err != nil || len(res.calls()) != tc.calls {
					t.Fatalf("%s: calls=%d want %d err=%v text=%q", mode, len(res.calls()), tc.calls, res.err, res.text())
				}
				if tc.calls == 0 && res.text() != tc.text {
					t.Fatalf("%s: text=%q want %q", mode, res.text(), tc.text)
				}
			}
		})
	}
}

func TestPipelineClosingFenceWithTrailingText(t *testing.T) {
	call := "<tool_call>{\"name\":\"get\",\"arguments\":{\"k\":\"x\"}}</tool_call>"
	cases := []struct {
		name  string
		text  string
		calls int
	}{
		{"tilde info after closer", "Example:\n~~~text\n~~~yaml\n" + call + "\n~~~\ndone", 0},
		{"tilde space then text", "Example:\n~~~\n~~~ yaml\n" + call + "\n~~~\ndone", 0},
		{"backtick info after closer", "Example:\n```\n```js\n" + call + "\n```\ndone", 0},
		{"closer with trailing spaces", "x\n~~~\ncode\n~~~  \t\n" + call, 1},
		{"closer with CRLF", "x\r\n~~~\r\ncode\r\n~~~\r\n" + call, 1},
		{"plain closer", "x\n```\ncode\n```\n" + call, 1},
		{"closer at end of stream", "x\n~~~\n" + call + "\n~~~", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			feeds := map[string][]string{"one chunk": chunkRuns(tc.text)}
			bytewise := make([]int, 0, len(tc.text))
			for i := 1; i < len(tc.text); i++ {
				bytewise = append(bytewise, i)
			}
			feeds["byte per chunk"] = chunkRuns(tc.text, bytewise...)
			// Cut right after every fence run so the trailing text arrives later.
			for i := 0; i+3 <= len(tc.text); i++ {
				if r := tc.text[i : i+3]; r == "~~~" || r == "```" {
					feeds[fmt.Sprintf("cut after run %d", i)] = chunkRuns(tc.text, i+3)
				}
			}
			for mode, lines := range feeds {
				res := run(reqFor(t, toolsAuto), nil, lines...)
				if res.err != nil || len(res.calls()) != tc.calls {
					t.Fatalf("%s: calls=%d want %d err=%v text=%q", mode, len(res.calls()), tc.calls, res.err, res.text())
				}
				if tc.calls == 0 && res.text() != tc.text {
					t.Fatalf("%s: text=%q want %q", mode, res.text(), tc.text)
				}
			}
		})
	}
}

func TestPipelineFunctionArgumentsMustBeObject(t *testing.T) {
	cases := []struct {
		name  string
		call  string
		valid bool
		args  string
	}{
		{"missing", `{"name":"f"}`, false, ""},
		{"null", `{"name":"f","arguments":null}`, false, ""},
		{"string with trailing text", `{"name":"f","arguments":"{} trailing"}`, false, ""},
		{"string with two objects", `{"name":"f","arguments":"{\"a\":1} {}"}`, false, ""},
		{"string null", `{"name":"f","arguments":"null"}`, false, ""},
		{"object", `{"name":"f","arguments":{}}`, true, `{}`},
		{"stringified object", `{"name":"f","arguments":" {\"a\":1}\n"}`, true, `{"a":1}`},
	}
	bodies := map[string]string{
		"auto":     `{"input":"x","tools":[{"type":"function","name":"f","strict":false}]}`,
		"required": `{"input":"x","tool_choice":"required","tools":[{"type":"function","name":"f","strict":false}]}`,
	}
	for _, tc := range cases {
		for choice, body := range bodies {
			t.Run(tc.name+"/"+choice, func(t *testing.T) {
				text := "<tool_call>" + tc.call + "</tool_call>"
				bytewise := make([]int, 0, len(text))
				for i := 1; i < len(text); i++ {
					bytewise = append(bytewise, i)
				}
				for mode, lines := range map[string][]string{"one chunk": chunkRuns(text), "byte per chunk": chunkRuns(text, bytewise...)} {
					res := run(reqFor(t, body), nil, lines...)
					switch {
					case tc.valid:
						if res.err != nil || len(res.calls()) != 1 || res.calls()[0].Arguments != tc.args {
							t.Fatalf("%s: calls=%+v err=%v", mode, res.calls(), res.err)
						}
					case choice == "auto":
						if res.err != nil || len(res.calls()) != 0 || res.text() != text || res.outcome.Counters.MalformedToolCall != 1 {
							t.Fatalf("%s: text=%q calls=%d outcome=%+v err=%v", mode, res.text(), len(res.calls()), res.outcome, res.err)
						}
					default:
						if code, _ := gatewayCode(res.err); code != CodeToolProtocolError || len(res.calls()) != 0 {
							t.Fatalf("%s: err=%v calls=%d", mode, res.err, len(res.calls()))
						}
					}
				}
			})
		}
	}
}
