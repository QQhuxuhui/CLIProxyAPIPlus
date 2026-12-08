package webtext

import (
	"bytes"
	"strconv"
	"strings"
	"time"

	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// Usage is the o200k usage estimate reported in the terminal event.
type Usage struct {
	InputTokens  int
	OutputTokens int
	TotalTokens  int
}

type outputItem struct {
	index int
	id    string
	typ   string // message | function_call | custom_tool_call
	text  strings.Builder
	call  *ToolCall
	done  bool
	// status is the final status stored when the item is closed; the
	// output_item.done event and the terminal snapshot both use it.
	status string
}

// ResponseBuilder renders codex Responses SSE events (one "data: {json}" line
// per event) from processor operations. Streaming and non-streaming use the
// same item sequence.
type ResponseBuilder struct {
	id          string
	model       string
	createdAt   int64
	seq         int
	inputTokens int
	items       []*outputItem
	open        *outputItem
	pendingWS   string
	terminal    []byte
	usage       Usage
}

// NewResponseBuilder creates a builder. model is the client alias; inputTokens
// is the estimate computed by CheckLimits.
func NewResponseBuilder(model string, inputTokens int) *ResponseBuilder {
	return &ResponseBuilder{
		id:          "resp_" + randomHex(16),
		model:       model,
		createdAt:   time.Now().Unix(),
		inputTokens: inputTokens,
	}
}

// ID returns the response id.
func (b *ResponseBuilder) ID() string { return b.id }

func (b *ResponseBuilder) line(event map[string]any) []byte {
	event["sequence_number"] = b.seq
	b.seq++
	data, errMarshal := marshalNoEscape(event)
	if errMarshal != nil {
		return nil
	}
	return append([]byte("data: "), data...)
}

func (b *ResponseBuilder) responseObject(status string) map[string]any {
	output := make([]any, 0, len(b.items))
	for _, item := range b.items {
		output = append(output, b.itemObject(item, itemStatus(item)))
	}
	return map[string]any{
		"id":         b.id,
		"object":     "response",
		"created_at": b.createdAt,
		"status":     status,
		"model":      b.model,
		"output":     output,
	}
}

func itemStatus(item *outputItem) string {
	if !item.done {
		return "in_progress"
	}
	return item.status
}

func (b *ResponseBuilder) itemObject(item *outputItem, status string) map[string]any {
	switch item.typ {
	case "message":
		content := []any{}
		if item.done || item.text.Len() > 0 {
			content = append(content, map[string]any{"type": "output_text", "text": item.text.String(), "annotations": []any{}})
		}
		return map[string]any{"id": item.id, "type": "message", "status": status, "role": "assistant", "content": content}
	case "custom_tool_call":
		obj := map[string]any{"id": item.id, "type": "custom_tool_call", "status": status, "call_id": item.call.CallID, "name": item.call.Decl.Name, "input": ""}
		if item.done {
			obj["input"] = item.call.Input
		}
		if item.call.Decl.Namespace != "" {
			obj["namespace"] = item.call.Decl.Namespace
		}
		return obj
	default:
		obj := map[string]any{"id": item.id, "type": "function_call", "status": status, "call_id": item.call.CallID, "name": item.call.Decl.Name, "arguments": ""}
		if item.done {
			obj["arguments"] = item.call.Arguments
		}
		if item.call.Decl.Namespace != "" {
			obj["namespace"] = item.call.Decl.Namespace
		}
		return obj
	}
}

// Start returns response.created and response.in_progress.
func (b *ResponseBuilder) Start() [][]byte {
	return [][]byte{
		b.line(map[string]any{"type": "response.created", "response": b.responseObject("in_progress")}),
		b.line(map[string]any{"type": "response.in_progress", "response": b.responseObject("in_progress")}),
	}
}

// Apply renders the events for a batch of operations.
func (b *ResponseBuilder) Apply(ops []Op) [][]byte {
	var lines [][]byte
	for _, op := range ops {
		switch op.Kind {
		case OpText:
			lines = append(lines, b.text(op.Text)...)
		case OpCall:
			lines = append(lines, b.closeMessage("completed")...)
			lines = append(lines, b.call(op.Call)...)
		}
	}
	return lines
}

func (b *ResponseBuilder) text(s string) [][]byte {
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
		item := &outputItem{index: len(b.items), id: "msg_" + randomHex(16), typ: "message"}
		b.items = append(b.items, item)
		b.open = item
		lines = append(lines,
			b.line(map[string]any{"type": "response.output_item.added", "output_index": item.index, "item": b.itemObject(item, "in_progress")}),
			b.line(map[string]any{"type": "response.content_part.added", "item_id": item.id, "output_index": item.index, "content_index": 0,
				"part": map[string]any{"type": "output_text", "text": "", "annotations": []any{}}}),
		)
	}
	b.open.text.WriteString(s)
	lines = append(lines, b.line(map[string]any{"type": "response.output_text.delta", "item_id": b.open.id, "output_index": b.open.index, "content_index": 0, "delta": s}))
	return lines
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
		b.line(map[string]any{"type": "response.output_text.done", "item_id": item.id, "output_index": item.index, "content_index": 0, "text": full}),
		b.line(map[string]any{"type": "response.content_part.done", "item_id": item.id, "output_index": item.index, "content_index": 0,
			"part": map[string]any{"type": "output_text", "text": full, "annotations": []any{}}}),
		b.line(map[string]any{"type": "response.output_item.done", "output_index": item.index, "item": b.itemObject(item, status)}),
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
		item.id = "fc_" + randomHex(16)
	}
	b.items = append(b.items, item)
	lines := [][]byte{b.line(map[string]any{"type": "response.output_item.added", "output_index": item.index, "item": b.itemObject(item, "in_progress")})}
	if item.typ == "custom_tool_call" {
		lines = append(lines,
			b.line(map[string]any{"type": "response.custom_tool_call_input.delta", "item_id": item.id, "output_index": item.index, "delta": call.Input}),
			b.line(map[string]any{"type": "response.custom_tool_call_input.done", "item_id": item.id, "output_index": item.index, "input": call.Input}),
		)
	} else {
		lines = append(lines,
			b.line(map[string]any{"type": "response.function_call_arguments.delta", "item_id": item.id, "output_index": item.index, "delta": call.Arguments}),
			b.line(map[string]any{"type": "response.function_call_arguments.done", "item_id": item.id, "output_index": item.index, "arguments": call.Arguments}),
		)
	}
	item.done = true
	item.status = "completed"
	lines = append(lines, b.line(map[string]any{"type": "response.output_item.done", "output_index": item.index, "item": b.itemObject(item, item.status)}))
	return lines
}

// Finish closes the open message item and renders the terminal event:
// response.completed, or response.incomplete with reason max_output_tokens
// when incomplete is true. Usage carries input/output/total tokens only.
func (b *ResponseBuilder) Finish(incomplete bool) [][]byte {
	status, typ := "completed", "response.completed"
	if incomplete {
		status, typ = "incomplete", "response.incomplete"
	}
	lines := b.closeMessage(status)
	b.usage = b.computeUsage()
	resp := b.responseObject(status)
	if incomplete {
		resp["incomplete_details"] = map[string]any{"reason": "max_output_tokens"}
	}
	resp["usage"] = map[string]any{
		"input_tokens":  b.usage.InputTokens,
		"output_tokens": b.usage.OutputTokens,
		"total_tokens":  b.usage.TotalTokens,
	}
	terminal := b.line(map[string]any{"type": typ, "response": resp})
	b.terminal = bytes.TrimPrefix(terminal, []byte("data: "))
	return append(lines, terminal)
}

// TerminalEvent returns the JSON of the terminal event (after Finish), the
// payload expected by sdktranslator.TranslateNonStream.
func (b *ResponseBuilder) TerminalEvent() []byte { return b.terminal }

// Usage returns the usage estimate (after Finish).
func (b *ResponseBuilder) Usage() Usage { return b.usage }

func (b *ResponseBuilder) computeUsage() Usage {
	var out strings.Builder
	for _, item := range b.items {
		switch item.typ {
		case "message":
			out.WriteString(item.text.String())
		case "custom_tool_call":
			out.WriteString(item.call.Decl.Name)
			out.WriteString(item.call.Input)
		default:
			out.WriteString(item.call.Decl.Name)
			out.WriteString(item.call.Arguments)
		}
	}
	n, errCount := CountTokens(out.String())
	if errCount != nil {
		n = 0
	}
	return Usage{InputTokens: b.inputTokens, OutputTokens: n, TotalTokens: b.inputTokens + n}
}

// BuildNonStream renders the terminal event JSON for a non-streaming request
// from all operations of the stream.
func BuildNonStream(model string, inputTokens int, ops []Op, incomplete bool) ([]byte, Usage) {
	b := NewResponseBuilder(model, inputTokens)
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
