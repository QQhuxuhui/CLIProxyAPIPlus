package webtext

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

const indentedCodeCall = "<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>"

// A line indented 4 or more columns that cannot continue a paragraph is an
// indented code block (CommonMark): a <tool_call> in it is code, kept verbatim.
func TestIndentedCodeBlockKeepsToolCallAsText(t *testing.T) {
	cases := []string{
		// After a blank line.
		"Example:\n\n    " + indentedCodeCall + "\n",
		// At the beginning of the text.
		"    " + indentedCodeCall,
		// After a fence end.
		"```\nx\n```\n    " + indentedCodeCall + "\n",
		// Tabs.
		"Example:\n\n\t" + indentedCodeCall + "\n",
		"Example:\n\n  \t" + indentedCodeCall + "\n",
		// The block continues over blank lines and lines indented 4+.
		"Example:\n\n    x\n\n    " + indentedCodeCall + "\n        " + indentedCodeCall + "\n",
		// UI markup inside the block is code too.
		"Example:\n\n    <badge/>" + indentedCodeCall + "\n",
		// Backticks in an indented code line do not open an inline span.
		"Example:\n\n    `a\n\n    " + indentedCodeCall + "\n",
		// Inside a list item, relative to the item content start.
		"- item\n\n      " + indentedCodeCall + "\n",
		"1. item\n\n       " + indentedCodeCall + "\n",
		// Inside a blockquote.
		"> quote\n>\n>     " + indentedCodeCall + "\n",
		// A '>' indented 4+ columns is code, not a blockquote marker.
		"Example:\n\n    > " + indentedCodeCall + "\n",
	}
	for _, text := range cases {
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

// A line indented 4+ columns right after a paragraph line is a paragraph
// continuation, not code, so its call is recognized; so is a call on a line
// that leaves the indented code block.
func TestIndentedParagraphContinuationAndBlockEnd(t *testing.T) {
	cases := []struct {
		text string
		kept string
	}{
		{text: "Calling now:\n    " + indentedCodeCall, kept: "Calling now:"},
		{text: "Calling now:\n\t" + indentedCodeCall, kept: "Calling now:"},
		{text: "- item\n      " + indentedCodeCall, kept: "- item"},
		{text: "Example:\n\n    code\n" + indentedCodeCall, kept: "Example:\n\n    code"},
		{text: "Example:\n\n    code\n\n" + indentedCodeCall, kept: "Example:\n\n    code"},
		{text: "- item\n\n      code\n  " + indentedCodeCall, kept: "- item\n\n      code"},
		{text: "Example:\n\n    code\n   " + indentedCodeCall, kept: "Example:\n\n    code"},
	}
	for _, tc := range cases {
		runListTextModes(t, tc.text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 || calls[0].Get("name").String() != "get" {
				t.Fatalf("%q %s: calls %v text %q", tc.text, mode, calls, got)
			}
			if strings.TrimSpace(got) != tc.kept {
				t.Fatalf("%q %s: text %q", tc.text, mode, got)
			}
		})
	}
}

// Indentation split across chunks is tracked: one chunk per byte and a cut
// inside the indentation both keep the call as code.
func TestIndentedCodeBlockSplitIndentation(t *testing.T) {
	text := "Example:\n\n    " + indentedCodeCall + "\n"
	cut := strings.Index(text, "  <tool")
	runTextBodies(t, map[string]string{
		"cut in indentation": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:cut]), contLine(text[cut:])),
		"cut before call":    sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:cut+2]), contLine(text[cut+2:])),
	}, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 0 || got != text {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

// ATX headings, thematic breaks and setext underlines leave no open paragraph,
// so a following line indented 4+ columns is indented code.
func TestIndentedCodeAfterSingleLineBlocks(t *testing.T) {
	cases := []string{
		"# h\n    " + indentedCodeCall + "\n",
		"###### h\n    " + indentedCodeCall + "\n",
		"#\n    " + indentedCodeCall + "\n",
		"  ## h ##\n    " + indentedCodeCall + "\n",
		"---\n    " + indentedCodeCall + "\n",
		"* * *\n    " + indentedCodeCall + "\n",
		"- - -\n    " + indentedCodeCall + "\n",
		"___\t\n    " + indentedCodeCall + "\n",
		"para\n---\n    " + indentedCodeCall + "\n",
		"para\n--\n    " + indentedCodeCall + "\n",
		"para\n===\n    " + indentedCodeCall + "\n",
		"> # h\n>     " + indentedCodeCall + "\n",
	}
	for _, text := range cases {
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

// Lines that are not single-line blocks keep the paragraph open, so an
// indented call after them is a paragraph continuation.
func TestIndentedContinuationAfterNonBlockLines(t *testing.T) {
	for _, prefix := range []string{
		"#hashtag",
		"####### seven",
		"    # indented heading text\nmore",
		"--",
		"-- x",
		"===",
		"para\n= =",
		"**bold**",
	} {
		text := prefix + "\n    " + indentedCodeCall
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 || calls[0].Get("name").String() != "get" {
				t.Fatalf("%q %s: calls %v text %q", text, mode, calls, got)
			}
		})
	}
}
