package auth

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	"github.com/tidwall/gjson"
)

// settleWebTextStream settles a Manager-owned web-text logical request (SDK
// direct entry) once: immediately when ExecuteStream fails, otherwise when
// the returned stream ends, with its last in-stream error.
func settleWebTextStream(ctx context.Context, result *cliproxyexecutor.StreamResult, err error) *cliproxyexecutor.StreamResult {
	if err != nil || result == nil || result.Chunks == nil {
		cliproxyexecutor.SettleWebTextLogicalRequest(ctx, err)
		return result
	}
	src := result.Chunks
	out := make(chan cliproxyexecutor.StreamChunk)
	wrapped := *result
	wrapped.Chunks = out
	go func() {
		defer close(out)
		var streamErr error
		for chunk := range src {
			if chunk.Err != nil {
				streamErr = chunk.Err
			}
			select {
			case out <- chunk:
			case <-ctx.Done():
				cliproxyexecutor.SettleWebTextLogicalRequest(ctx, ctx.Err())
				// Drain so the producer never blocks on a gone consumer.
				for range src {
				}
				return
			}
		}
		cliproxyexecutor.SettleWebTextLogicalRequest(ctx, streamErr)
	}()
	return &wrapped
}

// noteWebTextAttempt adds one recorded execution result to the attempt
// sequence of the web-text logical request of ctx (observability, §4.3).
func noteWebTextAttempt(ctx context.Context, result Result, auth *Auth) {
	if !cliproxyexecutor.WebTextLogicalActive(ctx) {
		return
	}
	key := ""
	if auth != nil {
		key = CodexWebTextAccountKey(auth)
	}
	if key == "" {
		key = result.AuthID
	}
	cliproxyexecutor.NoteWebTextAttempt(ctx, key, webTextAttemptResult(result))
}

var webTextStatusCodePattern = regexp.MustCompile(`status \d+ \(([A-Za-z0-9_.-]+)\)`)

// webTextRejectedCodePattern matches the business code of a web credential
// rejection ("web image credential was rejected (token_revoked)").
var webTextRejectedCodePattern = regexp.MustCompile(`credential was rejected \(([a-z0-9_]{1,64})\)`)

// webTextAttemptResult renders a result as "ok" or "<status> <code>".
func webTextAttemptResult(result Result) string {
	if result.Success {
		return "ok"
	}
	if result.Error == nil {
		return "error"
	}
	code := webTextErrorCode(result.Error.Message)
	if code == "" {
		code = strings.TrimSpace(result.Error.Code)
	}
	status := result.Error.HTTPStatus
	switch {
	case status > 0 && code != "":
		return strconv.Itoa(status) + " " + code
	case status > 0:
		return strconv.Itoa(status)
	case code != "":
		return code
	default:
		return "error"
	}
}

// webTextErrorCode extracts the upstream or web-text error code of message.
func webTextErrorCode(message string) string {
	if m := webTextStatusCodePattern.FindStringSubmatch(message); len(m) == 2 {
		return m[1]
	}
	if m := webTextRejectedCodePattern.FindStringSubmatch(message); len(m) == 2 {
		return m[1]
	}
	if i := strings.IndexByte(message, '{'); i >= 0 {
		body := message[i:]
		for _, path := range []string{"error.code", "detail.code", "code"} {
			if code := strings.TrimSpace(gjson.Get(body, path).String()); code != "" {
				return code
			}
		}
	}
	return ""
}

// noteWebTextRetryStop records why runCodexRetry stopped switching accounts.
func noteWebTextRetryStop(ctx context.Context, reason string) {
	cliproxyexecutor.NoteWebTextStopReason(ctx, reason)
}
