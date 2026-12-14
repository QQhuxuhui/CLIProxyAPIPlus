package webtext

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	claudetranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/claude"
	geminitranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/gemini"
	chattranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/openai/chat-completions"
)

func seqIDs() func() string {
	n := 0
	return func() string {
		n++
		return fmt.Sprintf("id-%d", n)
	}
}

func fixedNow() time.Time { return time.Unix(1800000000, 0) }

func build(t *testing.T, source string, original, body string) (*Request, error) {
	t.Helper()
	if errValidate := ValidateOriginal(source, []byte(original), 529); errValidate != nil {
		return nil, errValidate
	}
	req, err := Build(BuildOptions{
		SourceFormat:  source,
		Original:      []byte(original),
		Body:          []byte(body),
		Parallel:      ParallelToolCalls([]byte(body)),
		GatewayStatus: 529,
		// The <tool_call> protocol tests pin tool_call; ACTION has its own tests.
		ToolProtocol: toolProtocolToolCall,
		Now:          fixedNow,
		NewID:        seqIDs(),
	})
	if err != nil {
		return req, err
	}
	// The construction tests check the messages without the identity head
	// (identity_test.go checks it).
	return stripIdentity(t, req), nil
}

func mustBuild(t *testing.T, source, original, body string) *Request {
	t.Helper()
	req, err := build(t, source, original, body)
	if err != nil {
		t.Fatalf("build failed: %v", err)
	}
	return req
}

func gatewayCode(err error) (string, int) {
	var gw *GatewayError
	if errors.As(err, &gw) {
		return gw.Code, gw.StatusCode()
	}
	return "", 0
}

func TestValidateOriginalRejections(t *testing.T) {
	cases := []struct {
		name   string
		source string
		body   string
		code   string
		status int
	}{
		{"previous_response_id", formatResponses, `{"previous_response_id":"resp_1","input":"hi"}`, CodeUnsupportedHistory, 529},
		{"conversation string", formatResponses, `{"conversation":"conv_1","input":"hi"}`, CodeUnsupportedHistory, 529},
		{"conversation object", formatResponses, `{"conversation":{"id":"conv_1"},"input":"hi"}`, CodeUnsupportedHistory, 529},
		{"image_generation_call", formatResponses, `{"input":[{"role":"user","content":"q"},{"type":"image_generation_call","id":"ig_1","status":"completed"},{"role":"user","content":"more"}]}`, CodeUnsupportedHistory, 529},
		{"item_reference", formatResponses, `{"input":[{"type":"item_reference","id":"msg_1"},{"role":"user","content":"hi"}]}`, CodeUnsupportedHistory, 529},
		{"refusal block", formatResponses, `{"input":[{"type":"message","role":"assistant","content":[{"type":"refusal","refusal":"no"}]},{"role":"user","content":"why"}]}`, CodeUnsupportedHistory, 529},
		{"compaction_trigger", formatResponses, `{"input":[{"role":"user","content":"hi"},{"type":"compaction_trigger"}]}`, CodeUnsupportedHistory, 529},
		{"encrypted compaction", formatResponses, `{"input":[{"type":"compaction","encrypted_content":"xyz"},{"role":"user","content":"hi"}]}`, CodeUnsupportedHistory, 529},
		{"encrypted compaction_summary", formatResponses, `{"input":[{"type":"compaction_summary","encrypted_content":"xyz"},{"role":"user","content":"hi"}]}`, CodeUnsupportedHistory, 529},
		{"responses image", formatResponses, `{"input":[{"role":"user","content":[{"type":"input_text","text":"see"},{"type":"input_image","image_url":"data:x"}]}]}`, CodeUnsupportedInput, 400},
		{"responses audio", formatResponses, `{"input":[{"role":"user","content":[{"type":"input_text","text":"hear"},{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`, CodeUnsupportedInput, 400},
		{"responses orphan tool output image", formatResponses, `{"input":[{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"data:x"}]},{"role":"user","content":"hi"}]}`, CodeUnsupportedInput, 400},
		{"chat file_id", formatOpenAI, `{"messages":[{"role":"user","content":[{"type":"text","text":"read"},{"type":"file","file":{"file_id":"file_1"}}]}]}`, CodeUnsupportedInput, 400},
		{"chat image_url", formatOpenAI, `{"messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://x"}}]}]}`, CodeUnsupportedInput, 400},
		{"chat input_audio", formatOpenAI, `{"messages":[{"role":"user","content":[{"type":"text","text":"a"},{"type":"input_audio","input_audio":{"data":"x","format":"wav"}}]}]}`, CodeUnsupportedInput, 400},
		{"chat stringified tool image", formatOpenAI, `{"messages":[{"role":"tool","tool_call_id":"c1","content":"[{\"type\":\"image_url\",\"image_url\":{\"url\":\"http://x\"}}]"}]}`, CodeUnsupportedInput, 400},
		{"claude image", formatClaude, `{"messages":[{"role":"user","content":[{"type":"image","source":{"type":"base64","data":"x"}}]}]}`, CodeUnsupportedInput, 400},
		{"claude tool_result image", formatClaude, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"image","source":{"type":"base64","data":"x"}}]}]}]}`, CodeUnsupportedInput, 400},
		{"claude document", formatClaude, `{"messages":[{"role":"user","content":[{"type":"document","source":{"type":"text","data":"x"}}]}]}`, CodeUnsupportedInput, 400},
		{"gemini file_data audio", formatGemini, `{"contents":[{"role":"user","parts":[{"text":"listen"},{"file_data":{"mime_type":"audio/mp3","file_uri":"gs://a.mp3"}}]}]}`, CodeUnsupportedInput, 400},
		{"gemini inlineData", formatGemini, `{"contents":[{"role":"user","parts":[{"inlineData":{"mimeType":"image/png","data":"x"}}]}]}`, CodeUnsupportedInput, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateOriginal(tc.source, []byte(tc.body), 529)
			code, status := gatewayCode(err)
			if code != tc.code || status != tc.status {
				t.Fatalf("got code=%q status=%d err=%v, want %q/%d", code, status, err, tc.code, tc.status)
			}
		})
	}
}

func TestValidateOriginalAccepts(t *testing.T) {
	ok := []struct{ source, body string }{
		{formatResponses, `{"input":"hi"}`},
		{formatResponses, `{"conversation":"","input":[{"role":"user","content":"hi"},{"type":"reasoning","summary":[]},{"type":"additional_tools","tools":[]}]}`},
		{formatOpenAI, `{"messages":[{"role":"user","content":[{"type":"text","text":"hi"}]}]}`},
		{formatClaude, `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t","content":[{"type":"text","text":"ok"}]}]}]}`},
		{formatGemini, `{"contents":[{"role":"user","parts":[{"text":"hi"}]}]}`},
	}
	for i, tc := range ok {
		if err := ValidateOriginal(tc.source, []byte(tc.body), 529); err != nil {
			t.Fatalf("case %d: unexpected error %v", i, err)
		}
	}
}

func TestBuildRevalidatesTranslatedBody(t *testing.T) {
	cases := []struct {
		name string
		body string
		code string
	}{
		{"tool output image array", `{"input":[{"type":"function_call","call_id":"c1","name":"f","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":[{"type":"input_image","image_url":"x"}]}]}`, CodeUnsupportedInput},
		{"custom tool output file", `{"input":[{"type":"custom_tool_call_output","call_id":"c1","output":[{"type":"input_file","file_id":"f"}]}]}`, CodeUnsupportedInput},
		{"message input_audio", `{"input":[{"type":"message","role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`, CodeUnsupportedInput},
		{"unknown item", `{"input":[{"type":"image_generation_call","id":"ig"},{"role":"user","content":"x"}]}`, CodeUnsupportedHistory},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Build(BuildOptions{SourceFormat: formatOpenAI, Body: []byte(tc.body), GatewayStatus: 529})
			if code, _ := gatewayCode(err); code != tc.code {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
		})
	}
}

func TestBuildChatTranslatedToolImageRejected(t *testing.T) {
	original := `{"model":"m","messages":[{"role":"user","content":"look"},{"role":"assistant","tool_calls":[{"id":"c1","type":"function","function":{"name":"shot","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":[{"type":"image_url","image_url":{"url":"http://x/a.png"}}]}]}`
	body := chattranslator.ConvertOpenAIRequestToCodex("m", []byte(original), true)
	_, err := Build(BuildOptions{SourceFormat: formatOpenAI, Original: []byte(original), Body: body, GatewayStatus: 529})
	if code, status := gatewayCode(err); code != CodeUnsupportedInput || status != http.StatusBadRequest {
		t.Fatalf("got %v", err)
	}
}

func TestBuildCompactionRestore(t *testing.T) {
	body := `{"instructions":"be nice","input":[{"type":"compaction_summary","summary":[{"type":"summary_text","text":"we discussed go"}],"encrypted_content":"x"},{"role":"user","content":"continue"}]}`
	req := mustBuild(t, formatResponses, body, body)
	if len(req.Messages) != 3 {
		t.Fatalf("messages=%d: %+v", len(req.Messages), req.Messages)
	}
	if req.Messages[1].Role != RoleSystem || req.Messages[1].Text != compactionSummaryPrefix+"we discussed go" {
		t.Fatalf("summary message = %+v", req.Messages[1])
	}
	body2 := `{"input":[{"type":"compaction","text":"older context"},{"role":"user","content":"hi"}]}`
	req2 := mustBuild(t, formatResponses, body2, body2)
	if req2.Messages[0].Text != compactionSummaryPrefix+"older context" {
		t.Fatalf("compaction text = %q", req2.Messages[0].Text)
	}
}

func TestBuildThreeEquivalentInputShapes(t *testing.T) {
	shapes := []string{
		`{"instructions":"sys","input":[{"role":"user","content":"hello there"}]}`,
		`{"instructions":"sys","input":[{"type":"message","role":"user","content":"hello there"}]}`,
		`{"instructions":"sys","input":[{"type":"message","role":"user","content":[{"type":"input_text","text":"hello there"}]}]}`,
	}
	var want []string
	var wantTokens int
	for i, shape := range shapes {
		req := mustBuild(t, formatResponses, shape, shape)
		texts := req.Texts()
		tokens, _, err := Measure(texts)
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			want, wantTokens = texts, tokens
			if len(texts) != 2 || texts[0] != "sys" || texts[1] != "hello there" || req.Messages[0].Role != RoleSystem {
				t.Fatalf("unexpected messages %+v", req.Messages)
			}
			continue
		}
		if strings.Join(texts, "|") != strings.Join(want, "|") || tokens != wantTokens {
			t.Fatalf("shape %d differs: %q (%d) vs %q (%d)", i, texts, tokens, want, wantTokens)
		}
	}
	str := `{"instructions":"sys","input":"hello there"}`
	if got := mustBuild(t, formatResponses, str, str).Texts(); strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("string input differs: %q", got)
	}
}

func TestBuildToolHistoryPairing(t *testing.T) {
	body := `{"input":[
		{"role":"user","content":"weather?"},
		{"type":"function_call","call_id":"c1","name":"get_weather","arguments":"{\"city\":\"A\"}"},
		{"type":"function_call","call_id":"c2","name":"get_weather","arguments":"{\"city\":\"B\"}"},
		{"type":"function_call_output","call_id":"c2","output":"sunny B"},
		{"type":"function_call_output","call_id":"c1","output":"rain A"},
		{"type":"function_call_output","call_id":"zz","output":"orphan"},
		{"type":"custom_tool_call","call_id":"c3","name":"apply_patch","input":"*** patch"},
		{"type":"custom_tool_call_output","call_id":"c3","output":"done"}
	],"tools":[{"type":"function","name":"get_weather","parameters":{"type":"object"}}]}`
	req := mustBuild(t, formatResponses, body, body)
	if len(req.Messages) < 6 {
		t.Fatalf("messages: %+v", req.Messages)
	}
	assistant := req.Messages[2]
	wantCalls := `<tool_call>{"name":"get_weather","call_id":"c1","arguments":{"city":"A"}}</tool_call>` + "\n" +
		`<tool_call>{"name":"get_weather","call_id":"c2","arguments":{"city":"B"}}</tool_call>`
	if assistant.Role != RoleAssistant || assistant.Text != wantCalls {
		t.Fatalf("assistant = %q", assistant.Text)
	}
	results := req.Messages[3]
	wantResults := `<tool_result name="get_weather" call_id="c2">sunny B</tool_result>` + "\n" +
		`<tool_result name="get_weather" call_id="c1">rain A</tool_result>` + "\n" +
		`<tool_result name="unknown" call_id="zz">orphan</tool_result>`
	if results.Role != RoleUser || results.Text != wantResults {
		t.Fatalf("results = %q", results.Text)
	}
	if req.Messages[4].Text != `<tool_call>{"name":"apply_patch","call_id":"c3","input":"*** patch"}</tool_call>` {
		t.Fatalf("custom call = %q", req.Messages[4].Text)
	}
	// The last user message carries the tool block before the client text.
	lastResult := `<tool_result name="apply_patch" call_id="c3">done</tool_result>`
	if req.Messages[5].Text != ToolPrompt(req.Tools)+"\n\n"+lastResult {
		t.Fatalf("custom result = %q", req.Messages[5].Text)
	}
	if req.Messages[0].Role != RoleSystem || req.Messages[0].Text != toolCallHead {
		t.Fatalf("system = %+v", req.Messages[0])
	}
	if req.PromptForPrepare != lastResult {
		t.Fatalf("prompt for prepare = %q", req.PromptForPrepare)
	}
	if len(req.HistoryIDs) != len(req.Messages) {
		t.Fatalf("history ids not recorded")
	}
}

func TestBuildDuplicateCallIDFirstWins(t *testing.T) {
	body := `{"input":[{"type":"function_call","call_id":"c1","name":"first","arguments":"{}"},{"type":"function_call","call_id":"c1","name":"second","arguments":"{}"},{"type":"function_call_output","call_id":"c1","output":"x"}]}`
	req := mustBuild(t, formatResponses, body, body)
	if !strings.Contains(req.Messages[1].Text, `name="first"`) {
		t.Fatalf("got %q", req.Messages[1].Text)
	}
}

func TestBuildTrailingAssistantGetsContinue(t *testing.T) {
	body := `{"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}]}`
	req := mustBuild(t, formatResponses, body, body)
	last := req.Messages[len(req.Messages)-1]
	if last.Role != RoleUser || last.Text != continuePrompt || req.PromptForPrepare != continuePrompt {
		t.Fatalf("last = %+v", last)
	}
	if len(req.HistoryAssistantTexts) != 1 || req.HistoryAssistantTexts[0] != "hello" {
		t.Fatalf("assistant texts = %q", req.HistoryAssistantTexts)
	}
}

func TestBuildAdditionalToolsNamespaces(t *testing.T) {
	body := `{"input":[
		{"type":"additional_tools","tools":[
			{"type":"namespace","name":"docs","tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]}}]},
			{"type":"namespace","name":"code","tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{"path":{"type":"string"}},"required":["path"]}}]}
		]},
		{"type":"function_call","call_id":"c1","namespace":"code","name":"lookup","arguments":"{\"path\":\"a.go\"}"},
		{"type":"function_call_output","call_id":"c1","output":"package a"},
		{"role":"user","content":"next"}
	],"tool_choice":{"type":"function","name":"lookup","namespace":"code"}}`
	req := mustBuild(t, formatResponses, body, body)
	if req.Tools.Mode != ChoiceSpecific || req.Tools.Specific.PromptName != "code.lookup" {
		t.Fatalf("specific = %+v", req.Tools.Specific)
	}
	if last := req.Messages[len(req.Messages)-1].Text; !strings.Contains(last, "`code.lookup`") || strings.Contains(last, `"name":"docs.lookup"`) || !strings.HasSuffix(last, "\n\nnext"+forcedToolReminder(req.Tools)) || !strings.Contains(last, "function `code.lookup` for this message") {
		t.Fatalf("prompt = %s", last)
	}
	if !strings.Contains(req.Messages[1].Text, `"name":"code.lookup","call_id":"c1"`) || !strings.Contains(req.Messages[2].Text, `name="code.lookup"`) {
		t.Fatalf("history = %+v", req.Messages)
	}
	call, err := req.Tools.ParseCall(`{"name":"code.lookup","arguments":{"path":"b.go"}}`, nil)
	if err != nil || call.Decl.Namespace != "code" || call.Decl.Name != "lookup" {
		t.Fatalf("call=%+v err=%v", call, err)
	}
	if _, err = req.Tools.ParseCall(`{"name":"docs.lookup","arguments":{"q":"x"}}`, nil); err == nil {
		t.Fatalf("docs.lookup must not be allowed")
	}
}

func TestBuildAllowedToolsSubset(t *testing.T) {
	body := `{"input":"hi","tools":[{"type":"function","name":"a","strict":false},{"type":"function","name":"b","strict":false}],
		"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"a"}]}}`
	req := mustBuild(t, formatResponses, body, body)
	if req.Tools.Mode != ChoiceRequired || len(req.Tools.Allowed) != 1 || req.Tools.Allowed[0].Name != "a" {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if !req.Tools.IsAllowed("a") || req.Tools.IsAllowed("b") {
		t.Fatalf("allowed set wrong")
	}
	if last := req.Messages[len(req.Messages)-1].Text; !strings.Contains(last, "must call at least one") {
		t.Fatalf("prompt = %s", last)
	}
}

func TestBuildSpecificCustomVsFunction(t *testing.T) {
	body := `{"input":"hi","tools":[{"type":"custom","name":"A","description":"freeform"},{"type":"function","name":"B","strict":false}],"tool_choice":{"type":"custom","name":"A"}}`
	req := mustBuild(t, formatResponses, body, body)
	if req.Tools.Mode != ChoiceSpecific || req.Tools.Specific.Type != ToolTypeCustom {
		t.Fatalf("tools = %+v", req.Tools)
	}
	if _, err := req.Tools.ParseCall(`{"name":"B","arguments":{}}`, nil); err == nil {
		t.Fatalf("B must be rejected")
	}
	call, err := req.Tools.ParseCall(`{"name":"A","input":"raw text"}`, nil)
	if err != nil || call.Input != "raw text" {
		t.Fatalf("call=%+v err=%v", call, err)
	}
	if _, err = req.Tools.ParseCall(`{"name":"A","input":{"x":1}}`, nil); err == nil {
		t.Fatalf("custom input must be a string")
	}
}

func TestBuildToolChoiceModes(t *testing.T) {
	tools := `"tools":[{"type":"function","name":"f","strict":false}]`
	cases := []struct {
		choice string
		mode   ChoiceMode
		inject bool
	}{
		{``, ChoiceAuto, true},
		{`,"tool_choice":"auto"`, ChoiceAuto, true},
		{`,"tool_choice":"none"`, ChoiceNone, false},
		{`,"tool_choice":"required"`, ChoiceRequired, true},
		{`,"tool_choice":{"type":"function","name":"f"}`, ChoiceSpecific, true},
	}
	for _, tc := range cases {
		body := `{"input":"hi",` + tools + tc.choice + `}`
		req := mustBuild(t, formatResponses, body, body)
		if req.Tools.Mode != tc.mode {
			t.Fatalf("%s: mode=%v", tc.choice, req.Tools.Mode)
		}
		hasPrompt := strings.Contains(req.Messages[len(req.Messages)-1].Text, "<tools>")
		if hasPrompt != tc.inject || strings.Contains(req.Messages[0].Text, "<tools>") {
			t.Fatalf("%s: inject=%v", tc.choice, hasPrompt)
		}
	}
	noTools := `{"input":"hi"}`
	if req := mustBuild(t, formatResponses, noTools, noTools); req.Tools.Active() || len(req.Messages) != 1 {
		t.Fatalf("no tools must not inject: %+v", req.Messages)
	}
	bad := `{"input":"hi",` + tools + `,"tool_choice":{"type":"function","name":"missing"}}`
	if _, err := build(t, formatResponses, bad, bad); err == nil {
		t.Fatalf("undeclared tool_choice must fail")
	}
}

func TestBuildParallelFalsePrompt(t *testing.T) {
	body := `{"input":"hi","parallel_tool_calls":false,"tools":[{"type":"function","name":"f","strict":false}]}`
	req := mustBuild(t, formatResponses, body, body)
	if last := req.Messages[len(req.Messages)-1].Text; req.Tools.Parallel || !strings.Contains(last, "at most one tool") {
		t.Fatalf("prompt = %s", last)
	}
	if !ParallelToolCalls([]byte(`{}`)) {
		t.Fatalf("missing parallel_tool_calls must default to true")
	}
}

func TestBuildStrictSchemaFromChatSource(t *testing.T) {
	original := `{"model":"m","messages":[{"role":"user","content":"go"}],"tools":[
		{"type":"function","function":{"name":"a.b","strict":true,"parameters":{"type":"object","properties":{"mode":{"type":"string","enum":["x"]}},"required":["mode"]}}},
		{"type":"function","function":{"name":"a_b","strict":true,"parameters":{"type":"object","properties":{"mode":{"type":"string","enum":["y"]}},"required":["mode"]}}}
	]}`
	body := chattranslator.ConvertOpenAIRequestToCodex("m", []byte(original), true)
	req, err := Build(BuildOptions{SourceFormat: formatOpenAI, Original: []byte(original), Body: body, Parallel: true, GatewayStatus: 529})
	if err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		call string
		ok   bool
	}{
		{`{"name":"a_b","arguments":{"mode":"x"}}`, true},
		{`{"name":"a_b","arguments":{"mode":"y"}}`, false},
		{`{"name":"a_b_1","arguments":{"mode":"y"}}`, true},
		{`{"name":"a_b_1","arguments":{"mode":"x"}}`, false},
		{`{"name":"a_b_1","arguments":{}}`, false},
	}
	for _, tc := range cases {
		_, errCall := req.Tools.ParseCall(tc.call, nil)
		if (errCall == nil) != tc.ok {
			t.Fatalf("%s: err=%v want ok=%v", tc.call, errCall, tc.ok)
		}
	}
}

func TestBuildClaudeLongNameCollisions(t *testing.T) {
	long := strings.Repeat("x", 70)
	original := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"go"}],"tools":[
		{"name":"%s_alpha","strict":true,"input_schema":{"type":"object","properties":{"v":{"type":"string","enum":["one"]}},"required":["v"]}},
		{"name":"%s_beta","strict":true,"input_schema":{"type":"object","properties":{"v":{"type":"string","enum":["two"]}},"required":["v"]}}
	]}`, long, long)
	body := claudetranslator.ConvertClaudeRequestToCodex("m", []byte(original), true)
	req, err := Build(BuildOptions{SourceFormat: formatClaude, Original: []byte(original), Body: body, Parallel: true, GatewayStatus: 529})
	if err != nil {
		t.Fatal(err)
	}
	if len(req.Tools.Decls) != 2 {
		t.Fatalf("decls = %d", len(req.Tools.Decls))
	}
	first, second := req.Tools.Decls[0], req.Tools.Decls[1]
	if first.Name == second.Name || !first.Strict || !second.Strict {
		t.Fatalf("decls = %+v / %+v", first, second)
	}
	if _, errCall := req.Tools.ParseCall(fmt.Sprintf(`{"name":%q,"arguments":{"v":"one"}}`, first.Name), nil); errCall != nil {
		t.Fatalf("first valid call rejected: %v", errCall)
	}
	if _, errCall := req.Tools.ParseCall(fmt.Sprintf(`{"name":%q,"arguments":{"v":"one"}}`, second.Name), nil); errCall == nil {
		t.Fatalf("second tool must use its own enum")
	}
	if _, errCall := req.Tools.ParseCall(fmt.Sprintf(`{"name":%q,"arguments":{"v":"two"}}`, second.Name), nil); errCall != nil {
		t.Fatalf("second valid call rejected: %v", errCall)
	}
}

func TestBuildGeminiNonStrict(t *testing.T) {
	original := `{"contents":[{"role":"user","parts":[{"text":"go"}]}],"tools":[{"functionDeclarations":[{"name":"f","parameters":{"type":"object","properties":{"n":{"type":"integer"}},"required":["n"]}}]}]}`
	body := geminitranslator.ConvertGeminiRequestToCodex("m", []byte(original), true)
	req, err := Build(BuildOptions{SourceFormat: formatGemini, Original: []byte(original), Body: body, Parallel: true, GatewayStatus: 529})
	if err != nil {
		t.Fatal(err)
	}
	if _, errCall := req.Tools.ParseCall(`{"name":"f","arguments":{"n":3,"extra":true}}`, nil); errCall != nil {
		t.Fatalf("non-strict extra field rejected: %v", errCall)
	}
	if _, errCall := req.Tools.ParseCall(`{"name":"f","arguments":{"n":"3"}}`, nil); errCall == nil {
		t.Fatalf("top-level type must be checked")
	}
	if _, errCall := req.Tools.ParseCall(`{"name":"f","arguments":{}}`, nil); errCall == nil {
		t.Fatalf("required must be checked")
	}
}

func TestStrictNestedAndNonStrictShallow(t *testing.T) {
	schema := `{"type":"object","properties":{"mode":{"type":"string","enum":["fast","slow"]},"opts":{"type":"object","properties":{"depth":{"type":"integer"}},"required":["depth"]}},"required":["mode","opts"]}`
	body := fmt.Sprintf(`{"input":"hi","tools":[{"type":"function","name":"s","strict":true,"parameters":%s},{"type":"function","name":"n","strict":false,"parameters":%s}]}`, schema, schema)
	req := mustBuild(t, formatResponses, body, body)
	cases := []struct {
		call string
		ok   bool
	}{
		{`{"name":"s","arguments":{"mode":"fast","opts":{"depth":1}}}`, true},
		{`{"name":"s","arguments":{"mode":"turbo","opts":{"depth":1}}}`, false},
		{`{"name":"s","arguments":{"mode":"fast","opts":{}}}`, false},
		{`{"name":"n","arguments":{"mode":"turbo","opts":{}}}`, true},
		{`{"name":"n","arguments":{"mode":"fast"}}`, false},
		{`{"name":"n","arguments":{"mode":1,"opts":{}}}`, false},
		{`{"name":"n","arguments":"{\"mode\":\"a\",\"opts\":{}}"}`, true},
		{`{"name":"n","arguments":[1]}`, false},
		{`{"arguments":{}}`, false},
	}
	for _, tc := range cases {
		_, err := req.Tools.ParseCall(tc.call, nil)
		if (err == nil) != tc.ok {
			t.Fatalf("%s: err=%v want ok=%v", tc.call, err, tc.ok)
		}
	}
}

func TestStrictSchemaCompileFailure(t *testing.T) {
	body := `{"input":"hi","tools":[{"type":"function","name":"bad","strict":true,"parameters":{"type":"object","properties":{"x":{"type":12}}}}]}`
	_, err := build(t, formatResponses, body, body)
	if code, status := gatewayCode(err); code != CodeInvalidToolSchema || status != http.StatusBadRequest {
		t.Fatalf("got %v", err)
	}
	ref := `{"input":"hi","tools":[{"type":"function","name":"ref","strict":true,"parameters":{"$ref":"file:///etc/passwd"}}]}`
	if _, err = build(t, formatResponses, ref, ref); err == nil {
		t.Fatalf("external refs must not compile")
	}
	nonStrict := `{"input":"hi","tools":[{"type":"function","name":"bad","strict":false,"parameters":{"type":"object","properties":{"x":{"type":12}}}}]}`
	if _, err = build(t, formatResponses, nonStrict, nonStrict); err != nil {
		t.Fatalf("non-strict schemas are not compiled: %v", err)
	}
}

func TestChatStopSequences(t *testing.T) {
	original := `{"model":"m","messages":[{"role":"user","content":"x"}],"stop":["END",""]}`
	body := chattranslator.ConvertOpenAIRequestToCodex("m", []byte(original), true)
	req, err := Build(BuildOptions{SourceFormat: formatOpenAI, Original: []byte(original), Body: body, GatewayStatus: 529})
	if err != nil || len(req.Stop) != 1 || req.Stop[0] != "END" {
		t.Fatalf("stop=%q err=%v", req.Stop, err)
	}
	respBody := `{"input":"x","stop":"END","max_output_tokens":5}`
	req2 := mustBuild(t, formatResponses, respBody, respBody)
	if len(req2.Stop) != 0 || req2.MaxOutputTokens != 5 {
		t.Fatalf("responses stop=%q budget=%d", req2.Stop, req2.MaxOutputTokens)
	}
}

func TestWebMessagesShape(t *testing.T) {
	body := `{"instructions":"s","input":"u"}`
	req := mustBuild(t, formatResponses, body, body)
	msgs := req.WebMessages()
	if len(msgs) != 2 || msgs[0]["id"] != "id-1" || msgs[1]["author"].(map[string]any)["role"] != RoleUser {
		t.Fatalf("msgs = %+v", msgs)
	}
	content := msgs[1]["content"].(map[string]any)
	if content["content_type"] != "text" || content["parts"].([]any)[0] != "u" {
		t.Fatalf("content = %+v", content)
	}
	if msgs[0]["create_time"].(float64) >= msgs[1]["create_time"].(float64) {
		t.Fatalf("create_time must increase")
	}
}

// The tool declarations and the call protocol go into a delimited block at
// the start of the last user message; the system message only gets a neutral
// note. Headings such as "# Tools" in the system message make the web model
// call the tools through its native tool channel (live capture 2026-12-08).
func TestBuildToolPromptPlacement(t *testing.T) {
	body := `{"instructions":"Be brief.","input":[{"role":"user","content":"weather?"}],"tools":[{"type":"function","name":"get_weather","description":"Query weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}]}`
	req := mustBuild(t, formatResponses, body, body)
	if len(req.Messages) != 2 {
		t.Fatalf("messages = %+v", req.Messages)
	}
	sys, user := req.Messages[0], req.Messages[1]
	if sys.Role != RoleSystem || sys.Text != toolCallHead+"\n\nBe brief." {
		t.Fatalf("system = %q", sys.Text)
	}
	for _, banned := range []string{"# Tools", "Tool call protocol", "<tools>", "get_weather"} {
		if strings.Contains(sys.Text, banned) {
			t.Fatalf("system message contains %q", banned)
		}
	}
	want := toolBlockOpen + "\nClient-side functions (run by the client application, called with text tags). Each line is one function declaration:\n<tools>\n" +
		`{"description":"Query weather","name":"get_weather","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]},"type":"function"}` + "\n</tools>\n\nCall format:\n"
	if user.Role != RoleUser || !strings.HasPrefix(user.Text, want) || !strings.HasSuffix(user.Text, toolBlockClose+"\n\nweather?") {
		t.Fatalf("user = %q", user.Text)
	}
	if strings.Contains(user.Text, "# ") {
		t.Fatalf("tool block must not use Markdown headings: %q", user.Text)
	}
	if req.PromptForPrepare != "weather?" {
		t.Fatalf("prompt for prepare = %q", req.PromptForPrepare)
	}
	// A trailing assistant turn gets the continue prompt, which carries the block.
	body = `{"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"}],"tools":[{"type":"function","name":"f","strict":false}]}`
	req = mustBuild(t, formatResponses, body, body)
	last := req.Messages[len(req.Messages)-1]
	if req.Messages[0].Text != toolCallHead || last.Role != RoleUser || last.Text != ToolPrompt(req.Tools)+"\n\n"+continuePrompt || req.PromptForPrepare != continuePrompt {
		t.Fatalf("messages = %+v", req.Messages)
	}
}

// A forced tool choice repeats the requirement after the client text.
func TestBuildForcedToolChoiceReminder(t *testing.T) {
	tools := `"tools":[{"type":"function","name":"f","strict":false}]`
	cases := []struct {
		choice string
		suffix string
	}{
		{`,"tool_choice":"required"`, "\n\nhi\n\n(The client requires a function call for this message: reply with a <tool_call> block.)"},
		{`,"tool_choice":{"type":"function","name":"f"}`, "\n\nhi\n\n(The client requires a call to the function `f` for this message: reply with a <tool_call> block.)"},
		{``, "\n\nhi"},
	}
	for _, tc := range cases {
		body := `{"input":"hi",` + tools + tc.choice + `}`
		req := mustBuild(t, formatResponses, body, body)
		last := req.Messages[len(req.Messages)-1].Text
		if !strings.HasSuffix(last, toolBlockClose+tc.suffix) {
			t.Fatalf("%s: last = %q", tc.choice, last)
		}
		if req.PromptForPrepare != "hi" {
			t.Fatalf("%s: prompt for prepare = %q", tc.choice, req.PromptForPrepare)
		}
	}
}
