package webtext

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// noneGoldenCases are requests without active tools. Their web messages must
// stay byte-identical to the construction before the tool protocols were
// added (testdata/protocol_none_golden.json was generated from that code).
var noneGoldenCases = []struct {
	name   string
	source string
	body   string
}{
	{"responses_instructions_developer_history", formatResponses, `{"instructions":"You are a helpful assistant.","input":[{"role":"developer","content":"Be terse."},{"role":"user","content":[{"type":"input_text","text":"hi"}]},{"role":"assistant","content":[{"type":"output_text","text":"Hello! How can I help you today?"}]},{"role":"user","content":"tell me a joke"}]}`},
	{"responses_tool_choice_none", formatResponses, `{"input":[{"role":"user","content":"hi"}],"tools":[{"type":"function","name":"get","parameters":{"type":"object"}}],"tool_choice":"none"}`},
	{"responses_compaction_trailing_assistant", formatResponses, `{"input":[{"type":"compaction_summary","summary":"earlier we talked about cats"},{"role":"user","content":"and dogs?"},{"role":"assistant","content":"Dogs are loyal companions to humans."}]}`},
	{"responses_string_input", formatResponses, `{"instructions":"sys","input":"Say hello"}`},
	{"chat_system_user", formatOpenAI, `{"instructions":"You are terse.","input":[{"role":"user","content":"hello"}]}`},
	{"claude_history_tool_results_without_tools", formatClaude, `{"input":[{"role":"user","content":"run"},{"type":"function_call","call_id":"c1","name":"get","arguments":"{\"k\":\"v\"}"},{"type":"function_call_output","call_id":"c1","output":"ok"}]}`},
}

type noneGolden struct {
	Messages              []Message `json:"messages"`
	PromptForPrepare      string    `json:"prompt_for_prepare"`
	HistoryAssistantTexts []string  `json:"history_assistant_texts"`
}

func buildNoneGolden(t *testing.T) map[string]noneGolden {
	t.Helper()
	out := map[string]noneGolden{}
	for _, tc := range noneGoldenCases {
		req := mustBuild(t, tc.source, tc.body, tc.body)
		out[tc.name] = noneGolden{Messages: req.Messages, PromptForPrepare: req.PromptForPrepare, HistoryAssistantTexts: req.HistoryAssistantTexts}
	}
	return out
}

func TestProtocolNoneGolden(t *testing.T) {
	got := buildNoneGolden(t)
	path := filepath.Join("testdata", "protocol_none_golden.json")
	if os.Getenv("WEBTEXT_WRITE_GOLDEN") == "1" {
		data, _ := json.MarshalIndent(got, "", "  ")
		if errWrite := os.WriteFile(path, data, 0o644); errWrite != nil {
			t.Fatal(errWrite)
		}
	}
	raw, errRead := os.ReadFile(path)
	if errRead != nil {
		t.Fatal(errRead)
	}
	var want map[string]noneGolden
	if errDecode := json.Unmarshal(raw, &want); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(want) != len(got) {
		t.Fatalf("golden has %d cases, got %d", len(want), len(got))
	}
	for name, w := range want {
		g := got[name]
		gj, _ := json.Marshal(g)
		wj, _ := json.Marshal(w)
		if string(gj) != string(wj) {
			t.Errorf("%s: web messages changed\n got %s\nwant %s", name, gj, wj)
		}
	}
}
