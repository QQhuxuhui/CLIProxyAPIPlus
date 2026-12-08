package webtext

import (
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

// runListTextModes runs text whole, byte per chunk, and split in the middle of
// the first "<tool_call" tag.
func runListTextModes(t *testing.T, text string, check func(mode string, gotText string, calls []gjson.Result)) {
	t.Helper()
	runTextModes(t, text, check)
	cut := strings.Index(text, "<tool_c")
	if cut < 0 {
		t.Fatalf("bad fixture %q", text)
	}
	cut += len("<tool_c")
	runTextBodies(t, map[string]string{
		"cut in tag": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), appendLine(text[:cut]), contLine(text[cut:])),
	}, check)
}

func TestListItemFenceKeepsToolCallAsText(t *testing.T) {
	cases := []string{
		"- ~~~json\n  <tool_call>{\"name\":\"lookup\",\"arguments\":{}}</tool_call>\n  ~~~",
		"- ~~~json\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ~~~",
		"* ```xml\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ```\n",
		"+ ~~~\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n~~~\n",
		"1. ~~~json\n   <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n   ~~~",
		"Steps:\n\n12) ```\n    <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n    ```\n\ndone",
		"> - ~~~\n>   <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n>   ~~~\n",
		"- > ~~~\n  > <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  > ~~~\n",
		"  - ~~~\n    <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n    ~~~\n",
	}
	for _, text := range cases {
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Fatalf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

func TestCallAfterListItemFenceRecognized(t *testing.T) {
	for _, listed := range []string{
		"- ~~~json\n  <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n  ~~~\n",
		"1. ~~~json\n   <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>\n   ~~~\n",
	} {
		text := listed + "\n<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
		runListTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 || calls[0].Get("name").String() != "get_weather" {
				t.Fatalf("%q %s: calls %v text %q", listed, mode, calls, got)
			}
			if strings.TrimSpace(got) != strings.TrimSpace(listed) {
				t.Fatalf("%q %s: text %q", listed, mode, got)
			}
		})
	}
}

// List markers not followed by whitespace are ordinary text, so a run after
// them is not a fence and a later call is real.
func TestNonListMarkerDoesNotOpenFence(t *testing.T) {
	for _, prefix := range []string{"-~~~\n", "1.~~~\n", "*x ~~~\n", "a. ~~~\n"} {
		text := prefix + "<tool_call>{\"name\":\"get_weather\",\"arguments\":{\"city\":\"Paris\"}}</tool_call>"
		runTextModes(t, text, func(mode, got string, calls []gjson.Result) {
			if len(calls) != 1 {
				t.Fatalf("%q %s: calls %d text %q", prefix, mode, len(calls), got)
			}
		})
	}
}
