package webtext

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

func actionHarness(t *testing.T) *harness {
	t.Helper()
	cfg := webTextConfig(defaultCandidate())
	cfg.Models[0].ToolProtocol = toolProtocolAction
	return newHarness(t, cfg)
}

const actionResponsesPayload = `{"model":"gpt-6-web","input":"list the files",` + actionExecTools + `}`

func actionReply(text string) fakeReply {
	return fakeReply{body: sseBody(assistantMsg("m-"+text[:4], text, "gpt-6-t-mini"))}
}

const validLsAction = "ACTION: exec_command\n```json\n{\"cmd\":\"ls\"}\n```"

func sentMessages(t *testing.T, body map[string]any) []gjson.Result {
	t.Helper()
	raw, _ := json.Marshal(body["messages"])
	return gjson.ParseBytes(raw).Array()
}

func (f *fakeWeb) bodies() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]map[string]any(nil), f.convBodies...)
}

// The Codex CLI request through the executor uses ACTION and returns one
// function call; the prepare prompt is the client's last user text.
func TestActionExecuteValidCall(t *testing.T) {
	h := actionHarness(t)
	h.web.replies = []fakeReply{actionReply("Listing.\n\n" + validLsAction)}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	item := gjson.GetBytes(resp.Payload, "output.0")
	if item.Get("type").String() != "function_call" || item.Get("name").String() != "exec_command" || gjson.Parse(item.Get("arguments").String()).Get("cmd").String() != "ls" {
		t.Fatalf("output %s", resp.Payload)
	}
	if len(gjson.GetBytes(resp.Payload, "output").Array()) != 1 {
		t.Fatalf("only the call is returned: %s", resp.Payload)
	}
	msgs := sentMessages(t, h.web.lastBody())
	if !strings.HasPrefix(msgs[0].Get("content.parts.0").String(), identityHead+"\n\n"+actionHead+"\n\n") {
		t.Fatalf("system = %s", msgs[0].Raw)
	}
	if h.web.calls() != 1 {
		t.Fatalf("calls = %d", h.web.calls())
	}
}

// A visible, lossless container.exec command becomes exec_command with the
// wrapper kept, without a second upstream request.
func TestActionStreamRewritesContainerExec(t *testing.T) {
	h := actionHarness(t)
	before := Snapshot().Counters
	h.web.replies = []fakeReply{{body: sseBody(
		assistantMsg("m1", "Let me look.", "gpt-6-t-mini"),
		finishedMsg("x1", "container.exec", "code", `bash -lc 'ls -la && cat README.md'`),
		msgLine("t1", "tool", "all", "execution_output", "Command failed due to container ServerError.", ""),
	)}}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var args, name string
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.output_item.done" && p.Get("item.type").String() == "function_call" {
			name, args = p.Get("item.name").String(), p.Get("item.arguments").String()
		}
		if p.Get("type").String() == "response.output_text.delta" {
			t.Fatalf("text emitted with the rewritten call: %s", p.Raw)
		}
	}
	if name != "exec_command" || args != `{"cmd":"bash -lc 'ls -la && cat README.md'"}` {
		t.Fatalf("call %q %s\n%s", name, args, text)
	}
	after := Snapshot().Counters
	if h.web.calls() != 1 || after.ActionRewriteExec != before.ActionRewriteExec+1 || after.ActionRetry != before.ActionRetry {
		t.Fatalf("calls %d counters %+v -> %+v", h.web.calls(), before, after)
	}
}

// The recorded ambiguous bash -lc reply is not rewritten; one internal retry
// with the reminder produces the call.
func TestActionRetryAfterAmbiguousContainerExec(t *testing.T) {
	h := actionHarness(t)
	capture, errRead := os.ReadFile(filepath.Join("testdata", "container_exec_unquoted_bash.sse"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	before := Snapshot().Counters
	h.web.replies = []fakeReply{{body: string(capture)}, actionReply(validLsAction)}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	item := gjson.GetBytes(resp.Payload, "output.0")
	if item.Get("type").String() != "function_call" || gjson.Parse(item.Get("arguments").String()).Get("cmd").String() != "ls" {
		t.Fatalf("output %s", resp.Payload)
	}
	bodies := h.web.bodies()
	if len(bodies) != 2 {
		t.Fatalf("conversation posts = %d", len(bodies))
	}
	first, second := sentMessages(t, bodies[0]), sentMessages(t, bodies[1])
	lastFirst := first[len(first)-1].Get("content.parts.0").String()
	lastSecond := second[len(second)-1].Get("content.parts.0").String()
	if strings.Contains(lastFirst, actionRetryReminder) || lastSecond != lastFirst+"\n\n"+actionRetryReminder {
		t.Fatalf("retry reminder: first %q second %q", lastFirst, lastSecond)
	}
	if first[0].Get("id").String() == second[0].Get("id").String() {
		t.Fatalf("retry reused message ids")
	}
	after := Snapshot().Counters
	if after.ActionRetry != before.ActionRetry+1 || after.ActionRetryOK != before.ActionRetryOK+1 || after.ActionRewriteExec != before.ActionRewriteExec {
		t.Fatalf("counters %+v -> %+v", before, after)
	}
}

// When the retry still has no valid action the stream fails before any
// event reaches the client (D4, D13), with the gateway status.
func TestActionStreamFailureEmitsNoEvents(t *testing.T) {
	h := actionHarness(t)
	before := Snapshot().Counters
	h.web.replies = []fakeReply{
		actionReply("The terminal is not available in this session, so I cannot run commands."),
		actionReply("The terminal is still not available."),
	}
	payload := strings.TrimSuffix(actionResponsesPayload, "}") + `,"tool_choice":"required"}`
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, true)
	result, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
	if result != nil {
		n := 0
		for range result.Chunks {
			n++
		}
		t.Fatalf("stream started with %d chunks", n)
	}
	if code, status := gwCode(t, err); code != CodeToolProtocolError || status != 529 {
		t.Fatalf("err %v", err)
	}
	var classifier webtextclient.Classifier
	if c, ok := err.(webtextclient.Classifier); ok {
		classifier = c
	}
	if classifier == nil || classifier.WebTextClientCode() != webtextclient.CodeModelUnavailable {
		t.Fatalf("client code: %v", err)
	}
	after := Snapshot().Counters
	if h.web.calls() != 2 || after.ActionRetry != before.ActionRetry+1 || after.ActionRetryOK != before.ActionRetryOK {
		t.Fatalf("calls %d counters %+v -> %+v", h.web.calls(), before, after)
	}
	if slotsHeld(h.auth.ID) != 0 {
		t.Fatalf("slot leaked")
	}
}

// Plain text that never entered the fallback ends normally.
func TestActionPlainTextEndsNormally(t *testing.T) {
	h := actionHarness(t)
	h.web.replies = []fakeReply{actionReply("Which directory do you mean?")}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil || !strings.Contains(text, "Which directory do you mean?") || h.web.calls() != 1 {
		t.Fatalf("err %v calls %d\n%s", err, h.web.calls(), text)
	}
}

// The send budget (D14) is drawn by ACTION conversation POSTs only: an
// exhausted budget stops the internal retry without a second POST.
func TestActionSendBudget(t *testing.T) {
	h := actionHarness(t)
	h.web.replies = []fakeReply{actionReply("I would rather not."), actionReply(validLsAction)}
	payload := strings.TrimSuffix(actionResponsesPayload, "}") + `,"tool_choice":"required"}`
	ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 1)
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, false)
	_, err := h.exec.Execute(ctx, h.auth, req, opts)
	if code, status := gwCode(t, err); code != CodeSendBudgetExhausted || status != 529 {
		t.Fatalf("err %v", err)
	}
	var gw *GatewayError
	if gw, _ = err.(*GatewayError); gw == nil || !gw.IsLocalTerminal() || gw.WebTextClientCode() != webtextclient.CodeModelUnavailable {
		t.Fatalf("budget error is not a local terminal model_unavailable: %v", err)
	}
	if h.web.calls() != 1 || cliproxyexecutor.WebTextSendsUsed(ctx) != 1 {
		t.Fatalf("posts %d used %d", h.web.calls(), cliproxyexecutor.WebTextSendsUsed(ctx))
	}

	// A budget of two allows the retry.
	h.web.mu.Lock()
	h.web.convCalls, h.web.convBodies = 0, nil
	h.web.mu.Unlock()
	ctx = cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
	if _, err = h.exec.Execute(ctx, h.auth, req, opts); err != nil {
		t.Fatalf("retry within budget: %v", err)
	}
	if h.web.calls() != 2 || cliproxyexecutor.WebTextSendsUsed(ctx) != 2 {
		t.Fatalf("posts %d used %d", h.web.calls(), cliproxyexecutor.WebTextSendsUsed(ctx))
	}

	// Requests outside ACTION mode never draw from the budget.
	ctx = cliproxyexecutor.WithWebTextSendBudget(context.Background(), 0)
	req, opts = h.request(sdktranslator.FormatOpenAI, chatWithTool, false)
	h.web.replies = []fakeReply{{body: toolCallReply("gpt-6-t-mini")}}
	h.web.mu.Lock()
	h.web.convCalls = 0
	h.web.mu.Unlock()
	if _, err = h.exec.Execute(ctx, h.auth, req, opts); err != nil {
		t.Fatalf("tool_call request with an empty budget: %v", err)
	}
	if cliproxyexecutor.WebTextSendsUsed(ctx) != 0 {
		t.Fatalf("tool_call request drew from the budget")
	}
}

// limitedHook allows a fixed number of reservations.
type limitedHook struct {
	mu   sync.Mutex
	left int
}

func (l *limitedHook) Reserve(*cliproxyauth.Auth, time.Time) (Ticket, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.left <= 0 {
		return nil, ErrReservationFull
	}
	l.left--
	return noopTicket{}, nil
}

func (l *limitedHook) EstimateRecover(string, time.Time) time.Time { return time.Time{} }
func (l *limitedHook) OnHourlyCap(string, time.Time) time.Time     { return time.Time{} }
func (l *limitedHook) OnStreamLimit(string, time.Time) time.Time   { return time.Time{} }

// A retry that cannot reserve quota ends like a failed fallback.
func TestActionRetryReservationFailure(t *testing.T) {
	h := actionHarness(t)
	SetQuotaHook(&limitedHook{left: 1})
	t.Cleanup(func() { SetQuotaHook(nil) })
	h.web.replies = []fakeReply{{body: sseBody(assistantMsg("m1", "Running.", "gpt-6-t-mini"), finishedMsg("x1", "container.exec", "code", "bash -lc sed -n 1p a"))}}
	_, err := h.execute(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if code, status := gwCode(t, err); code != CodeToolProtocolError || status != 529 {
		t.Fatalf("err %v", err)
	}
	if h.web.calls() != 1 {
		t.Fatalf("posts = %d", h.web.calls())
	}
}

// Classification of the internal errors (public mapping is done elsewhere).
func TestWebTextClientCodes(t *testing.T) {
	cases := []struct {
		err  webtextclient.Classifier
		code string
	}{
		{NewContextLengthExceeded(529, ""), webtextclient.CodeContextLength},
		{NewUnsupportedInput("x"), webtextclient.CodeUnsupportedInput},
		{NewUnsupportedHistory(529, "x"), webtextclient.CodeUnsupportedRequest},
		{NewUnsupportedTransport(529), webtextclient.CodeUnsupportedRequest},
		{NewCompactUnsupported(), webtextclient.CodeUnsupportedRequest},
		{NewEmptyResponse(529, true), webtextclient.CodeModelUnavailable},
		{NewToolProtocolError(529, ""), webtextclient.CodeModelUnavailable},
		{NewCandidateUnavailable("m"), webtextclient.CodeModelUnavailable},
		{NewNoAvailableCandidate("a"), webtextclient.CodeModelUnavailable},
		{NewSendBudgetExhausted(529), webtextclient.CodeModelUnavailable},
		{&GatewayError{Code: "something_new"}, webtextclient.CodeModelUnavailable},
		{&UpstreamFailure{Code: CodeUpstreamStreamFailed}, webtextclient.CodeModelUnavailable},
		{&HourlyCapError{}, webtextclient.CodeRateLimited},
		{&AccountBusyError{}, webtextclient.CodeRateLimited},
		{NewInvalidToolSchema("t", nil), webtextclient.CodeInvalidRequest},
		{NewInvalidToolChoice("x"), webtextclient.CodeInvalidRequest},
	}
	for _, tc := range cases {
		if got := tc.err.WebTextClientCode(); got != tc.code {
			t.Errorf("%T %v: code %q, want %q", tc.err, tc.err, got, tc.code)
		}
	}
}
