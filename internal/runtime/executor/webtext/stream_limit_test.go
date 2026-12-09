package webtext

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	cliproxyauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	cliproxyexecutor "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/executor"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

const usageLimitMessageText = "你已达到限额。请稍后重试。"

// usageLimitFrame is the in-stream usage limit as upstream sends it.
var usageLimitFrame = `data: {"type":"error","error":{"code":"usage_limit","message":"` + usageLimitMessageText + `"}}`

func usageLimitReply(before ...string) fakeReply {
	return fakeReply{body: sseBody(append(append([]string(nil), before...), usageLimitFrame)...)}
}

// TestDecoderUsageLimitClassification covers the classification before the
// default code: the same limit message with no code, an explicit
// stream_error or another business code, and a mixed-case usage_limit.
func TestDecoderUsageLimitClassification(t *testing.T) {
	cases := []struct {
		name         string
		line         string
		limit        bool
		upstreamCode bool
		code         string
	}{
		{"message without code", `data: {"type":"error","message":"` + usageLimitMessageText + `"}`, true, false, UsageLimitCode},
		{"message string error without code", `data: {"error":"` + usageLimitMessageText + `"}`, true, false, UsageLimitCode},
		{"explicit stream_error", `data: {"type":"error","error":{"code":"stream_error","message":"` + usageLimitMessageText + `"}}`, false, true, "stream_error"},
		{"other business code", `data: {"type":"error","error":{"code":"rate_limited","message":"` + usageLimitMessageText + `"}}`, false, true, "rate_limited"},
		{"mixed case usage_limit", `data: {"type":"error","error":{"code":"Usage_LIMIT","message":"limit"}}`, true, true, UsageLimitCode},
		{"top level error_code", `data: {"error":"limit","error_code":"usage_limit"}`, true, true, UsageLimitCode},
		{"no code other message", `data: {"type":"error","message":"boom"}`, false, false, "stream_error"},
	}
	for _, tc := range cases {
		events := decodeAll(tc.line)
		if len(events) != 1 || events[0].Kind != EventStreamError {
			t.Fatalf("%s: events = %+v", tc.name, events)
		}
		ev := events[0]
		if ev.UsageLimit != tc.limit || ev.UpstreamCode != tc.upstreamCode || ev.Code != tc.code {
			t.Fatalf("%s: got limit=%v upstreamCode=%v code=%q", tc.name, ev.UsageLimit, ev.UpstreamCode, ev.Code)
		}
	}
}

type streamLimitMode struct {
	name    string
	harness func(t *testing.T) *harness
	source  sdktranslator.Format
	payload string
}

func streamLimitModes() []streamLimitMode {
	plain := func(t *testing.T) *harness { return newHarness(t, webTextConfig(defaultCandidate())) }
	return []streamLimitMode{
		{"no tools", plain, sdktranslator.FormatOpenAI, chatHello},
		{"tool_call", plain, sdktranslator.FormatOpenAI, chatWithTool},
		{"action", actionHarness, sdktranslator.FormatOpenAIResponse, actionResponsesPayload},
	}
}

func requireStreamLimitCap(t *testing.T, err error, key string, applied bool) *HourlyCapError {
	t.Helper()
	var capped *HourlyCapError
	if !errors.As(err, &capped) || capped == nil {
		t.Fatalf("error = %T %v, want *HourlyCapError", err, err)
	}
	if capped.Source != cliproxyauth.WebTextCapSourceStreamLimit || capped.AccountKey != key || capped.Applied != applied || capped.ResetAt.IsZero() {
		t.Fatalf("cap error = %+v", capped)
	}
	// The internal failure log keeps the usage_limit code (spec §6).
	if !strings.Contains(capped.Error(), `"code":"usage_limit"`) {
		t.Fatalf("internal error %s lost the usage_limit code", capped.Error())
	}
	var signal cliproxyauth.WebTextCapSignal
	if !errors.As(err, &signal) {
		t.Fatal("error is not a WebTextCapSignal")
	}
	return capped
}

// TestStreamLimitBeforeCommitIsHourlyCap: before anything was committed the
// in-stream limit ends the attempt with the account cap error (the conductor
// switches accounts) in all three modes, stream and non-stream, and the hook
// is told through OnStreamLimit (not OnHourlyCap).
func TestStreamLimitBeforeCommitIsHourlyCap(t *testing.T) {
	for _, mode := range streamLimitModes() {
		for _, stream := range []bool{false, true} {
			t.Run(mode.name+map[bool]string{false: "/execute", true: "/stream"}[stream], func(t *testing.T) {
				h := mode.harness(t)
				hook := newFakeQuotaHook(t, 100)
				hook.capUntil = h.clock.Now().Add(42 * time.Minute)
				h.web.replies = []fakeReply{usageLimitReply()}
				var err error
				if stream {
					_, err, _ = h.stream(t, mode.source, mode.payload)
					var inStream *inStreamError
					if errors.As(err, &inStream) {
						t.Fatalf("limit before commit delivered in-stream: %v", err)
					}
				} else {
					_, err = h.execute(t, mode.source, mode.payload)
				}
				capped := requireStreamLimitCap(t, err, "acc-1", true)
				if !capped.ResetAt.Equal(hook.capUntil) {
					t.Fatalf("ResetAt = %v, want %v", capped.ResetAt, hook.capUntil)
				}
				if keys := hook.streamLimitKeys(); len(keys) != 1 || keys[0] != "acc-1" {
					t.Fatalf("OnStreamLimit keys = %v", keys)
				}
				if len(hook.capCalls) != 0 {
					t.Fatalf("OnHourlyCap called for a stream limit: %v", hook.capCalls)
				}
				if h.web.calls() != 1 {
					t.Fatalf("posts = %d, want 1 (no internal retry)", h.web.calls())
				}
			})
		}
	}
}

// TestStreamLimitAfterCommitIsRateLimited: after the first output reached
// the client the account is still cooled down and the in-stream error is the
// public rate_limited.
func TestStreamLimitAfterCommitIsRateLimited(t *testing.T) {
	for _, payload := range []string{chatHello, chatWithTool} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		hook := newFakeQuotaHook(t, 100)
		hook.capUntil = h.clock.Now().Add(30 * time.Minute)
		h.web.replies = []fakeReply{usageLimitReply(assistantMsg("m1", "Here is the first part of a longer answer. ", "gpt-6-t-mini"))}
		text, err, _ := h.stream(t, sdktranslator.FormatOpenAI, payload)
		var inStream *inStreamError
		if !errors.As(err, &inStream) {
			t.Fatalf("error = %v, want an in-stream error after commit", err)
		}
		if !strings.Contains(joinedDeltas(text), "first part") {
			t.Fatalf("committed text missing: %s", text)
		}
		requireStreamLimitCap(t, inStream.err, "acc-1", true)
		if public := cliproxyauth.PublicWebTextError(inStream.err, 529); public.Code != webtextclient.CodeRateLimited {
			t.Fatalf("public in-stream error = %+v, want rate_limited", public)
		}
		if keys := hook.streamLimitKeys(); len(keys) != 1 {
			t.Fatalf("OnStreamLimit keys = %v", keys)
		}
	}
}

// TestStreamLimitWithoutHookAppliesCap: without the quota hook the executor
// writes the stream_limit cap itself and reports it as not applied by a
// Manager, so the conductor fallback writes it again with its source.
func TestStreamLimitWithoutHookAppliesCap(t *testing.T) {
	cliproxyauth.ClearWebTextCapsForTest()
	t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
	h := newHarness(t, webTextConfig(defaultCandidate()))
	// The cap table runs on the wall clock.
	h.clock.now = time.Now()
	h.web.replies = []fakeReply{usageLimitReply()}
	_, err := h.execute(t, sdktranslator.FormatOpenAI, chatHello)
	requireStreamLimitCap(t, err, "acc-1", false)
	c, ok := cliproxyauth.WebTextCapFor("acc-1")
	if !ok || c.Source != cliproxyauth.WebTextCapSourceStreamLimit || !c.StreamHoldUntil.After(time.Now()) {
		t.Fatalf("cap = %+v", c)
	}
}

// TestStreamLimitAppliedWhenCancelledOnTheFrame: the client goes away right
// when the limit frame is read. The cooldown is applied in the read loop
// before the cancellation check, with and without the hook.
func TestStreamLimitAppliedWhenCancelledOnTheFrame(t *testing.T) {
	for _, withHook := range []bool{true, false} {
		for _, stream := range []bool{false, true} {
			name := map[bool]string{true: "hook", false: "no hook"}[withHook] + map[bool]string{false: "/execute", true: "/stream"}[stream]
			t.Run(name, func(t *testing.T) {
				cliproxyauth.ClearWebTextCapsForTest()
				t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
				h := newHarness(t, webTextConfig(defaultCandidate()))
				// The cap table runs on the wall clock.
				h.clock.now = time.Now()
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				var hook *fakeQuotaHook
				if withHook {
					hook = newFakeQuotaHook(t, 100)
					hook.capUntil = h.clock.Now().Add(time.Hour)
					hook.onLimit = cancel
				} else {
					// The cap observer runs synchronously after the table write.
					cliproxyauth.SetWebTextCapObserver(func(string, cliproxyauth.WebTextCap) { cancel() })
					t.Cleanup(func() { cliproxyauth.SetWebTextCapObserver(nil) })
				}
				h.web.replies = []fakeReply{usageLimitReply()}
				req, opts := h.request(sdktranslator.FormatOpenAI, chatHello, stream)
				var err error
				if stream {
					_, err = h.exec.ExecuteStream(ctx, h.auth, req, opts)
				} else {
					_, err = h.exec.Execute(ctx, h.auth, req, opts)
				}
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("error = %v, want the cancellation", err)
				}
				if withHook {
					if keys := hook.streamLimitKeys(); len(keys) != 1 || keys[0] != "acc-1" {
						t.Fatalf("OnStreamLimit keys = %v", keys)
					}
					return
				}
				c, ok := cliproxyauth.WebTextCapFor("acc-1")
				if !ok || c.Source != cliproxyauth.WebTextCapSourceStreamLimit || !c.EffectiveUntil().After(time.Now()) {
					t.Fatalf("account state after cancel = %+v", c)
				}
			})
		}
	}
}

// TestSendRefundOnAccountLevelRejection covers A2: the reminder POST of an
// ACTION request refused at account level without content gives its send
// back; a failure before the POST never drew one.
func TestSendRefundOnAccountLevelRejection(t *testing.T) {
	first := actionReply("I would rather not do that.")
	// A required tool choice makes the plain first reply need the reminder.
	payload := strings.TrimSuffix(actionResponsesPayload, "}") + `,"tool_choice":"required"}`
	cases := []struct {
		name   string
		second fakeReply
	}{
		{"usage_limit", usageLimitReply()},
		{"hourly cap 429", hourlyCapReply()},
		{"revoked 401", fakeReply{status: http.StatusUnauthorized, body: `{"detail":{"code":"token_revoked","message":"revoked"}}`}},
	}
	for _, tc := range cases {
		for _, stream := range []bool{false, true} {
			t.Run(tc.name+map[bool]string{false: "/execute", true: "/stream"}[stream], func(t *testing.T) {
				cliproxyauth.ClearWebTextCapsForTest()
				t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
				h := actionHarness(t)
				h.clock.now = time.Now()
				h.web.replies = []fakeReply{first, tc.second}
				ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
				req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, stream)
				var err error
				if stream {
					_, err = h.exec.ExecuteStream(ctx, h.auth, req, opts)
				} else {
					_, err = h.exec.Execute(ctx, h.auth, req, opts)
				}
				if err == nil {
					t.Fatal("reminder rejection succeeded")
				}
				if h.web.calls() != 2 {
					t.Fatalf("posts = %d, want 2", h.web.calls())
				}
				if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 1 {
					t.Fatalf("sends used = %d, want 1 after the refund", used)
				}
			})
		}
	}

	t.Run("reminder prepare 401 never drew a send", func(t *testing.T) {
		h := actionHarness(t)
		h.web.replies = []fakeReply{first}
		h.web.prepareStatus = func(call int) int {
			if call == 1 {
				return http.StatusUnauthorized
			}
			return 0
		}
		ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
		req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, false)
		if _, err := h.exec.Execute(ctx, h.auth, req, opts); err == nil {
			t.Fatal("prepare 401 succeeded")
		}
		if h.web.calls() != 1 {
			t.Fatalf("posts = %d, want 1", h.web.calls())
		}
		if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 1 {
			t.Fatalf("sends used = %d, want 1", used)
		}
	})

	t.Run("a reply with content keeps its send", func(t *testing.T) {
		cliproxyauth.ClearWebTextCapsForTest()
		t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
		h := actionHarness(t)
		h.clock.now = time.Now()
		h.web.replies = []fakeReply{first, usageLimitReply(assistantMsg("m2", "Partial text before the limit.", "gpt-6-t-mini"))}
		ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
		req, opts := h.request(sdktranslator.FormatOpenAIResponse, payload, false)
		_, err := h.exec.Execute(ctx, h.auth, req, opts)
		requireStreamLimitCap(t, err, "acc-1", false)
		if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 2 {
			t.Fatalf("sends used = %d, want 2 (content was produced)", used)
		}
	})

	t.Run("the same error is refunded once", func(t *testing.T) {
		ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
		cliproxyexecutor.TakeWebTextSend(ctx)
		ticket, ok := cliproxyexecutor.TakeWebTextSendTicket(ctx)
		if !ok || ticket == nil {
			t.Fatal("no ticket")
		}
		proc := NewProcessor(ProcessorOptions{GatewayStatus: 529})
		proc.Handle(Event{Kind: EventStreamError, Code: UsageLimitCode, UsageLimit: true})
		at := &attempt{accountKey: "acc-x", send: ticket}
		cliproxyauth.ClearWebTextCapsForTest()
		t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
		for range 3 {
			_ = at.streamLimitError(ctx, proc, &UpstreamFailure{Code: UsageLimitCode})
		}
		if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 1 {
			t.Fatalf("sends used = %d, want 1", used)
		}
	})
}

// A reminder POST that only produced whitespace before the in-stream usage
// limit shows nothing to the client: its send is refunded, so the healthy
// account B can still send the reminder (net sends <= 2) and its valid call
// succeeds. Covers the ACTION and the buffered <tool_call> modes.
func TestWhitespaceBeforeStreamLimitRefundsSend(t *testing.T) {
	type mode struct {
		name    string
		harness func(t *testing.T) *harness
		source  sdktranslator.Format
		payload string
		first   fakeReply
		valid   fakeReply
		want    string
	}
	modes := []mode{
		{"action", actionHarness, sdktranslator.FormatOpenAIResponse, actionResponsesPayload,
			actionReply("ACTION: exec_command\n```json\n{\"cmd\": \n```"), actionReply(validLsAction), `\"cmd\":\"ls\"`},
		{"toolcall", func(t *testing.T) *harness { return newHarness(t, webTextConfig(defaultCandidate())) },
			sdktranslator.FormatOpenAI, chatToolHistory,
			textReply("m-give", giveUpSample(t, "positive_opencode_py_cli_csvq.txt")), textReply("m-call", toolCallPytest), "pytest -q"},
	}
	for _, m := range modes {
		for _, blank := range []string{"\n", " \n\t"} {
			for _, stream := range []bool{false, true} {
				t.Run(m.name+map[bool]string{false: "/execute", true: "/stream"}[stream]+map[bool]string{true: "/newline", false: "/spaces"}[blank == "\n"], func(t *testing.T) {
					cliproxyauth.ClearWebTextCapsForTest()
					t.Cleanup(cliproxyauth.ClearWebTextCapsForTest)
					h := m.harness(t)
					h.clock.now = time.Now()
					h.web.replies = []fakeReply{m.first, usageLimitReply(assistantMsg("m-blank", blank, "gpt-6-t-mini")), m.valid}
					ctx := cliproxyexecutor.WithWebTextSendBudget(context.Background(), 2)
					req, opts := h.request(m.source, m.payload, stream)
					var errA error
					if stream {
						var result *cliproxyexecutor.StreamResult
						if result, errA = h.exec.ExecuteStream(ctx, h.auth, req, opts); result != nil {
							t.Fatal("account A: stream started")
						}
					} else {
						_, errA = h.exec.Execute(ctx, h.auth, req, opts)
					}
					requireStreamLimitCap(t, errA, "acc-1", false)
					if h.web.calls() != 2 {
						t.Fatalf("account A: posts = %d, want 2", h.web.calls())
					}
					if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 1 {
						t.Fatalf("account A: sends used = %d, want 1 after the refund", used)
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
					if errB != nil || !strings.Contains(out, m.want) {
						t.Fatalf("account B: err %v\n%s", errB, out)
					}
					if h.web.calls() != 3 {
						t.Fatalf("posts = %d, want 3", h.web.calls())
					}
					if used := cliproxyexecutor.WebTextSendsUsed(ctx); used != 2 {
						t.Fatalf("net sends = %d, want 2", used)
					}
				})
			}
		}
	}
}
