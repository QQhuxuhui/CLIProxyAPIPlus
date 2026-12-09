package webtext

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

// editToolBody declares the OpenCode edit tool of the v117 samples.
const editToolBody = `{"input":"fix it","tools":[{"type":"function","name":"edit","parameters":{"type":"object","properties":{"filePath":{"type":"string"},"oldString":{"type":"string"},"newString":{"type":"string"},"replaceAll":{"type":"boolean"}},"required":["filePath","oldString","newString"]}}]}`

type tailSample struct {
	Task string `json:"task"`
	Text string `json:"text"`
}

// v117TailSamples are the seven <tool_call> blocks of the v117 OpenCode
// acceptance (py_edge_duration, py_cli_csvq) that end with one "}" too many.
func v117TailSamples(t *testing.T) []tailSample {
	t.Helper()
	raw, errRead := os.ReadFile(filepath.Join("testdata", "toolcall_tail", "v117_opencode_samples.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var samples []tailSample
	if errDecode := json.Unmarshal(raw, &samples); errDecode != nil {
		t.Fatal(errDecode)
	}
	if len(samples) != 7 {
		t.Fatalf("samples %d", len(samples))
	}
	return samples
}

// segmentAll runs text through the segmenter in chunks of size n.
func segmentAll(text string, n int) []segment {
	var seg toolSegmenter
	var out []segment
	for len(text) > 0 {
		k := min(n, len(text))
		out = append(out, seg.Push(text[:k])...)
		text = text[k:]
	}
	return append(out, seg.Flush()...)
}

// D12: a <tool_call> block with extra closing braces before </tool_call>
// is one valid call (whole text and split into small deltas).
func TestToolCallLenientTailV117Samples(t *testing.T) {
	req := mustBuild(t, formatResponses, editToolBody, editToolBody)
	for i, sample := range v117TailSamples(t) {
		if !strings.HasSuffix(sample.Text, "}}}</tool_call>") {
			t.Fatalf("sample %d does not have the extra brace", i)
		}
		for _, n := range []int{len(sample.Text), 7, 1} {
			segs := segmentAll("前文\n"+sample.Text+"\n后文", n)
			var calls []segment
			for _, s := range segs {
				if s.kind == segMalformed {
					t.Fatalf("sample %d (%s) chunk %d: malformed %q", i, sample.Task, n, s.text)
				}
				if s.kind == segCall {
					calls = append(calls, s)
				}
			}
			if len(calls) != 1 || calls[0].text != sample.Text {
				t.Fatalf("sample %d chunk %d: calls %d", i, n, len(calls))
			}
			call, errCall := req.Tools.ParseCall(calls[0].json, nil)
			if errCall != nil {
				t.Fatalf("sample %d chunk %d: %v", i, n, errCall)
			}
			if call.Decl.Name != "edit" || gjson.Get(call.Arguments, "filePath").String() == "" {
				t.Fatalf("sample %d: call %+v", i, call)
			}
		}
	}
}

// Anything other than braces and whitespace after the first object stays
// invalid text, as before.
func TestToolCallLenientTailRejectsOtherTails(t *testing.T) {
	cases := []string{
		`<tool_call>{"name":"edit","arguments":{}}}}} trailing</tool_call>`,
		`<tool_call>{"name":"edit","arguments":{}}]</tool_call>`,
		`<tool_call>{"name":"edit","arguments":{}} x }</tool_call>`,
		`<tool_call>{"name":"edit","arguments":{}}}`,
	}
	for _, text := range cases {
		segs := segmentAll(text, len(text))
		malformed, joined := false, ""
		for _, s := range segs {
			if s.kind == segCall {
				t.Fatalf("%q: became a call", text)
			}
			malformed = malformed || s.kind == segMalformed
			joined += s.text
		}
		if !malformed || joined != text {
			t.Fatalf("%q: segments %+v", text, segs)
		}
	}
	if got, ok := lenientCallJSON(` {"a":{"b":1}} } }`); !ok || got != `{"a":{"b":1}}` {
		t.Fatalf("lenient = %q %v", got, ok)
	}
	for _, raw := range []string{`{"a":1}}x`, `[1]}`, `{"a":}}`} {
		if _, ok := lenientCallJSON(raw); ok {
			t.Fatalf("lenient accepted %q", raw)
		}
	}
}

// ACTION argument blocks stay strict: an extra brace is not a valid action.
func TestActionArgumentsStayStrict(t *testing.T) {
	req := buildAction(t, `{"input":"hi",`+actionTools+`}`)
	a := ParsedAction{Name: "exec_command", Body: `{"cmd":"ls"}}`}
	if _, errJSON := a.callJSON(req.Tools); errJSON == nil {
		t.Fatal("extra brace accepted in an ACTION block")
	}
}

// End to end (OpenCode <tool_call> with history calls): the v117 reply with
// the extra brace is delivered as a tool call without a retry.
func TestToolCallLenientTailEndToEnd(t *testing.T) {
	sample := v117TailSamples(t)[4]
	payload := `{"model":"gpt-6-web","messages":[{"role":"user","content":"fix the bug"},` +
		`{"role":"assistant","content":null,"tool_calls":[{"id":"call_1","type":"function","function":{"name":"edit","arguments":"{\"filePath\":\"a\",\"oldString\":\"b\",\"newString\":\"c\"}"}}]},` +
		`{"role":"tool","tool_call_id":"call_1","content":"ok"}],` +
		`"tools":[{"type":"function","function":{"name":"edit","parameters":{"type":"object","properties":{"filePath":{"type":"string"},"oldString":{"type":"string"},"newString":{"type":"string"}},"required":["filePath","oldString","newString"]}}}]}`
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.web.replies = []fakeReply{textReply("m-call", sample.Text)}
		out := runOnce(t, h, stream, sdktranslator.FormatOpenAI, payload)
		if !strings.Contains(out, `"finish_reason":"tool_calls"`) || !strings.Contains(out, "csvq/__main__.py") ||
			strings.Contains(out, `\u003ctool_call`) || strings.Contains(out, "<tool_call") || h.web.calls() != 1 {
			t.Fatalf("stream=%v: posts %d\n%s", stream, h.web.calls(), out)
		}
	}
}
