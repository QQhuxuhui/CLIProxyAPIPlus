package webtext

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// Once the request entered the fallback (an unrewritable container.exec),
// the retry reply succeeds only with a valid call, also under the default
// tool_choice (D13): plain text or the terminal marker fails before any
// event and does not count as a successful retry.
func TestActionRetryWithoutCallFailsUnderDefaultToolChoice(t *testing.T) {
	capture, errRead := os.ReadFile(filepath.Join("testdata", "container_exec_unquoted_bash.sse"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	for _, retryText := range []string{
		"terminal unavailable",
		"ACTION: done\nAll finished.",
	} {
		h := actionHarness(t)
		before := Snapshot().Counters
		h.web.replies = []fakeReply{{body: string(capture)}, actionReply(retryText)}
		req, opts := h.request(sdktranslator.FormatOpenAIResponse, actionResponsesPayload, true)
		result, err := h.exec.ExecuteStream(context.Background(), h.auth, req, opts)
		if result != nil {
			n := 0
			for range result.Chunks {
				n++
			}
			t.Fatalf("%q: stream started with %d chunks", retryText, n)
		}
		if code, status := gwCode(t, err); code != CodeToolProtocolError || status != 529 {
			t.Fatalf("%q: err %v", retryText, err)
		}
		c, ok := err.(webtextclient.Classifier)
		if !ok || c.WebTextClientCode() != webtextclient.CodeModelUnavailable {
			t.Fatalf("%q: client code: %v", retryText, err)
		}
		after := Snapshot().Counters
		if h.web.calls() != 2 || after.ActionRetry != before.ActionRetry+1 || after.ActionRetryOK != before.ActionRetryOK {
			t.Fatalf("%q: calls %d counters %+v -> %+v", retryText, h.web.calls(), before, after)
		}
		if slotsHeld(h.auth.ID) != 0 {
			t.Fatalf("%q: slot leaked", retryText)
		}
	}
}

// The same fallback path succeeds when the retry yields a valid action.
func TestActionRetryWithCallSucceedsUnderDefaultToolChoice(t *testing.T) {
	capture, errRead := os.ReadFile(filepath.Join("testdata", "container_exec_unquoted_bash.sse"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	h := actionHarness(t)
	before := Snapshot().Counters
	h.web.replies = []fakeReply{{body: string(capture)}, actionReply(validLsAction)}
	text, err, _ := h.stream(t, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	var name string
	for _, p := range dataPayloads(text) {
		if p.Get("type").String() == "response.output_item.done" && p.Get("item.type").String() == "function_call" {
			name = p.Get("item.name").String()
		}
	}
	after := Snapshot().Counters
	if name != "exec_command" || after.ActionRetryOK != before.ActionRetryOK+1 {
		t.Fatalf("call %q counters %+v -> %+v\n%s", name, before, after, text)
	}
}
