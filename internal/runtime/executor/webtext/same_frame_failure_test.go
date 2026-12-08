package webtext

import (
	"errors"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const stopEndChatReq = `{"model":"gpt-6-web","stop":"END","messages":[{"role":"user","content":"hi"}]}`

// failedAssistantSnapshot is one frame carrying a visible assistant message
// with text and status failed.
func failedAssistantSnapshot(id, text string) string {
	msg := map[string]any{
		"id":        id,
		"author":    map[string]any{"role": "assistant"},
		"recipient": "all",
		"content":   map[string]any{"content_type": "text", "parts": []any{text}},
		"status":    "failed",
		"metadata":  map[string]any{"model_slug": "gpt-6-t-mini"},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

// failedPatchBatch is one frame appending text and setting status failed.
func failedPatchBatch(text string) string {
	return jsonLine(map[string]any{"o": "patch", "v": []any{
		map[string]any{"p": visiblePartPath, "o": "append", "v": text},
		map[string]any{"p": "/message/status", "o": "replace", "v": "failed"},
	}})
}

func assertPreCommitUpstreamFailure(t *testing.T, mode string, err error) {
	t.Helper()
	var inStream *inStreamError
	if errors.As(err, &inStream) {
		t.Fatalf("%s: got in-stream error %v, want a pre-commit function error", mode, err)
	}
	var uf *UpstreamFailure
	if !errors.As(err, &uf) || uf.StatusCode() != 502 {
		t.Fatalf("%s: err = %v, want UpstreamFailure 502", mode, err)
	}
	if lt, ok := err.(interface{ IsLocalTerminal() bool }); ok && lt.IsLocalTerminal() {
		t.Fatalf("%s: upstream failure must stay retryable", mode)
	}
}

func TestSameFrameFailureBeatsChatStopPreCommit(t *testing.T) {
	bodies := map[string]string{
		"full snapshot":   sseBody(failedAssistantSnapshot("m1", "partial END"), `data: [DONE]`),
		"batched patches": sseBody(assistantMsg("m1", "", "gpt-6-t-mini"), failedPatchBatch("partial END"), `data: [DONE]`),
	}
	for name, body := range bodies {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
			resp, err := h.execute(t, sdktranslator.FormatOpenAI, stopEndChatReq)
			if err == nil {
				t.Fatalf("non-stream succeeded: %s", resp.Payload)
			}
			assertPreCommitUpstreamFailure(t, "non-stream", err)
			text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, stopEndChatReq)
			if err == nil {
				t.Fatalf("stream succeeded:\n%s", text)
			}
			assertPreCommitUpstreamFailure(t, "stream", err)
		})
	}
}

func TestSameFrameFailureAfterCommitIsStreamError(t *testing.T) {
	for name, failing := range map[string]string{
		"full snapshot":   failedAssistantSnapshot("m1", "Hello there. partial END"),
		"batched patches": failedPatchBatch(" partial END"),
	} {
		t.Run(name, func(t *testing.T) {
			body := sseBody(assistantMsg("m1", "Hello there.", "gpt-6-t-mini"), failing, `data: [DONE]`)
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.reply = func(int, string) fakeReply { return fakeReply{body: body} }
			text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, stopEndChatReq)
			var inStream *inStreamError
			if !errors.As(err, &inStream) {
				t.Fatalf("err = %v, want an in-stream error\n%s", err, text)
			}
			if !strings.Contains(text, `"content":"Hello`) {
				t.Fatalf("earlier text was not committed:\n%s", text)
			}
			if strings.Contains(text, `"finish_reason":"`) {
				t.Fatalf("stream must not end with a success terminal:\n%s", text)
			}
		})
	}
}
