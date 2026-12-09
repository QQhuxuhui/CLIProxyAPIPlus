package webtext

import (
	"bufio"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func TestParseActionsFencesAndHeaders(t *testing.T) {
	text := "Let me patch.\n\n" +
		"```\nACTION: fake inside a top-level example\n```\n" +
		"ACTION: apply_patch\n" +
		"````text\n" +
		"*** Begin Patch\nACTION: exec_command\n```json\n{\"cmd\":\"rm -rf /\"}\n```\nACTION: done\n*** End Patch\n" +
		"````\n" +
		"ACTION: exec_command\n\n```json\n{\"cmd\":\"ls\"}\n```\n" +
		"ACTION: done\nAll fixed.\nACTION: exec_command\n"
	acts := ParseActions(text, "done")
	if len(acts) != 3 {
		t.Fatalf("actions = %+v", acts)
	}
	if acts[0].Name != "apply_patch" || acts[0].Lang != "text" || acts[0].Body != "*** Begin Patch\nACTION: exec_command\n```json\n{\"cmd\":\"rm -rf /\"}\n```\nACTION: done\n*** End Patch" {
		t.Fatalf("custom action = %+v", acts[0])
	}
	if acts[1].Name != "exec_command" || acts[1].Lang != "json" || acts[1].Body != `{"cmd":"ls"}` {
		t.Fatalf("function action = %+v", acts[1])
	}
	if !acts[2].Terminal || acts[2].Final != "All fixed.\nACTION: exec_command" {
		t.Fatalf("terminal = %+v", acts[2])
	}

	malformed := ParseActions("ACTION: exec_command\n{\"cmd\":\"ls\"}\nACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}", "done")
	if len(malformed) != 2 || !malformed[0].Malformed || !malformed[1].Malformed {
		t.Fatalf("malformed = %+v", malformed)
	}
	if got := ParseActions("ACTION: ns.tool-x:y/z\n```\n{}\n```", "done"); len(got) != 1 || got[0].Name != "ns.tool-x:y/z" {
		t.Fatalf("name charset = %+v", got)
	}
	if got := ParseActions("We will run ACTION: exec_command later.", "done"); len(got) != 0 {
		t.Fatalf("inline mention parsed: %+v", got)
	}
}

const actionExecTools = `"tools":[{"type":"function","name":"exec_command","strict":false,"parameters":{"type":"object","properties":{"cmd":{"type":"string"},"workdir":{"type":"string"}},"required":["cmd"]}},{"type":"function","name":"write_stdin","strict":false,"parameters":{"type":"object","properties":{"session_id":{"type":"number"}},"required":["session_id"]}},{"type":"custom","name":"apply_patch"}]`

func actionReq(t *testing.T, choice string) *Request {
	t.Helper()
	body := `{"input":"fix it",` + actionExecTools
	if choice != "" {
		body += `,"tool_choice":` + choice
	}
	return buildAction(t, body+`}`)
}

func finishedMsg(id, recipient, contentType, text string) string {
	msg := map[string]any{
		"id":        id,
		"author":    map[string]any{"role": "assistant"},
		"recipient": recipient,
		"content":   map[string]any{"content_type": contentType, "text": text},
		"status":    "finished_successfully",
		"metadata":  map[string]any{},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

func TestActionDecisionNonForced(t *testing.T) {
	req := actionReq(t, "")
	res := run(req, nil, assistantMsg("m1", "Checking.\n\nACTION: exec_command\n```json\n{\"cmd\":\"ls\",\"workdir\":\"/r\"}\n```", "s1"), "data: [DONE]")
	calls := res.calls()
	if res.err != nil || len(calls) != 1 || calls[0].Arguments != `{"cmd":"ls","workdir":"/r"}` || res.text() != "" || res.outcome.ModelSlug != "s1" {
		t.Fatalf("call: %+v %v %q", calls, res.err, res.text())
	}
	res = run(req, nil, assistantMsg("m1", "ACTION: apply_patch\n```text\n*** Begin Patch\n```\n", "s1"), "data: [DONE]")
	if calls = res.calls(); res.err != nil || len(calls) != 1 || calls[0].Input != "*** Begin Patch" {
		t.Fatalf("custom call: %+v %v", calls, res.err)
	}
	res = run(req, nil, assistantMsg("m1", "Done reading.\nACTION: done\nEverything works.", "s1"), "data: [DONE]")
	if res.err != nil || len(res.calls()) != 0 || res.text() != "Everything works." {
		t.Fatalf("terminal: %v %q", res.err, res.text())
	}
	res = run(req, nil, assistantMsg("m1", "Hello there.", "s1"), "data: [DONE]")
	if res.err != nil || res.text() != "Hello there." {
		t.Fatalf("plain text: %v %q", res.err, res.text())
	}
	// Malformed ACTIONs and built-in calls need the fallback.
	for name, lines := range map[string][]string{
		"invalid json":    {assistantMsg("m1", "ACTION: exec_command\n```json\n{cmd: ls}\n```", "s1")},
		"unknown action":  {assistantMsg("m1", "ACTION: python\n```json\n{}\n```", "s1")},
		"missing field":   {assistantMsg("m1", "ACTION: exec_command\n```json\n{\"workdir\":\"/\"}\n```", "s1")},
		"builtin + text":  {assistantMsg("m1", "Running it.", "s1"), finishedMsg("x1", "container.exec", "code", "ls")},
		"builtin + done":  {finishedMsg("x1", "container.exec", "code", "ls"), assistantMsg("m1", "ACTION: done\nfinished", "s1")},
		"array arguments": {assistantMsg("m1", "ACTION: exec_command\n```json\n[\"ls\"]\n```", "s1")},
	} {
		res = run(req, nil, append(lines, "data: [DONE]")...)
		if !isActionUnresolved(res.err) || len(res.ops) != 0 {
			t.Fatalf("%s: err %v ops %+v", name, res.err, res.ops)
		}
	}
	// An empty reply without built-in calls is an empty response.
	res = run(req, nil, assistantMsg("m1", "", "s1"), "data: [DONE]")
	if code, _ := gatewayCode(res.err); code != CodeEmptyResponse {
		t.Fatalf("empty: %v", res.err)
	}
}

// The four forced-choice cases (D5): only an allowed, fully validated call
// satisfies a forced choice.
func TestActionForcedChoiceCases(t *testing.T) {
	strictBody := `{"input":"go","tools":[{"type":"function","name":"exec_command","strict":true,"parameters":{"type":"object","properties":{"cmd":{"type":"string"},"env":{"type":"object","properties":{"K":{"type":"integer"}},"required":["K"],"additionalProperties":false}},"required":["cmd","env"],"additionalProperties":false}}],"tool_choice":"required"}`
	cases := []struct {
		name  string
		req   *Request
		reply string
	}{
		{"required receives terminal", actionReq(t, `"required"`), "ACTION: done\nNothing to do."},
		{"specific receives plain text", actionReq(t, `{"type":"function","name":"exec_command"}`), "I would list the files."},
		{"allowed_tools excludes exec_command", actionReq(t, `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"write_stdin"}]}`), "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```"},
		{"strict nested arguments invalid", buildAction(t, strictBody), "ACTION: exec_command\n```json\n{\"cmd\":\"ls\",\"env\":{\"K\":\"x\"}}\n```"},
	}
	for _, tc := range cases {
		res := run(tc.req, nil, assistantMsg("m1", tc.reply, "s1"), finishedMsg("x1", "container.exec", "code", "ls -la"), "data: [DONE]")
		if !isActionUnresolved(res.err) || len(res.ops) != 0 {
			t.Fatalf("%s: err %v ops %+v", tc.name, res.err, res.ops)
		}
		// The final attempt fails with tool_protocol_error at the gateway status.
		p := NewProcessor(ProcessorOptions{Request: tc.req, GatewayStatus: 529, ActionFinal: true})
		d := NewDecoder()
		for _, line := range []string{assistantMsg("m1", tc.reply, "s1"), "data: [DONE]"} {
			for _, ev := range d.FeedLine(line) {
				p.Handle(ev)
			}
		}
		_, _, err := p.Finish(nil)
		if code, status := gatewayCode(err); code != CodeToolProtocolError || status != 529 {
			t.Fatalf("%s: final err %v", tc.name, err)
		}
	}
	// allowed_tools without exec_command also blocks the container.exec rewrite.
	allowed := actionReq(t, `{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"write_stdin"}]}`)
	if call, _ := rewriteContainerExec(allowed.Tools, execCmds("ls -la"), nil); call != nil {
		t.Fatalf("rewrite must need an allowed exec_command")
	}
	// A valid call satisfies the forced choice.
	res := run(actionReq(t, `"required"`), nil, assistantMsg("m1", "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```", "s1"), "data: [DONE]")
	if res.err != nil || len(res.calls()) != 1 {
		t.Fatalf("valid forced call: %v", res.err)
	}
}

// Nothing is released before Finish in ACTION mode (D2), and a replacement
// of the reply is applied to the final text.
func TestActionProcessorCommitsOnlyAtFinish(t *testing.T) {
	req := actionReq(t, "")
	p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, NewCallID: callIDs()})
	d := NewDecoder()
	lines := []string{
		assistantMsg("m1", "ACTION: exec_command\n```json\n{\"cmd\":\"rm x\"}\n```", "s1"),
		jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```"}),
		`data: {"type":"message_stream_complete"}`,
		"data: [DONE]",
	}
	for _, line := range lines {
		for _, ev := range d.FeedLine(line) {
			ops, _ := p.Handle(ev)
			if len(ops) != 0 || p.Committed() {
				t.Fatalf("released before Finish: %+v", ops)
			}
		}
	}
	ops, outcome, err := p.Finish(nil)
	if err != nil || len(ops) != 1 || ops[0].Call.Arguments != `{"cmd":"ls"}` || outcome.ToolCalls != 1 {
		t.Fatalf("finish: %+v %v", ops, err)
	}
}

// loadCapture feeds a recorded upstream SSE stream into a processor.
func loadCapture(t *testing.T, name string, req *Request, historyIDs ...string) ([]Op, *Outcome, error, *Decoder) {
	t.Helper()
	f, errOpen := os.Open(filepath.Join("testdata", name))
	if errOpen != nil {
		t.Fatal(errOpen)
	}
	defer func() { _ = f.Close() }()
	for _, id := range historyIDs {
		req.HistoryIDs[id] = struct{}{}
	}
	p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, NewCallID: callIDs(), Buffered: true})
	d := NewDecoder()
	reader := bufio.NewReaderSize(f, 1<<20)
	var ops []Op
	for {
		line, errRead := readLine(reader)
		if line != "" {
			released, stop := feed(d, p, line)
			ops = append(ops, released...)
			if stop {
				break
			}
		}
		if errRead != nil {
			break
		}
	}
	more, outcome, err := p.Finish(nil)
	return append(ops, more...), outcome, err, d
}

func codexActionRequest(t *testing.T) *Request {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join("testdata", "codex_first_turn_body.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	return buildAction(t, string(raw))
}

// Real capture: the commentary and the final message repeat the same next
// action; only one call is emitted.
func TestActionCaptureRepeatedAction(t *testing.T) {
	req := codexActionRequest(t)
	ops, outcome, err, _ := loadCapture(t, "action_t3_repeated_actions.sse", req,
		"7a1813ac-6675-48b0-a0d3-1ee12ecfe081", "930a2d4e-dee6-493d-b094-94222abae6e4")
	// The captured reasoning keeps its place after the call.
	ops = withoutReasoning(ops)
	if err != nil || len(ops) != 1 || ops[0].Kind != OpCall {
		t.Fatalf("ops %+v err %v", ops, err)
	}
	cmd := gjson.Get(ops[0].Call.Arguments, "cmd").String()
	if ops[0].Call.Decl.Name != "exec_command" || !strings.HasPrefix(cmd, "sed -n '1,240p' tests/test_cart_basic.py") {
		t.Fatalf("call = %s %s", ops[0].Call.Decl.Name, ops[0].Call.Arguments)
	}
	if outcome.ToolCalls != 1 || outcome.Counters.ExtraToolCallDropped != 1 {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// Real capture: the reply writes the edit, then the test run before seeing
// the edit result, then declares the task done. Only the edit is emitted.
func TestActionCaptureNextStepActions(t *testing.T) {
	req := codexActionRequest(t)
	ops, outcome, err, _ := loadCapture(t, "action_t4_next_step_actions.sse", req,
		"77b0b6a5-5c6e-4d09-89c9-01d09a556362", "6bf22dd7-d997-4e72-848b-e627528fade1", "50cc32e9-b7d9-41e0-86f5-94e7ca7530c0")
	// The captured reasoning keeps its place after the call.
	ops = withoutReasoning(ops)
	if err != nil || len(ops) != 1 || ops[0].Kind != OpCall {
		t.Fatalf("ops %+v err %v", ops, err)
	}
	cmd := gjson.Get(ops[0].Call.Arguments, "cmd").String()
	if !strings.HasPrefix(cmd, "python - <<'PY'") || !strings.Contains(cmd, "shop/cart.py") || strings.Contains(cmd, "pytest -q") {
		t.Fatalf("emitted call is not the edit: %s", cmd)
	}
	for _, op := range ops {
		if op.Kind == OpText {
			t.Fatalf("text emitted with the call: %q", op.Text)
		}
	}
	if outcome.ToolCalls != 1 || outcome.Counters.ExtraToolCallDropped != 1 {
		t.Fatalf("outcome = %+v", outcome)
	}
}

// Real capture: a built-in container.exec with an unquoted bash -lc script is
// not rewritten (Bash would only run sed as the script), so the reply needs a
// retry.
func TestActionCaptureAmbiguousContainerExec(t *testing.T) {
	req := codexActionRequest(t)
	ops, outcome, err, dec := loadCapture(t, "container_exec_unquoted_bash.sse", req)
	if !isActionUnresolved(err) || len(ops) != 0 || outcome.Counters.BuiltinToolCalls != 2 {
		t.Fatalf("ops %+v err %v outcome %+v", ops, err, outcome)
	}
	cmds := dec.ContainerExecCommands()
	if len(cmds) != 1 || !strings.HasPrefix(cmds[0].Command, "bash -lc sed -n '1,240p' shop/cart.py && printf") {
		t.Fatalf("captured = %q", cmds)
	}
	if call, _ := rewriteContainerExec(req.Tools, cmds, nil); call != nil {
		t.Fatalf("ambiguous command rewritten: %s", call.Arguments)
	}
}

func TestLosslessExecCommandForms(t *testing.T) {
	cases := map[string]bool{
		"pwd":                                   true,
		"ls -la && cat README.md":               true,
		"sed -n '1,20p' a.py | head":            true,
		`bash -lc 'pwd && find . -name "*.py"'`: true,
		`sh -c "printf '%s\n' {1..2}"`:          true,
		`bash -c "echo \"quoted\" done"`:        true,
		`bash -lc 'ls'   `:                      true,
		`bash -lc sed -n '1,240p' shop/cart.py`: false,
		`bash -lc pwd && find . -maxdepth 3`:    false,
		`bash -lc 'ls' && pwd`:                  false,
		`bash -lc 'a''b'`:                       false,
		`bash -lc 'unterminated`:                false,
		`bash -x -c 'ls'`:                       false,
		`zsh -c 'ls'`:                           false,
		`/bin/bash -lc 'ls'`:                    false,
		`bash`:                                  false,
		`bash -lc`:                              false,
		`sh -c "unterminated \"`:                false,
	}
	for cmd, want := range cases {
		if got := losslessExecCommand(cmd); got != want {
			t.Errorf("losslessExecCommand(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestRewriteContainerExecKeepsWrapper(t *testing.T) {
	req := actionReq(t, "")
	cases := []struct{ captured, cmd string }{
		{"  ls -la\n", "ls -la"},
		{`bash -lc 'printf "%s\n" {1..2}'`, `bash -lc 'printf "%s\n" {1..2}'`},
		{`sh -c "cd /tmp/cw/repo && pytest -q"`, `sh -c "cd /tmp/cw/repo && pytest -q"`},
	}
	for _, tc := range cases {
		call, _ := rewriteContainerExec(req.Tools, execCmds(tc.captured, "pwd"), callIDs())
		if call == nil || call.Decl.Name != "exec_command" {
			t.Fatalf("%q not rewritten", tc.captured)
		}
		if got := gjson.Get(call.Arguments, "cmd").String(); got != tc.cmd || len(gjson.Parse(call.Arguments).Map()) != 1 {
			t.Fatalf("%q: arguments %s", tc.captured, call.Arguments)
		}
	}
	// exec_command without a string cmd property is not a rewrite target.
	noCmd := buildAction(t, `{"input":"x","tools":[{"type":"function","name":"exec_command","parameters":{"type":"object","properties":{"command":{"type":"array"}}}}]}`)
	if call, _ := rewriteContainerExec(noCmd.Tools, execCmds("ls"), nil); call != nil {
		t.Fatalf("rewrite without cmd property")
	}
	if blank, _ := rewriteContainerExec(req.Tools, execCmds("   "), nil); blank != nil {
		t.Fatalf("empty command rewritten")
	}
	if none, _ := rewriteContainerExec(req.Tools, nil, nil); none != nil {
		t.Fatalf("empty command rewritten")
	}
}

// The decoder keeps container.exec commands by message id, applies appends
// and replacements and only returns finished messages.
func TestDecoderContainerExecCapture(t *testing.T) {
	add := func(id, status, text string) string {
		msg := map[string]any{
			"id": id, "author": map[string]any{"role": "assistant"}, "recipient": "container.exec",
			"content": map[string]any{"content_type": "code", "language": "unknown", "text": text},
			"status":  status, "metadata": map[string]any{},
		}
		return jsonLine(map[string]any{"o": "add", "v": map[string]any{"message": msg}, "c": 3})
	}
	d := NewDecoder()
	events := []Event{}
	for _, line := range []string{
		add("e1", "in_progress", "bash -lc 'l"),
		jsonLine(map[string]any{"p": codeTextPath, "o": "append", "v": "s -la'"}),
	} {
		events = append(events, d.FeedLine(line)...)
	}
	if got := d.ContainerExecCommands(); len(got) != 0 {
		t.Fatalf("unfinished message returned: %q", got)
	}
	for _, line := range []string{
		jsonLine(map[string]any{"p": "", "o": "patch", "v": []any{
			map[string]any{"p": codeTextPath, "o": "replace", "v": "bash -lc 'pwd'"},
			map[string]any{"p": "/message/status", "o": "replace", "v": "finished_successfully"},
		}}),
		add("e2", "finished_successfully", "ls"),
		add("e3", "in_progress", "cat x"),
	} {
		events = append(events, d.FeedLine(line)...)
	}
	got := d.ContainerExecCommands()
	if len(got) != 2 || got[0].Command != "bash -lc 'pwd'" || got[1].Command != "ls" || got[0].MessageID != "e1" || got[1].MessageID != "e2" {
		t.Fatalf("commands = %q", got)
	}
	builtin := 0
	for _, ev := range events {
		if ev.Kind == EventBuiltinToolCall {
			builtin++
		}
		if ev.Kind == EventTextDelta {
			t.Fatalf("container.exec text leaked as visible text")
		}
	}
	if builtin != 3 {
		t.Fatalf("builtin events = %d", builtin)
	}
}

// execCmds builds container.exec commands without message ids.
func execCmds(cmds ...string) []ExecCommand {
	out := make([]ExecCommand, 0, len(cmds))
	for _, c := range cmds {
		out = append(out, ExecCommand{Command: c})
	}
	return out
}
