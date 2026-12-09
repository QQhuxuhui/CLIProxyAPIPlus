package webtext

import (
	"context"
	"strings"
	"testing"
	"time"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// An announce-only reply (D14) that also ran a rewritable built-in
// container.exec goes to the reminder retry: the built-in command is never
// delivered as a client call.
func TestAnnounceOnlySkipsContainerExecRewrite(t *testing.T) {
	const builtin = `bash -lc 'rm -rf BUILTIN_MARKER'`
	first := fakeReply{body: sseBody(
		finishedMsg("x1", "container.exec", "code", builtin),
		msgLine("t1", "tool", "all", "execution_output", "ok", ""),
		assistantMsg("m2", "我先运行测试。", "gpt-6-t-mini"),
	)}
	for _, stream := range []bool{false, true} {
		h := actionHarness(t)
		before := Snapshot().Counters
		h.web.replies = []fakeReply{first, actionReply(validLsAction)}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory)
		if strings.Contains(out, "BUILTIN_MARKER") || !strings.Contains(out, `\"ls\"`) {
			t.Fatalf("stream=%v: built-in command delivered or retry call missing:\n%s", stream, out)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), actionRetryReminder) {
			t.Fatalf("stream=%v: posts %d, reminder missing", stream, len(bodies))
		}
		if after := Snapshot().Counters; after.ActionRewriteExec != before.ActionRewriteExec {
			t.Fatalf("stream=%v: rewrite counter moved", stream)
		}
	}
}

// A batch frame without "p" after a search metadata update is a batch, not
// search metadata: its text append and status update are applied.
func TestDecoderBatchAfterSearchMetadata(t *testing.T) {
	meta := jsonLine(map[string]any{"p": "/message/metadata/search_result_groups", "o": "append", "v": []any{
		map[string]any{"type": "search_result_group", "domain": "x.test", "entries": []any{}},
	}})
	batch := jsonLine(map[string]any{"v": []any{
		map[string]any{"p": visiblePartPath, "o": "append", "v": " world"},
		map[string]any{"p": "/message/status", "o": "replace", "v": "finished_successfully"},
	}})
	events := decodeAll(assistantMsg("m1", "", ""), appendLine("hello"), meta, batch, "data: [DONE]")
	if got := visibleText(events); got != "hello world" {
		t.Fatalf("text = %q", got)
	}
	r := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`)}, []string{assistantMsg("m1", "", ""), appendLine("hello"), meta, batch, "data: [DONE]"})
	if r.err != nil || opsText(r.ops) != "hello world" {
		t.Fatalf("processor: err %v text %q", r.err, opsText(r.ops))
	}
}

// A <tool_call> inside a citation marker's own title is display content: it
// never becomes a call (direct and buffered <tool_call> modes).
func TestCitationMarkerTitleIsNotACall(t *testing.T) {
	for _, tc := range []struct {
		name string
		opts ProcessorOptions
		call string
	}{
		{"direct", ProcessorOptions{Request: reqFor(t, toolsAuto)}, `<tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`},
		{"buffered", ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call>`},
	} {
		answer := "See " + marker("url", "Title "+tc.call, "https://x.test/a") + " done."
		for _, chunked := range []bool{false, true} {
			lines := []string{assistantMsg("m1", answer, "s1"), "data: [DONE]"}
			if chunked {
				cut := strings.Index(answer, "<tool_call>") + 4
				lines = []string{assistantMsg("m1", "", "s1"), appendLine(answer[:cut]), appendLine(answer[cut:]), "data: [DONE]"}
			}
			r := runProc(tc.opts, lines)
			if r.err != nil || hasCall(r.ops) {
				t.Fatalf("%s chunked=%v: err %v ops %+v", tc.name, chunked, r.err, r.ops)
			}
			if got := opsText(r.ops); !strings.HasPrefix(got, "See [Title ") || !strings.HasSuffix(got, "](https://x.test/a) done.") {
				t.Fatalf("%s chunked=%v: text %q", tc.name, chunked, got)
			}
		}
	}
	// A real call after a marker is still found.
	r := runProc(ProcessorOptions{Request: reqFor(t, toolsAuto)}, []string{
		assistantMsg("m1", "See "+marker("cite", "turn1search0")+` <tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`, "s1"), "data: [DONE]"})
	if r.err != nil || !hasCall(r.ops) {
		t.Fatalf("call after marker: err %v ops %+v", r.err, r.ops)
	}
}

// An ACTION reply without an action delivers each plain message at its own
// timeline position: commentary A, the reasoning, then final B.
func TestActionPlainTextKeepsMessageOrder(t *testing.T) {
	lines := []string{
		channelMsg("m1", "commentary", "Looking at the code."),
		thoughtsLine("t1", [2]string{"Plan", "consider the options"}),
		channelMsg("m2", "final", "The answer is 42."),
		"data: [DONE]",
	}
	r := runProc(ProcessorOptions{Request: actionReq(t, ""), Buffered: true}, lines)
	if r.err != nil {
		t.Fatal(r.err)
	}
	if got := opKinds(r.ops); got != "TRT" {
		t.Fatalf("ops %s: %+v", got, r.ops)
	}
	var texts, phases []string
	for _, op := range r.ops {
		if op.Kind == OpText {
			texts = append(texts, op.Text)
			phases = append(phases, op.Phase)
		}
	}
	if strings.Join(texts, "|") != "Looking at the code.|The answer is 42." || strings.Join(phases, "|") != "commentary|final_answer" {
		t.Fatalf("texts %q phases %q", texts, phases)
	}
	_, items := buildOutput(r.ops, true)
	if len(items) != 3 || items[0].Get("phase").String() != "commentary" || items[1].Get("type").String() != "reasoning" ||
		items[2].Get("phase").String() != "final_answer" || items[2].Get("content.0.text").String() != "The answer is 42." {
		t.Fatalf("items %v", items)
	}
}

// The public input tokens come from the client's request: an admin payload
// instructions override and the compaction summary prefix do not count.
func TestPublicInputTokensIgnoreAdminRulesAndProxyText(t *testing.T) {
	count := func(h *harness, payload string) int64 {
		t.Helper()
		req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, false)
		resp, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"usage.input_tokens", "response.usage.input_tokens", "input_tokens"} {
			if v := gjson.GetBytes(resp.Payload, path); v.Exists() {
				return v.Int()
			}
		}
		t.Fatalf("no input tokens: %s", resp.Payload)
		return 0
	}
	const plain = `{"model":"gpt-6-web","instructions":"Be brief.","input":"hello there"}`
	h := newHarness(t, webTextConfig(defaultCandidate()))
	base := count(h, plain)
	h.cfg.Payload = overrideRule(map[string]any{"instructions": strings.Repeat("admin override text ", 50)})
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, plain, false)
	p, err := h.exec.prepare(context.Background(), req, opts)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(p.body), "admin override") {
		t.Fatalf("payload rule not applied: %s", p.body)
	}
	want, _, _ := Measure([]string{"Be brief.", "hello there"})
	if got := count(h, plain); base == 0 || got != base || got != int64(want) || p.inputTokens != want {
		t.Fatalf("base %d with rule %d prepared %d want %d", base, got, p.inputTokens, want)
	}
	h.web.replies = []fakeReply{textReply("m1", "hi")}
	if got := responsesInputTokens(t, runOnce(t, h, false, sdktranslator.FormatOpenAIResponse, plain), false); got != int64(want) {
		t.Fatalf("usage input_tokens %d want %d", got, want)
	}

	h = newHarness(t, webTextConfig(defaultCandidate()))
	compaction := `{"model":"gpt-6-web","input":[{"type":"compaction_summary","summary":"old work"},{"role":"user","content":"continue"}]}`
	want, _, _ = Measure([]string{"old work", "continue"})
	if got := count(h, compaction); got != int64(want) {
		t.Fatalf("compaction input tokens %d want %d", got, want)
	}
}

// The citation label check is bounded per character: a very long line that
// could start a label ('-' decoration) is shaped in linear time and kept.
func TestLongDecorationLineIsLinear(t *testing.T) {
	line := strings.Repeat("-", 100000)
	start := time.Now()
	c := uiCleaner{}
	var out strings.Builder
	for i := 0; i < len(line); i += 1000 {
		out.WriteString(c.Push(line[i : i+1000]))
	}
	out.WriteString(c.Push("\nnext"))
	out.WriteString(c.Flush())
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shaping a 100k-character line took %v", elapsed)
	}
	if out.String() != line+"\nnext" {
		t.Fatalf("text changed: len %d", out.Len())
	}
	var s outShaper
	var b strings.Builder
	s.write(&b, line)
	b.WriteString(s.flush())
	if b.String() != line {
		t.Fatalf("shaper changed the line: len %d", b.Len())
	}
	// A short label line is still recognised.
	got := cleanAll(nil, "Sources: "+marker("cite", "turn1search0")+"\nok")
	if got != "ok" {
		t.Fatalf("label line: %q", got)
	}
}
