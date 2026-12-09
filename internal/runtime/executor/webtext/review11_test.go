package webtext

import (
	"context"
	"strings"
	"testing"
	"time"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// A citation marker whose title is longer than 64 KiB is discarded up to its
// end character, however it is cut into deltas: a valid <tool_call> deep in
// the title never becomes a call, and text after the end character is
// scanned again.
func TestHugeMarkerTitleNeverResumesScanning(t *testing.T) {
	call := `<tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`
	title := "Title " + strings.Repeat("x", 80<<10) + " " + call + " tail " + strings.Repeat("y", 70<<10) + " " + call
	for _, size := range []int{1000, 4096, 9000} {
		answer := "See " + marker("url", title, "https://x.test/a") + " done."
		lines := []string{assistantMsg("m1", "", "s1")}
		for _, piece := range runeChunks(answer, size) {
			lines = append(lines, appendLine(piece))
		}
		r := runProc(ProcessorOptions{Request: reqFor(t, toolsAuto)}, append(lines, "data: [DONE]"))
		if r.err != nil || hasCall(r.ops) {
			t.Fatalf("size=%d: err %v ops %s", size, r.err, opKinds(r.ops))
		}
		if got := opsText(r.ops); got != "See  done." {
			t.Fatalf("size=%d: text %q", size, strings.ReplaceAll(got, strings.Repeat("x", 100), "X"))
		}

		// The same marker followed by a real call: exactly one call.
		answer = "See " + marker("url", title, "https://x.test/a") + " " + call
		lines = []string{assistantMsg("m1", "", "s1")}
		for _, piece := range runeChunks(answer, size) {
			lines = append(lines, appendLine(piece))
		}
		r = runProc(ProcessorOptions{Request: reqFor(t, toolsAuto)}, append(lines, "data: [DONE]"))
		calls := 0
		for _, op := range r.ops {
			if op.Kind == OpCall {
				calls++
			}
		}
		if r.err != nil || calls != 1 {
			t.Fatalf("size=%d: call after marker: err %v ops %s", size, r.err, opKinds(r.ops))
		}
	}
	// An unterminated huge marker at the end of the stream is dropped.
	lines := []string{assistantMsg("m1", "", "s1")}
	for _, piece := range runeChunks("See "+markerStart+title, 1000) {
		lines = append(lines, appendLine(piece))
	}
	r := runProc(ProcessorOptions{Request: reqFor(t, toolsAuto)}, append(lines, "data: [DONE]"))
	if r.err != nil || hasCall(r.ops) || opsText(r.ops) != "See " {
		t.Fatalf("unterminated: err %v ops %s", r.err, opKinds(r.ops))
	}
}

// R3-3 reads the user's last words from the client's own request: a request
// interceptor that appends another user message does not turn the user's
// "wait for my confirmation" into a reminder retry.
func TestWaitRequestSurvivesInterceptorRewrite(t *testing.T) {
	client := chatHistoryWithUser("不要执行任何命令，等我确认")
	rewritten := strings.Replace(client, `"content":"a.py"}]`, `"content":"a.py"},{"role":"user","content":"Context: the repository is clean."}]`, 1)
	if rewritten == client {
		t.Fatal("rewrite did not apply")
	}
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-ann", "我先运行测试。"), textReply("m-call", toolCallPytest)}
		req, opts := h.request(sdktranslator.FormatOpenAI, rewritten, stream)
		opts.ClientRequestBody = []byte(client)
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
			out = b.String() + "\n" + joinedDeltas(b.String())
		} else {
			resp, err := h.exec.Execute(context.Background(), h.auth, req, opts)
			if err != nil {
				t.Fatal(err)
			}
			out = string(resp.Payload)
		}
		if h.web.calls() != 1 || !strings.Contains(out, "我先运行测试") || strings.Contains(out, "pytest") {
			t.Fatalf("stream=%v: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// R2-2: the separator is only inserted between upstream messages whose text
// shares one output item. After a message that produced only a call, the
// next message opens a new item without leading newlines, and a Chat stop
// sequence "\n\n" does not cut it.
func TestNoSeparatorAfterCallOnlyMessage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		body     string
		call     string
		buffered bool
	}{
		{"direct", toolsAuto, `<tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`, false},
		{"buffered", reasoningToolHistory, `<tool_call>{"name":"bash","arguments":{"command":"ls"}}</tool_call>`, true},
	} {
		for _, stop := range [][]string{nil, {"\n\n"}} {
			req := reqFor(t, tc.body)
			req.Stop = stop
			r := runProc(ProcessorOptions{Request: req, Buffered: tc.buffered}, []string{
				assistantMsg("m1", tc.call, "s1"), assistantMsg("m2", "Done.", "s1"), "data: [DONE]"})
			if r.err != nil || !hasCall(r.ops) || opsText(r.ops) != "Done." {
				t.Fatalf("%s stop=%q: err %v ops %s text %q", tc.name, stop, r.err, opKinds(r.ops), opsText(r.ops))
			}
		}
		// Two text messages still share one item with the separator.
		req := reqFor(t, tc.body)
		r := runProc(ProcessorOptions{Request: req, Buffered: tc.buffered}, []string{
			assistantMsg("m1", "One.", "s1"), assistantMsg("m2", "Two.", "s1"), "data: [DONE]"})
		if r.err != nil || opsText(r.ops) != "One.\n\nTwo." {
			t.Fatalf("%s two texts: err %v text %q", tc.name, r.err, opsText(r.ops))
		}
	}
}

// A buffered reply holding only a resolvable navigation list is visible: a
// usage limit after it keeps the send. An unresolvable list leaves nothing
// visible and refunds it.
func TestNavlistOnlyMessageProducedBeforeUsageLimit(t *testing.T) {
	search := searchLine("s1", [3]string{"turn1search0", "https://x.test/a", "Site A"})
	nav := marker("navlist", "More", "turn1search0")
	r := runProc(ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, []string{
		search, channelMsg("m1", "final", nav), usageLimitFrame})
	if !r.proc.StreamLimited() || !r.proc.Produced() {
		t.Fatalf("resolvable: limited %v produced %v", r.proc.StreamLimited(), r.proc.Produced())
	}
	r = runProc(ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, []string{
		channelMsg("m1", "final", nav), usageLimitFrame})
	if !r.proc.StreamLimited() || r.proc.Produced() {
		t.Fatalf("unresolvable: limited %v produced %v", r.proc.StreamLimited(), r.proc.Produced())
	}
}

// R2-7: the public input tokens count the tool declarations as the client
// submitted them: two Claude requests differing only in a long schema $id
// (which the translator drops) report different input tokens.
func TestPublicInputTokensCountClientToolSchema(t *testing.T) {
	tools := func(id string) string {
		return `[{"name":"get","description":"Get a value.","input_schema":{"$id":"` + id + `","type":"object","properties":{"k":{"type":"string"}},"required":["k"]}}]`
	}
	body := func(id string) string {
		return `{"model":"gpt-6-web","max_tokens":100,"messages":[{"role":"user","content":"hi"}],"tools":` + tools(id) + `}`
	}
	h := newHarness(t, webTextConfig(defaultCandidate()))
	count := func(source sdktranslator.Format, payload string) int64 {
		req, opts := h.request(source, payload, false)
		resp, err := h.exec.CountTokens(context.Background(), h.auth, req, opts)
		if err != nil {
			t.Fatal(err)
		}
		return countInputTokens(t, resp.Payload)
	}
	short, long := "https://x.test/s", "https://x.test/"+strings.Repeat("schema-part/", 40)
	shortTokens, _, _ := Measure([]string{tools(short)})
	longTokens, _, _ := Measure([]string{tools(long)})
	base, grown := count(sdktranslator.FormatClaude, body(short)), count(sdktranslator.FormatClaude, body(long))
	if grown <= base || grown-base != int64(longTokens-shortTokens) {
		t.Fatalf("claude input tokens %d -> %d, want delta %d", base, grown, longTokens-shortTokens)
	}

	chatTools := func(desc string) string {
		return `[{"type":"function","function":{"name":"bash","description":"` + desc + `","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]`
	}
	chatBody := func(desc string) string {
		return `{"model":"gpt-6-web","messages":[{"role":"user","content":"hi"}],"tools":` + chatTools(desc) + `}`
	}
	shortDesc, longDesc := "Run.", "Run. "+strings.Repeat("Runs a shell command in the repository. ", 30)
	shortTokens, _, _ = Measure([]string{chatTools(shortDesc)})
	longTokens, _, _ = Measure([]string{chatTools(longDesc)})
	base, grown = count(sdktranslator.FormatOpenAI, chatBody(shortDesc)), count(sdktranslator.FormatOpenAI, chatBody(longDesc))
	if grown <= base || grown-base != int64(longTokens-shortTokens) {
		t.Fatalf("chat input tokens %d -> %d, want delta %d", base, grown, longTokens-shortTokens)
	}
}

// Deeply nested wrapping tags are unwrapped at a bounded cost.
func TestRealUserTextDeepNestingIsLinear(t *testing.T) {
	const depth = 10000
	text := strings.Repeat("<task>", depth) + "等我确认" + strings.Repeat("</task>", depth)
	start := time.Now()
	got := realUserText(text)
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("realUserText took %v", elapsed)
	}
	if want := strings.Repeat("<task>", depth-maxUnwrapTags) + "等我确认" + strings.Repeat("</task>", depth-maxUnwrapTags); got != want {
		t.Fatalf("unexpected result of length %d", len(got))
	}
	if got := realUserText("<task><b x=\"1\">  等我确认 </b></task>"); got != "等我确认" {
		t.Fatalf("two layers: %q", got)
	}
	for _, in := range []string{"<a> and <b>", "<a>x</b>", "<a>", "<1a>x</1a>"} {
		if got := realUserText(in); got != in {
			t.Fatalf("%q -> %q", in, got)
		}
	}
	if got := realUserText("<a></a>"); got != "" {
		t.Fatalf("empty wrapper -> %q", got)
	}
}
