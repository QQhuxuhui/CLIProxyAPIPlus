package webtext

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const actionPwd = "ACTION: exec_command\n```json\n{\"cmd\":\"pwd\"}\n```"

func callCmd(t *testing.T, ops []Op) string {
	t.Helper()
	for _, op := range ops {
		if op.Kind == OpCall {
			return gjson.Get(op.Call.Arguments, "cmd").String()
		}
	}
	return ""
}

// A full snapshot of an earlier message (another message came in between,
// no stream index) replaces that message's text in place: the withdrawn
// action is not emitted, and a new action in it is.
func TestActionFullSnapshotOfEarlierMessage(t *testing.T) {
	for _, buffered := range []bool{false, true} {
		ops, err := runActionCursor(t, buffered,
			assistantMsg("m1", actionLs, "s1"),
			assistantMsg("m2", "Plain answer.", "s1"),
			assistantMsg("m1", "已撤回", "s1"),
			"data: [DONE]",
		)
		if err != nil || hasCall(ops) {
			t.Fatalf("buffered=%v: withdrawn call: ops %+v err %v", buffered, ops, err)
		}
		if got := opsText(ops); got != "已撤回\n\nPlain answer." {
			t.Fatalf("buffered=%v: text %q", buffered, got)
		}

		ops, err = runActionCursor(t, buffered,
			assistantMsg("m1", actionLs, "s1"),
			assistantMsg("m2", "Plain answer.", "s1"),
			assistantMsg("m1", actionPwd, "s1"),
			"data: [DONE]",
		)
		if err != nil || callCmd(t, ops) != "pwd" {
			t.Fatalf("buffered=%v: want the pwd call: ops %+v err %v", buffered, ops, err)
		}
	}
}

// The same four frames through the stream and non-stream executor entries.
func TestActionFullSnapshotOfEarlierMessageExecutor(t *testing.T) {
	body := sseBody(
		assistantMsg("m1", actionLs, "gpt-6-t-mini"),
		assistantMsg("m2", "Plain answer.", "gpt-6-t-mini"),
		assistantMsg("m1", "已撤回", "gpt-6-t-mini"),
	)
	h := actionHarness(t)
	h.web.replies = []fakeReply{{body: body}}
	resp, err := h.execute(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(string(resp.Payload), "function_call") || !strings.Contains(string(resp.Payload), "已撤回") {
		t.Fatalf("output %s", resp.Payload)
	}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil || strings.Contains(text, "function_call") || !strings.Contains(text, "已撤回") {
		t.Fatalf("stream err %v\n%s", err, text)
	}
}

// An ACTION shown inside a <CodeBlock> component is an example (a fence after
// UI cleaning), not a call; the same text outside the component is a call.
func TestActionInsideCodeBlockIsNotACall(t *testing.T) {
	example := "调用格式如下：\n<CodeBlock language=\"text\">\n" + actionPwd + "\n</CodeBlock>\n照此格式即可。"
	for _, buffered := range []bool{false, true} {
		ops, err := runActionCursor(t, buffered, assistantMsg("m1", example, "s1"), "data: [DONE]")
		if err != nil || hasCall(ops) {
			t.Fatalf("buffered=%v: example became a call: ops %+v err %v", buffered, ops, err)
		}
		got := opsText(ops)
		if strings.Contains(got, "<CodeBlock") || !strings.Contains(got, "```text\nACTION: exec_command") {
			t.Fatalf("buffered=%v: text not cleaned: %q", buffered, got)
		}

		plain := "调用格式如下：\n" + actionPwd + "\n照此格式即可。"
		ops, err = runActionCursor(t, buffered, assistantMsg("m1", plain, "s1"), "data: [DONE]")
		if err != nil || callCmd(t, ops) != "pwd" {
			t.Fatalf("buffered=%v: real call missed: ops %+v err %v", buffered, ops, err)
		}
	}
}

// fallbackSwitch runs account A (first reply with an invalid ACTION, the
// reminder retry's prepare answers 503) and then, like the conductor after
// the retryable error, account B with the same logical request context. It
// returns B's result.
func fallbackSwitch(t *testing.T, stream bool, bReply string) (*harness, cliproxyexecutor.Response, string, error) {
	t.Helper()
	return fallbackSwitchWith(t, stream, bReply, nil)
}

// fallbackSwitchWith is fallbackSwitch with a hook run between the two
// account attempts (e.g. a config reload).
func fallbackSwitchWith(t *testing.T, stream bool, bReply string, between func()) (*harness, cliproxyexecutor.Response, string, error) {
	t.Helper()
	h := actionHarness(t)
	malformed := "ACTION: exec_command\n```json\n{\"cmd\": \n```"
	h.web.replies = []fakeReply{actionReply(malformed), actionReply(bReply)}
	h.web.prepareStatus = func(call int) int {
		if call == 1 {
			return http.StatusServiceUnavailable
		}
		return 0
	}
	ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
	req, opts := h.request(sdktranslator.FormatOpenAIResponse, actionResponsesPayload, stream)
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
	if !cliproxyexecutor.WebTextActionFallback(ctx) {
		t.Fatal("account A: the fallback was not recorded")
	}
	if h.web.calls() != 1 || cliproxyexecutor.WebTextSendsUsed(ctx) != 1 {
		t.Fatalf("account A: posts %d used %d", h.web.calls(), cliproxyexecutor.WebTextSendsUsed(ctx))
	}

	if between != nil {
		between()
	}
	authB := &cliproxyauth.Auth{ID: "auth-2", Provider: "codex", Metadata: map[string]any{
		"access_token": "oauth-token-b", "account_id": "acc-2",
	}}
	if stream {
		result, errB := h.exec.ExecuteStream(ctx, authB, req, opts)
		if errB != nil {
			return h, cliproxyexecutor.Response{}, "", errB
		}
		var b strings.Builder
		for chunk := range result.Chunks {
			if chunk.Err != nil {
				return h, cliproxyexecutor.Response{}, b.String(), &inStreamError{chunk.Err}
			}
			b.Write(chunk.Payload)
			b.WriteString("\n")
		}
		return h, cliproxyexecutor.Response{}, b.String(), nil
	}
	resp, errB := h.exec.Execute(ctx, authB, req, opts)
	return h, resp, string(resp.Payload), errB
}

// D13/D14 across accounts: after the reminder retry failed before it was
// sent, the next account sends the reminder and only a valid call succeeds;
// plain text ends as model_unavailable with no stream events, and the
// logical request posts at most two conversations.
func TestActionFallbackSurvivesAccountSwitch(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h, _, text, err := fallbackSwitch(t, stream, "The terminal is unavailable in this session.")
		if stream && text != "" {
			t.Fatalf("stream=%v: events before the failure:\n%s", stream, text)
		}
		if code, _ := gwCode(t, err); code != CodeToolProtocolError {
			t.Fatalf("stream=%v: err %v", stream, err)
		}
		var classifier webtextclient.Classifier
		if c, ok := err.(webtextclient.Classifier); ok {
			classifier = c
		}
		if classifier == nil || classifier.WebTextClientCode() != webtextclient.CodeModelUnavailable {
			t.Fatalf("stream=%v: client code: %v", stream, err)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 {
			t.Fatalf("stream=%v: conversation posts = %d", stream, len(bodies))
		}
		second := sentMessages(t, bodies[1])
		if last := second[len(second)-1].Get("content.parts.0").String(); !strings.HasSuffix(last, actionRetryReminder) {
			t.Fatalf("stream=%v: account B did not send the reminder: %q", stream, last)
		}

		h, resp, text, err := fallbackSwitch(t, stream, validLsAction)
		if err != nil {
			t.Fatalf("stream=%v: valid call on account B: %v", stream, err)
		}
		if !stream {
			text = string(resp.Payload)
		}
		if !strings.Contains(text, "function_call") || !strings.Contains(text, `\"cmd\":\"ls\"`) {
			t.Fatalf("stream=%v: output\n%s", stream, text)
		}
		if h.web.calls() != 2 {
			t.Fatalf("stream=%v: conversation posts = %d", stream, h.web.calls())
		}
	}
}
