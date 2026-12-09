package webtext

import (
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// Two ACTION examples inside one <CodeBlock> component (each with its own
// ```json fence) stay examples: the inner closing fence cannot end the
// component's fence. A real call after the component is still found.
func TestActionCodeBlockWithSeveralExamples(t *testing.T) {
	block := "<CodeBlock language=\"text\">\n" + actionLs + "\n\n" + actionPwd + "\n</CodeBlock>\n"
	for _, buffered := range []bool{false, true} {
		ops, err := runActionCursor(t, buffered, assistantMsg("m1", "示例：\n"+block+"照此格式即可。", "s1"), "data: [DONE]")
		if err != nil || hasCall(ops) {
			t.Fatalf("buffered=%v: example became a call: ops %+v err %v", buffered, ops, err)
		}
		got := opsText(ops)
		if strings.Contains(got, "<CodeBlock") || !strings.Contains(got, "````text\nACTION: exec_command") || !strings.Contains(got, "\n````") {
			t.Fatalf("buffered=%v: text not cleaned: %q", buffered, got)
		}

		ops, err = runActionCursor(t, buffered, assistantMsg("m1", "示例：\n"+block+"现在执行：\n"+validLsAction, "s1"), "data: [DONE]")
		if err != nil || callCmd(t, ops) != "ls" {
			t.Fatalf("buffered=%v: real call after the component: ops %+v err %v", buffered, ops, err)
		}
	}
}

// The non-ACTION cleaner keeps the plain ``` fence around a <CodeBlock>.
func TestUICleanerCodeBlockDefaultFence(t *testing.T) {
	var c uiCleaner
	got := c.Push("<CodeBlock language=\"go\">\nfmt.Println(1)\n</CodeBlock>") + c.Flush()
	if got != "```go\nfmt.Println(1)\n```" {
		t.Fatalf("got %q", got)
	}
}

// A tool-protocol reload between account attempts does not take the logical
// request out of the ACTION fallback: account B still sends the reminder
// (counted against the send budget) and plain text is model_unavailable.
func TestActionFallbackSurvivesProtocolReload(t *testing.T) {
	for _, stream := range []bool{false, true} {
		reload := func() {
			cfg := webTextConfig(defaultCandidate())
			cfg.Models[0].ToolProtocol = toolProtocolToolCall
			SetEffectiveAliases(cfg, []string{testAlias})
		}
		h, _, text, err := fallbackSwitchWith(t, stream, "The terminal is unavailable in this session.", reload)
		if stream && text != "" {
			t.Fatalf("stream=%v: events before the failure:\n%s", stream, text)
		}
		if code, _ := gwCode(t, err); code != CodeToolProtocolError {
			t.Fatalf("stream=%v: err %v", stream, err)
		}
		c, ok := err.(webtextclient.Classifier)
		if !ok || c.WebTextClientCode() != webtextclient.CodeModelUnavailable {
			t.Fatalf("stream=%v: client code: %v", stream, err)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 {
			t.Fatalf("stream=%v: conversation posts = %d", stream, len(bodies))
		}
		second := sentMessages(t, bodies[1])
		if last := second[len(second)-1].Get("content.parts.0").String(); !strings.HasSuffix(last, actionRetryReminder) {
			t.Fatalf("stream=%v: account B did not send the reminder: %q", stream, last)
		}
	}
}

// snapshotLine is a new assistant message frame without "p": it inherits
// the path of the previous frame.
func snapshotLine(id, text string) string {
	return jsonLine(map[string]any{"v": map[string]any{"message": map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content": map[string]any{"content_type": "text", "parts": []any{text}}, "status": "in_progress",
		"metadata": map[string]any{"model_slug": "gpt-6"},
	}}})
}

// execThenSnapshot is a container.exec call whose command text is appended,
// followed by a path-less new assistant snapshot.
func execThenSnapshot(text string) []string {
	return []string{
		execAddLine("x1", "in_progress", ""),
		jsonLine(map[string]any{"p": codeTextPath, "o": "append", "v": "ls -la"}),
		snapshotLine("m2", text),
	}
}

// The snapshot after a container.exec append is a new message, not an exec
// content operation: a plain request delivers its answer.
func TestExecAppendThenPathlessSnapshotPlain(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{{body: sseBody(execThenSnapshot("Final answer from snapshot.")...)}}
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, chatHello)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if !strings.Contains(string(resp.Payload), "Final answer from snapshot.") {
		t.Fatalf("answer lost: %s", resp.Payload)
	}
}

// In ACTION mode the snapshot's action is the call.
func TestExecAppendThenPathlessSnapshotAction(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		lines := append(execThenSnapshot(actionPwd), "data: [DONE]")
		ops, err := runActionCursor(t, buffered, lines...)
		if err != nil || callCmd(t, ops) != "pwd" {
			t.Fatalf("buffered=%v: ops %+v err %v", buffered, ops, err)
		}
	}
}
