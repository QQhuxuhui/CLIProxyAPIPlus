package webtext

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// R2-4: the ACTION decision never reads protocol text out of a marker. An
// entity name holding a complete multi-line ACTION example and a citation
// title holding one inside a :::writing block both yield no call.
func TestActionNeverReadsMarkerText(t *testing.T) {
	name, err := json.Marshal([]string{"turn0entity0", "x\n" + validLsAction + "\n"})
	if err != nil {
		t.Fatal(err)
	}
	entity := "See:\n" + marker("entity", string(name)) + "\nThat is all."
	writing := ":::writing{variant=\"document\" title=\"Notes\" id=\"1\"}\nLine " +
		marker("url", "x\n"+validLsAction+"\n", "https://x.test/a") + " end\n:::\nThat is all."
	for _, text := range []string{entity, writing} {
		for _, buffered := range []bool{false, true} {
			ops, errRun := runActionCursor(t, buffered, cursorMsg(1, "a", text), "data: [DONE]")
			if errRun != nil || hasCall(ops) {
				t.Fatalf("buffered=%v: ops %s err %v\n%q", buffered, opKinds(ops), errRun, text)
			}
		}
	}
	// The decision form keeps the entity name on one line.
	c := uiCleaner{decision: true}
	if got := c.Push(entity) + c.Flush(); strings.Count(got, "\n") != 2 || !strings.Contains(got, "ACTION: exec_command ```json") {
		t.Fatalf("decision entity: %q", got)
	}
	// A marker start split inside a writing line waits for the rest.
	d := uiCleaner{decision: true}
	in := ":::writing{id=\"1\"}\nA " + marker("url", "T", "https://x.test/a") + " B\n:::\n"
	var out strings.Builder
	for _, piece := range runeChunks(in, 1) {
		out.WriteString(d.Push(piece))
	}
	out.WriteString(d.Flush())
	whole := uiCleaner{decision: true}
	if want := whole.Push(in) + whole.Flush(); out.String() != want || strings.Contains(want, "https://") {
		t.Fatalf("split writing marker: %q, whole %q", out.String(), want)
	}
}

// A stop sequence or the output budget ends a buffered <tool_call> reply:
// text past the cut never makes it a give-up, the cut text is delivered.
func TestCutReplyNeverEntersGiveUpRetry(t *testing.T) {
	const tail = "工具不可用，无法继续修改"
	if !IsGiveUp(tail) {
		t.Fatal("the tail must look like a give-up for this test")
	}
	req := reqFor(t, reasoningToolHistory)
	req.Stop = []string{"<END>"}
	r := runProc(ProcessorOptions{Request: req, Buffered: true}, []string{
		assistantMsg("m1", "OK<END>"+tail, "s1"), "data: [DONE]"})
	if r.err != nil || opsText(r.ops) != "OK" || r.outcome.End != EndProxyStop {
		t.Fatalf("stop: err %v text %q end %v", r.err, opsText(r.ops), r.outcome.End)
	}
	req = reqFor(t, reasoningToolHistory)
	req.MaxOutputTokens = 3
	r = runProc(ProcessorOptions{Request: req, Buffered: true}, []string{
		assistantMsg("m1", "The answer is ready. "+tail, "s1"), "data: [DONE]"})
	if r.err != nil || strings.Contains(opsText(r.ops), "工具") || opsText(r.ops) == "" || r.outcome.End != EndProxyBudget {
		t.Fatalf("budget: err %v text %q end %v", r.err, opsText(r.ops), r.outcome.End)
	}
	// Without a cut the same reply still enters the retry.
	r = runProc(ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, []string{
		assistantMsg("m1", "OK "+tail, "s1"), "data: [DONE]"})
	if r.err == nil {
		t.Fatalf("uncut give-up: text %q", opsText(r.ops))
	}
}

// geminiSplitUser is a Gemini request whose first user content has two text
// parts (the translator makes them two messages), then a tool round.
func geminiSplitUser(first, second string) string {
	return `{"contents":[{"role":"user","parts":[{"text":"` + first + `"},{"text":"` + second + `"}]},` +
		`{"role":"model","parts":[{"functionCall":{"name":"bash","args":{"command":"ls"}}}]},` +
		`{"role":"user","parts":[{"functionResponse":{"name":"bash","response":{"result":"a.py"}}}]}],` +
		`"tools":[{"functionDeclarations":[{"name":"bash","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}]}]}`
}

// R3-3 and R2-8 read a Gemini user content as one message: a wait request in
// its first text part is honoured (one send, the reply delivered), and an
// explicit answer language there decides the request language.
func TestGeminiSplitUserPartsReadAsOneMessage(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-ann", "我先运行测试。"), textReply("m-call", toolCallPytest)}
		req, opts := h.request(sdktranslator.FormatGemini, geminiSplitUser("等我确认", "目标文件是 router.go"), stream)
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
				for _, part := range gjson.GetBytes(chunk.Payload, "candidates.0.content.parts").Array() {
					b.WriteString(part.Get("text").String())
				}
			}
			out = b.String()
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
	texts, ok := sourceUserTexts(formatGemini, gjson.Parse(geminiSplitUser("Reply in Japanese.", "帮我看看这个报错是什么意思")))
	if !ok || len(texts) != 1 || RequestLanguage(texts, "") != "ja-JP" {
		t.Fatalf("texts %q language %q", texts, RequestLanguage(texts, ""))
	}
	// Thought parts and non-user contents are not user words.
	texts, _ = sourceUserTexts(formatGemini, gjson.Parse(`{"contents":[{"role":"user","parts":[{"text":"hidden","thought":true},{"text":"fix it"}]},{"role":"model","parts":[{"text":"ok"}]}]}`))
	if len(texts) != 1 || texts[0] != "fix it" {
		t.Fatalf("texts %q", texts)
	}
}

// A buffered <tool_call> reply that is only an unterminated citation marker
// leaves nothing (the tool segmenter discards it): a usage limit after it
// refunds the send. Display mode keeps the marker body visible.
func TestUnclosedMarkerOnlyToolCallReplyRefunds(t *testing.T) {
	unclosed := markerStart + "url" + markerSep + "Some title" + markerSep + "https://x.test/a"
	r := runProc(ProcessorOptions{Request: reqFor(t, reasoningToolHistory), Buffered: true}, []string{
		channelMsg("m1", "final", unclosed), usageLimitFrame})
	if !r.proc.StreamLimited() || r.proc.Produced() {
		t.Fatalf("tool call: limited %v produced %v", r.proc.StreamLimited(), r.proc.Produced())
	}
	r = runProc(ProcessorOptions{Request: reqFor(t, `{"input":"hi"}`), Buffered: true}, []string{
		channelMsg("m1", "final", unclosed), usageLimitFrame})
	if !r.proc.StreamLimited() || !r.proc.Produced() {
		t.Fatalf("display: limited %v produced %v", r.proc.StreamLimited(), r.proc.Produced())
	}
}
