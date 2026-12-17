package webtext

import (
	"bytes"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Usage is the o200k usage estimate reported in the terminal event.
type Usage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
	// CachedTokens and ReasoningTokens are only set with codex-shape.
	CachedTokens    int
	ReasoningTokens int
}

type outputItem struct {
	index int
	id    string
	typ   string // message | function_call | custom_tool_call | reasoning
	text  strings.Builder
	call  *ToolCall
	done  bool
	// status is the final status stored when the item is closed; the
	// output_item.done event and the terminal snapshot both use it.
	status string
	// phase is the Codex phase of a message item.
	phase string
	// summaries are the summary texts of a reasoning item.
	summaries []string
}

// ResponseOptions configure a ResponseBuilder.
type ResponseOptions struct {
	// Model is the client alias; InputTokens the public input estimate.
	Model       string
	InputTokens int
	// Summaries emits reasoning summary parts (the client asked for
	// reasoning summaries, R3-6).
	Summaries bool
	// MergeSummaries keeps one summary part per reasoning item (non-stream
	// builds for targets other than OpenAI Responses, R2-1).
	MergeSummaries bool
	// Chunk splits streamed text deltas into o200k token pieces (A4).
	Chunk bool
	// Echo holds the request fields the response object echoes (nil uses
	// the values of a request without them).
	Echo *ResponseEcho
	// Shape is the codex-shape block of the alias (nil = off). With it the
	// response reports CachedTokens, estimated reasoning tokens and the
	// output overhead, access_programs from the block, parallel_tool_calls
	// false and SafetyID as safety_identifier.
	Shape *config.WebTextCodexShape
	// KeepParallel keeps the echoed parallel_tool_calls under Shape (alias
	// parallel-tool-calls).
	KeepParallel bool
	CachedTokens int
	SafetyID     string
}

// ResponseBuilder renders codex Responses SSE events (one "data: {json}" line
// per event) from processor operations. Streaming and non-streaming use the
// same item sequence. Events, response objects and items keep the field order
// of the Codex samples (testdata/codex_shape).
type ResponseBuilder struct {
	opts      ResponseOptions
	echo      ResponseEcho
	cacheKey  string
	idPrefix  string
	id        string
	createdAt int64
	seq       int
	items     []*outputItem
	open      *outputItem
	rs        *outputItem
	pendingWS string
	terminal  []byte
	usage     Usage
	// thoughts and thinking are the reasoning seen by a codex-shape
	// response: the text of the reasoning entries and the counted recap time.
	thoughts int
	thinking float64
	reasoned bool
}

// NewResponseBuilder creates a builder. model is the client alias; inputTokens
// is the public input estimate.
func NewResponseBuilder(model string, inputTokens int) *ResponseBuilder {
	return NewResponseBuilderWith(ResponseOptions{Model: model, InputTokens: inputTokens})
}

// NewResponseBuilderWith creates a builder from options.
func NewResponseBuilderWith(opts ResponseOptions) *ResponseBuilder {
	b := &ResponseBuilder{opts: opts, idPrefix: randomHex(8), createdAt: time.Now().Unix()}
	if opts.Echo != nil {
		b.echo = *opts.Echo
	} else {
		b.echo = defaultEcho()
	}
	b.cacheKey = promptCacheKeyFor(b.echo)
	b.id = b.newID("resp_")
	return b
}

// newID returns a Codex-like id: the per-response 16-hex prefix, "01", the
// creation time as 8 hex digits and 24 random hex digits (A3).
func (b *ResponseBuilder) newID(kind string) string {
	return kind + b.idPrefix + "01" + fmt.Sprintf("%08x", uint32(time.Now().Unix())) + randomHex(12)
}

// ID returns the response id.
func (b *ResponseBuilder) ID() string { return b.id }

// line renders one event: type, sequence_number, then the event fields.
func (b *ResponseBuilder) line(typ string, fields ...kv) []byte {
	event := make(orderedObject, 0, len(fields)+2)
	event = append(event, kv{"type", typ}, kv{"sequence_number", b.seq})
	event = append(event, fields...)
	b.seq++
	data, errMarshal := marshalNoEscape(event)
	if errMarshal != nil {
		return nil
	}
	return append([]byte("data: "), data...)
}

// toolUsage is the neutral tool usage of a response without built-in tools.
var toolUsage = rawJSON(`{"image_gen":{"input_tokens":0,"output_tokens":0,"total_tokens":0,"input_tokens_details":{"text_tokens":0,"image_tokens":0},"output_tokens_details":{"image_tokens":0,"text_tokens":0}},"web_search":{"num_requests":0}}`)

// responseObject renders the full response object in the Codex key order.
// The value of every key follows testdata/codex_shape/rules.json; the only
// keys left out are listed there as excluded (safety_identifier, which needs
// the upstream account identity).
func (b *ResponseBuilder) responseObject(status string, terminal bool, incomplete bool, usage any) orderedObject {
	output := make([]any, 0, len(b.items))
	for _, item := range b.items {
		output = append(output, b.itemObject(item, itemStatus(item)))
	}
	var completedAt any
	if terminal && status == "completed" {
		completedAt = time.Now().Unix()
	}
	var incompleteDetails any
	if incomplete {
		incompleteDetails = orderedObject{{"reason", "max_output_tokens"}}
	}
	tier := "auto"
	if terminal {
		tier = "default"
	}
	var accessPrograms any
	parallel := b.echo.ParallelToolCalls
	if shape := b.opts.Shape; shape != nil {
		if programs := shape.AccessProgramsJSON(); programs != nil {
			accessPrograms = programs
		}
		if !b.opts.KeepParallel {
			parallel = rawJSON("false")
		}
	}
	object := orderedObject{
		{"input_transformations", emptyList},
		{"id", b.id},
		{"object", "response"},
		{"created_at", b.createdAt},
		{"completed_at", completedAt},
		{"status", status},
		{"background", false},
		{"frequency_penalty", pyFloat(0)},
		{"presence_penalty", pyFloat(0)},
		{"moderation", nil},
		{"model", b.opts.Model},
		{"access_programs", accessPrograms},
		{"previous_response_id", nil},
		{"instructions", b.echo.Instructions},
		{"output", output},
		{"error", nil},
		{"incomplete_details", incompleteDetails},
		{"tools", b.echo.Tools},
		{"tool_choice", b.echo.ToolChoice},
		{"parallel_tool_calls", parallel},
		{"prompt_cache_key", b.cacheKey},
		{"prompt_cache_retention", "24h"},
		{"text", b.echo.Text},
		{"top_p", b.echo.TopP},
		{"top_logprobs", 0},
		{"temperature", b.echo.Temperature},
		{"reasoning", b.echo.Reasoning},
		{"user", nil},
		{"usage", usage},
		{"tool_usage", toolUsage},
		{"store", false},
		{"metadata", emptyObject},
		{"max_output_tokens", b.echo.MaxOutputTokens},
		{"max_tool_calls", nil},
		{"service_tier", tier},
		{"truncation", "disabled"},
		{"image", orderedObject{{"context_compression", "disabled"}}},
	}
	if b.opts.Shape == nil || b.opts.SafetyID == "" {
		return object
	}
	// safety_identifier follows tool_usage in the Codex key order.
	shaped := make(orderedObject, 0, len(object)+1)
	for _, field := range object {
		shaped = append(shaped, field)
		if field.k == "tool_usage" {
			shaped = append(shaped, kv{"safety_identifier", b.opts.SafetyID})
		}
	}
	return shaped
}

func itemStatus(item *outputItem) string {
	if !item.done {
		return "in_progress"
	}
	return item.status
}

// textPart renders an output_text content part.
func textPart(text string) orderedObject {
	return orderedObject{{"type", "output_text"}, {"text", text}, {"annotations", emptyList}, {"logprobs", emptyList}}
}

// summaryPart renders a reasoning summary part.
func summaryPart(text string) orderedObject {
	return orderedObject{{"type", "summary_text"}, {"text", text}}
}

func (b *ResponseBuilder) itemObject(item *outputItem, status string) orderedObject {
	switch item.typ {
	case "message":
		content := []any{}
		if item.done || item.text.Len() > 0 {
			content = append(content, textPart(item.text.String()))
		}
		phase := item.phase
		if phase == "" {
			phase = "final_answer"
		}
		return orderedObject{{"type", "message"}, {"id", item.id}, {"role", "assistant"}, {"status", status}, {"content", content}, {"phase", phase}}
	case "reasoning":
		summary := make([]any, 0, len(item.summaries))
		for _, s := range item.summaries {
			summary = append(summary, summaryPart(s))
		}
		return orderedObject{{"type", "reasoning"}, {"id", item.id}, {"summary", summary}, {"content", emptyList}}
	case "custom_tool_call":
		input := ""
		if item.done {
			input = item.call.Input
		}
		obj := orderedObject{{"type", "custom_tool_call"}, {"id", item.id}, {"call_id", item.call.CallID}, {"name", item.call.Decl.Name}}
		if item.call.Decl.Namespace != "" {
			obj = append(obj, kv{"namespace", item.call.Decl.Namespace})
		}
		return append(obj, kv{"input", input}, kv{"status", status})
	default:
		args := ""
		if item.done {
			args = item.call.Arguments
		}
		obj := orderedObject{{"type", "function_call"}, {"id", item.id}, {"call_id", item.call.CallID}, {"name", item.call.Decl.Name}}
		if item.call.Decl.Namespace != "" {
			obj = append(obj, kv{"namespace", item.call.Decl.Namespace})
		}
		return append(obj, kv{"arguments", args}, kv{"status", status})
	}
}

// Start returns response.created and response.in_progress.
func (b *ResponseBuilder) Start() [][]byte {
	return [][]byte{
		b.line("response.created", kv{"response", b.responseObject("in_progress", false, false, nil)}),
		b.line("response.in_progress", kv{"response", b.responseObject("in_progress", false, false, nil)}),
	}
}

// Apply renders the events for a batch of operations.
func (b *ResponseBuilder) Apply(ops []Op) [][]byte {
	var lines [][]byte
	for _, op := range ops {
		switch op.Kind {
		case OpText:
			lines = append(lines, b.text(op.Text, op.Phase)...)
		case OpCall:
			lines = append(lines, b.closeMessage("completed")...)
			lines = append(lines, b.closeReasoning()...)
			lines = append(lines, b.call(op.Call)...)
		case OpReasoning, OpReasoningSeen:
			lines = append(lines, b.reasoning(op)...)
		}
	}
	return lines
}

func (b *ResponseBuilder) text(s, phase string) [][]byte {
	if s == "" {
		return nil
	}
	var lines [][]byte
	if b.open == nil {
		if strings.TrimSpace(s) == "" {
			b.pendingWS += s
			return nil
		}
		s = b.pendingWS + s
		b.pendingWS = ""
		lines = append(lines, b.closeReasoning()...)
		item := &outputItem{index: len(b.items), id: b.newID("msg_"), typ: "message", phase: phase}
		b.items = append(b.items, item)
		b.open = item
		lines = append(lines,
			b.line("response.output_item.added", kv{"output_index", item.index}, kv{"item", b.itemObject(item, "in_progress")}),
			b.line("response.content_part.added", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"content_index", 0}, kv{"part", textPart("")}),
		)
	}
	b.open.text.WriteString(s)
	pieces := []string{s}
	if b.opts.Chunk {
		pieces = tokenPieces(s)
	}
	for _, piece := range pieces {
		lines = append(lines, b.line("response.output_text.delta", kv{"item_id", b.open.id}, kv{"output_index", b.open.index}, kv{"content_index", 0}, kv{"delta", piece}, kv{"logprobs", emptyList}))
	}
	return lines
}

// reasoning adds a reasoning op: it ends the open message item, opens a
// reasoning item when none is open (consecutive reasoning ops share one),
// and renders a summary part when the client asked for summaries and the
// entry has text. Reasoning items have no encrypted_content (D4).
func (b *ResponseBuilder) reasoning(op Op) [][]byte {
	lines := b.closeMessage("completed")
	if b.rs == nil {
		item := &outputItem{index: len(b.items), id: b.newID("rs_"), typ: "reasoning"}
		b.items = append(b.items, item)
		b.rs = item
		lines = append(lines, b.line("response.output_item.added", kv{"output_index", item.index}, kv{"item", b.itemObject(item, "")}))
	}
	if b.opts.Shape != nil {
		b.reasoned = true
		if op.Kind == OpReasoning {
			if n, errCount := CountTokens(op.Text); errCount == nil {
				b.thoughts += n
			}
		} else {
			b.thinking += op.Seconds
		}
	}
	if op.Kind != OpReasoning || !b.opts.Summaries || strings.TrimSpace(op.Text) == "" {
		return lines
	}
	text := op.Text
	if op.Title != "" {
		text = "**" + op.Title + "**\n\n" + op.Text
	}
	item := b.rs
	if b.opts.MergeSummaries && len(item.summaries) > 0 {
		item.summaries[0] += "\n\n" + text
		return lines
	}
	idx := len(item.summaries)
	item.summaries = append(item.summaries, text)
	return append(lines,
		b.line("response.reasoning_summary_part.added", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"summary_index", idx}, kv{"part", summaryPart("")}),
		b.line("response.reasoning_summary_text.delta", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"summary_index", idx}, kv{"delta", text}),
		b.line("response.reasoning_summary_text.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"summary_index", idx}, kv{"text", text}),
		b.line("response.reasoning_summary_part.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"summary_index", idx}, kv{"part", summaryPart(text)}),
	)
}

// closeReasoning closes the open reasoning item.
func (b *ResponseBuilder) closeReasoning() [][]byte {
	item := b.rs
	if item == nil {
		return nil
	}
	b.rs = nil
	item.done = true
	return [][]byte{b.line("response.output_item.done", kv{"output_index", item.index}, kv{"item", b.itemObject(item, "")})}
}

// closeMessage closes the open message item with its final status:
// "incomplete" only for the message interrupted by the output budget.
func (b *ResponseBuilder) closeMessage(status string) [][]byte {
	b.pendingWS = ""
	item := b.open
	if item == nil {
		return nil
	}
	b.open = nil
	item.done = true
	item.status = status
	full := item.text.String()
	return [][]byte{
		b.line("response.output_text.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"content_index", 0}, kv{"text", full}, kv{"logprobs", emptyList}),
		b.line("response.content_part.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"content_index", 0}, kv{"part", textPart(full)}),
		b.line("response.output_item.done", kv{"output_index", item.index}, kv{"item", b.itemObject(item, status)}),
	}
}

func (b *ResponseBuilder) call(call *ToolCall) [][]byte {
	if call == nil || call.Decl == nil {
		return nil
	}
	item := &outputItem{index: len(b.items), call: call}
	if call.Decl.Type == ToolTypeCustom {
		item.typ = "custom_tool_call"
		item.id = "ctc_" + randomHex(16)
	} else {
		item.typ = "function_call"
		item.id = b.newID("fc_")
	}
	b.items = append(b.items, item)
	lines := [][]byte{b.line("response.output_item.added", kv{"output_index", item.index}, kv{"item", b.itemObject(item, "in_progress")})}
	if item.typ == "custom_tool_call" {
		lines = append(lines,
			b.line("response.custom_tool_call_input.delta", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"delta", call.Input}),
			b.line("response.custom_tool_call_input.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"input", call.Input}),
		)
	} else {
		lines = append(lines,
			b.line("response.function_call_arguments.delta", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"delta", call.Arguments}),
			b.line("response.function_call_arguments.done", kv{"item_id", item.id}, kv{"output_index", item.index}, kv{"arguments", call.Arguments}),
		)
	}
	item.done = true
	item.status = "completed"
	lines = append(lines, b.line("response.output_item.done", kv{"output_index", item.index}, kv{"item", b.itemObject(item, item.status)}))
	return lines
}

// usageObject renders usage in the Codex order. The cache and reasoning
// details are zero unless codex-shape set them (no real counts exist for the
// web line).
func usageObject(u Usage) orderedObject {
	return orderedObject{
		{"input_tokens", u.InputTokens},
		{"input_tokens_details", orderedObject{
			{"cached_tokens", u.CachedTokens},
			{"cache_write_tokens", 0},
			{"cache_write_tokens_details", orderedObject{{"ttl_30m_tokens", 0}, {"ttl_12h_tokens", 0}}},
		}},
		{"output_tokens", u.OutputTokens},
		{"output_tokens_details", orderedObject{{"reasoning_tokens", u.ReasoningTokens}}},
		{"total_tokens", u.TotalTokens},
	}
}

// Finish closes the open item and renders the terminal event:
// response.completed, or response.incomplete with reason max_output_tokens
// when incomplete is true.
func (b *ResponseBuilder) Finish(incomplete bool) [][]byte {
	status, typ := "completed", "response.completed"
	if incomplete {
		status, typ = "incomplete", "response.incomplete"
	}
	lines := b.closeReasoning()
	lines = append(lines, b.closeMessage(status)...)
	b.usage = b.computeUsage()
	resp := b.responseObject(status, true, incomplete, usageObject(b.usage))
	terminal := b.line(typ, kv{"response", resp})
	b.terminal = bytes.TrimPrefix(terminal, []byte("data: "))
	return append(lines, terminal)
}

// TerminalEvent returns the JSON of the terminal event (after Finish), the
// payload expected by sdktranslator.TranslateNonStream.
func (b *ResponseBuilder) TerminalEvent() []byte { return b.terminal }

// Usage returns the usage estimate (after Finish).
func (b *ResponseBuilder) Usage() Usage { return b.usage }

// computeUsage counts the visible output: message text and call names and
// arguments. Reasoning items count 0 tokens (no real counts exist).
func (b *ResponseBuilder) computeUsage() Usage {
	var out strings.Builder
	for _, item := range b.items {
		switch item.typ {
		case "message":
			out.WriteString(item.text.String())
		case "reasoning":
		case "custom_tool_call":
			if item.call != nil && item.call.Decl != nil {
				out.WriteString(item.call.Decl.Name)
				out.WriteString(item.call.Input)
			}
		default:
			if item.call != nil && item.call.Decl != nil {
				out.WriteString(item.call.Decl.Name)
				out.WriteString(item.call.Arguments)
			}
		}
	}
	n, errCount := CountTokens(out.String())
	if errCount != nil {
		n = 0
	}
	shape := b.opts.Shape
	if shape == nil {
		return Usage{InputTokens: b.opts.InputTokens, OutputTokens: n, TotalTokens: b.opts.InputTokens + n}
	}
	reasoning := b.reasoningTokens(shape)
	output := clampTokens(int64(n) + int64(reasoning) + int64(shape.EffectiveOutputOverheadTokens()))
	cached := min(max(b.opts.CachedTokens, 0), b.opts.InputTokens)
	return Usage{
		InputTokens:     b.opts.InputTokens,
		OutputTokens:    output,
		TotalTokens:     clampTokens(int64(b.opts.InputTokens) + int64(output)),
		CachedTokens:    cached,
		ReasoningTokens: reasoning,
	}
}

// reasoningTokens estimates the reasoning tokens of a codex-shape response:
// the counted thinking time at the configured rate, at least the tokens of
// the reasoning text and at least 1. It is 0 when the response has no
// reasoning item.
func (b *ResponseBuilder) reasoningTokens(shape *config.WebTextCodexShape) int {
	rate := shape.EffectiveReasoningTokensPerSecond()
	timed := int64(math.Round(b.thinking * float64(rate)))
	tokens := max(int64(b.thoughts), timed)
	if tokens == 0 && b.reasoned && rate > 0 {
		// A response with a reasoning item does not report 0 (unless the
		// rate is configured as 0).
		tokens = 1
	}
	return clampTokens(tokens)
}

// clampTokens bounds a token count to the int32 range.
func clampTokens(n int64) int {
	if n < 0 {
		return 0
	}
	if n > math.MaxInt32 {
		return math.MaxInt32
	}
	return int(n)
}

// BuildNonStream renders the terminal event JSON for a non-streaming request
// from all operations of the stream.
func BuildNonStream(model string, inputTokens int, ops []Op, incomplete bool) ([]byte, Usage) {
	return BuildNonStreamWith(ResponseOptions{Model: model, InputTokens: inputTokens}, ops, incomplete)
}

// BuildNonStreamWith renders the non-streaming terminal event from options
// (text deltas are never split).
func BuildNonStreamWith(opts ResponseOptions, ops []Op, incomplete bool) ([]byte, Usage) {
	opts.Chunk = false
	b := NewResponseBuilderWith(opts)
	b.Start()
	b.Apply(ops)
	b.Finish(incomplete)
	return b.TerminalEvent(), b.Usage()
}

// RewriteChatFinishReason rewrites finish_reason "tool_calls" to "stop" in a
// translated Chat Completions chunk or response (with or without a "data: "
// prefix). It is used when the proxy ended the stream on a stop sequence.
func RewriteChatFinishReason(chunk []byte) []byte {
	prefix := []byte(nil)
	body := chunk
	trimmed := bytes.TrimSpace(chunk)
	if bytes.HasPrefix(trimmed, []byte("data:")) {
		idx := bytes.Index(chunk, []byte("data:"))
		rest := chunk[idx+len("data:"):]
		lead := len(rest) - len(bytes.TrimLeft(rest, " "))
		prefix = chunk[:idx+len("data:")+lead]
		body = rest[lead:]
	}
	if !gjson.ValidBytes(bytes.TrimSpace(body)) {
		return chunk
	}
	choices := gjson.GetBytes(body, "choices")
	if !choices.IsArray() {
		return chunk
	}
	changed := false
	for i, choice := range choices.Array() {
		if choice.Get("finish_reason").String() == "tool_calls" {
			updated, errSet := sjson.SetBytes(body, "choices."+strconv.Itoa(i)+".finish_reason", "stop")
			if errSet == nil {
				body = updated
				changed = true
			}
		}
	}
	if !changed {
		return chunk
	}
	if prefix == nil {
		return body
	}
	out := append([]byte{}, prefix...)
	return append(out, body...)
}
