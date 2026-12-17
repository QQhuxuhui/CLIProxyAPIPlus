package webtext

import "testing"

// cursorMsg adds a visible assistant message with stream index c.
func cursorMsg(c int, id, text string) string {
	return jsonLine(map[string]any{"c": c, "v": map[string]any{"message": map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "all",
		"content": map[string]any{"content_type": "text", "parts": []any{text}}, "status": "in_progress",
		"metadata": map[string]any{"model_slug": "gpt-6"},
	}}})
}

// runActionCursor feeds lines into an ACTION processor (streaming and
// buffered) and finishes it.
func runActionCursor(t *testing.T, buffered bool, lines ...string) ([]Op, error) {
	t.Helper()
	p := NewProcessor(ProcessorOptions{Request: actionReq(t, ""), GatewayStatus: 529, NewCallID: callIDs(), Buffered: buffered})
	d := NewDecoder()
	for _, line := range lines {
		for _, ev := range d.FeedLine(line) {
			if ops, _ := p.Handle(ev); len(ops) != 0 {
				t.Fatalf("released before Finish: %+v", ops)
			}
		}
	}
	ops, _, err := p.Finish(nil)
	return ops, err
}

// A string replace on an earlier message (the decoder switches back to its
// index) applies to that message: a withdrawn action is not emitted and the
// reply is decided on the final texts (D13).
func TestActionReplaceOnEarlierMessageWithdrawsCall(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		ops, err := runActionCursor(t, buffered,
			cursorMsg(1, "a", actionLs),
			cursorMsg(2, "b", "Plain answer."),
			jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": "Never mind.", "c": 1}),
			"data: [DONE]",
		)
		if err != nil || hasCall(ops) {
			t.Fatalf("buffered=%v: ops %+v err %v", buffered, ops, err)
		}
		if got := opsText(ops); got != "Never mind.\n\nPlain answer." {
			t.Fatalf("buffered=%v: text %q", buffered, got)
		}
	}
}

// A replace on an earlier message that swaps in another valid action emits
// that action.
func TestActionReplaceOnEarlierMessageSwapsAction(t *testing.T) {
	pwd := "ACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```"
	for _, buffered := range []bool{false, true} {
		ops, err := runActionCursor(t, buffered,
			cursorMsg(1, "a", actionLs),
			cursorMsg(2, "b", "Plain answer."),
			jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": pwd, "c": 1}),
			"data: [DONE]",
		)
		if err != nil || len(ops) != 1 || ops[0].Kind != OpCall || ops[0].Call.Arguments != `{"cmd":"pwd"}` {
			t.Fatalf("buffered=%v: ops %+v err %v", buffered, ops, err)
		}
	}
}

// Text appended to an earlier message that had no text yet keeps the
// message order: its action comes first.
func TestActionAppendToEarlierEmptyMessageKeepsOrder(t *testing.T) {
	pwd := "ACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```"
	ops, err := runActionCursor(t, false,
		cursorMsg(1, "a", ""),
		cursorMsg(2, "b", pwd),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": actionLs, "c": 1}),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": "\nmore", "c": 2}),
		"data: [DONE]",
	)
	if err != nil || len(ops) != 1 || ops[0].Kind != OpCall || ops[0].Call.Arguments != `{"cmd":"ls"}` {
		t.Fatalf("ops %+v err %v", ops, err)
	}
}

func opsText(ops []Op) string {
	var out string
	for _, op := range ops {
		if op.Kind == OpText {
			out += op.Text
		}
	}
	return out
}

// An ACTION example inside a list-item fence is text, and an indented header
// outside any fence is not a header.
func TestParseActionsListFenceAndIndentedHeader(t *testing.T) {
	list := "Example:\n\n" +
		"- ~~~~markdown\n" +
		"  ACTION: exec_command\n" +
		"  ```json\n" +
		"  {\"cmd\":\"pwd\"}\n" +
		"  ```\n" +
		"  ~~~~\n\n" +
		"That is the format."
	if acts := ParseActions(list, "done"); len(acts) != 0 {
		t.Fatalf("list actions = %+v", acts)
	}
	d := decideAction(oneText(list), actionReq(t, "").Tools, "done", 0, callIDs(), false)
	if d.call != nil || d.unresolved || d.text != list {
		t.Fatalf("list decision = %+v", d)
	}
	// A real action after the closed list fence is still found.
	if acts := ParseActions(list+"\n"+actionLs, "done"); len(acts) != 1 || acts[0].Body != `{"cmd":"ls"}` {
		t.Fatalf("after list = %+v", acts)
	}
	// An unclosed list fence runs to the end of the reply.
	if acts := ParseActions("1. ```\n   x\n"+actionLs, "done"); len(acts) != 0 {
		t.Fatalf("unclosed list fence = %+v", acts)
	}
	indented := "  ACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```"
	if acts := ParseActions(indented, "done"); len(acts) != 0 {
		t.Fatalf("indented header = %+v", acts)
	}
	if acts := ParseActions("ACTION: exec_command  \n```json\n{\"cmd\":\"ls\"}\n```", "done"); len(acts) != 1 || acts[0].Malformed {
		t.Fatalf("trailing spaces = %+v", acts)
	}
	for _, line := range []string{"-~~~", "1.~~~", "a. ~~~", "-      ~~~", "- x ~~~"} {
		if _, _, _, ok := listFenceOpen(line); ok {
			t.Fatalf("listFenceOpen(%q) = true", line)
		}
	}
	for _, tc := range []struct {
		line   string
		indent int
	}{{"- ~~~", 2}, {"*  ```go", 3}, {"12) ~~~", 4}, {"  + ````", 4}} {
		if _, _, indent, ok := listFenceOpen(tc.line); !ok || indent != tc.indent {
			t.Fatalf("listFenceOpen(%q) = %d %v", tc.line, indent, ok)
		}
	}
}
