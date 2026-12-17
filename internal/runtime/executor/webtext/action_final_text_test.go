package webtext

import (
	"strings"
	"testing"
)

// runActionLines feeds SSE lines into an ACTION processor and finishes it.
func runActionLines(t *testing.T, lines ...string) ([]Op, *Outcome, error) {
	t.Helper()
	p := NewProcessor(ProcessorOptions{Request: actionReq(t, ""), GatewayStatus: 529, NewCallID: callIDs()})
	d := NewDecoder()
	for _, line := range lines {
		for _, ev := range d.FeedLine(line) {
			ops, _ := p.Handle(ev)
			if len(ops) != 0 || p.Committed() {
				t.Fatalf("released before Finish: %+v", ops)
			}
		}
	}
	return p.Finish(nil)
}

const actionLs = "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```"

var actionEndLines = []string{`data: {"type":"message_stream_complete"}`, "data: [DONE]"}

func hasCall(ops []Op) bool {
	for _, op := range ops {
		if op.Kind == OpCall {
			return true
		}
	}
	return false
}

// A removal of a visible message's content takes back the action it carried:
// the decision is made on the final content upstream left.
func TestActionVisibleContentRemovalWithdrawsCall(t *testing.T) {
	for _, path := range []string{visiblePartPath, codeTextPath, "/message/content/parts", "/message/content"} {
		lines := append([]string{
			assistantMsg("m1", actionLs, "s1"),
			jsonLine(map[string]any{"p": path, "o": "remove"}),
		}, actionEndLines...)
		ops, _, err := runActionLines(t, lines...)
		if hasCall(ops) {
			t.Fatalf("%s: withdrawn call emitted: %+v", path, ops)
		}
		// Empty plain reply that never entered the fallback (D13).
		if err == nil {
			t.Fatalf("%s: want empty response error, got ops %+v", path, ops)
		}
	}
	// Inside a batch, followed by plain text: the reply is that text only.
	lines := append([]string{
		assistantMsg("m1", actionLs, "s1"),
		jsonLine(map[string]any{"o": "patch", "v": []any{
			map[string]any{"p": visiblePartPath, "o": "remove"},
			map[string]any{"p": visiblePartPath, "o": "append", "v": "All good."},
		}}),
	}, actionEndLines...)
	ops, _, err := runActionLines(t, lines...)
	if err != nil || hasCall(ops) || len(ops) != 1 || ops[0].Kind != OpText || ops[0].Text != "All good." {
		t.Fatalf("batch: ops %+v err %v", ops, err)
	}
}

// A replacement of the content object or parts list with a new action emits
// the new action, not the earlier one.
func TestActionVisibleContentReplaceEmitsNewAction(t *testing.T) {
	pwd := "ACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```"
	for name, frame := range map[string]string{
		"content": jsonLine(map[string]any{"p": "/message/content", "o": "replace", "v": map[string]any{"content_type": "text", "parts": []any{pwd}}}),
		"parts":   jsonLine(map[string]any{"p": "/message/content/parts", "o": "replace", "v": []any{pwd}}),
		"remove then append": jsonLine(map[string]any{"o": "patch", "v": []any{
			map[string]any{"p": visiblePartPath, "o": "remove"},
			map[string]any{"p": visiblePartPath, "o": "append", "v": pwd},
		}}),
	} {
		lines := append([]string{assistantMsg("m1", "ACTION: exec_command\n```json\n{\"cmd\":\"rm x\"}\n```", "s1"), frame}, actionEndLines...)
		ops, outcome, err := runActionLines(t, lines...)
		if err != nil || len(ops) != 1 || ops[0].Kind != OpCall || ops[0].Call.Arguments != `{"cmd":"pwd"}` || outcome.ToolCalls != 1 {
			t.Fatalf("%s: ops %+v err %v", name, ops, err)
		}
	}
}

// An unknown operation on the visible text makes the content unknown: no
// call is emitted and the reply goes to the fallback.
func TestActionVisibleContentUnknownOpFallsBack(t *testing.T) {
	lines := append([]string{
		assistantMsg("m1", actionLs, "s1"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "splice", "v": 3}),
	}, actionEndLines...)
	ops, _, err := runActionLines(t, lines...)
	if hasCall(ops) || !isActionUnresolved(err) {
		t.Fatalf("ops %+v err %v", ops, err)
	}
	// An ASCII truncation is applied: cutting the closing fence leaves a
	// malformed action, which is not emitted.
	lines = append([]string{
		assistantMsg("m1", actionLs, "s1"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "truncate", "v": len(actionLs) - 3}),
	}, actionEndLines...)
	ops, _, err = runActionLines(t, lines...)
	if hasCall(ops) || !isActionUnresolved(err) {
		t.Fatalf("truncate: ops %+v err %v", ops, err)
	}
}

// Streaming (non-ACTION) output ignores the final-text events.
func TestDecoderFinalTextKeepsTextEvents(t *testing.T) {
	events := decodeAll(
		assistantMsg("m1", "hello", "s1"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "remove"}),
		appendLine(" world"),
	)
	var deltas []string
	finals := 0
	for _, ev := range events {
		switch ev.Kind {
		case EventTextDelta:
			deltas = append(deltas, ev.Text)
		case EventReplaceText:
			t.Fatalf("unexpected replace: %+v", ev)
		case EventFinalText:
			finals++
			if finals == 2 && (ev.Text != " world" || ev.Lost) {
				t.Fatalf("final = %+v", ev)
			}
		}
	}
	if strings.Join(deltas, "|") != "hello| world" || finals != 2 {
		t.Fatalf("deltas %q finals %d", deltas, finals)
	}
}

// A closing fence follows the opening rule: an indented (4+ spaces) marker
// inside an example does not close it, so an ACTION inside the example is
// not read as a real one.
func TestParseActionsIndentedCloserInsideExample(t *testing.T) {
	text := "Here is how the format looks:\n\n" +
		"~~~markdown\n" +
		"    ~~~\n" +
		"ACTION: exec_command\n" +
		"```json\n{\"cmd\":\"pwd\"}\n```\n" +
		"~~~\n\n" +
		"That is all."
	if acts := ParseActions(text, "done"); len(acts) != 0 {
		t.Fatalf("actions = %+v", acts)
	}
	d := decideAction(oneText(text), actionReq(t, "").Tools, "done", 0, callIDs(), false)
	if d.call != nil || d.unresolved || d.text != text {
		t.Fatalf("decision = %+v", d)
	}

	backtick := "````\n" +
		"    ````\n" +
		"ACTION: exec_command\n" +
		"```json\n{\"cmd\":\"pwd\"}\n```\n" +
		"    `````\n" +
		"````\n" +
		actionLs + "\n"
	acts := ParseActions(backtick, "done")
	if len(acts) != 1 || acts[0].Body != `{"cmd":"ls"}` {
		t.Fatalf("backtick actions = %+v", acts)
	}
}

// Closing fences: at most three spaces, same marker, at least the opening
// length, only whitespace after the run.
func TestFenceClosesRules(t *testing.T) {
	cases := []struct {
		line string
		c    byte
		n    int
		want bool
	}{
		{"~~~", '~', 3, true},
		{"   ~~~", '~', 3, true},
		{"    ~~~", '~', 3, false},
		{"\t~~~", '~', 3, false},
		{"~~~~  ", '~', 3, true},
		{"~~", '~', 3, false},
		{"```", '~', 3, false},
		{"~~~ x", '~', 3, false},
		{"```", '`', 4, false},
		{"`````", '`', 4, true},
		{"   ```` \t", '`', 4, true},
		{"     ````", '`', 4, false},
	}
	for _, tc := range cases {
		if got := fenceCloses(tc.line, tc.c, tc.n); got != tc.want {
			t.Fatalf("fenceCloses(%q, %q, %d) = %v", tc.line, tc.c, tc.n, got)
		}
	}
}

func oneText(text string) []messageText {
	texts := make([]messageText, 1)
	texts[0].text.WriteString(text)
	return texts
}

// ACTION: an empty message whose content is replaced and then appended to
// must not write to a copied text builder: the full action is decided.
func TestActionEmptyMessageReplaceThenAppend(t *testing.T) {
	lines := append(emptyThenReplacedLines("ACTION: exec_command\n```json\n", "{\"cmd\":\"ls\"}\n```"), actionEndLines...)
	ops, _, err := runActionLines(t, lines...)
	if err != nil {
		t.Fatalf("err: %v", err)
	}
	if !hasCall(ops) {
		t.Fatalf("want the call, got %+v", ops)
	}
}
