package webtext

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const escapeTestCall = `<tool_call>{"name":"get","arguments":{}}</tool_call>`

// textBodiesWithCut returns text whole, one byte per chunk, and cut in two at
// each given offset.
func textBodiesWithCut(text string, cuts ...int) map[string]string {
	bodies := map[string]string{
		"one chunk":      sseBody(assistantMsg("m1", text, "gpt-6-t-mini")),
		"byte per chunk": bytePerChunkBody(text),
	}
	for _, cut := range cuts {
		bodies["cut at "+text[:cut]] = sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:cut]), contLine(text[cut:]))
	}
	return bodies
}

func TestEscapedBacktickDoesNotOpenInlineSpan(t *testing.T) {
	cases := []string{
		"Literal \\` then `" + escapeTestCall + "`.",
		// Three backslashes: an escaped backslash, then an escaped backtick.
		"Literal \\\\\\` then `" + escapeTestCall + "`.",
		// Escaped backtick before a double-backtick span.
		"Literal \\``` " + escapeTestCall + " `` done",
	}
	for _, text := range cases {
		tag := strings.Index(text, "<tool_call>")
		esc := strings.IndexByte(text, '`')
		runTextBodies(t, textBodiesWithCut(text, tag+4, esc, esc+1), func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

func TestEvenBackslashesBeforeBacktickOpenInlineSpan(t *testing.T) {
	// Two backslashes are an escaped backslash: the backtick opens a span.
	text := "Path C:\\\\`" + escapeTestCall + "` done"
	tag := strings.Index(text, "<tool_call>")
	runTextBodies(t, textBodiesWithCut(text, tag+4, strings.IndexByte(text, '`')), func(mode, got string, calls []gjson.Result) {
		if len(calls) != 0 || got != text {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

func TestBackslashInsideInlineSpanIsLiteral(t *testing.T) {
	// Inside a code span a backslash is literal, so "\`" closes the span and the
	// later call is real.
	text := "Code `a\\` then " + escapeTestCall
	runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 1 {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

func TestEscapedFenceMarkersAtLineStartDoNotOpenFence(t *testing.T) {
	cases := []string{
		"\\~~~\n" + escapeTestCall + "\n~~~\n",
		"\\```\n\n" + escapeTestCall + "\n```\n",
	}
	for _, text := range cases {
		runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}
