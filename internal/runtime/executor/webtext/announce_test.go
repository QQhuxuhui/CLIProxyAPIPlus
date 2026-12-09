package webtext

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

func announceSample(t *testing.T) string {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join("testdata", "announce", "positive_codex_v117_js_router_r1.txt"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	return string(raw)
}

func TestAnnounceOnlyPositives(t *testing.T) {
	positives := []string{
		announceSample(t),
		"我先运行测试。",
		"我会先查看 `src/router.js` 的实现",
		"接下来我会修改解析函数并补测试。",
		"Let me check the failing tests.",
		"I'll run the test suite now.",
		"I will inspect the queue module first",
	}
	for _, text := range positives {
		if !IsAnnounceOnly(text) {
			t.Errorf("IsAnnounceOnly(%q) = false", text)
		}
	}
}

func TestAnnounceOnlyNegatives(t *testing.T) {
	negatives := []string{
		// Conditionals, offers, questions and quotes (raw-text exclusions).
		"I will run the tests if you ask.",
		"如果你需要我可以先检查一下。",
		"我先检查一下可以吗？",
		"Let me check: should I run the tests?",
		"Should I run the tests? Let me know.",
		`我先运行 "pytest -q"。`,
		"我先查看「README」。",
		"Let me know if you want me to run the tests.",
		// Completion markers: the reply reports results.
		"我先运行了测试，全部通过。",
		"已完成修改。",
		"Let me summarize: all tests passed.",
		"I fixed the parser and the tests pass.",
		"Done.",
		// More than one sentence, line, or too long.
		"我先检查文件。然后修改实现。",
		"Let me check the tests. Then I will fix them.",
		"我先检查文件\n然后修改",
		"我先检查" + strings.Repeat("这个很长的模块", 20) + "。",
		// No announcement prefix or no concrete action.
		"测试已经修好了。",
		"我先想一想。",
		"The parser is fixed.",
		"",
	}
	for _, text := range negatives {
		if IsAnnounceOnly(text) {
			t.Errorf("IsAnnounceOnly(%q) = true", text)
		}
	}
	// Every recorded reply of testdata/giveup (finished summaries and the
	// multi-line give-ups) is not announce-only.
	files, errGlob := filepath.Glob(filepath.Join("testdata", "giveup", "*.txt"))
	if errGlob != nil || len(files) == 0 {
		t.Fatalf("samples: %v", errGlob)
	}
	for _, file := range files {
		raw, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		if IsAnnounceOnly(string(raw)) {
			t.Errorf("%s: IsAnnounceOnly = true", filepath.Base(file))
		}
	}
}

// chatHistoryWithUser is chatToolHistory with another user text.
func chatHistoryWithUser(user string) string {
	return `{"model":"gpt-6-web","messages":[{"role":"user","content":"` + user + `"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"bash","arguments":"{\"command\":\"ls\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"a.py"}],` + chatBashTool + `}`
}

// D14 end to end (ACTION, Codex CLI): the recorded v117 Codex reply that only
// announced its next step enters the reminder retry and the retry's call is
// returned; on the first turn (no history calls) it is delivered as is.
func TestActionAnnounceOnlyEndToEnd(t *testing.T) {
	announce := announceSample(t)
	for _, stream := range []bool{false, true} {
		h := actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-ann", announce), actionReply(validLsAction)}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, responsesToolHistory)
		if !strings.Contains(out, "function_call") || strings.Contains(out, "收敛") {
			t.Fatalf("stream=%v: announce-only reply was not retried:\n%s", stream, out)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 || !strings.HasSuffix(lastUserText(t, bodies[1]), actionRetryReminder) {
			t.Fatalf("stream=%v: posts %d", stream, len(bodies))
		}

		h = actionHarness(t)
		h.web.replies = []fakeReply{textReply("m-first", announce)}
		out = runOnce(t, h, stream, sdktranslator.FormatOpenAIResponse, actionResponsesPayload)
		if h.web.calls() != 1 || !strings.Contains(out, "收敛") {
			t.Fatalf("stream=%v: first turn must not use announce detection: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}

// D14 end to end (<tool_call>): an announce-only reply gets the reminder;
// the R2-6 negatives are delivered after a single upstream send.
func TestToolCallAnnounceOnlyEndToEnd(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-ann", "我先运行测试。"), textReply("m-call", toolCallPytest)}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatToolHistory)
		if !strings.Contains(out, "pytest -q") || strings.Contains(out, "我先运行测试") {
			t.Fatalf("stream=%v: announce-only reply was not retried:\n%s", stream, out)
		}
		bodies := h.web.bodies()
		if len(bodies) != 2 || lastUserText(t, bodies[1]) != lastUserText(t, bodies[0])+"\n\n"+toolCallRetryReminder {
			t.Fatalf("stream=%v: posts %d", stream, len(bodies))
		}

		for _, text := range []string{"I will run the tests if you ask.", "如果你需要我可以先检查一下。"} {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.replies = []fakeReply{textReply("m-neg", text)}
			out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatToolHistory)
			if h.web.calls() != 1 || !strings.Contains(out, strings.TrimSuffix(text, "。")) {
				t.Fatalf("stream=%v %q: posts %d\n%s", stream, text, h.web.calls(), out)
			}
		}
	}
}

// R3-3: with the same history and reply "我先运行测试。", the reminder is
// sent while the user drives the task, and the reply is delivered after a
// single send when the user asked for the plan only or to wait.
func TestAnnounceOnlyUserRequestedPlan(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			user  string
			posts int
		}{
			{"修复这个 bug", 2},
			{"先别改代码，先告诉我下一步计划", 1},
			{"不要执行任何命令，等我确认", 1},
			{"Just tell me what you would do next, wait for my confirmation.", 1},
		} {
			h := newHarness(t, webTextConfig(defaultCandidate()))
			h.web.replies = []fakeReply{textReply("m-ann", "我先运行测试。"), textReply("m-call", toolCallPytest)}
			out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, chatHistoryWithUser(tc.user))
			if h.web.calls() != tc.posts {
				t.Fatalf("stream=%v %q: posts %d, want %d\n%s", stream, tc.user, h.web.calls(), tc.posts, out)
			}
			if tc.posts == 1 && !strings.Contains(out, "我先运行测试") {
				t.Fatalf("stream=%v %q: reply not delivered\n%s", stream, tc.user, out)
			}
		}
	}
}
