package webtext

import (
	"bytes"
	"context"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	log "github.com/sirupsen/logrus"
)

const redactionCanary = "REDACTION_CANARY"

// captureProductionLog routes the standard logger through the production
// LogFormatter into a buffer for the test.
func captureProductionLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	logger := log.StandardLogger()
	prevOut, prevFormatter, prevLevel := logger.Out, logger.Formatter, logger.GetLevel()
	var buf bytes.Buffer
	logger.SetOutput(&buf)
	logger.SetFormatter(&logging.LogFormatter{})
	logger.SetLevel(log.InfoLevel)
	t.Cleanup(func() {
		logger.SetOutput(prevOut)
		logger.SetFormatter(prevFormatter)
		logger.SetLevel(prevLevel)
	})
	return &buf
}

// canaryStreamError runs an upstream reply with visible text followed by an
// SSE error frame whose message is a credential-like canary through the real
// decoder and processor, and returns the resulting stream error.
func canaryStreamError(t *testing.T) error {
	t.Helper()
	dec := NewDecoder()
	proc := NewProcessor(ProcessorOptions{Request: &Request{}, GatewayStatus: http.StatusBadGateway})
	var released []Op
	for _, line := range []string{
		assistantMsg("m1", "partial answer", "gpt-6-t-mini"),
		jsonLine(map[string]any{"type": "error", "error": map[string]any{"message": "access_token=" + redactionCanary}}),
	} {
		ops, _ := feed(dec, proc, line)
		released = append(released, ops...)
	}
	if len(released) == 0 {
		t.Fatal("visible text was not released before the error")
	}
	_, _, err := proc.Finish(nil)
	if err == nil || !strings.Contains(err.Error(), redactionCanary) {
		t.Fatalf("fixture: want the canary in the raw error, got %v", err)
	}
	return err
}

// §4.3: the per-request line never carries raw error text, records the
// bootstrap revocation as token_revoked and is visible through the
// production formatter with the attempt sequence and stop reason.
func TestLogicalRequestLogRedactsAndShowsAttempts(t *testing.T) {
	useLiveClock(t)
	buf := captureProductionLog(t)
	streamErr := canaryStreamError(t)

	f := newLiveFixture(t)
	f.e.steps[f.ids[0]] = func(context.Context, int) (*cliproxyexecutor.StreamResult, error) {
		// The conversation bootstrap rejected the credential (no send).
		return nil, &webimage.StatusError{Status: http.StatusUnauthorized, Kind: webimage.ErrorKindAuth, Stage: "bootstrap", Msg: "web image credential was rejected (token_revoked)"}
	}
	f.e.steps[f.ids[1]] = func(ctx context.Context, _ int) (*cliproxyexecutor.StreamResult, error) {
		cliproxyexecutor.NoteWebTextConversationSend(ctx)
		ch := make(chan cliproxyexecutor.StreamChunk, 2)
		ch <- cliproxyexecutor.StreamChunk{Payload: []byte("partial answer")}
		ch <- cliproxyexecutor.StreamChunk{Err: streamErr}
		close(ch)
		return &cliproxyexecutor.StreamResult{Chunks: ch}, nil
	}
	result, err := f.m.ExecuteStream(context.Background(), []string{"codex"}, cliproxyexecutor.Request{Model: liveAlias}, cliproxyexecutor.Options{})
	if err != nil {
		t.Fatalf("ExecuteStream: %v", err)
	}
	if drainStream(result) == nil {
		t.Fatal("expected the in-stream failure")
	}

	out := buf.String()
	var line string
	for _, l := range strings.Split(out, "\n") {
		if strings.Contains(l, "web text logical request") {
			line = l
		}
	}
	if line == "" {
		t.Fatalf("no logical request line in:\n%s", out)
	}
	if strings.Contains(out, redactionCanary) || strings.Contains(line, "access_token") || strings.Contains(line, "credential was rejected") {
		t.Fatalf("raw error text leaked into the log:\n%s", out)
	}
	for _, id := range f.ids {
		a, _ := f.m.GetByID(id)
		if acct, _ := a.Metadata["account_id"].(string); strings.Contains(line, acct) || strings.Contains(line, id) {
			t.Fatalf("raw account identifier in the line: %s", line)
		}
	}
	want := regexp.MustCompile(`\[info \] web text logical request id=- model=` + liveAlias + ` outcome=failed sends=1 fallback=false stop=\S+ attempts=\[acct#[0-9a-f]{8}/first/401:token_revoked,acct#[0-9a-f]{8}/retry/502:stream_error\] dur=\S+ error=502:stream_error$`)
	if !want.MatchString(line) {
		t.Fatalf("line does not show the sanitized summary:\n%s", line)
	}
}

// Free text in attempt results, stop reasons or error codes is replaced.
func TestLogicalRequestLineSanitizesCodes(t *testing.T) {
	line := logicalRequestLine(context.Background(), cliproxyexecutor.WebTextLogicalSummary{
		Model:      "gpt-6-web",
		Attempts:   []cliproxyexecutor.WebTextLogicalAttempt{{AccountKey: "user@example.com", Stage: "first", Result: "502 access_token=" + redactionCanary}},
		StopReason: "upstream said: access_token=" + redactionCanary,
		Failed:     true,
		Err:        &UpstreamFailure{Status: http.StatusBadGateway, Code: "x=" + redactionCanary, Message: "access_token=" + redactionCanary},
	})
	if strings.Contains(line, redactionCanary) || strings.Contains(line, "user@example.com") {
		t.Fatalf("unsanitized line: %s", line)
	}
	if !strings.Contains(line, "/first/502:other]") || !strings.Contains(line, "stop=other") || !strings.HasSuffix(line, "error=502:other") {
		t.Fatalf("line: %s", line)
	}
}
