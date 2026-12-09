package webtext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func buildWith(t *testing.T, source, protocol, original, body string) *Request {
	t.Helper()
	if errValidate := ValidateOriginal(source, []byte(original), 529); errValidate != nil {
		t.Fatalf("validate: %v", errValidate)
	}
	req, err := Build(BuildOptions{
		SourceFormat:  source,
		Original:      []byte(original),
		Body:          []byte(body),
		Parallel:      ParallelToolCalls([]byte(body)),
		GatewayStatus: 529,
		ToolProtocol:  protocol,
		Now:           fixedNow,
		NewID:         seqIDs(),
	})
	if err != nil {
		t.Fatalf("build: %v", err)
	}
	return req
}

func buildAction(t *testing.T, body string) *Request {
	t.Helper()
	return buildWith(t, formatResponses, toolProtocolAction, body, body)
}

// The protocol depends on the source format and the alias setting; ACTION is
// never used outside Responses sources (D7).
func TestProtocolSelectionTable(t *testing.T) {
	responsesBody := `{"input":"hi","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}`
	chatOriginal := `{"messages":[{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`
	claudeOriginal := `{"max_tokens":8,"messages":[{"role":"user","content":"hi"}],"tools":[{"name":"f","input_schema":{"type":"object"}}]}`
	noTools := `{"input":"hi"}`
	choiceNone := `{"input":"hi","tools":[{"type":"function","name":"f"}],"tool_choice":"none"}`
	cases := []struct {
		source, original, body string
		want                   map[string]Protocol
	}{
		{formatResponses, responsesBody, responsesBody, map[string]Protocol{"": ProtocolAction, "auto": ProtocolAction, "tool_call": ProtocolToolCall, "action": ProtocolAction}},
		{formatOpenAI, chatOriginal, responsesBody, map[string]Protocol{"": ProtocolToolCall, "auto": ProtocolToolCall, "tool_call": ProtocolToolCall, "action": ProtocolToolCall}},
		{formatClaude, claudeOriginal, responsesBody, map[string]Protocol{"": ProtocolToolCall, "auto": ProtocolToolCall, "tool_call": ProtocolToolCall, "action": ProtocolToolCall}},
		{formatResponses, noTools, noTools, map[string]Protocol{"": ProtocolNone, "auto": ProtocolNone, "tool_call": ProtocolNone, "action": ProtocolNone}},
		{formatResponses, choiceNone, choiceNone, map[string]Protocol{"": ProtocolNone, "action": ProtocolNone}},
	}
	for _, tc := range cases {
		for setting, want := range tc.want {
			req := buildWith(t, tc.source, setting, tc.original, tc.body)
			if req.Protocol != want {
				t.Errorf("%s/%q: protocol %v, want %v", tc.source, setting, req.Protocol, want)
			}
			if got := selectProtocol(req.Tools.Active(), tc.source, setting); got != want {
				t.Errorf("selectProtocol %s/%q = %v", tc.source, setting, got)
			}
		}
	}
}

// ToolCall mode puts the decision head in front of the client system text.
func TestToolCallHeadForChatSource(t *testing.T) {
	original := `{"messages":[{"role":"system","content":"Be brief."},{"role":"user","content":"hi"}],"tools":[{"type":"function","function":{"name":"f","parameters":{"type":"object"}}}]}`
	body := `{"instructions":"Be brief.","input":[{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"f","parameters":{"type":"object"}}]}`
	req := buildWith(t, formatOpenAI, toolProtocolAction, original, body)
	if req.Protocol != ProtocolToolCall || req.Messages[0].Text != toolCallHead+"\n\nBe brief." {
		t.Fatalf("system = %q", req.Messages[0].Text)
	}
	if !strings.Contains(toolCallHead, "performs exactly the client function call you write in the format described in the user's message") ||
		strings.Contains(toolCallHead, "ONE action") {
		t.Fatalf("tool call head = %q", toolCallHead)
	}
}

const actionTools = `"tools":[{"type":"function","name":"exec_command","description":"Run a command.\nMore details.","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}},{"type":"custom","name":"apply_patch","description":"Patch files.","format":{"type":"grammar","syntax":"lark","definition":"x"}}]`

func TestBuildActionConstruction(t *testing.T) {
	body := `{"instructions":"Client rules.","input":[
		{"role":"developer","content":"Dev rules."},
		{"type":"compaction_summary","summary":"old work"},
		{"role":"user","content":"fix the bug"},
		{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\": \"ls\"}"},
		{"type":"function_call_output","call_id":"c1","output":"a.py\n` + "```x```" + `"},
		{"type":"custom_tool_call","call_id":"c2","name":"apply_patch","input":"*** Begin Patch\n` + "````" + `\n*** End Patch"},
		{"type":"custom_tool_call_output","call_id":"c2","output":"ok"},
		{"type":"function_call_output","call_id":"zz","output":"orphan"}
	],` + actionTools + `}`
	req := buildAction(t, body)
	if req.Protocol != ProtocolAction || req.Terminal != "done" {
		t.Fatalf("protocol %v terminal %q", req.Protocol, req.Terminal)
	}
	cont := "Continue: write the next ACTION, or ACTION: done when the task is complete."
	list := "Available actions (name: purpose; arguments as JSON schema):\n" +
		`- exec_command: Run a command. Arguments: {"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}` + "\n" +
		`- apply_patch: Patch files. Input: raw text Format: {"type":"grammar","syntax":"lark","definition":"x"}`
	want := []struct{ role, text string }{
		{RoleSystem, actionHead + "\n\n" + strings.ReplaceAll(actionFormatTemplate, terminalPlaceholder, "done")},
		{RoleUser, "Instructions from the client application (follow them; you act only through ACTION replies):\n\nClient rules.\n\nDev rules.\n\n" + compactionSummaryPrefix + "old work"},
		{RoleUser, "fix the bug"},
		{RoleAssistant, "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```"},
		{RoleUser, "Result of exec_command (call c1):\n````\na.py\n```x```\n````\n" + cont},
		{RoleAssistant, "ACTION: apply_patch\n`````text\n*** Begin Patch\n````\n*** End Patch\n`````"},
		{RoleUser, list + "\n\nResult of apply_patch (call c2):\n```\nok\n```\n\nResult of unknown (call zz):\n```\norphan\n```\n" + cont},
	}
	if len(req.Messages) != len(want) {
		t.Fatalf("messages = %+v", req.Messages)
	}
	for i, w := range want {
		if req.Messages[i].Role != w.role || req.Messages[i].Text != w.text {
			t.Fatalf("message %d = %s %q\nwant %s %q", i, req.Messages[i].Role, req.Messages[i].Text, w.role, w.text)
		}
	}
	if req.PromptForPrepare != "Result of unknown (call zz):\n```\norphan\n```" {
		t.Fatalf("prompt for prepare = %q", req.PromptForPrepare)
	}
	if len(req.HistoryIDs) != len(req.Messages) || len(req.HistoryAssistantTexts) != 2 {
		t.Fatalf("history ids %d texts %d", len(req.HistoryIDs), len(req.HistoryAssistantTexts))
	}
	// The action list and the protocol lines never mention tools or functions.
	for _, text := range []string{actionListHeader, actionContinueResults, actionRequiredReminder, actionSpecificReminder, actionRetryReminder} {
		for _, banned := range []string{"tool", "function"} {
			if strings.Contains(strings.ToLower(text), banned) {
				t.Fatalf("protocol text contains %q: %q", banned, text)
			}
		}
	}
}

func TestBuildActionTerminalConflict(t *testing.T) {
	cases := []struct {
		names    []string
		terminal string
	}{
		{nil, "done"},
		{[]string{"done"}, "task_complete"},
		{[]string{"done", "task_complete"}, "task_complete_1"},
		{[]string{"done", "task_complete", "task_complete_1"}, "task_complete_2"},
	}
	for _, tc := range cases {
		tools := `{"type":"function","name":"f","parameters":{"type":"object"}}`
		for _, n := range tc.names {
			tools += `,{"type":"function","name":"` + n + `","parameters":{"type":"object"}}`
		}
		body := `{"input":"hi","tools":[` + tools + `]}`
		req := buildAction(t, body)
		if req.Terminal != tc.terminal {
			t.Fatalf("%v: terminal %q", tc.names, req.Terminal)
		}
		if !strings.Contains(req.Messages[0].Text, "ACTION: "+tc.terminal+"\n<final message") || strings.Contains(req.Messages[0].Text, terminalPlaceholder) {
			t.Fatalf("%v: system %q", tc.names, req.Messages[0].Text)
		}
		// A client tool named done is a normal action when it is not the terminal.
		if tc.terminal != "done" {
			acts := ParseActions("ACTION: done\n```json\n{}\n```", req.Terminal)
			if len(acts) != 1 || acts[0].Terminal || acts[0].Malformed {
				t.Fatalf("%v: done parsed as %+v", tc.names, acts)
			}
		}
	}
}

func TestBuildActionContinueAndForcedSentences(t *testing.T) {
	tools := `"tools":[{"type":"function","name":"f","parameters":{"type":"object"}},{"type":"function","name":"g","parameters":{"type":"object"}}]`
	// A trailing assistant turn gets the Continue line.
	body := `{"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}],` + tools + `}`
	req := buildAction(t, body)
	last := req.Messages[len(req.Messages)-1]
	if last.Role != RoleUser || !strings.HasSuffix(last.Text, "\n\nContinue: next ACTION.") || req.PromptForPrepare != "Continue: next ACTION." {
		t.Fatalf("last = %q prepare %q", last.Text, req.PromptForPrepare)
	}
	if req.Messages[len(req.Messages)-2].Text != "hello" {
		t.Fatalf("assistant text not kept: %+v", req.Messages)
	}

	cases := []struct {
		choice, suffix string
		allowed        []string
	}{
		{`"required"`, "hi\n\n(This reply must be an ACTION calling one of the listed actions; ACTION: done is not allowed.)", []string{"f", "g"}},
		{`{"type":"function","name":"g"}`, "hi\n\n(This reply must be ACTION: g.)", []string{"g"}},
		{`{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"f"}]}`, "\n\nhi", []string{"f"}},
		{`"auto"`, "\n\nhi", []string{"f", "g"}},
	}
	for _, tc := range cases {
		body := `{"input":"hi",` + tools + `,"tool_choice":` + tc.choice + `}`
		req := buildAction(t, body)
		last := req.Messages[len(req.Messages)-1].Text
		if !strings.HasSuffix(last, tc.suffix) || !strings.HasPrefix(last, actionListHeader) {
			t.Fatalf("%s: last = %q", tc.choice, last)
		}
		for _, name := range []string{"f", "g"} {
			listed := strings.Contains(last, "\n- "+name+":")
			allowed := false
			for _, a := range tc.allowed {
				allowed = allowed || a == name
			}
			if listed != allowed {
				t.Fatalf("%s: %s listed=%v allowed=%v", tc.choice, name, listed, allowed)
			}
		}
		if req.PromptForPrepare != "hi" {
			t.Fatalf("%s: prepare %q", tc.choice, req.PromptForPrepare)
		}
	}
}

func TestActionFenceAdaptive(t *testing.T) {
	cases := map[string]string{
		"plain":        "```\nplain\n```",
		"a ` b":        "```\na ` b\n```",
		"x ``` y":      "````\nx ``` y\n````",
		"````` z\n":    "``````\n````` z\n``````",
		"ends with ``": "```\nends with ``\n```",
	}
	for in, want := range cases {
		if got := fence("", in); got != want {
			t.Fatalf("fence(%q) = %q, want %q", in, got, want)
		}
	}
}

// PromptForPrepare is taken from the original fragments (D3): the last client
// user text on a first turn, the rendered last result on a result turn and the
// Continue line after an assistant turn.
func TestActionPromptForPrepareSamples(t *testing.T) {
	raw, errRead := os.ReadFile(filepath.Join("testdata", "codex_first_turn_body.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	body := string(raw)
	req := buildAction(t, body)
	input := gjson.Get(body, "input").Array()
	lastUser := input[len(input)-1].Get("content.0.text").String()
	if input[len(input)-1].Get("role").String() != "user" || req.PromptForPrepare != lastUser {
		t.Fatalf("first turn prepare = %q, want %q", req.PromptForPrepare, lastUser)
	}
	// The recorded developer messages (developer, developer, user, user) are
	// kept as the first user message; the two user messages are merged and
	// the action list leads them.
	if len(req.Messages) != 3 || req.Messages[1].Role != RoleUser || !strings.HasPrefix(req.Messages[1].Text, actionInstructionsPrefix) {
		t.Fatalf("first turn messages = %d", len(req.Messages))
	}
	for _, i := range []int{0, 1} {
		for _, part := range input[i].Get("content").Array() {
			if !strings.Contains(req.Messages[1].Text, part.Get("text").String()) {
				t.Fatalf("developer instructions dropped")
			}
		}
	}
	firstUser := input[2].Get("content.0.text").String()
	if !strings.HasPrefix(req.Messages[2].Text, actionListHeader+"\n- exec_command: ") || !strings.HasSuffix(req.Messages[2].Text, "\n\n"+firstUser+"\n\n"+lastUser) {
		t.Fatalf("last user message = %q", req.Messages[2].Text)
	}
	if strings.Contains(req.Messages[2].Text, "web_search") {
		t.Fatalf("built-in tools must not be listed")
	}

	resultTurn := `{"input":[{"role":"user","content":"go"},{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"ls\"}"},{"type":"function_call_output","call_id":"c1","output":"a.py"}],` + actionTools + `}`
	req = buildAction(t, resultTurn)
	if req.PromptForPrepare != "Result of exec_command (call c1):\n```\na.py\n```" {
		t.Fatalf("result turn prepare = %q", req.PromptForPrepare)
	}

	assistantEnd := `{"input":[{"role":"user","content":"go"},{"role":"assistant","content":"working"}],` + actionTools + `}`
	req = buildAction(t, assistantEnd)
	if req.PromptForPrepare != "Continue: next ACTION." {
		t.Fatalf("assistant end prepare = %q", req.PromptForPrepare)
	}
}

func TestActionRetryRequest(t *testing.T) {
	req := buildAction(t, `{"input":"hi","tools":[{"type":"function","name":"f","parameters":{"type":"object"}}],"tool_choice":"required"}`)
	retry := req.RetryRequest()
	if retry == nil || len(retry.Messages) != len(req.Messages) {
		t.Fatalf("retry = %+v", retry)
	}
	last := retry.Messages[len(retry.Messages)-1]
	if last.Text != req.Messages[len(req.Messages)-1].Text+"\n\n"+actionRetryReminder {
		t.Fatalf("retry last = %q", last.Text)
	}
	for i, m := range retry.Messages {
		if m.ID == req.Messages[i].ID {
			t.Fatalf("retry message %d reuses id %s", i, m.ID)
		}
		if _, ok := retry.HistoryIDs[m.ID]; !ok {
			t.Fatalf("retry history id missing")
		}
	}
	if retry.PromptForPrepare != req.PromptForPrepare || retry.Protocol != ProtocolAction {
		t.Fatalf("retry prepare/protocol changed")
	}
	if _, ok := req.HistoryIDs[retry.Messages[0].ID]; ok {
		t.Fatalf("original history ids changed")
	}
	none := buildWith(t, formatResponses, "", `{"input":"hi"}`, `{"input":"hi"}`)
	if none.RetryRequest() != nil {
		t.Fatalf("retry only exists for ACTION requests")
	}
}
