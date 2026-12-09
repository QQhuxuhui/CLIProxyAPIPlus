package webtext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Codex shape baselines (testdata/codex_shape): ordered keys and value kinds
// of real Codex samples. The rules file lists the value rule of every
// response key and the allowed differences (R2-5, R3-5).

type shapeEvent struct {
	Type  string   `json:"type"`
	Paths []string `json:"paths"`
}

type shapeBaseline struct {
	Source string       `json:"source"`
	Events []shapeEvent `json:"events"`
}

type shapeRule struct {
	Rule    string `json:"rule"`
	Raw     string `json:"raw"`
	Pattern string `json:"pattern"`
}

type shapeRules struct {
	ExcludedEvents []string             `json:"excluded_events"`
	ExcludedKeys   []string             `json:"excluded_keys"`
	ExcludedPaths  []string             `json:"excluded_paths"`
	Response       map[string]shapeRule `json:"response"`
	IDs            map[string]string    `json:"ids"`
}

func loadShape(t *testing.T, name string) shapeBaseline {
	t.Helper()
	data, errRead := os.ReadFile(filepath.Join("testdata", "codex_shape", name+".json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var b shapeBaseline
	if errJSON := json.Unmarshal(data, &b); errJSON != nil {
		t.Fatal(errJSON)
	}
	return b
}

func loadRules(t *testing.T) shapeRules {
	t.Helper()
	data, errRead := os.ReadFile(filepath.Join("testdata", "codex_shape", "rules.json"))
	if errRead != nil {
		t.Fatal(errRead)
	}
	var r shapeRules
	if errJSON := json.Unmarshal(data, &r); errJSON != nil {
		t.Fatal(errJSON)
	}
	return r
}

// flattenJSON lists "path:kind" for every value of data in document order.
func flattenJSON(t *testing.T, data []byte) []string {
	t.Helper()
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var out []string
	var walk func(prefix string) error
	walk = func(prefix string) error {
		tok, errTok := dec.Token()
		if errTok != nil {
			return errTok
		}
		add := func(kind string) {
			if prefix != "" {
				out = append(out, prefix+":"+kind)
			}
		}
		switch v := tok.(type) {
		case json.Delim:
			if v == '{' {
				add("object")
				for dec.More() {
					keyTok, errKey := dec.Token()
					if errKey != nil {
						return errKey
					}
					key := keyTok.(string)
					next := key
					if prefix != "" {
						next = prefix + "." + key
					}
					if errWalk := walk(next); errWalk != nil {
						return errWalk
					}
				}
				_, errEnd := dec.Token()
				return errEnd
			}
			add("array")
			for i := 0; dec.More(); i++ {
				if errWalk := walk(fmt.Sprintf("%s[%d]", prefix, i)); errWalk != nil {
					return errWalk
				}
			}
			_, errEnd := dec.Token()
			return errEnd
		case string:
			add("string")
		case json.Number:
			add("number")
		case bool:
			add("bool")
		case nil:
			add("null")
		}
		return nil
	}
	if errWalk := walk(""); errWalk != nil {
		t.Fatalf("flatten %s: %v", data, errWalk)
	}
	return out
}

// shapeFilter drops the excluded keys and paths.
func (r shapeRules) filter(paths []string) []string {
	var out []string
	for _, p := range paths {
		path := p[:strings.LastIndexByte(p, ':')]
		skip := false
		for _, key := range r.ExcludedKeys {
			if path == key || strings.HasSuffix(path, "."+key) || strings.Contains(path, "."+key+".") || strings.HasPrefix(path, key+".") {
				skip = true
			}
		}
		for _, ex := range r.ExcludedPaths {
			if path == ex || strings.HasPrefix(path, ex+".") || strings.HasPrefix(path, ex+"[") {
				skip = true
			}
		}
		if !skip {
			out = append(out, p)
		}
	}
	return out
}

func (r shapeRules) eventExcluded(typ string) bool {
	for _, ex := range r.ExcludedEvents {
		if ex == typ {
			return true
		}
	}
	return false
}

// collapse renders our event lines like the baselines: consecutive events of
// one type are collapsed to the first.
func collapseLines(t *testing.T, lines [][]byte) []shapeEvent {
	t.Helper()
	var out []shapeEvent
	for _, line := range lines {
		data := bytes.TrimPrefix(line, []byte("data: "))
		typ := gjson.GetBytes(data, "type").String()
		if n := len(out); n > 0 && out[n-1].Type == typ {
			continue
		}
		out = append(out, shapeEvent{Type: typ, Paths: flattenJSON(t, data)})
	}
	return out
}

func compareShapes(t *testing.T, rules shapeRules, want, got []shapeEvent) {
	t.Helper()
	var w []shapeEvent
	for _, e := range want {
		if !rules.eventExcluded(e.Type) {
			w = append(w, e)
		}
	}
	// The excluded metadata event may split a run of one event type.
	var merged []shapeEvent
	for _, e := range w {
		if n := len(merged); n > 0 && merged[n-1].Type == e.Type {
			continue
		}
		merged = append(merged, e)
	}
	var wantTypes, gotTypes []string
	for _, e := range merged {
		wantTypes = append(wantTypes, e.Type)
	}
	for _, e := range got {
		gotTypes = append(gotTypes, e.Type)
	}
	if strings.Join(wantTypes, ",") != strings.Join(gotTypes, ",") {
		t.Fatalf("event sequence\n got %s\nwant %s", strings.Join(gotTypes, ","), strings.Join(wantTypes, ","))
	}
	for i := range merged {
		wp, gp := rules.filter(merged[i].Paths), rules.filter(got[i].Paths)
		if strings.Join(wp, "\n") != strings.Join(gp, "\n") {
			t.Fatalf("event %d %s keys differ\n got %v\nwant %v", i, merged[i].Type, gp, wp)
		}
	}
}

// checkResponseRules applies the value rules to a response object.
func checkResponseRules(t *testing.T, rules shapeRules, resp gjson.Result, baselineKeys []string) {
	t.Helper()
	for _, key := range baselineKeys {
		rule, ok := rules.Response[key]
		if !ok {
			t.Fatalf("response key %q has no value rule", key)
		}
		v := resp.Get(key)
		switch rule.Rule {
		case "excluded":
			if v.Exists() {
				t.Fatalf("excluded key %q present", key)
			}
		case "exact":
			if v.Raw != rule.Raw {
				t.Fatalf("%s = %s, want %s", key, v.Raw, rule.Raw)
			}
		case "format":
			if !regexp.MustCompile(rule.Pattern).MatchString(v.Raw) {
				t.Fatalf("%s = %s does not match %s", key, v.Raw, rule.Pattern)
			}
		case "presence":
			if !v.Exists() {
				t.Fatalf("%s missing", key)
			}
		default:
			t.Fatalf("unknown rule %q", rule.Rule)
		}
	}
}

// topKeys returns the top-level keys under prefix in baseline paths.
func topKeys(paths []string, prefix string) []string {
	var out []string
	for _, p := range paths {
		path := p[:strings.LastIndexByte(p, ':')]
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		rest := path[len(prefix):]
		if rest == "" || strings.ContainsAny(rest, ".[") {
			continue
		}
		out = append(out, rest)
	}
	return out
}

func streamLines(b *ResponseBuilder, ops []Op, incomplete bool) [][]byte {
	var lines [][]byte
	lines = append(lines, b.Start()...)
	lines = append(lines, b.Apply(ops)...)
	return append(lines, b.Finish(incomplete)...)
}

const shapeReasoningRequest = `{"model":"gpt-6-luna","stream":true,"reasoning":{"effort":"high","summary":"auto"},"input":"Is 391 prime? Answer briefly."}`

const shapeToolRequest = `{"model":"gpt-6-luna","stream":true,"tools":[{"type":"function","name":"get_weather","description":"Get current weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"]}}],"parallel_tool_calls":true,"input":"What's the weather in Paris and in Tokyo right now? Call the tool for both cities."}`

// The Responses stream of a reasoning answer has the Codex event sequence and
// the Codex keys in the Codex order for every event, with the listed
// exceptions only; the response object follows the value rules.
func TestCodexShapeReasoningStream(t *testing.T) {
	rules := loadRules(t)
	base := loadShape(t, "r_st2_luna")
	echo := NewResponseEcho([]byte(shapeReasoningRequest))
	b := NewResponseBuilderWith(ResponseOptions{Model: "gpt-6-luna", InputTokens: 14, Summaries: true, Chunk: true, Echo: &echo})
	lines := streamLines(b, []Op{
		{Kind: OpReasoning, Title: "Identifying 391 as composite", Text: "391 = 17 × 23."},
		{Kind: OpText, Text: `No. \(391 = 17 \times 23\).`, Phase: "final_answer"},
	}, false)
	compareShapes(t, rules, base.Events, collapseLines(t, lines))
	created := eventData(lines[0]).Get("response")
	terminal := eventData(lines[len(lines)-1]).Get("response")
	checkResponseRules(t, rules, created, topKeys(base.Events[0].Paths, "response."))
	checkResponseRules(t, rules, terminal, topKeys(base.Events[len(base.Events)-1].Paths, "response."))
	if created.Get("reasoning").Raw != `{"effort":"high","summary":"detailed","context":"all_turns","mode":"standard"}` ||
		created.Get("service_tier").String() != "auto" || terminal.Get("service_tier").String() != "default" ||
		created.Get("completed_at").Type != gjson.Null || terminal.Get("completed_at").Int() == 0 {
		t.Fatalf("normalized values: created %s terminal %s", created.Raw, terminal.Raw)
	}
	if created.Get("prompt_cache_key").String() != terminal.Get("prompt_cache_key").String() {
		t.Fatal("prompt_cache_key must stay within one response")
	}
	// Deltas are o200k pieces whose concatenation is the text.
	var deltas []string
	for _, line := range lines {
		ev := eventData(line)
		if ev.Get("type").String() == "response.output_text.delta" {
			deltas = append(deltas, ev.Get("delta").String())
		}
	}
	if len(deltas) < 5 || strings.Join(deltas, "") != `No. \(391 = 17 \times 23\).` {
		t.Fatalf("deltas = %q", deltas)
	}
}

// Two parallel function calls: Codex event sequence, keys and ids.
func TestCodexShapeToolStream(t *testing.T) {
	rules := loadRules(t)
	base := loadShape(t, "tool_r_st_luna")
	req := reqFor(t, shapeToolRequest)
	var ops []Op
	for _, city := range []string{"Paris", "Tokyo"} {
		call, errCall := req.Tools.ParseCall(`{"name":"get_weather","arguments":{"city":"`+city+`"}}`, nil)
		if errCall != nil {
			t.Fatal(errCall)
		}
		ops = append(ops, Op{Kind: OpCall, Call: call})
	}
	echo := NewResponseEcho([]byte(shapeToolRequest))
	b := NewResponseBuilderWith(ResponseOptions{Model: "gpt-6-luna", InputTokens: 61, Chunk: true, Echo: &echo})
	lines := streamLines(b, ops, false)
	compareShapes(t, rules, base.Events, collapseLines(t, lines))
	terminal := eventData(lines[len(lines)-1]).Get("response")
	checkResponseRules(t, rules, terminal, topKeys(base.Events[len(base.Events)-1].Paths, "response."))
	if got := terminal.Get("tools").Raw; got != `[{"type":"function","name":"get_weather","description":"Get current weather for a city","parameters":{"type":"object","properties":{"city":{"type":"string"}},"required":["city"],"additionalProperties":false},"output_schema":null,"strict":true}]` {
		t.Fatalf("tools = %s", got)
	}
	if terminal.Get("reasoning").Raw != `{"context":"all_turns","effort":"medium","summary":null,"mode":"standard"}` {
		t.Fatalf("reasoning = %s", terminal.Get("reasoning").Raw)
	}
	idRe := regexp.MustCompile(rules.IDs["function_call"])
	callRe := regexp.MustCompile(rules.IDs["call_id"])
	respID := terminal.Get("id").String()
	for _, item := range terminal.Get("output").Array() {
		if !idRe.MatchString(item.Get("id").String()) || !callRe.MatchString(item.Get("call_id").String()) {
			t.Fatalf("ids %s", item.Raw)
		}
		// One response shares the 16-hex prefix of its ids.
		if item.Get("id").String()[len("fc_"):len("fc_")+16] != respID[len("resp_"):len("resp_")+16] {
			t.Fatalf("id prefix %s vs %s", item.Get("id").String(), respID)
		}
	}
	if len(respID) > 64 {
		t.Fatalf("id too long: %s", respID)
	}
}

// Non-stream: the response object equals the Codex non-stream sample shape.
func TestCodexShapeNonStream(t *testing.T) {
	rules := loadRules(t)
	base := loadShape(t, "r_ns_codex")
	echo := NewResponseEcho([]byte(`{"model":"gpt-5.6-sol","input":"Reply with exactly: hello there"}`))
	payload, _ := BuildNonStreamWith(ResponseOptions{Model: "gpt-5.6-sol", InputTokens: 12, Echo: &echo}, []Op{{Kind: OpText, Text: "hello there", Phase: "final_answer"}}, false)
	resp := gjson.GetBytes(payload, "response")
	got := rules.filter(flattenJSON(t, []byte(resp.Raw)))
	want := rules.filter(base.Events[0].Paths)
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("non-stream keys\n got %v\nwant %v", got, want)
	}
	checkResponseRules(t, rules, resp, topKeys(base.Events[0].Paths, ""))
	if resp.Get("service_tier").String() != "default" || resp.Get("output.0.phase").String() != "final_answer" {
		t.Fatalf("non-stream values %s", resp.Raw)
	}
}

// The incomplete terminal keeps the Codex key order with status incomplete,
// incomplete_details.reason max_output_tokens and completed_at null.
func TestCodexShapeIncomplete(t *testing.T) {
	rules := loadRules(t)
	base := loadShape(t, "maxtok_codex")
	payload, _ := BuildNonStreamWith(ResponseOptions{Model: "gpt-5.6-sol", InputTokens: 16}, []Op{{Kind: OpReasoningSeen}, {Kind: OpText, Text: "The sea"}}, true)
	resp := gjson.GetBytes(payload, "response")
	if strings.Join(topKeys(flattenJSON(t, []byte(resp.Raw)), ""), ",") != strings.Join(topKeys(rules.filter(base.Events[0].Paths), ""), ",") {
		t.Fatalf("incomplete keys\n got %v\nwant %v", topKeys(flattenJSON(t, []byte(resp.Raw)), ""), topKeys(base.Events[0].Paths, ""))
	}
	if resp.Get("status").String() != "incomplete" || resp.Get("incomplete_details").Raw != `{"reason":"max_output_tokens"}` ||
		resp.Get("completed_at").Type != gjson.Null || resp.Get("output.0.type").String() != "reasoning" ||
		resp.Get("usage.output_tokens_details.reasoning_tokens").Int() != 0 {
		t.Fatalf("incomplete = %s", resp.Raw)
	}
}

// Request values are echoed with Codex normalization.
func TestResponseEchoValues(t *testing.T) {
	echo := NewResponseEcho([]byte(`{"instructions":"be brief","temperature":0.7,"top_p":1,"max_output_tokens":64,"tool_choice":"required","parallel_tool_calls":false,"prompt_cache_key":"k-1","text":{"verbosity":"low"},"reasoning":{"summary":"concise"}}`))
	b := NewResponseBuilderWith(ResponseOptions{Model: "m", Echo: &echo})
	resp := eventData(b.Start()[0]).Get("response")
	for key, want := range map[string]string{
		"instructions": `"be brief"`, "temperature": "0.7", "top_p": "1.0", "max_output_tokens": "64", "tool_choice": `"required"`,
		"parallel_tool_calls": "false", "prompt_cache_key": `"k-1"`, "text": `{"format":{"type":"text"},"verbosity":"low"}`,
		"reasoning": `{"effort":"medium","summary":"concise","context":"all_turns","mode":"standard"}`,
	} {
		if got := resp.Get(key).Raw; got != want {
			t.Fatalf("%s = %s, want %s", key, got, want)
		}
	}
	plain := NewResponseBuilder("m", 1)
	other := NewResponseBuilder("m", 1)
	k1 := eventData(plain.Start()[0]).Get("response.prompt_cache_key").String()
	k2 := eventData(other.Start()[0]).Get("response.prompt_cache_key").String()
	if k1 == "" || k1 == k2 {
		t.Fatalf("fresh prompt_cache_key per response: %q %q", k1, k2)
	}
}

// Ordered JSON keeps marshalNoEscape semantics (no HTML escaping).
func TestOrderedObjectNoEscape(t *testing.T) {
	data, err := marshalNoEscape(orderedObject{{"b", "<tool_call>&"}, {"a", orderedObject{{"z", 1}, {"y", []any{orderedObject{}}}}}})
	if err != nil || string(data) != `{"b":"<tool_call>&","a":{"z":1,"y":[{}]}}` {
		t.Fatalf("%s %v", data, err)
	}
}

// Every event line starts with type and sequence_number.
func TestEventFieldOrder(t *testing.T) {
	b := NewResponseBuilderWith(ResponseOptions{Model: "m", Summaries: true, Chunk: true})
	for _, line := range streamLines(b, append([]Op{{Kind: OpReasoning, Title: "t", Text: "x"}}, sampleOps(t)...), false) {
		if !bytes.HasPrefix(line, []byte(`data: {"type":"`)) || !bytes.Contains(line, []byte(`","sequence_number":`)) {
			t.Fatalf("line %s", line)
		}
		idx := bytes.Index(line, []byte(`"sequence_number"`))
		if bytes.Count(line[:idx], []byte(`":`)) != 1 {
			t.Fatalf("sequence_number is not the second key: %s", line)
		}
	}
}

// o200k delta chunking is byte-identical, keeps UTF-8 characters whole and
// is used for streams only.
func TestTokenPiecesByteIdentical(t *testing.T) {
	for _, text := range []string{
		"Hello, world! 391 = 17 × 23.",
		"中文测试：模型输出的增量应当按词元切分。",
		"emoji 👩‍👩‍👧‍👦 and 🇨🇳 flags\n\n```go\nfmt.Println(\"x\")\n```",
		strings.Repeat("长", 700) + strings.Repeat("x", 1200),
		" ",
	} {
		pieces := tokenPieces(text)
		if strings.Join(pieces, "") != text {
			t.Fatalf("concatenation differs for %q", text)
		}
		for _, p := range pieces {
			if !utf8.ValidString(p) || p == "" {
				t.Fatalf("piece %q of %q", p, text)
			}
		}
	}
	if len(tokenPieces("Hello, world!")) < 3 {
		t.Fatalf("pieces = %q", tokenPieces("Hello, world!"))
	}
	ops := []Op{{Kind: OpText, Text: "Hello, world! 你好"}}
	payload, _ := BuildNonStreamWith(ResponseOptions{Model: "m", Chunk: true}, ops, false)
	if gjson.GetBytes(payload, "response.output.0.content.0.text").String() != "Hello, world! 你好" {
		t.Fatalf("non-stream text %s", payload)
	}
	stream := NewResponseBuilderWith(ResponseOptions{Model: "m", Chunk: true})
	var joined strings.Builder
	n := 0
	for _, line := range streamLines(stream, ops, false) {
		if ev := eventData(line); ev.Get("type").String() == "response.output_text.delta" {
			joined.WriteString(ev.Get("delta").String())
			n++
		}
	}
	if n < 3 || joined.String() != "Hello, world! 你好" {
		t.Fatalf("%d deltas %q", n, joined.String())
	}
}
