package webtext

import (
	"fmt"
	"math/rand"
	"runtime"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	sdktranslator "github.com/router-for-me/CLIProxyAPI/v7/sdk/translator"
	"github.com/tidwall/gjson"
)

const sdktranslatorFormatResponses = sdktranslator.FormatOpenAIResponse

func TestBlockBoundaryEndsInlineSpan(t *testing.T) {
	cases := []string{
		// ATX heading with an unmatched backtick.
		"# Literal `\nUse `" + escapeTestCall + "` as text.",
		// A paragraph with an unmatched backtick ended by an ATX heading.
		"Para `\n# Head\nUse `" + escapeTestCall + "` as text.",
		// The heading interrupts the paragraph, so its backtick opens a new span.
		"Para `\n# Head `" + escapeTestCall + "` as text.",
		// Setext underline.
		"Title `\n---\nUse `" + escapeTestCall + "` as text.",
		// Thematic break.
		"Para `\n***\nUse `" + escapeTestCall + "` as text.",
	}
	for _, text := range cases {
		tag := strings.Index(text, "<tool_call>")
		nl := strings.IndexByte(text, '\n')
		runTextBodies(t, textBodiesWithCut(text, tag+4, nl, nl+1), func(mode, got string, calls []gjson.Result) {
			if len(calls) != 0 || got != text {
				t.Errorf("%q %s: calls %d text %q", text, mode, len(calls), got)
			}
		})
	}
}

func TestForcedChoiceWithoutEmulatableToolRejectedLocally(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	fn := `{"type":"function","name":"get","parameters":{"type":"object","properties":{}}}`
	cases := map[string]string{
		"allowed_tools required, no match": `{"model":"gpt-6-web","input":"hi","tools":[` + fn + `],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"function","name":"other"}]}}`,
		"allowed_tools required, built-in": `{"model":"gpt-6-web","input":"hi","tools":[` + fn + `,{"type":"web_search"}],"tool_choice":{"type":"allowed_tools","mode":"required","tools":[{"type":"web_search"}]}}`,
		"required, only built-in tools":    `{"model":"gpt-6-web","input":"hi","tools":[{"type":"web_search"}],"tool_choice":"required"}`,
		"specific built-in tool forced":    `{"model":"gpt-6-web","input":"hi","tools":[` + fn + `,{"type":"web_search"}],"tool_choice":{"type":"web_search"}}`,
	}
	for name, body := range cases {
		_, err := h.execute(t, sdktranslatorFormatResponses, body)
		if code, status := gwCode(t, err); code != CodeInvalidToolChoice || status != 400 {
			t.Fatalf("%s non-stream: %s/%d", name, code, status)
		}
		_, err, _ = h.stream(t, sdktranslatorFormatResponses, body)
		if code, status := gwCode(t, err); code != CodeInvalidToolChoice || status != 400 {
			t.Fatalf("%s stream: %s/%d", name, code, status)
		}
	}
	if h.web.calls() != 0 {
		t.Fatalf("upstream calls = %d", h.web.calls())
	}
	// auto with an empty allowed set keeps the plain text behaviour.
	auto := `{"model":"gpt-6-web","input":"hi","tools":[` + fn + `],"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[{"type":"function","name":"other"}]}}`
	resp, err := h.execute(t, sdktranslatorFormatResponses, auto)
	if err != nil {
		t.Fatal(err)
	}
	if got := gjson.GetBytes(resp.Payload, "output.0.content.0.text").String(); got != "Hello world" {
		t.Fatalf("auto text %q", got)
	}
}

// bufferedProcessorAlloc feeds total bytes of text as n deltas through a
// buffered Processor and returns the bytes allocated and the final text.
func bufferedProcessorAlloc(t *testing.T, n, total int) (uint64, string) {
	t.Helper()
	req := reqFor(t, `{"input":"hi"}`)
	p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, Buffered: true})
	frag := strings.Repeat("ab ", total/n/3)
	p.Handle(Event{Kind: EventNewAssistantMessage, MsgID: "m1"})
	var before, after runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	for i := 0; i < n; i++ {
		p.Handle(Event{Kind: EventTextDelta, MsgID: "m1", Text: frag})
	}
	p.Handle(Event{Kind: EventDone})
	ops, _, err := p.Finish(nil)
	runtime.ReadMemStats(&after)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	for _, op := range ops {
		b.WriteString(op.Text)
	}
	if b.String() != strings.Repeat(frag, n) {
		t.Fatalf("text mismatch: %d bytes", b.Len())
	}
	return after.TotalAlloc - before.TotalAlloc, b.String()
}

func TestBufferedProcessorTextAllocationsLinear(t *testing.T) {
	const total = 1 << 20
	allocated, _ := bufferedProcessorAlloc(t, 8192, total)
	// Copying the accumulated text on each delta costs ~total*n/2 bytes
	// (about 4 GiB here); linear accumulation stays within a small multiple.
	if allocated > 64*total {
		t.Fatalf("allocated %d bytes for %d bytes of text in 8192 deltas", allocated, total)
	}
}

// runBuffered runs lines through a Processor, streaming or buffered.
func runBuffered(req *Request, buffered bool, lines ...string) runResult {
	p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529, CandidateModel: "cand", NewCallID: callIDs(), Buffered: buffered})
	d := NewDecoder()
	res := runResult{committedAfter: -1}
	for _, line := range lines {
		stop := false
		for _, ev := range d.FeedLine(line) {
			ops, done := p.Handle(ev)
			res.ops = append(res.ops, ops...)
			if done {
				stop = true
				break
			}
		}
		if stop {
			break
		}
	}
	ops, outcome, err := p.Finish(nil)
	res.ops = append(res.ops, ops...)
	res.outcome, res.err = outcome, err
	return res
}

// chunkedLines renders text as an assistant message cut at every offset in
// cuts (byte per chunk when cuts is nil), followed by [DONE].
func chunkedLines(text string, cuts []int) []string {
	if cuts == nil {
		for i := 1; i < len(text); i++ {
			cuts = append(cuts, i)
		}
	}
	lines := []string{assistantMsg("m1", "", "gpt-6")}
	prev := 0
	for _, c := range append(cuts, len(text)) {
		if prev == 0 {
			lines = append(lines, appendLine(text[prev:c]))
		} else {
			lines = append(lines, contLine(text[prev:c]))
		}
		prev = c
	}
	return append(lines, `data: [DONE]`)
}

func TestInvalidToolSegmentKeepsStopMatcher(t *testing.T) {
	req := chatReq(t, `"\n<tool_call>"`, `,"tools":[{"type":"function","name":"lookup","strict":false,"parameters":{"type":"object","properties":{}}}]`)
	text := "Hello\n<tool_call>{\"name\":\"undeclared\",\"arguments\":{}}</tool_call> more"
	nl := strings.IndexByte(text, '\n')
	splits := map[string][]int{
		"one chunk":      {},
		"byte per chunk": nil,
		"cut at newline": {nl},
		"cut after nl":   {nl + 1},
		"cut in tag":     {nl + 4},
	}
	for name, cuts := range splits {
		for _, buffered := range []bool{false, true} {
			res := runBuffered(req, buffered, chunkedLines(text, cuts)...)
			if res.err != nil || res.text() != "Hello" || len(res.calls()) != 0 || res.outcome.End != EndProxyStop {
				t.Errorf("%s buffered=%v: text=%q calls=%d outcome=%+v err=%v", name, buffered, res.text(), len(res.calls()), res.outcome, res.err)
			}
		}
	}
}

// itemStatuses returns the status of each output item in the
// response.output_item.done events and in the terminal snapshot, by item id.
func itemStatuses(lines [][]byte) (done, terminal map[string]string, order []string) {
	done, terminal = map[string]string{}, map[string]string{}
	for _, line := range lines {
		ev := eventData(line)
		switch ev.Get("type").String() {
		case "response.output_item.done":
			done[ev.Get("item.id").String()] = ev.Get("item.status").String()
		case "response.completed", "response.incomplete":
			for _, item := range ev.Get("response.output").Array() {
				terminal[item.Get("id").String()] = item.Get("status").String()
				order = append(order, item.Get("id").String())
			}
		}
	}
	return done, terminal, order
}

func TestBudgetTruncationItemStatusConsistent(t *testing.T) {
	ops := sampleOps(t)
	// A -> call -> B (truncated by the budget).
	ops = []Op{ops[0], ops[1], {Kind: OpText, Text: "B cut"}}
	b := NewResponseBuilder("alias", 1)
	lines := b.Start()
	lines = append(lines, b.Apply(ops)...)
	lines = append(lines, b.Finish(true)...)
	done, terminal, order := itemStatuses(lines)
	want := []string{"completed", "completed", "incomplete"}
	if len(order) != 3 {
		t.Fatalf("items %v", order)
	}
	for i, id := range order {
		if done[id] != want[i] || terminal[id] != want[i] {
			t.Errorf("item %d (%s): output_item.done %q, terminal %q, want %q", i, id, done[id], terminal[id], want[i])
		}
	}
}

func TestBudgetTruncationItemStatusConsistentThroughExecutor(t *testing.T) {
	h := newHarness(t, webTextConfig(defaultCandidate()))
	answer := "Alpha <tool_call>{\"name\":\"get\",\"arguments\":{}}</tool_call>one two three four five six seven eight nine ten"
	h.web.reply = func(int, string) fakeReply {
		return fakeReply{body: sseBody(assistantMsg("m1", answer, "gpt-6-t-mini"))}
	}
	req := `{"model":"gpt-6-web","input":"go","max_output_tokens":5,"tools":[{"type":"function","name":"get","parameters":{"type":"object","properties":{}}}]}`
	text, err, _ := h.stream(t, sdktranslatorFormatResponses, req)
	if err != nil {
		t.Fatal(err)
	}
	var lines [][]byte
	for _, l := range strings.Split(text, "\n") {
		if strings.HasPrefix(l, "data: {") {
			lines = append(lines, []byte(l))
		}
	}
	done, terminal, order := itemStatuses(lines)
	want := []string{"completed", "completed", "incomplete"}
	if len(order) != 3 {
		t.Fatalf("items %v:\n%s", order, text)
	}
	for i, id := range order {
		if done[id] != want[i] || terminal[id] != want[i] {
			t.Errorf("item %d: output_item.done %q, terminal %q, want %q", i, done[id], terminal[id], want[i])
		}
	}
	resp, err := h.execute(t, sdktranslatorFormatResponses, req)
	if err != nil {
		t.Fatal(err)
	}
	out := gjson.GetBytes(resp.Payload, "output").Array()
	if len(out) != 3 {
		t.Fatalf("non-stream output: %s", resp.Payload)
	}
	for i, item := range out {
		if item.Get("status").String() != want[i] {
			t.Errorf("non-stream item %d status %q, want %q", i, item.Get("status").String(), want[i])
		}
	}
}

func TestLateSlugOnSameMessageRecoversProbe(t *testing.T) {
	for _, stream := range []bool{false, true} {
		h := newHarness(t, webTextConfig(config.WebTextCandidate{Model: "model-a"}, config.WebTextCandidate{Model: "model-b"}))
		disableCandidate(t, h)
		h.web.reply = func(_ int, model string) fakeReply {
			// The first snapshot has no slug; a later full snapshot of the same
			// message carries it.
			return fakeReply{body: sseBody(assistantMsg("m1", "", ""), appendLine("answer"), assistantMsg("m1", "answer", model))}
		}
		var err error
		if stream {
			_, err, _ = h.stream(t, sdktranslatorFormatResponses, responsesHello)
		} else {
			_, err = h.execute(t, sdktranslatorFormatResponses, responsesHello)
		}
		if err != nil {
			t.Fatal(err)
		}
		if got := h.web.models(); got[len(got)-1] != "model-a" {
			t.Fatalf("stream=%v: probe not sent to A: %v", stream, got)
		}
		if cand := Snapshot().Aliases[0].Candidates[0]; !cand.Available || cand.ConsecutiveFailures != 0 {
			t.Fatalf("stream=%v: late slug did not restore the candidate: %+v", stream, cand)
		}
	}
}

func TestLateSlugUpdatesOutcome(t *testing.T) {
	req := reqFor(t, toolsAuto)
	// Text message: slug only in the second snapshot.
	res := run(req, nil, assistantMsg("m1", "", ""), appendLine("hi"), assistantMsg("m1", "hi", "gpt-late"), `data: [DONE]`)
	if res.err != nil || res.outcome.ModelSlug != "gpt-late" {
		t.Fatalf("text: outcome=%+v err=%v", res.outcome, res.err)
	}
	// Call-only message: slug only in the second snapshot.
	call := `<tool_call>{"name":"get","arguments":{"k":"a"}}</tool_call>`
	res = run(req, nil, assistantMsg("m1", "", ""), appendLine(call), assistantMsg("m1", call, "gpt-late"), `data: [DONE]`)
	if res.err != nil || len(res.calls()) != 1 || res.outcome.ModelSlug != "gpt-late" {
		t.Fatalf("call: outcome=%+v err=%v", res.outcome, res.err)
	}
	// A slug update of an earlier message does not change the slug of a later one.
	res = run(req, nil, assistantMsg("m1", "a", "s1"), assistantMsg("m2", "b", "s2"), `data: [DONE]`)
	if res.err != nil || res.outcome.ModelSlug != "s2" {
		t.Fatalf("two messages: outcome=%+v err=%v", res.outcome, res.err)
	}
}

func TestPayloadDefaultDoesNotOverrideClientMaxTokens(t *testing.T) {
	long := "one two three four five six seven eight nine ten"
	rule := func(kind string, value any) config.PayloadConfig {
		r := []config.PayloadRule{{Models: []config.PayloadModelRule{{Name: testAlias, Protocol: "codex"}}, Params: map[string]any{"max_output_tokens": value}}}
		switch kind {
		case "default":
			return config.PayloadConfig{Default: r}
		case "default-raw":
			return config.PayloadConfig{DefaultRaw: r}
		default:
			return config.PayloadConfig{Override: r}
		}
	}
	chat := func(extra string) string {
		return `{"model":"gpt-6-web"` + extra + `,"messages":[{"role":"user","content":"count"}]}`
	}
	responses := func(extra string) string { return `{"model":"gpt-6-web"` + extra + `,"input":"count"}` }
	cases := []struct {
		name      string
		responses bool
		body      string
		rules     config.PayloadConfig
		truncated bool
	}{
		{"chat client 2 vs default 4096", false, chat(`,"max_tokens":2`), rule("default", 4096), true},
		{"chat client 2 vs default-raw 4096", false, chat(`,"max_completion_tokens":2`), rule("default-raw", "4096"), true},
		{"chat omitted, default 2", false, chat(``), rule("default", 2), true},
		{"chat client 4096 vs override 2", false, chat(`,"max_tokens":4096`), rule("override", 2), true},
		{"chat client 4096 vs default 2", false, chat(`,"max_tokens":4096`), rule("default", 2), false},
		{"responses client 2 vs default 4096", true, responses(`,"max_output_tokens":2`), rule("default", 4096), true},
		{"responses client 2 vs default-raw 4096", true, responses(`,"max_output_tokens":2`), rule("default-raw", "4096"), true},
		{"responses omitted, default 2", true, responses(``), rule("default", 2), true},
		{"responses client 4096 vs override 2", true, responses(`,"max_output_tokens":4096`), rule("override", 2), true},
	}
	for _, tc := range cases {
		h := newHarness(t, webTextConfig(defaultCandidate()))
		h.cfg.Payload = tc.rules
		h.web.reply = func(int, string) fakeReply {
			return fakeReply{body: sseBody(assistantMsg("m1", long, "gpt-6-t-mini"))}
		}
		format := sdktranslator.FormatOpenAI
		if tc.responses {
			format = sdktranslatorFormatResponses
		}
		resp, err := h.execute(t, format, tc.body)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var got bool
		if tc.responses {
			got = gjson.GetBytes(resp.Payload, "status").String() == "incomplete"
		} else {
			got = gjson.GetBytes(resp.Payload, "choices.0.finish_reason").String() == "length"
		}
		if got != tc.truncated {
			t.Errorf("%s non-stream: truncated=%v: %s", tc.name, got, resp.Payload)
		}
		text, err, _ := h.stream(t, format, tc.body)
		if err != nil {
			t.Fatalf("%s stream: %v", tc.name, err)
		}
		if tc.responses {
			got = strings.Contains(text, `"type":"response.incomplete"`)
		} else {
			got = strings.Contains(text, `"finish_reason":"length"`)
		}
		if got != tc.truncated {
			t.Errorf("%s stream: truncated=%v:\n%s", tc.name, got, text)
		}
	}
}

// budgetTexts are texts with varied o200k piece boundaries.
var budgetTexts = []string{
	strings.Repeat("Hello world, it's a test. They'll go  home\tnow!\n/path/to/x and more's words ", 40),
	strings.Repeat("中文测试，这是一个句子。没有空格的长段落继续写下去！English mixed中文\n", 40),
	strings.Repeat("func main() { x := a.b(c, d) // comment\n\tif x != nil { return }\n}\n", 40),
	// Runs longer than one encoder segment (forced segment cuts).
	strings.Repeat(strings.Repeat("中", 400)+"，"+strings.Repeat("7", 700)+" "+strings.Repeat("x", 900)+" end\n", 3),
	strings.Repeat("emoji 🚀🚀 done 123456789 12 x y　z  \n\n  indented ''s 'S CAPS WORDLower\r\n", 40),
}

// runBudget feeds text in chunks of size n through a Processor with a budget.
func runBudget(t *testing.T, text string, limit, n int) runResult {
	t.Helper()
	req := reqFor(t, fmt.Sprintf(`{"input":"x","max_output_tokens":%d}`, limit))
	lines := []string{assistantMsg("m1", "", "gpt-6")}
	runes := []rune(text)
	for i := 0; i < len(runes); i += n {
		end := i + n
		if end > len(runes) {
			end = len(runes)
		}
		if i == 0 {
			lines = append(lines, appendLine(string(runes[i:end])))
		} else {
			lines = append(lines, contLine(string(runes[i:end])))
		}
	}
	return run(req, nil, append(lines, `data: [DONE]`)...)
}

func TestBudgetTruncationMatchesFullEncoding(t *testing.T) {
	for ti, text := range budgetTexts {
		total, err := CountTokens(text)
		if err != nil {
			t.Fatal(err)
		}
		for _, limit := range []int{1, 2, 7, 50, total / 3, total - 1, total, total + 5} {
			want := text
			if total > limit {
				if want, err = truncateToTokens(text, limit); err != nil {
					t.Fatal(err)
				}
			}
			for _, n := range []int{1, 2, 3, 7, 64} {
				res := runBudget(t, text, limit, n)
				if res.err != nil {
					t.Fatalf("text %d limit %d chunk %d: %v", ti, limit, n, res.err)
				}
				if res.text() != want || (res.outcome.End == EndProxyBudget) != (total > limit) {
					t.Fatalf("text %d limit %d chunk %d: got %d bytes (end %v), want %d bytes", ti, limit, n, len(res.text()), res.outcome.End, len(want))
				}
			}
		}
	}
}

func TestBudgetTokenizerWorkLinear(t *testing.T) {
	counted := 0
	prev := budgetCount
	budgetCount = func(s string) (int, error) {
		counted += len(s)
		return CountTokens(s)
	}
	t.Cleanup(func() { budgetCount = prev })
	for ti, text := range budgetTexts {
		total, _ := CountTokens(text)
		counted = 0
		runBudget(t, text, total-1, 2)
		// Re-counting the whole prefix on each chunk costs ~len^2/4 bytes.
		if counted > 16*len(text) {
			t.Errorf("text %d: tokenized %d bytes for %d bytes of text", ti, counted, len(text))
		}
	}
}

func BenchmarkBudgetFineChunks(b *testing.B) {
	text := strings.Repeat(budgetTexts[0], 4)
	total, _ := CountTokens(text)
	req, err := Build(BuildOptions{SourceFormat: formatResponses, Original: []byte(`{"input":"x"}`), Body: []byte(fmt.Sprintf(`{"input":"x","max_output_tokens":%d}`, total-1)), GatewayStatus: 529})
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		p := NewProcessor(ProcessorOptions{Request: req, GatewayStatus: 529})
		p.Handle(Event{Kind: EventNewAssistantMessage, MsgID: "m1"})
		for j := 0; j < len(text); j += 4 {
			p.Handle(Event{Kind: EventTextDelta, MsgID: "m1", Text: text[j:min(j+4, len(text))]})
		}
		p.Handle(Event{Kind: EventDone})
		_, _, _ = p.Finish(nil)
	}
}

// randomBudgetText builds text from runes that exercise o200k piece rules.
func randomBudgetText(rng *rand.Rand, n int) string {
	alphabet := []string{"a", "b", "Z", "Q", "é", "中", "文", "，", "。", "1", "2", "'", "'s", "'LL", " ", " ", "  ", "\t", "\n", "\r\n", "/", ".", ",", "!", "(", "\u00a0", "\u3000", "\u0301", "🚀", "-", "_", "\"", "<", "x"}
	var b strings.Builder
	for i := 0; i < n; i++ {
		b.WriteString(alphabet[rng.Intn(len(alphabet))])
	}
	return b.String()
}

func TestStableBoundarySplitsEncoding(t *testing.T) {
	enc, err := o200k()
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewSource(1))
	checked := 0
	for iter := 0; iter < 400; iter++ {
		s := randomBudgetText(rng, 40)
		full, _, _ := enc.Encode(s)
		for b := 1; b < len(s); b++ {
			if !utf8.RuneStart(s[b]) {
				continue
			}
			prev, _ := utf8.DecodeLastRuneInString(s[:b])
			next, _ := utf8.DecodeRuneInString(s[b:])
			if !stableBoundary(prev, next) {
				continue
			}
			checked++
			left, _, _ := enc.Encode(s[:b])
			right, _, _ := enc.Encode(s[b:])
			if fmt.Sprint(append(left, right...)) != fmt.Sprint(full) {
				t.Fatalf("boundary %d in %q (%q|%q) changes the encoding", b, s, s[:b], s[b:])
			}
		}
	}
	if checked < 1000 {
		t.Fatalf("only %d boundaries checked", checked)
	}
}

func TestBudgetRandomTextMatchesFullEncoding(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	for iter := 0; iter < 60; iter++ {
		text := strings.TrimLeft(randomBudgetText(rng, 200), " \t\r\n\u00a0\u3000")
		text = strings.ReplaceAll(text, "<", "")
		if text == "" {
			continue
		}
		total, _ := CountTokens(text)
		limit := 1 + rng.Intn(total+3)
		want := text
		if total > limit {
			want, _ = truncateToTokens(text, limit)
		}
		chunk := 1 + rng.Intn(5)
		res := runBudget(t, text, limit, chunk)
		if res.err != nil && strings.TrimSpace(want) != "" {
			t.Fatalf("iter %d: %v", iter, res.err)
		}
		if res.err == nil && res.text() != want {
			t.Fatalf("iter %d limit %d chunk %d:\n got %q\nwant %q", iter, limit, chunk, res.text(), want)
		}
	}
}
