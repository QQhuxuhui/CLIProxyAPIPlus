package webtext

import (
	"errors"
	"strings"
	"testing"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
)

// History records of newer Codex clients that carry no conversation content
// are skipped instead of rejecting the request.
func TestBuildSkipsRecordOnlyHistoryItems(t *testing.T) {
	body := `{"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"find the docs"}]},
		{"type":"web_search_call","id":"ws_1","status":"completed","action":{"type":"search","query":"cliproxy docs","queries":["cliproxy docs"]}},
		{"type":"web_search_call","status":"completed","action":{"type":"open_page","url":"https://example.com/docs"}},
		{"type":"message","role":"assistant","content":[{"type":"output_text","text":"The docs are at example.com."}]},
		{"type":"configuration_update","reasoning":{"effort":"xhigh"}},
		{"type":"tool_search_call","id":"tsc_1","call_id":"call_1","status":"completed","execution":"client","arguments":{"query":"goals"}},
		{"type":"tool_search_output","id":"tso_1","call_id":"call_1","status":"completed","execution":"client","tools":[{"type":"namespace","name":"goals","tools":[]}]},
		{"type":"message","role":"user","content":[{"type":"input_text","text":"thanks, now summarise"}]}
	]}`
	if errValidate := ValidateOriginal(formatResponses, []byte(body), 529); errValidate != nil {
		t.Fatal(errValidate)
	}
	req, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: []byte(body), GatewayStatus: 529})
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	var roles []string
	joined := ""
	for _, m := range req.Messages {
		roles = append(roles, m.Role)
		joined += m.Text + "\n"
	}
	if got := strings.Join(roles, ","); got != "system,user,assistant,user" {
		t.Fatalf("roles = %s", got)
	}
	for _, leaked := range []string{"cliproxy docs", "example.com/docs", "xhigh", "tsc_1", "goals"} {
		if strings.Contains(joined, leaked) {
			t.Fatalf("a skipped record leaked %q into the conversation", leaked)
		}
	}
	if strings.Join(req.UserTexts, "|") != "find the docs|thanks, now summarise" {
		t.Fatalf("user texts = %v", req.UserTexts)
	}
}

func agentMessage(author, recipient string, parts ...string) string {
	return `{"type":"agent_message","id":"amsg_1","author":"` + author + `","recipient":"` + recipient + `","content":[` + strings.Join(parts, ",") + `]}`
}

func agentTextPart(text string) string {
	return `{"type":"input_text","text":"` + text + `"}`
}

// A readable message between agents becomes a text turn; it is not the
// user's own text.
func TestBuildReadsAgentMessages(t *testing.T) {
	header := `Message Type: FINAL_ANSWER\nTask name: /root/audit\nSender: /root/audit\nPayload:\n`
	body := `{"input":[
		{"type":"message","role":"user","content":[{"type":"input_text","text":"审查这个仓库"}]},
		` + agentMessage("/root/audit", "/root", agentTextPart(header), agentTextPart("No open pull request needs a comment.")) + `
	]}`
	req, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: []byte(body), GatewayStatus: 529})
	if errBuild != nil {
		t.Fatal(errBuild)
	}
	last := req.Messages[len(req.Messages)-1]
	if last.Role != RoleUser {
		t.Fatalf("last role = %s", last.Role)
	}
	for _, want := range []string{"[Message between agents, from /root/audit to /root]", "Message Type: FINAL_ANSWER", "No open pull request needs a comment."} {
		if !strings.Contains(last.Text, want) {
			t.Fatalf("agent message text misses %q: %q", want, last.Text)
		}
	}
	// Language choice and the public user texts only see the user's words.
	if strings.Join(req.UserTexts, "|") != "审查这个仓库" {
		t.Fatalf("user texts = %v", req.UserTexts)
	}
}

// An encrypted or empty payload cannot be recovered: the request stays
// rejected so the client can fall back to a line that can read it.
func TestAgentMessageWithUnreadableContentIsRejected(t *testing.T) {
	header := agentTextPart(`Message Type: NEW_TASK\nTask name: /root/job\nSender: /root\nPayload:\n`)
	for name, item := range map[string]string{
		"encrypted payload": agentMessage("/root", "/root/job", header, `{"type":"encrypted_content","encrypted_content":"gAAAAAB"}`),
		"no content":        agentMessage("/root", "/root/job"),
		"blank text":        agentMessage("/root", "/root/job", agentTextPart("  ")),
	} {
		body := []byte(`{"input":[{"type":"message","role":"user","content":"go"},` + item + `]}`)
		for _, errGot := range []error{ValidateOriginal(formatResponses, body, 529), func() error {
			_, errBuild := Build(BuildOptions{SourceFormat: formatResponses, Body: body, GatewayStatus: 529})
			return errBuild
		}()} {
			var gw *GatewayError
			if !errors.As(errGot, &gw) || gw.Code != CodeUnsupportedHistory {
				t.Fatalf("%s: err = %v", name, errGot)
			}
		}
	}
}

// Encrypted compaction and unknown items are still rejected.
func TestOtherUnsupportedHistoryStaysRejected(t *testing.T) {
	for _, item := range []string{
		`{"type":"compaction","id":"cmp_1","encrypted_content":"gAAAAAB"}`,
		`{"type":"compaction_trigger"}`,
		`{"type":"image_generation_call","id":"ig_1"}`,
	} {
		body := []byte(`{"input":[{"type":"message","role":"user","content":"go"},` + item + `]}`)
		var gw *GatewayError
		if errGot := ValidateOriginal(formatResponses, body, 529); !errors.As(errGot, &gw) || gw.Code != CodeUnsupportedHistory {
			t.Fatalf("%s: err = %v", item, errGot)
		}
	}
}

func TestThinkingEffortMax(t *testing.T) {
	plain := config.WebTextCandidate{Model: "m"}
	effort := config.WebTextCandidate{Model: "m", ThinkingEffort: true}
	max := config.WebTextCandidate{Model: "m", ThinkingEffort: true, ThinkingEffortMax: true}
	onlyMax := config.WebTextCandidate{Model: "m", ThinkingEffortMax: true}
	cases := []struct {
		level     string
		candidate config.WebTextCandidate
		want      string
	}{
		{"max", max, "max"},
		{"MAX ", max, "max"},
		{"max", effort, "extended"},
		{"max", plain, ""},
		{"max", onlyMax, ""},
		{"xhigh", max, "extended"},
		{"high", max, "extended"},
		{"medium", max, ""},
		{"none", max, "zero"},
	}
	for _, tc := range cases {
		got, _ := ThinkingEffortExtra(tc.level, tc.candidate)["thinking_effort"].(string)
		if got != tc.want {
			t.Fatalf("%q on %+v: thinking_effort = %q, want %q", tc.level, tc.candidate, got, tc.want)
		}
	}
}

// The max level reaches the upstream request: as "max" on a candidate that
// declares it, as "extended" otherwise.
func TestExecuteSendsMaxReasoningLevel(t *testing.T) {
	for _, tc := range []struct {
		candidate config.WebTextCandidate
		want      string
	}{
		{config.WebTextCandidate{Model: "gpt-6-t-mini", ThinkingEffort: true, ThinkingEffortMax: true}, "max"},
		{config.WebTextCandidate{Model: "gpt-6-t-mini", ThinkingEffort: true}, "extended"},
	} {
		h := newHarness(t, webTextConfig(tc.candidate))
		for _, request := range []struct {
			source sdktranslator.Format
			body   string
		}{
			{sdktranslator.FromString(formatResponses), responsesMax},
			{sdktranslator.FromString(formatOpenAI), chatMax},
		} {
			if _, errExec := h.execute(t, request.source, request.body); errExec != nil {
				t.Fatalf("want %s: %v", tc.want, errExec)
			}
			if got, _ := h.web.lastBody()["thinking_effort"].(string); got != tc.want {
				t.Fatalf("%s: upstream thinking_effort = %q, want %q", request.source, got, tc.want)
			}
		}
	}
}
