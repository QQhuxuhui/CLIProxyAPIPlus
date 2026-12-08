package webtext

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// A closing fence may be indented at most 3 columns relative to the content
// start of its container; with 4 or more it is fence content (CommonMark).
func TestIndentedCloserIsFenceContent(t *testing.T) {
	cases := []string{
		"~~~xml\n    ~~~\n<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n~~~",
		"~~~xml\n\t~~~\n<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n~~~",
		"```xml\n     ```\n<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n```\n",
		"> ~~~xml\n>     ~~~\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n> ~~~",
		"- ~~~xml\n      ~~~\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ~~~",
		// The tab advances from column 2 to 4, so the run is at column 6: 4 past the item content.
		"- ~~~xml\n  \t  ~~~\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ~~~",
	}
	for _, text := range cases {
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

// A closer indented 0-3 columns relative to its container still closes the
// fence, so a later real call is recognized.
func TestCloserWithinThreeColumnsCloses(t *testing.T) {
	for _, fenced := range []string{
		"~~~xml\n<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n   ~~~\n",
		"  ~~~xml\n<tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n ~~~\n",
		"> ~~~xml\n> <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n>    ~~~\n",
		"- ~~~xml\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n     ~~~\n",
		// Tab stops are absolute: column 3 + tab = column 4, 1 past the item content.
		"1. ~~~xml\n   <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n   \t~~~\n",
		"- item\n\n    ~~~xml\n    <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n    ~~~\n",
	} {
		text := fenced + "\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 || calls[0].Get("name").String() != "get_weather" {
				t.Fatalf("%q %s: calls %v text %q", fenced, mode, calls, got)
			}
			if strings.TrimSpace(got) != strings.TrimSpace(fenced) {
				t.Fatalf("%q %s: text %q", fenced, mode, got)
			}
		})
	}
}

// An opener indented 4 or more columns is an indented code block line, not a
// fence, so it does not hide a later call.
func TestIndentedOpenerIsNotFence(t *testing.T) {
	text := "Example:\n\n    ~~~\n\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
	runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 1 {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

// A new list item at the parent indentation ends the previous item and the
// fence inside it; its own fence then keeps its call as text.
func TestListItemEndsFenceOfPreviousItem(t *testing.T) {
	text := "- ~~~\n  x\n- ~~~xml\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ~~~\n"
	runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 0 || got != text {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

// A non-blank line indented less than the list item content ends the item and
// with it the unclosed fence (CommonMark: fenced code has no lazy continuation).
func TestOutdentedLineEndsListItemFence(t *testing.T) {
	text := "- ~~~\n  x\n\nafter\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
	runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
		if len(calls) != 1 {
			t.Fatalf("%s: calls %d text %q", mode, len(calls), got)
		}
	})
}

// The line that ends the list item may itself be the call.
func TestOutdentedCallEndsListItemFence(t *testing.T) {
	for _, prefix := range []string{"- ~~~\n  x\n", "> ~~~\n> x\n"} {
		text := prefix + "<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 || got != prefix {
				t.Fatalf("%q %s: calls %d text %q", prefix, mode, len(calls), got)
			}
		})
	}
}
