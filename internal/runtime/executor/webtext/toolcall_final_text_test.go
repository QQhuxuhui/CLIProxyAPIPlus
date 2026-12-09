package webtext

import (
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// runToolCallHistory runs chatToolHistory (buffered <tool_call> mode) with
// one upstream reply and returns the client output and the request error.
func runToolCallHistory(t *testing.T, stream bool, lines ...string) (string, error, *harness) {
	t.Helper()
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{{body: sseBody(lines...)}}
	if stream {
		text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, chatToolHistory)
		return text, err, h
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAI, chatToolHistory)
	return string(resp.Payload), err, h
}

// D1: the buffered <tool_call> mode decides on each visible message's final
// content. A call that upstream withdrew before the end is never delivered.
func TestBufferedToolCallRemovalWithdrawsCall(t *testing.T) {
	for _, stream := range []bool{false, true} {
		out, err, h := runToolCallHistory(t, stream,
			assistantMsg("m1", toolCallPytest, "gpt-6-t-mini"),
			jsonLine(map[string]any{"p": "/message/content", "o": "remove"}),
		)
		if strings.Contains(out, "pytest -q") || strings.Contains(out, "tool_calls") {
			t.Fatalf("stream=%v: withdrawn call delivered:\n%s", stream, out)
		}
		// Nothing is left: an empty reply (no fallback was entered).
		if err == nil {
			t.Fatalf("stream=%v: want empty response error, got\n%s", stream, out)
		}
		if h.web.calls() != 1 {
			t.Fatalf("stream=%v: posts %d", stream, h.web.calls())
		}
	}
}

// D1: a replacement of the message content with another valid call delivers
// the new call only.
func TestBufferedToolCallReplacementDeliversNewCall(t *testing.T) {
	ls := `<tool_call>{"name":"bash","arguments":{"command":"ls -la"}}</tool_call>`
	for name, frame := range map[string]string{
		"content": jsonLine(map[string]any{"p": "/message/content", "o": "replace", "v": map[string]any{"content_type": "text", "parts": []any{ls}}}),
		"parts":   jsonLine(map[string]any{"p": "/message/content/parts", "o": "replace", "v": []any{ls}}),
	} {
		for _, stream := range []bool{false, true} {
			out, err, _ := runToolCallHistory(t, stream, assistantMsg("m1", toolCallPytest, "gpt-6-t-mini"), frame)
			if err != nil {
				t.Fatalf("%s stream=%v: %v", name, stream, err)
			}
			if strings.Contains(out, "pytest -q") || !strings.Contains(out, "ls -la") || !strings.Contains(out, "tool_calls") {
				t.Fatalf("%s stream=%v: want only the new call:\n%s", name, stream, out)
			}
		}
	}
}

// D1: an operation that leaves the message content unknown is a reply
// without a known call: it enters the reminder retry.
func TestBufferedToolCallUnknownContentFallsBack(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{
			{body: sseBody(assistantMsg("m1", "<tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"rm -rf x\"}}</tool_call>", "gpt-6-t-mini"),
				jsonLine(map[string]any{"p": visiblePartPath, "o": "splice", "v": 3}))},
			textReply("m-call", toolCallPytest),
		}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatToolHistory)
		if strings.Contains(out, "rm -rf") || !strings.Contains(out, "pytest -q") || h.web.calls() != 2 {
			t.Fatalf("stream=%v: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// emptyThenReplacedLines is an upstream reply that creates an empty assistant
// message, replaces its whole content with the first text, then appends the
// rest to the visible part.
func emptyThenReplacedLines(first, rest string) []string {
	return []string{
		assistantMsg("m1", "", "gpt-6-t-mini"),
		jsonLine(map[string]any{"p": "/message/content", "o": "replace", "v": map[string]any{"content_type": "text", "parts": []any{first}}}),
		appendLine(rest),
	}
}

// An empty message whose content is replaced and then appended to must not
// write to a copied text builder: the full call is delivered.
func TestBufferedToolCallEmptyMessageReplaceThenAppend(t *testing.T) {
	for _, stream := range []bool{false, true} {
		out, err, h := runToolCallHistory(t, stream,
			emptyThenReplacedLines(`<tool_call>{"name":"bash",`, `"arguments":{"command":"ls -la"}}</tool_call>`)...)
		if err != nil {
			t.Fatalf("stream=%v: %v", stream, err)
		}
		if !strings.Contains(out, "ls -la") || !strings.Contains(out, "tool_calls") || h.web.calls() != 1 {
			t.Fatalf("stream=%v: posts %d, want the call:\n%s", stream, h.web.calls(), out)
		}
	}
}
