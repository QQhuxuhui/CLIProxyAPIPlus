package webtext

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// thoughtsLine adds an assistant thoughts message; entries are
// {summary, content} pairs.
func thoughtsLine(id string, entries ...[2]string) string {
	list := make([]any, 0, len(entries))
	for _, e := range entries {
		list = append(list, map[string]any{"summary": e[0], "content": e[1], "chunks": []any{}, "finished": true})
	}
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content": map[string]any{"content_type": "thoughts", "thoughts": list},
		"status":  "finished_successfully", "metadata": map[string]any{},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

// recapLine adds a reasoning_recap message.
func recapLine(id string) string {
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content": map[string]any{"content_type": "reasoning_recap", "content": "Thought for 3s"},
		"status":  "finished_successfully", "metadata": map[string]any{},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

// channelMsg adds a visible assistant message on an upstream channel.
func channelMsg(id, channel, text string) string {
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all", "channel": channel,
		"content": map[string]any{"content_type": "text", "parts": []any{text}},
		"status":  "in_progress", "metadata": map[string]any{"model_slug": "gpt-6-t-mini"},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

// searchLine adds a web.run tool message with search results; refs are
// {ref, url, title} triples with ref like "turn1search0".
func searchLine(id string, refs ...[3]string) string {
	var entries []any
	for _, r := range refs {
		var turn, index int
		var typ string
		if _, errScan := fmtSscanRef(r[0], &turn, &typ, &index); errScan != nil {
			panic(errScan)
		}
		entries = append(entries, map[string]any{"type": "search_result", "url": r[1], "title": r[2],
			"ref_id": map[string]any{"turn_index": turn, "ref_type": typ, "ref_index": index}})
	}
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "tool"}, "recipient": "all",
		"content": map[string]any{"content_type": "text", "parts": []any{""}},
		"status":  "finished_successfully",
		"metadata": map[string]any{"search_result_groups": []any{
			map[string]any{"type": "search_result_group", "entries": entries},
		}},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

// fmtSscanRef parses "turn<turn><type><index>".
func fmtSscanRef(ref string, turn *int, typ *string, index *int) (int, error) {
	rest := strings.TrimPrefix(ref, "turn")
	i := 0
	for i < len(rest) && rest[i] >= '0' && rest[i] <= '9' {
		*turn = *turn*10 + int(rest[i]-'0')
		i++
	}
	j := i
	for j < len(rest) && (rest[j] < '0' || rest[j] > '9') {
		j++
	}
	*typ = rest[i:j]
	for k := j; k < len(rest); k++ {
		*index = *index*10 + int(rest[k]-'0')
	}
	return 3, nil
}

// captureLines reads the data lines of a testdata capture.
func captureLines(t *testing.T, name string) []string {
	t.Helper()
	f, errOpen := os.Open(filepath.Join("testdata", name))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	var out []string
	for sc.Scan() {
		if line := sc.Text(); strings.HasPrefix(line, "data:") {
			out = append(out, line)
		}
	}
	return out
}

type procRun struct {
	ops      []Op
	releases [][]Op
	outcome  *Outcome
	err      error
	proc     *Processor
	dec      *Decoder
}

// runProc feeds lines through the decoder and processor like the executor.
func runProc(opts ProcessorOptions, lines []string) procRun {
	if opts.NewCallID == nil {
		opts.NewCallID = callIDs()
	}
	if opts.GatewayStatus == 0 {
		opts.GatewayStatus = 529
	}
	p := NewProcessor(opts)
	d := NewDecoder()
	var r procRun
	for _, line := range lines {
		released, stop := feed(d, p, line)
		if len(released) > 0 {
			r.releases = append(r.releases, released)
		}
		r.ops = append(r.ops, released...)
		if stop {
			break
		}
	}
	more, outcome, err := p.Finish(nil)
	r.ops = append(r.ops, more...)
	r.outcome, r.err, r.proc, r.dec = outcome, err, p, d
	return r
}

// buildOutput renders ops through a streaming builder and returns the lines
// and the terminal output items.
func buildOutput(ops []Op, summaries bool) ([][]byte, []gjson.Result) {
	b := NewResponseBuilderWith(ResponseOptions{Model: "m", InputTokens: 1, Summaries: summaries, Chunk: true})
	lines := streamLines(b, ops, false)
	return lines, eventData(lines[len(lines)-1]).Get("response.output").Array()
}

func itemTypes(items []gjson.Result) string {
	var parts []string
	for _, it := range items {
		typ := it.Get("type").String()
		if typ == "message" {
			typ += "/" + it.Get("phase").String()
		}
		parts = append(parts, typ)
	}
	return strings.Join(parts, ",")
}

// The decoder reports thoughts entries with content as reasoning text,
// status-only entries and recaps as seen, and never as visible text.
func TestDecoderThoughtsEvents(t *testing.T) {
	d := NewDecoder()
	var reasoning []Event
	seen := 0
	var text strings.Builder
	for _, line := range captureLines(t, "reasoning/thoughts_puzzle.sse") {
		for _, ev := range d.FeedLine(line) {
			switch ev.Kind {
			case EventReasoning:
				reasoning = append(reasoning, ev)
			case EventReasoningSeen:
				seen++
			case EventTextDelta:
				text.WriteString(ev.Text)
			}
		}
	}
	if len(reasoning) != 1 || reasoning[0].Title != "计算排列数量" || !strings.HasPrefix(reasoning[0].Text, "我会用指数生成函数计数") {
		t.Fatalf("reasoning = %+v", reasoning)
	}
	// Status entries (empty first entry, the appended past-tense repeat and
	// the last status) plus the recap.
	if seen != 4 {
		t.Fatalf("seen = %d", seen)
	}
	if strings.Contains(text.String(), "指数生成函数计数") || !strings.HasPrefix(text.String(), "The exact count") {
		t.Fatalf("visible text = %q", text.String())
	}
}

// Interleaved capture (commentary, search, thoughts, recap, final) in direct
// streaming: items follow arrival order, phases come from the channel at
// output_item.added, no separator joins the messages of different items, and
// reasoning waits for the first text to commit.
func TestReasoningInterleavedDirectStream(t *testing.T) {
	lines := captureLines(t, "citations/cite_web-gpt_3.sse")
	r := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"最近一周 NVIDIA 股价走势如何？列出来源。"}`)}, lines)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := opKinds(r.ops); got != "STSST" {
		t.Fatalf("ops = %s", got)
	}
	if len(r.releases) == 0 || opKinds(r.releases[0]) != "ST" {
		t.Fatalf("first release = %s (reasoning must wait for the commit)", opKinds(r.releases[0]))
	}
	out, items := buildOutput(r.ops, false)
	if got := itemTypes(items); got != "reasoning,message/commentary,reasoning,message/final_answer" {
		t.Fatalf("items = %s", got)
	}
	commentary := items[1].Get("content.0.text").String()
	if commentary != "我按最近一个完整交易周并结合今天盘中价格来看：NVDA 这一周是明显的下跌走势，周五和周一跌幅尤其大。我也核对了历史日线与当日行情。" {
		t.Fatalf("commentary = %q", commentary)
	}
	final := items[3].Get("content.0.text").String()
	if !strings.HasPrefix(final, "# NVIDIA 最近一周股价走势") || strings.Contains(final, "") {
		t.Fatalf("final = %q", final)
	}
	// Event order: each item is added and done before the next one opens,
	// with phases at output_item.added and increasing output_index.
	var seq []string
	for _, line := range out {
		ev := eventData(line)
		switch ev.Get("type").String() {
		case "response.output_item.added":
			seq = append(seq, "+"+ev.Get("item.type").String()+ev.Get("item.phase").String()+":"+ev.Get("output_index").String())
		case "response.output_item.done":
			seq = append(seq, "-"+ev.Get("item.type").String()+":"+ev.Get("output_index").String())
		}
	}
	if got := strings.Join(seq, " "); got != "+reasoning:0 -reasoning:0 +messagecommentary:1 -message:1 +reasoning:2 -reasoning:2 +messagefinal_answer:3 -message:3" {
		t.Fatalf("items events = %s", got)
	}

	// Non-stream (buffered): the same output.
	nb := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`), Buffered: true}, lines)
	payload, _ := BuildNonStream("m", 1, nb.ops, false)
	nsItems := gjson.GetBytes(payload, "response.output").Array()
	if itemTypes(nsItems) != itemTypes(items) || nsItems[1].Get("content.0.text").String() != commentary || nsItems[3].Get("content.0.text").String() != final {
		t.Fatalf("non-stream output = %s", gjson.GetBytes(payload, "response.output").Raw)
	}
}

const reasoningToolHistory = `{"input":[{"role":"user","content":"look up NVIDIA"},` +
	`{"type":"function_call","call_id":"call_1","name":"bash","arguments":"{\"command\":\"ls\"}"},` +
	`{"type":"function_call_output","call_id":"call_1","output":"a.py"}],` +
	`"tools":[{"type":"function","name":"bash","strict":false,"parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]}`

// Buffered <tool_call> (history calls): the replay keeps reasoning in place.
func TestReasoningInterleavedBufferedToolCall(t *testing.T) {
	req := reqFor(t, reasoningToolHistory)
	if !req.BufferedTools() {
		t.Fatal("request must use the buffered tool mode")
	}
	lines := captureLines(t, "citations/cite_web-gpt_3.sse")
	r := runProc(ProcessorOptions{Request: req, Buffered: true}, lines)
	if r.err != nil {
		t.Fatal(r.err)
	}
	direct := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`)}, lines)
	_, items := buildOutput(r.ops, false)
	_, want := buildOutput(direct.ops, false)
	if itemTypes(items) != "reasoning,message/commentary,reasoning,message/final_answer" {
		t.Fatalf("items = %s", itemTypes(items))
	}
	for i := range want {
		if items[i].Get("content.0.text").String() != want[i].Get("content.0.text").String() {
			t.Fatalf("item %d text differs:\n%q\n%q", i, items[i].Get("content.0.text").String(), want[i].Get("content.0.text").String())
		}
	}
}

// R3-1: the interleaved capture (with web.run calls) under ACTION goes to
// the fallback and emits nothing of the first reply.
func TestReasoningActionCaptureFallsBack(t *testing.T) {
	r := runProc(ProcessorOptions{Request: actionReq(t, ""), Buffered: true}, captureLines(t, "citations/cite_web-gpt_3.sse"))
	if !isActionUnresolved(r.err) || len(r.ops) != 0 {
		t.Fatalf("err %v ops %s", r.err, opKinds(r.ops))
	}
}

// Synthetic interleaved ACTION reply: the call takes the place of the
// message it was parsed from.
func TestReasoningActionCallPlacement(t *testing.T) {
	lines := []string{
		thoughtsLine("t1", [2]string{"Plan", "Look at the files."}),
		channelMsg("m1", "commentary", "Checking the repo."),
		thoughtsLine("t2", [2]string{"Decide", "Run ls."}),
		channelMsg("m2", "final", validLsAction),
		recapLine("r1"),
		"data: [DONE]",
	}
	r := runProc(ProcessorOptions{Request: actionReq(t, ""), Buffered: true}, lines)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := opKinds(r.ops); got != "RRCS" {
		t.Fatalf("ops = %s", got)
	}
	_, items := buildOutput(r.ops, true)
	if itemTypes(items) != "reasoning,function_call,reasoning" || len(items[0].Get("summary").Array()) != 2 ||
		items[0].Get("summary.1.text").String() != "**Decide**\n\nRun ls." || len(items[2].Get("summary").Array()) != 0 {
		t.Fatalf("output = %v", items)
	}

	// The same reply as ACTION plain text: reasoning around the text.
	text := []string{
		thoughtsLine("t1", [2]string{"Plan", "Answer directly."}),
		channelMsg("m1", "final", "The answer is 4."),
		recapLine("r1"),
		"data: [DONE]",
	}
	r = runProc(ProcessorOptions{Request: actionReq(t, ""), Buffered: true}, text)
	if r.err != nil || opKinds(r.ops) != "RTS" {
		t.Fatalf("text reply: err %v ops %s", r.err, opKinds(r.ops))
	}
}

// R3-4: reasoning A, a finished built-in command, reasoning B: the rewrite
// keeps the command's place (A, call, B).
func TestReasoningRewritePlacement(t *testing.T) {
	req := actionReq(t, "")
	lines := []string{
		thoughtsLine("t1", [2]string{"A", "first"}),
		finishedMsg("x1", "container.exec", "code", "ls -la"),
		thoughtsLine("t2", [2]string{"B", "second"}),
		"data: [DONE]",
	}
	r := runProc(ProcessorOptions{Request: req, Buffered: true}, lines)
	if !isActionUnresolved(r.err) || skipsExecRewrite(r.err) || len(r.ops) != 0 {
		t.Fatalf("err %v ops %s", r.err, opKinds(r.ops))
	}
	cmds := r.dec.ContainerExecCommands()
	call, msgID := rewriteContainerExec(req.Tools, cmds, callIDs())
	if call == nil || msgID != "x1" {
		t.Fatalf("rewrite = %v %q", call, msgID)
	}
	ops := r.proc.PlaceRewrite(call, msgID)
	if opKinds(ops) != "RCR" || ops[0].Title != "A" || ops[2].Title != "B" {
		t.Fatalf("ops = %+v", ops)
	}
	if got := opKinds(r.proc.PlaceRewrite(call, "unknown")); got != "RRC" {
		t.Fatalf("unknown id = %s", got)
	}
}

// R2-3: a reply with reasoning only keeps the empty response handling: no
// output, nothing produced (the send is refunded as before).
func TestReasoningOnlyReply(t *testing.T) {
	r := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`)}, []string{
		thoughtsLine("t1", [2]string{"Plan", "Thinking."}), recapLine("r1"), "data: [DONE]",
	})
	if r.err == nil || len(r.ops) != 0 || r.proc.Produced() || r.proc.Committed() {
		t.Fatalf("err %v ops %s produced %v", r.err, opKinds(r.ops), r.proc.Produced())
	}
	if code, _ := gwCode(t, r.err); code != NewEmptyResponse(529, false).Code {
		t.Fatalf("code = %s", code)
	}
	// Abnormal end: unchanged failure, reasoning discarded.
	r = runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`)}, []string{thoughtsLine("t1", [2]string{"Plan", "Thinking."})})
	if _, ok := r.err.(*UpstreamFailure); !ok || len(r.ops) != 0 {
		t.Fatalf("abnormal end: err %v ops %s", r.err, opKinds(r.ops))
	}
	// Buffered ToolCall reply with reasoning only: unchanged handling too.
	r = runProc(ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, []string{
		thoughtsLine("t1", [2]string{"Plan", "Thinking."}), "data: [DONE]",
	})
	if r.err == nil || len(r.ops) != 0 || r.proc.Produced() {
		t.Fatalf("buffered: err %v ops %s", r.err, opKinds(r.ops))
	}
}

// Finish and BuildNonStream with reasoning items: no panic, 0 tokens.
func TestBuilderReasoningItems(t *testing.T) {
	ops := []Op{{Kind: OpReasoningSeen}, {Kind: OpReasoning, Title: "T", Text: "x"}}
	for _, summaries := range []bool{false, true} {
		b := NewResponseBuilderWith(ResponseOptions{Model: "m", InputTokens: 3, Summaries: summaries})
		lines := streamLines(b, ops, false)
		out := eventData(lines[len(lines)-1]).Get("response")
		if out.Get("output.#").Int() != 1 || out.Get("output.0.type").String() != "reasoning" || b.Usage().OutputTokens != 0 ||
			out.Get("output.0.encrypted_content").Exists() || out.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 {
			t.Fatalf("summaries=%v: %s", summaries, out.Raw)
		}
		hasSummaryEvents := false
		for _, line := range lines {
			if strings.HasPrefix(eventData(line).Get("type").String(), "response.reasoning_summary") {
				hasSummaryEvents = true
			}
		}
		if hasSummaryEvents != summaries || (out.Get("output.0.summary.#").Int() == 1) != summaries {
			t.Fatalf("summaries=%v: events %v output %s", summaries, hasSummaryEvents, out.Get("output.0").Raw)
		}
		payload, usage := BuildNonStreamWith(ResponseOptions{Model: "m", InputTokens: 3, Summaries: summaries}, ops, false)
		if gjson.GetBytes(payload, "response.output.0.type").String() != "reasoning" || usage.OutputTokens != 0 {
			t.Fatalf("non-stream: %s", payload)
		}
	}
	// R2-1: non-stream builds for other targets merge the entries.
	two := []Op{{Kind: OpReasoning, Title: "A", Text: "one"}, {Kind: OpReasoning, Title: "B", Text: "two"}, {Kind: OpText, Text: "ok"}}
	merged, _ := BuildNonStreamWith(ResponseOptions{Model: "m", Summaries: true, MergeSummaries: true}, two, false)
	if gjson.GetBytes(merged, "response.output.0.summary.#").Int() != 1 || gjson.GetBytes(merged, "response.output.0.summary.0.text").String() != "**A**\n\none\n\n**B**\n\ntwo" {
		t.Fatalf("merged = %s", merged)
	}
	parts, _ := BuildNonStreamWith(ResponseOptions{Model: "m", Summaries: true}, two, false)
	if gjson.GetBytes(parts, "response.output.0.summary.#").Int() != 2 {
		t.Fatalf("responses parts = %s", parts)
	}
}

// thinkingReply is an upstream reply with two reasoning entries, a status
// entry, a recap and the answer.
func thinkingReply() fakeReply {
	return fakeReply{body: sseBody(
		thoughtsLine("t1", [2]string{"Checking", "First idea."}, [2]string{"已搜索 2 个网站", ""}),
		thoughtsLine("t2", [2]string{"Deciding", "Second idea."}),
		recapLine("r1"),
		channelMsg("m1", "final", "Hello world"),
	)}
}

// R3-6 and the translator check: summaries follow the client's own request;
// Chat and Claude receive both texts when asked and no empty reasoning or
// thinking block otherwise.
func TestReasoningSummaryIntentAcrossFormats(t *testing.T) {
	cases := []struct {
		name    string
		source  sdktranslator.Format
		payload string
		want    bool
	}{
		{"chat-effort", sdktranslator.FormatOpenAI, `{"model":"gpt-6-web","reasoning_effort":"high","messages":[{"role":"user","content":"Say hello"}]}`, true},
		{"chat-plain", sdktranslator.FormatOpenAI, chatHello, false},
		{"claude-summarized", sdktranslator.FormatClaude, `{"model":"gpt-6-web","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048,"display":"summarized"},"messages":[{"role":"user","content":"Say hello"}]}`, true},
		{"claude-omitted", sdktranslator.FormatClaude, `{"model":"gpt-6-web","max_tokens":4096,"thinking":{"type":"enabled","budget_tokens":2048,"display":"omitted"},"messages":[{"role":"user","content":"Say hello"}]}`, false},
		{"responses-auto", sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-web","input":"Say hello","reasoning":{"summary":"auto"}}`, true},
		{"responses-plain", sdktranslator.FormatOpenAIResponse, responsesHello, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.replies = []fakeReply{thinkingReply()}
			text, err, _ := h.stream(t, tc.source, tc.payload)
			if err != nil {
				t.Fatalf("stream: %v", err)
			}
			streamed := reasoningText(tc.source, text)
			resp, errExec := h.execute(t, tc.source, tc.payload)
			if errExec != nil {
				t.Fatalf("execute: %v", errExec)
			}
			nonStream := reasoningText(tc.source, string(resp.Payload))
			for _, got := range []string{streamed, nonStream} {
				has := strings.Contains(got, "First idea.") && strings.Contains(got, "Second idea.")
				if has != tc.want || (!tc.want && strings.TrimSpace(got) != "") {
					t.Fatalf("reasoning text %q (want summaries %v)\nstream:\n%s\nnon-stream: %s", got, tc.want, text, resp.Payload)
				}
			}
			if tc.source == sdktranslator.FormatOpenAIResponse {
				if !strings.Contains(string(resp.Payload), `"type":"reasoning"`) {
					t.Fatalf("reasoning item missing: %s", resp.Payload)
				}
			}
			if !strings.Contains(joinedDeltas(text), "Hello world") {
				t.Fatalf("answer missing:\n%s", text)
			}
		})
	}
}

// reasoningText extracts the reasoning text a client sees, stream or
// non-stream, for Chat, Claude and Responses.
func reasoningText(source sdktranslator.Format, text string) string {
	var b strings.Builder
	for _, p := range dataPayloads(text) {
		switch source {
		case sdktranslator.FormatOpenAI:
			b.WriteString(p.Get("choices.0.delta.reasoning_content").String())
			b.WriteString(p.Get("choices.0.message.reasoning_content").String())
		case sdktranslator.FormatClaude:
			if p.Get("delta.type").String() == "thinking_delta" {
				b.WriteString(p.Get("delta.thinking").String())
			}
			if p.Get("content_block.type").String() == "thinking" {
				b.WriteString("<block>")
			}
			for _, c := range p.Get("content").Array() {
				if c.Get("type").String() == "thinking" {
					b.WriteString("<block>" + c.Get("thinking").String())
				}
			}
		default:
			if p.Get("type").String() == "response.reasoning_summary_text.delta" {
				b.WriteString(p.Get("delta").String())
			}
			for _, it := range p.Get("output").Array() {
				for _, s := range it.Get("summary").Array() {
					b.WriteString(s.Get("text").String())
				}
			}
		}
	}
	return b.String()
}

// An admin payload rule that adds a summary does not make the client ask for
// one (R3-6).
func TestReasoningSummaryIgnoresPayloadRule(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.cfg.Payload.Override = []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: "*"}}, Params: map[string]any{"reasoning.summary": "auto"}}}
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, responsesHello, true)
	p, errPrepare := h.exec.prepare(t.Context(), req, opts)
	if errPrepare != nil {
		t.Fatal(errPrepare)
	}
	if gjson.GetBytes(p.body, "reasoning.summary").String() != "auto" {
		t.Fatalf("payload rule not applied: %s", p.body)
	}
	if p.summaries {
		t.Fatal("summary intent must come from the client request")
	}
	h.web.replies = []fakeReply{thinkingReply()}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, responsesHello)
	if err != nil || strings.Contains(text, "reasoning_summary") || strings.Contains(text, "First idea.") {
		t.Fatalf("err %v\n%s", err, text)
	}
}

// R3-2: output budget exhaustion with visible text keeps the reasoning item
// before the cut in the incomplete terminal; reasoning_tokens stays 0.
func TestReasoningKeptInIncompleteTerminal(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{{body: sseBody(
		thoughtsLine("t1", [2]string{"Plan", "Write long."}),
		channelMsg("m1", "final", strings.Repeat("The sea is wide and deep. ", 40)),
	)}}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, `{"model":"gpt-6-web","input":"Write about the sea.","max_output_tokens":16}`)
	if err != nil {
		t.Fatal(err)
	}
	var terminal gjson.Result
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.incomplete" {
			terminal = p.Get("response")
		}
	}
	if !terminal.Exists() || itemTypes(terminal.Get("output").Array()) != "reasoning,message/final_answer" ||
		terminal.Get("output.1.status").String() != "incomplete" || terminal.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 ||
		terminal.Get("incomplete_details.reason").String() != "max_output_tokens" {
		t.Fatalf("terminal = %s\n%s", terminal.Raw, text)
	}
}

// R3-4 end to end and the discarded first reply: the rewrite keeps the
// reasoning around the call; a reply discarded for the reminder retry
// contributes no reasoning.
func TestReasoningActionExecutor(t *testing.T) {
	payload := `{"model":"gpt-6-web","input":"list the files","reasoning":{"summary":"auto"},` + actionExecTools + `}`
	h := actionHarness(t)
	h.web.replies = []fakeReply{{body: sseBody(
		thoughtsLine("t1", [2]string{"A", "first"}),
		finishedMsg("x1", "container.exec", "code", "ls -la"),
		thoughtsLine("t2", [2]string{"B", "second"}),
	)}}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, payload)
	if err != nil {
		t.Fatal(err)
	}
	terminal := gjson.Result{}
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.completed" {
			terminal = p.Get("response")
		}
	}
	items := terminal.Get("output").Array()
	if itemTypes(items) != "reasoning,function_call,reasoning" || items[0].Get("summary.0.text").String() != "**A**\n\nfirst" ||
		items[2].Get("summary.0.text").String() != "**B**\n\nsecond" || h.web.calls() != 1 {
		t.Fatalf("output = %s", terminal.Get("output").Raw)
	}

	h = actionHarness(t)
	h.web.replies = []fakeReply{
		{body: sseBody(thoughtsLine("t1", [2]string{"A", "first"}), channelMsg("m1", "final", "ACTION: exec_command\n```json\n{\"cmd\":\n```"))},
		actionReply("Retrying.\n\n" + validLsAction),
	}
	resp, errExec := h.execute(t, sdktranslator.FormatOpenAIResponse, payload)
	if errExec != nil {
		t.Fatal(errExec)
	}
	if got := itemTypes(gjson.GetBytes(resp.Payload, "output").Array()); got != "function_call" || h.web.calls() != 2 {
		t.Fatalf("retry output = %s (calls %d)", got, h.web.calls())
	}
}
