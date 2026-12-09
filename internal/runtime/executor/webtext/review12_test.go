package webtext

import (
	"context"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// A short citation marker without its end character at the end of the
// stream is display content: a valid <tool_call> in its body never becomes a
// call, in the direct and the buffered tool modes, however it is cut.
func TestShortUnclosedMarkerAtEOFNeverCalls(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		call     string
		buffered bool
	}{
		{"direct", toolsAuto, `<tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`, false},
		{"buffered", reasoningToolHistory, `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call>`, true},
	} {
		answer := "See " + markerStart + "url" + markerSep + "Title " + tc.call + " tail"
		for _, size := range []int{3, 16, len(answer)} {
			lines := []string{assistantMsg("m1", "", "s1")}
			for _, piece := range runeChunks(answer, size) {
				lines = append(lines, appendLine(piece))
			}
			r := runProc(ProcessorOptions{Request: reqFor(t, tc.body), Buffered: tc.buffered}, append(lines, "data: [DONE]"))
			if r.err != nil || hasCall(r.ops) || opsText(r.ops) != "See " {
				t.Fatalf("%s size=%d: err %v ops %s text %q", tc.name, size, r.err, opKinds(r.ops), opsText(r.ops))
			}
		}
	}
}

// In decision mode the UI cleaner discards an unterminated marker body, so
// the ACTION and give-up decisions never see it; for display only the start
// character is dropped and the body stays visible.
func TestCleanerUnterminatedMarkerBody(t *testing.T) {
	body := "url" + markerSep + "ACTION: exec\n<tool_call>{}</tool_call>"
	long := strings.Repeat("x", maxPendingMarker+10)
	for _, in := range []string{"A " + markerStart + body, "A " + markerStart + body + long} {
		c := uiCleaner{decision: true}
		if got := c.Push(in) + c.Flush(); got != "A " && got != "A" {
			t.Fatalf("decision: cleaned %q", got[:min(len(got), 80)])
		}
		d := uiCleaner{}
		want := strings.TrimRight("A "+body+in[len("A "+markerStart+body):], " ")
		if got := d.Push(in) + d.Flush(); strings.TrimRight(got, " ") != want {
			t.Fatalf("display: cleaned %q", got[:min(len(got), 80)])
		}
	}
	// Decision mode: text after the end character is kept.
	c := uiCleaner{decision: true}
	if got := c.Push("A "+markerStart+"x"+long) + c.Push(markerEnd+" B") + c.Flush(); got != "A  B" {
		t.Fatalf("decision after end: %q", got)
	}
	// Display mode end to end: a short unclosed marker at EOF without tools
	// keeps its body as text.
	r := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"hi"}`)}, []string{
		assistantMsg("m1", "See "+markerStart+"url"+markerSep+"Title tail", "s1"), "data: [DONE]"})
	if r.err != nil || opsText(r.ops) != "See url"+markerSep+"Title tail" {
		t.Fatalf("display stream: err %v text %q", r.err, opsText(r.ops))
	}
}

// R2-4: give-up and announce-only decisions read the minimal marker form. A
// normal answer followed by a navigation list whose search title reads like a
// give-up is delivered after a single send, with the link rendered.
func TestNavlistTitleDoesNotTriggerGiveUp(t *testing.T) {
	const title = "工具不可用，无法继续修改"
	if !IsGiveUp("答案是 42。\n\n- [" + title + "](https://x.test/a)") {
		t.Fatal("the rendered title must look like a give-up for this test")
	}
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		answer := "答案是 42。\n\n" + marker("navlist", "More", "turn1search0")
		h.web.replies = []fakeReply{{body: sseBody(
			searchLine("s1", [3]string{"turn1search0", "https://x.test/a", title}),
			assistantMsg("m1", answer, "gpt-6-t-mini"))}}
		req, opts := h.request(sdktranslator.FormatOpenAI, chatToolHistory, stream)
		var out string
		if stream {
			result, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			var b strings.Builder
			for chunk := range result.Chunks {
				if chunk.Err != nil {
					t.Fatal(chunk.Err)
				}
				b.Write(chunk.Payload)
				b.WriteString("\n")
			}
			out = joinedDeltas(b.String())
		} else {
			resp, err := h.exec.Execute(context.Background(), h.auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			out = string(resp.Payload)
		}
		if h.web.calls() != 1 || !strings.Contains(out, "答案是 42") || !strings.Contains(out, "https://x.test/a") {
			t.Fatalf("stream=%v: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// R2-7: the public input tokens count the client's tool results as
// submitted: two Gemini requests differing only in a long
// functionResponse.response.details (the translator keeps only result)
// report different input tokens in CountTokens and in the response usage.
func TestPublicInputTokensCountGeminiToolResults(t *testing.T) {
	body := func(details string) string {
		return `{"contents":[{"role":"user","parts":[{"text":"fix the bug"}]},` +
			`{"role":"model","parts":[{"functionCall":{"name":"bash","args":{"command":"ls"}}}]},` +
			`{"role":"user","parts":[{"functionResponse":{"name":"bash","response":{"result":"a.py","details":"` + details + `"}}}]}],` +
			`"tools":[{"functionDeclarations":[{"name":"bash","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]}]}`
	}
	geminiTokens := func(payload []byte) int64 {
		for _, path := range []string{"totalTokens", "usageMetadata.promptTokenCount"} {
			if v := gjson.GetBytes(payload, path); v.Exists() {
				return v.Int()
			}
		}
		t.Fatalf("no input tokens: %s", payload)
		return 0
	}
	h := newHarness(t, webTextConfig(defaultCandidate()))
	count := func(payload string) int64 {
		req, opts := h.request(sdktranslator.FormatGemini, payload, false)
		resp, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		return geminiTokens(resp.Payload)
	}
	usage := func(payload string) int64 {
		h.web.replies = []fakeReply{textReply("m1", "Done.")}
		req, opts := h.request(sdktranslator.FormatGemini, payload, false)
		resp, err := h.exec.Execute(context.Background(), h.auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		return geminiTokens(resp.Payload)
	}
	short, long := "ok", strings.Repeat("the build log continues with more lines ", 40)
	base, grown := count(body(short)), count(body(long))
	if grown <= base {
		t.Fatalf("count tokens %d -> %d", base, grown)
	}
	if u0, u1 := usage(body(short)), usage(body(long)); u0 != base || u1 != grown {
		t.Fatalf("usage %d/%d, count %d/%d", u0, u1, base, grown)
	}
}

// R2-2: a message the output shaper still holds (a possible citation label
// line) is text of the open item: the next message gets the separator, and a
// Chat stop sequence "\n\n" cuts there.
func TestSeparatorAfterHeldLabelLine(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		buffered bool
	}{
		{"no tools", `{"input":"hi"}`, false},
		{"direct", toolsAuto, false},
		{"buffered", reasoningToolHistory, true},
	} {
		for _, stop := range [][]string{nil, {"\n\n"}} {
			req := reqFor(t, tc.body)
			req.Stop = stop
			r := runProc(ProcessorOptions{Request: req, Buffered: tc.buffered}, []string{
				assistantMsg("m1", "Sources:", "s1"), assistantMsg("m2", "Report", "s1"), "data: [DONE]"})
			want := "Sources:\n\nReport"
			if stop != nil {
				want = "Sources:"
			}
			if r.err != nil || opsText(r.ops) != want {
				t.Fatalf("%s stop=%q: err %v text %q", tc.name, stop, r.err, opsText(r.ops))
			}
		}
	}
}

// A replace of the whole thoughts array reports the entries not reported
// before: an empty thoughts message replaced by entries with content gives a
// reasoning item with their summaries; a repeated replace or snapshot does
// not report them again.
func TestThoughtsArrayReplaceReportsEntries(t *testing.T) {
	entries := []any{
		map[string]any{"summary": "Plan", "content": "first step", "finished": true},
		map[string]any{"summary": "", "content": "", "finished": true},
	}
	replace := jsonLine(map[string]any{"p": thoughtsPath, "o": "replace", "v": entries})
	grown := jsonLine(map[string]any{"p": thoughtsPath, "o": "replace", "v": append(append([]any{}, entries...),
		map[string]any{"summary": "Check", "content": "second step", "finished": true})})
	lines := []string{thoughtsLine("t1"), replace, replace, grown, thoughtsLine("t1", [2]string{"Plan", "first step"}),
		assistantMsg("m1", "Answer.", "s1"), "data: [DONE]"}
	for _, buffered := range []bool{false, true} {
		r := runProc(ProcessorOptions{Request: reqFor(t, `{"input":"x"}`), Buffered: buffered}, lines)
		if r.err != nil {
			t.Fatal(r.err)
		}
		var texts []string
		for _, op := range r.ops {
			if op.Kind == OpReasoning {
				texts = append(texts, op.Title+":"+op.Text)
			}
		}
		if got := strings.Join(texts, "|"); got != "Plan:first step|Check:second step" {
			t.Fatalf("buffered=%v: reasoning %q ops %s", buffered, got, opKinds(r.ops))
		}
		_, items := buildOutput(r.ops, true)
		if itemTypes(items) != "reasoning,message/final_answer" || items[0].Get("summary.#").Int() != 2 ||
			items[0].Get("summary.0.text").String() == "" {
			t.Fatalf("buffered=%v: items %s", buffered, gjson.Parse("["+items[0].Raw+"]").Raw)
		}
		payload, _ := BuildNonStreamWith(ResponseOptions{Model: "m", Summaries: true}, r.ops, false)
		if gjson.GetBytes(payload, "response.output.0.summary.#").Int() != 2 {
			t.Fatalf("buffered=%v: non-stream %s", buffered, payload)
		}
	}
}
