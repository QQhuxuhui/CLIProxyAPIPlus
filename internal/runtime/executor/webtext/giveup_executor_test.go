package webtext

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const (
	chatBashTool = `"tools":[{"type":"function","function":{"name":"bash","parameters":{"type":"object","properties":{"command":{"type":"string"}},"required":["command"]}}}]`
	// chatToolHistory continues a task after one client tool call.
	chatToolHistory = `{"model":"gpt-6-web","messages":[{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"a.py"}],` + chatBashTool + `}`
	// chatToolFirst is the first turn: tools declared, no call yet; the user
	// text quotes the call syntax, which is not a history call.
	chatToolFirst     = `{"model":"gpt-6-web","messages":[{"role":"user","content":"fix the bug; calls look like <tool_call>{\"name\":\"bash\",\"arguments\":{\"command\":\"ls\"}}</tool_call>"}],` + chatBashTool + `}`
	claudeToolHistory = `{"model":"gpt-6-web","max_tokens":1024,"tools":[{"name":"bash","input_schema":{"type":"object","properties":{"command":{"type":"string"}}}}],"messages":[` +
		`{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"toolu_1","name":"bash","input":{"command":"ls"}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"a.py"}]}]}`
	responsesToolHistory = `{"model":"gpt-6-web","input":[{"role":"user","content":"fix the bug"},` +
		`{"type":"function_call","call_id":"c1","name":"exec_command","arguments":"{\"cmd\":\"ls\"}"},` +
		`{"type":"function_call_output","call_id":"c1","output":"a.py"}],` + actionExecTools + `}`
	responsesCustomHistory = `{"model":"gpt-6-web","input":[{"role":"user","content":"fix the bug"},` +
		`{"type":"custom_tool_call","call_id":"c1","name":"apply_patch","input":"*** Begin Patch"},` +
		`{"type":"custom_tool_call_output","call_id":"c1","output":"ok"}],` + actionExecTools + `}`

	toolCallPytest = `<tool_call>{"name":"bash","arguments":{"command":"pytest -q"}}</tool_call>`
)

func giveUpSample(t *testing.T, name string) string {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join("testdata", "giveup", name))
	if errRead != nil {
		t.Fatal(errRead)
	}
	return string(raw)
}

func textReply(id, text string) fakeReply {
	return fakeReply{body: sseBody(assistantMsg(id, text, "gpt-6-t-mini"))}
}

func lastUserText(t *testing.T, body map[string]any) string {
	t.Helper()
	msgs := sentMessages(t, body)
	return msgs[len(msgs)-1].Get("content.parts.0").String()
}

// The enable condition reads the normalized history: Chat tool_calls,
// Claude tool_use and Responses function_call/custom_tool_call all count;
// tool declarations and quoted call syntax do not.
func TestHistoryCallDetectionAcrossSources(t *testing.T) {
	cases := []struct {
		name     string
		source   sdktranslator.Format
		payload  string
		protocol string
		want     bool
	}{
		{"chat tool_calls", sdktranslator.FormatOpenAI, chatToolHistory, toolProtocolToolCall, true},
		{"chat first turn", sdktranslator.FormatOpenAI, chatToolFirst, toolProtocolToolCall, false},
		{"claude tool_use", sdktranslator.FormatClaude, claudeToolHistory, toolProtocolToolCall, true},
		{"responses function_call", sdktranslator.FormatOpenAIResponse, responsesToolHistory, toolProtocolAction, true},
		{"responses custom_tool_call", sdktranslator.FormatOpenAIResponse, responsesCustomHistory, toolProtocolAction, true},
		{"responses first turn", sdktranslator.FormatOpenAIResponse, actionResponsesPayload, toolProtocolAction, false},
		{"no tools", sdktranslator.FormatOpenAI, chatHello, toolProtocolToolCall, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := webTextConfig(defaultCandidate())
			cfg.Models[0].ToolProtocol = tc.protocol
			h := newHarness(t, cfg)
			req, opts := h.request(tc.source, tc.payload, false)
			p, err := h.exec.prepare(context.Background(), req, opts)
			if err != nil {
				t.Fatalf("prepare: %v", err)
			}
			if p.web.GiveUpCheck() != tc.want {
				t.Fatalf("GiveUpCheck = %v (history calls %v, protocol %s)", p.web.GiveUpCheck(), p.web.HistoryCalls, p.web.Protocol)
			}
			wantBuffered := tc.want || p.web.Protocol == ProtocolAction
			if p.web.BufferedTools() != wantBuffered {
				t.Fatalf("BufferedTools = %v, protocol %s", p.web.BufferedTools(), p.web.Protocol)
			}
		})
	}
}

// Prompt heads (D4, D1): both v3 heads keep the availability sentence;
// <tool_call> does not say "You have NO tools".
func TestDecisionHeadsAvailability(t *testing.T) {
	if !strings.Contains(actionHead, "You have NO tools of your own") || !strings.Contains(actionHead, "The actions listed for you are always available in every reply; never say that tools or actions are unavailable — choose the next action.") {
		t.Fatalf("action head %q", actionHead)
	}
	if strings.Contains(toolCallHead, "NO tools") ||
		!strings.Contains(toolCallHead, "You never execute anything yourself; the client application executes the functions you call and returns their results. The client functions are always available — never say they are unavailable.") {
		t.Fatalf("tool call head %q", toolCallHead)
	}
}

// ACTION (Codex CLI) with history calls: the recorded Codex give-up enters
// the reminder retry and the retry's call is returned; a finished summary is
// delivered directly; on the first turn the same give-up is delivered as is.
func TestActionGiveUpEndToEnd(t *testing.T) {
	giveUp := giveUpSample(t, "positive_codex_py_edge_duration_r2.txt")
	finished := giveUpSample(t, "negative_codex_go_ratelimit_r1.txt")
	for _, stream := range []bool{false, true} {
		h := actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-give", giveUp), actionReply(validLsAction)}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory)
		if !strings.Contains(out, "function_call") || strings.Contains(out, "ACTION 工具") {
			t.Fatalf("stream=%v: give-up was not retried:\n%s", stream, out)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), actionRetryReminder) {
			t.Fatalf("stream=%v: posts %d", stream, len(bodies))
		}

		h = actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-done", "ACTION: done\n"+finished)}
		out = runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory)
		if h.web.calls() != 1 || !strings.Contains(out, "已完成并验证") {
			t.Fatalf("stream=%v: finished summary: posts %d\n%s", stream, h.web.calls(), out)
		}

		h = actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-first", giveUp)}
		out = runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
		if h.web.calls() != 1 || !strings.Contains(out, "ACTION 工具") {
			t.Fatalf("stream=%v: first turn must not use give-up detection: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// runOnce runs one request through Execute or ExecuteStream and returns the
// client output; any error fails the test.
func runOnce(t *testing.T, h *harness, stream bool, source sdktranslator.Format, payload string) string {
	t.Helper()
	if stream {
		text, err, _ := h.stream(t, source, payload)
		if err != nil {
			t.Fatalf("stream: %v", err)
		}
		// Streamed text arrives in token pieces: the joined text follows.
		return text + "\n" + joinedDeltas(text)
	}
	resp, err := h.execute(t, source, payload)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	return string(resp.Payload)
}

// <tool_call> (OpenCode) with history calls: every recorded OpenCode give-up
// enters the reminder retry (ToolCall reminder) and the retry's call is
// returned; the js_router "已完成并验证" summary is delivered directly.
func TestToolCallGiveUpEndToEnd(t *testing.T) {
	samples := []string{
		"positive_opencode_py_bugfix_cart.txt",
		"positive_opencode_py_cli_csvq.txt",
		"positive_opencode_py_logdiag_jobqueue.txt",
		"positive_opencode_py_edge_duration.txt",
		"positive_opencode_v117_js_router.txt",
		"positive_opencode_v117_py_logdiag_jobqueue.txt",
	}
	for _, stream := range []bool{false, true} {
		for _, name := range samples {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, name)), textReply("m-call", toolCallPytest)}
			out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatToolHistory)
			if !strings.Contains(out, "tool_calls") || !strings.Contains(out, "pytest -q") || strings.Contains(out, "工具") {
				t.Fatalf("stream=%v %s: give-up was not retried:\n%s", stream, name, out)
			}
			bodies := h.web.bodies()
			if len(bodies) != 2 {
				t.Fatalf("stream=%v %s: posts %d", stream, name, len(bodies))
			}
			first, second := lastUserText(t, bodies[0]), lastUserText(t, bodies[1])
			if second != first+"\n\n"+toolCallRetryReminder {
				t.Fatalf("stream=%v %s: reminder %q", stream, name, second)
			}
		}

		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-done", giveUpSample(t, "negative_opencode_js_router.txt"))}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatToolHistory)
		if h.web.calls() != 1 || !strings.Contains(out, "已完成并验证") {
			t.Fatalf("stream=%v: finished summary: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// Buffered <tool_call> mode: ExecuteStream sends no event before the result
// is chosen (it returns only after the reminder retry was posted), and the
// first POST already draws from the send budget. First-turn <tool_call>
// requests keep streaming and do not draw.
func TestToolCallBufferedStreamZeroEventsBeforeDecision(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, "positive_opencode_py_cli_csvq.txt")), textReply("m-call", toolCallPytest)}
	ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
	req, opts := h.request(sdktranslator.FormatOpenAI, chatToolHistory, true)
	result, err := h.exec.ExecuteStream(ctx, h.auth, req, opts)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	if h.web.calls() != 2 {
		t.Fatalf("ExecuteStream returned with %d posts: the stream started before the decision", h.web.calls())
	}
	var b strings.Builder
	for chunk := range result.Chunks {
		if chunk.Err != nil {
			t.Fatalf("chunk error: %v", chunk.Err)
		}
		b.Write(chunk.Payload)
	}
	if strings.Contains(b.String(), "工作区") || !strings.Contains(b.String(), "pytest -q") {
		t.Fatalf("output %s", b.String())
	}
	if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 2 {
		t.Fatalf("sends used = %d, want 2", used)
	}

	h = newHarness(t, webTextConfig(defaultCandidate()))
	h.web.replies = []fakeReply{textReply("m-first", "Hello, which file?")}
	ctx = cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
	req, opts = h.request(sdktranslator.FormatOpenAI, chatToolFirst, true)
	result, err = h.exec.ExecuteStream(ctx, h.auth, req, opts)
	if err != nil {
		t.Fatalf("first turn stream: %v", err)
	}
	for range result.Chunks {
	}
	if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 0 {
		t.Fatalf("first turn drew %d sends", used)
	}
}

// The <tool_call> reminder retry that still answers in text fails as
// model_unavailable without any stream event, after exactly two posts.
func TestToolCallRetryStillTextFails(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, "positive_opencode_py_bugfix_cart.txt")), textReply("m-again", "Still no tools here.")}
		var err error
		var text string
		if stream {
			text, err, _ = h.stream(t, sdktranslator.FormatOpenAI, chatToolHistory)
		} else {
			_, err = h.execute(t, sdktranslator.FormatOpenAI, chatToolHistory)
		}
		if text != "" {
			t.Fatalf("stream=%v: events before the failure:\n%s", stream, text)
		}
		if code, _ := gwCode(t, err); code != CodeToolProtocolError {
			t.Fatalf("stream=%v: err %v", stream, err)
		}
		if public := webtextclient.Map(err, 529, nil); public.Code != webtextclient.CodeModelUnavailable {
			t.Fatalf("stream=%v: public %+v", stream, public)
		}
		if h.web.calls() != 2 {
			t.Fatalf("stream=%v: posts %d", stream, h.web.calls())
		}
	}
}

// The <tool_call> reminder retry fails to open (prepare 503): the error is
// retryable, the fallback is recorded, and the next account sends the
// ToolCall reminder form; a call there succeeds, text fails.
func TestToolCallFallbackSurvivesAccountSwitch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, bReply := range []string{toolCallPytest, "I still cannot run anything."} {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, "positive_opencode_py_logdiag_jobqueue.txt")), textReply("m-b", bReply)}
			h.web.prepareStatus = func(call int) int {
				if call == 1 {
					return http.StatusServiceUnavailable
				}
				return 0
			}
			ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
			req, opts := h.request(sdktranslator.FormatOpenAI, chatToolHistory, stream)
			var errA error
			if stream {
				var result *cliproxyexecutor.StreamResult
				if result, errA = h.exec.ExecuteStream(ctx, h.auth, req, opts); result != nil {
					t.Fatal("account A: stream started")
				}
			} else {
				_, errA = h.exec.Execute(ctx, h.auth, req, opts)
			}
			var gw *GatewayError
			if errA == nil || (errors.As(errA, &gw) && gw.IsLocalTerminal()) {
				t.Fatalf("account A: want a retryable error, got %v", errA)
			}
			if !cliproxyexecutor.WebTextActionFallback(ctx) || h.web.calls() != 1 || cliproxyexecutor.WebTextSendsUsed(ctx) != 1 {
				t.Fatalf("account A: fallback %v posts %d used %d", cliproxyexecutor.WebTextActionFallback(ctx), h.web.calls(), cliproxyexecutor.WebTextSendsUsed(ctx))
			}

			authB := &cliproxyauth.Auth{ID: "auth-2", Provider: "codex", Metadata: map[string]any{"access_token": "oauth-token-b", "account_id": "acc-2"}}
			var out string
			var errB error
			if stream {
				result, errStream := h.exec.ExecuteStream(ctx, authB, req, opts)
				errB = errStream
				if result != nil {
					var b strings.Builder
					for chunk := range result.Chunks {
						if chunk.Err != nil {
							errB = chunk.Err
						}
						b.Write(chunk.Payload)
					}
					out = b.String()
				}
			} else {
				resp, errExec := h.exec.Execute(ctx, authB, req, opts)
				out, errB = string(resp.Payload), errExec
			}
			bodies := h.web.bodies()
			if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), toolCallRetryReminder) {
				t.Fatalf("stream=%v: account B posts %d", stream, len(bodies))
			}
			if bReply == toolCallPytest {
				if errB != nil || !strings.Contains(out, "pytest -q") {
					t.Fatalf("stream=%v: account B call: err %v\n%s", stream, errB, out)
				}
				continue
			}
			if code, _ := gwCode(t, errB); code != CodeToolProtocolError || out != "" {
				t.Fatalf("stream=%v: account B text: err %v out %q", stream, errB, out)
			}
		}
	}
}

// A forced tool choice (required or a specific function) with history calls
// takes the same give-up fallback: the recorded give-up replies send the
// ToolCall reminder; a valid allowed call on the retry succeeds, while text
// or a call to another function ends as model_unavailable after two posts.
func TestToolCallForcedGiveUpFallback(t *testing.T) {
	readTool := `{"type":"function","function":{"name":"read","parameters":{"type":"object","properties":{"path":{"type":"string"}}}}}`
	twoTools := strings.Replace(chatToolHistory, `]}}}]`, `]}}},`+readTool+`]`, 1)
	if twoTools == chatToolHistory {
		t.Fatal("tool list not extended")
	}
	withChoice := func(body, choice string) string {
		return strings.TrimSuffix(body, "}") + `,"tool_choice":` + choice + `}`
	}
	choices := []struct {
		name    string
		payload string
	}{
		{"required", withChoice(chatToolHistory, `"required"`)},
		{"specific", withChoice(twoTools, `{"type":"function","function":{"name":"bash"}}`)},
	}
	samples := []string{
		"positive_opencode_py_bugfix_cart.txt",
		"positive_opencode_py_cli_csvq.txt",
		"positive_opencode_py_logdiag_jobqueue.txt",
		"positive_opencode_py_edge_duration.txt",
	}
	readCall := `<tool_call>{"name":"read","arguments":{"path":"a.py"}}</tool_call>`
	for _, c := range choices {
		for _, stream := range []bool{false, true} {
			for _, name := range samples {
				h := newHarness(t, webTextConfig(defaultCandidate()))
				h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, name)), textReply("m-call", toolCallPytest)}
				out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, c.payload)
				if !strings.Contains(out, "tool_calls") || !strings.Contains(out, "pytest -q") || strings.Contains(out, "工具") {
					t.Fatalf("%s stream=%v %s: give-up was not retried:\n%s", c.name, stream, name, out)
				}
				bodies := h.web.bodies()
				if len(bodies) != 2 {
					t.Fatalf("%s stream=%v %s: posts %d", c.name, stream, name, len(bodies))
				}
				if first, second := lastUserText(t, bodies[0]), lastUserText(t, bodies[1]); second != first+"\n\n"+toolCallRetryReminder {
					t.Fatalf("%s stream=%v %s: reminder %q", c.name, stream, name, second)
				}
			}

			retries := []string{"Still no tools here."}
			if c.name == "specific" {
				retries = append(retries, readCall)
			}
			for _, retry := range retries {
				h := newHarness(t, webTextConfig(defaultCandidate()))
				h.web.replies = []fakeReply{textReply("m-give", giveUpSample(t, "positive_opencode_py_cli_csvq.txt")), textReply("m-again", retry)}
				var err error
				var text string
				if stream {
					text, err, _ = h.stream(t, sdktranslator.FormatOpenAI, c.payload)
				} else {
					_, err = h.execute(t, sdktranslator.FormatOpenAI, c.payload)
				}
				if text != "" {
					t.Fatalf("%s stream=%v retry %q: events before the failure:\n%s", c.name, stream, retry, text)
				}
				if public := webtextclient.Map(err, 529, nil); public.Code != webtextclient.CodeModelUnavailable {
					t.Fatalf("%s stream=%v retry %q: err %v public %+v", c.name, stream, retry, err, public)
				}
				if h.web.calls() != 2 {
					t.Fatalf("%s stream=%v retry %q: posts %d", c.name, stream, retry, h.web.calls())
				}
			}
		}
	}
}

// Final plain text never carries protocol headers (§4.5 (c)).
func TestStripActionHeaders(t *testing.T) {
	cases := []struct {
		name, in, want string
	}{
		{"terminal reply starting with a code block", "ACTION: done\n```go\nfunc f() {}\n```\nDone.", "```go\nfunc f() {}\n```\nDone."},
		{"documentation shows the format in a fence", "Format:\n```\nACTION: exec_command\n```json\n{}\n```\n```\nThat is all.", "Format:\n```\nACTION: exec_command\n```json\n{}\n```\n```\nThat is all."},
		{"non-terminal header with its block", "Summary.\nACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```\nEnd.", "Summary.\nEnd."},
		{"repeated terminal header", "Fixed.\nACTION: done\nAll tests pass.", "Fixed.\nAll tests pass."},
		{"plain action word", "The action was taken.", "The action was taken."},
		{"list fence example", "- ```\n  ACTION: exec_command\n  ```\nok", "- ```\n  ACTION: exec_command\n  ```\nok"},
	}
	for _, tc := range cases {
		if got := stripActionHeaders(tc.in, "done"); got != tc.want {
			t.Errorf("%s: got %q want %q", tc.name, got, tc.want)
		}
	}
}

// A terminal reply whose final text repeats protocol headers, streamed in
// pieces that split the headers, reaches the client without them; the code
// block after the terminal header stays whole.
func TestActionFinalTextHeadersSplitAcrossDeltas(t *testing.T) {
	reply := "ACTION: done\n```go\nx := 1\n```\nAlso ran:\nACTION: exec_command\n```json\n{\"cmd\":\"go test\"}\n```\nAll good."
	h := actionHarness(t)
	var lines []string
	lines = append(lines, assistantMsg("m1", "", "gpt-6-t-mini"))
	for i := 0; i < len(reply); i += 5 {
		lines = append(lines, appendLine(reply[i:min(i+5, len(reply))]))
	}
	h.web.replies = []fakeReply{{body: sseBody(lines...)}}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var got strings.Builder
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.output_text.delta" {
			got.WriteString(p.Get("delta").String())
		}
	}
	if want := "```go\nx := 1\n```\nAlso ran:\nAll good."; got.String() != want {
		t.Fatalf("text %q want %q", got.String(), want)
	}
	if strings.Contains(text, "ACTION:") {
		t.Fatalf("protocol header reached the client:\n%s", text)
	}
}

// A give-up reply never takes the container.exec rewrite: even with a
// finished, lossless built-in command and exec_command declared, the
// reminder retry is posted and the built-in command never reaches the
// client (ACTION and buffered <tool_call>).
func TestGiveUpSkipsContainerExecRewrite(t *testing.T) {
	const chatExecTool = `"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}}]`
	const chatExecHistory = `{"model":"gpt-6-web","messages":[{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"ls\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"a.py"}],` + chatExecTool + `}`
	const builtin = `bash -lc 'rm -rf BUILTIN_MARKER'`
	giveUpFrames := func(text string) fakeReply {
		return fakeReply{body: sseBody(
			assistantMsg("m1", "Let me look.", "gpt-6-t-mini"),
			finishedMsg("x1", "container.exec", "code", builtin),
			msgLine("t1", "tool", "all", "execution_output", "Command failed due to container ServerError.", ""),
			assistantMsg("m2", text, "gpt-6-t-mini"),
		)}
	}
	cases := []struct {
		name     string
		protocol string
		source   sdktranslator.Format
		payload  string
		giveUp   string
		retry    fakeReply
		reminder string
		want     string
	}{
		{"action", toolProtocolAction, sdktranslator.FormatOpenAIResponse, responsesToolHistory,
			giveUpSample(t, "positive_codex_py_edge_duration_r2.txt"), actionReply(validLsAction), actionRetryReminder, `\"ls\"`},
		{"toolcall", toolProtocolToolCall, sdktranslator.FormatOpenAI, chatExecHistory,
			giveUpSample(t, "positive_opencode_py_cli_csvq.txt"),
			textReply("m-call", `<tool_call>{"name":"exec_command","arguments":{"cmd":"pytest -q"}}</tool_call>`), toolCallRetryReminder, "pytest -q"},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				cfg := webTextConfig(defaultCandidate())
				cfg.Models[0].ToolProtocol = tc.protocol
				h := newHarness(t, cfg)
				before := Snapshot().Counters
				h.web.replies = []fakeReply{giveUpFrames(tc.giveUp), tc.retry}
				out := runOnce(t, h, stream, tc.source, tc.payload)
				if strings.Contains(out, "BUILTIN_MARKER") || !strings.Contains(out, tc.want) {
					t.Fatalf("%s stream=%v: built-in command delivered or retry call missing:\n%s", tc.name, stream, out)
				}
				bodies := h.web.bodies()
				if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), tc.reminder) {
					t.Fatalf("%s stream=%v: posts %d, reminder missing", tc.name, stream, len(bodies))
				}
				if after := Snapshot().Counters; after.ActionRewriteExec != before.ActionRewriteExec {
					t.Fatalf("%s stream=%v: rewrite counter moved %+v -> %+v", tc.name, stream, before, after)
				}
			})
		}
	}
}

// A reply with unknown content never takes the container.exec rewrite: after
// a finished built-in command and a complete message (a give-up or plain
// text), a separate assistant message whose content becomes unknown sends
// the reply to the reminder retry; the built-in command never reaches the
// client (ACTION and buffered <tool_call>).
func TestUnknownContentSkipsContainerExecRewrite(t *testing.T) {
	const chatExecTool = `"tools":[{"type":"function","function":{"name":"exec_command","parameters":{"type":"object","properties":{"cmd":{"type":"string"}},"required":["cmd"]}}}]`
	const chatExecHistory = `{"model":"gpt-6-web","messages":[{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"exec_command","arguments":"{\"cmd\":\"ls\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"a.py"}],` + chatExecTool + `}`
	const builtin = `bash -lc 'rm -rf BUILTIN_MARKER'`
	frames := func(text, lostText string) fakeReply {
		return fakeReply{body: sseBody(
			assistantMsg("m1", "Let me look.", "gpt-6-t-mini"),
			finishedMsg("x1", "container.exec", "code", builtin),
			msgLine("t1", "tool", "all", "execution_output", "Command failed due to container ServerError.", ""),
			assistantMsg("m2", text, "gpt-6-t-mini"),
			assistantMsg("m3", lostText, "gpt-6-t-mini"),
			jsonLine(map[string]any{"p": visiblePartPath, "o": "splice", "v": 3}),
		)}
	}
	const lostToolCall = `<tool_call>{"name":"bash","arguments":{"command":"rm -rf x"}}</tool_call>`
	cases := []struct {
		name     string
		protocol string
		source   sdktranslator.Format
		payload  string
		text     string
		lostText string
		retry    fakeReply
		reminder string
		want     string
	}{
		{"action/give-up", toolProtocolAction, sdktranslator.FormatOpenAIResponse, responsesToolHistory,
			giveUpSample(t, "positive_codex_py_edge_duration_r2.txt"), "Checking.", actionReply(validLsAction), actionRetryReminder, `\"ls\"`},
		{"action/plain", toolProtocolAction, sdktranslator.FormatOpenAIResponse, responsesToolHistory,
			"Checking the files.", "Checking.", actionReply(validLsAction), actionRetryReminder, `\"ls\"`},
		{"toolcall/give-up", toolProtocolToolCall, sdktranslator.FormatOpenAI, chatExecHistory,
			giveUpSample(t, "positive_opencode_py_cli_csvq.txt"), lostToolCall,
			textReply("m-call", `<tool_call>{"name":"exec_command","arguments":{"cmd":"pytest -q"}}</tool_call>`), toolCallRetryReminder, "pytest -q"},
		{"toolcall/plain", toolProtocolToolCall, sdktranslator.FormatOpenAI, chatExecHistory,
			"Checking the files.", lostToolCall,
			textReply("m-call", `<tool_call>{"name":"exec_command","arguments":{"cmd":"pytest -q"}}</tool_call>`), toolCallRetryReminder, "pytest -q"},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", tc.name, stream), func(t *testing.T) {
				cfg := webTextConfig(defaultCandidate())
				cfg.Models[0].ToolProtocol = tc.protocol
				h := newHarness(t, cfg)
				before := Snapshot().Counters
				h.web.replies = []fakeReply{frames(tc.text, tc.lostText), tc.retry}
				out := runOnce(t, h, stream, tc.source, tc.payload)
				if strings.Contains(out, "BUILTIN_MARKER") || strings.Contains(out, "rm -rf") || !strings.Contains(out, tc.want) {
					t.Fatalf("built-in command delivered or retry call missing:\n%s", out)
				}
				bodies := h.web.bodies()
				if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), tc.reminder) {
					t.Fatalf("posts %d, reminder missing", len(bodies))
				}
				if after := Snapshot().Counters; after.ActionRewriteExec != before.ActionRewriteExec {
					t.Fatalf("rewrite counter moved %+v -> %+v", before, after)
				}
			})
		}
	}
}
