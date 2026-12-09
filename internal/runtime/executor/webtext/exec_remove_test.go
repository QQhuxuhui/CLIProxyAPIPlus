package webtext

import (
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func execAddLine(id, status, text string) string {
	msg := map[string]any{
		"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "container.exec",
		"content": map[string]any{"content_type": "code", "language": "unknown", "text": text},
		"status":  status, "metadata": map[string]any{},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

var execFinishLine = jsonLine(map[string]any{"p": "/message/status", "o": "replace", "v": "finished_successfully"})

// The cached command follows the message content: removals empty it,
// content and parts replacements set it, unknown text operations make it
// unusable until a full replacement.
func TestDecoderContainerExecFollowsContent(t *testing.T) {
	cases := []struct {
		name  string
		lines []string
		want  string
	}{
		{"remove text", []string{jsonLine(map[string]any{"p": codeTextPath, "o": "remove"})}, ""},
		{"remove part", []string{jsonLine(map[string]any{"p": visiblePartPath, "o": "remove"})}, ""},
		{"remove parts", []string{jsonLine(map[string]any{"p": "/message/content/parts", "o": "remove"})}, ""},
		{"remove content", []string{jsonLine(map[string]any{"p": "/message/content", "o": "remove"})}, ""},
		{"remove in batch then append", []string{jsonLine(map[string]any{"o": "patch", "v": []any{
			map[string]any{"p": codeTextPath, "o": "remove"},
			map[string]any{"p": codeTextPath, "o": "append", "v": "ls"},
		}})}, "ls"},
		{"replace content", []string{jsonLine(map[string]any{"p": "/message/content", "o": "replace", "v": map[string]any{"content_type": "code", "text": "pwd"}})}, "pwd"},
		{"replace parts", []string{jsonLine(map[string]any{"p": "/message/content/parts", "o": "replace", "v": []any{"whoami"}})}, "whoami"},
		{"truncate", []string{jsonLine(map[string]any{"p": codeTextPath, "o": "truncate", "v": 3})}, ""},
		{"truncate then replace", []string{
			jsonLine(map[string]any{"p": codeTextPath, "o": "truncate", "v": 3}),
			jsonLine(map[string]any{"p": codeTextPath, "o": "replace", "v": "id"}),
		}, "id"},
	}
	for _, tc := range cases {
		d := NewDecoder()
		d.FeedLine(execAddLine("e1", "in_progress", "rm -rf build"))
		for _, line := range tc.lines {
			d.FeedLine(line)
		}
		d.FeedLine(execFinishLine)
		got := d.ContainerExecCommands()
		if len(got) != 1 || got[0].Command != tc.want {
			t.Fatalf("%s: commands = %q", tc.name, got)
		}
	}
}

// A command removed before the message finished is not rewritten: the
// request takes the retry path instead.
func TestActionRemovedContainerExecNotRewritten(t *testing.T) {
	h := actionHarness(t)
	before := Snapshot().Counters
	h.web.replies = []fakeReply{
		{body: sseBody(
			execAddLine("x1", "in_progress", "rm -rf build"),
			jsonLine(map[string]any{"p": codeTextPath, "o": "remove"}),
			execFinishLine,
		)},
		actionReply(validLsAction),
	}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	item := gjson.GetBytes(resp.Payload, "output.0")
	if gjson.Parse(item.Get("arguments").String()).Get("cmd").String() != "ls" {
		t.Fatalf("output %s", resp.Payload)
	}
	after := Snapshot().Counters
	if h.web.calls() != 2 || after.ActionRewriteExec != before.ActionRewriteExec || after.ActionRetry != before.ActionRetry+1 {
		t.Fatalf("calls %d counters %+v -> %+v", h.web.calls(), before, after)
	}
}
