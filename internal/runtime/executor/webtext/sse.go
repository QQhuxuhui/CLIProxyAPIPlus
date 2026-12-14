package webtext

import (
	"encoding/json"
	"fmt"
	"strings"
)

// EventKind is the type of a decoded web stream event.
type EventKind int

const (
	// EventNewAssistantMessage starts a visible assistant text message
	// (role assistant, recipient all, content_type text).
	EventNewAssistantMessage EventKind = iota + 1
	// EventTextDelta appends text to the current visible assistant message.
	EventTextDelta
	// EventBuiltinToolCall reports an assistant message addressed to a
	// built-in tool (recipient other than all).
	EventBuiltinToolCall
	// EventStreamError reports an in-stream error frame or a failed message.
	EventStreamError
	// EventStreamComplete reports a message_stream_complete event.
	EventStreamComplete
	// EventDone reports the [DONE] sentinel.
	EventDone
	// EventReplaceText reports that upstream replaced the full text of the
	// current visible assistant message with content that does not extend
	// the text seen so far. Text is the complete new content.
	EventReplaceText
	// EventMessageSlug reports a model slug carried by a later snapshot of
	// the current visible assistant message (Slug is the new value).
	EventMessageSlug
	// EventFinalText reports the complete final content of a visible
	// assistant message after upstream changed it in a way the text events
	// do not express (a removal, a content or parts replacement, a truncation
	// or an unknown operation), and after every later change of that message.
	// Text is the full content; Lost is set when the content is unknown. Only
	// the ACTION protocol uses it; streaming output ignores it.
	EventFinalText
	// EventReasoning reports one upstream reasoning entry with text (a
	// "thoughts" entry with content): Title is its summary line, Text its
	// content. It never contributes visible text.
	EventReasoning
	// EventReasoningSeen reports that upstream reasoned without giving text
	// (a status-only thoughts entry or a reasoning_recap message).
	EventReasoningSeen
	// EventSearchRefs reports search result references found in a message
	// (Refs, keyed like the citation markers: turn<turn><type><index>).
	EventSearchRefs
)

// Event is one decoded stream event.
type Event struct {
	Kind EventKind
	// MsgID is the upstream message id (new message and deltas).
	MsgID string
	// Slug is metadata.model_slug (or resolved_model_slug) of a new message,
	// or the updated slug for EventMessageSlug.
	Slug string
	// Text is the delta text, the full new text for EventReplaceText, or the
	// recipient for EventBuiltinToolCall.
	Text string
	// Error fields.
	Code           string
	Message        string
	ModelNotFound  bool
	LengthExceeded bool
	// UpstreamCode reports that upstream supplied an error code (Code is
	// otherwise the local default stream_error).
	UpstreamCode bool
	// UsageLimit marks the in-stream account usage limit ("你已达到限额"),
	// which is handled as the hourly cap of the sending account.
	UsageLimit bool
	// Lost marks an EventFinalText whose message content is unknown.
	Lost bool
	// Channel is the upstream channel of a new visible message
	// ("commentary", "final" or empty).
	Channel string
	// Title is the summary line of an EventReasoning entry.
	Title string
	// Recap marks an EventReasoningSeen from a reasoning_recap message;
	// RecapSeconds is its thinking time (0 when unknown) and RecapHidden
	// reports the recap type "hide_all".
	Recap        bool
	RecapSeconds float64
	RecapHidden  bool
	// Refs are the references of an EventSearchRefs event.
	Refs map[string]citeRef
}

// citeRef is one search result a citation marker can point to.
type citeRef struct {
	URL   string
	Title string
}

// ExecCommand is the command of one finished built-in container.exec call
// with the upstream message that carried it.
type ExecCommand struct {
	MessageID string
	Command   string
}

// LengthExceededCode is the upstream business code for oversized requests.
const LengthExceededCode = "message_length_exceeds_limit"

const visiblePartPath = "/message/content/parts/0"

type messageState struct {
	id          string
	role        string
	recipient   string
	contentType string
	status      string
	slug        string
	channel     string
	// text accumulates the visible text as reported by the text events;
	// appends grow it in place.
	text []byte
	// diverged is set once an operation changed the visible content in a way
	// the text events do not express; final is then the real content (and
	// finalLost marks it unknown), reported with EventFinalText.
	diverged  bool
	final     []byte
	finalLost bool
	failed    bool
	// fragment is true for a message with metadata.is_message_fragment: a
	// piece of the answer whose text is also streamed into the merged
	// answer message (metadata.is_merged_message), so it is not visible.
	fragment bool
	// execText accumulates the command of a built-in container.exec call.
	execText []byte
	// execLost is true when an operation left the command content unknown;
	// it is cleared by a full replacement.
	execLost bool
	// thoughts records, per entry index of a thoughts message, whether the
	// entry's content was reported, so a replacement of the whole array or a
	// repeated snapshot reports only entries not reported before.
	thoughts []bool
}

// containerExecRecipient is the recipient of the built-in shell tool.
const containerExecRecipient = "container.exec"

// isContainerExec reports whether m is an assistant call of container.exec.
func (m *messageState) isContainerExec() bool {
	return m != nil && m.role == RoleAssistant && m.recipient == containerExecRecipient
}

// codeTextPath is the content path of code messages (built-in tool calls).
const codeTextPath = "/message/content/text"

func (m *messageState) visible() bool {
	return m != nil && m.role == RoleAssistant && m.recipient == "all" && m.contentType == "text" && !m.fragment
}

// Decoder decodes the ChatGPT web v1 delta SSE stream.
//
// Every message added to the stream carries an index "c"; a later frame with
// "c" addresses the message with that index (and frames without "c" keep
// addressing it). When the model calls a built-in tool in the middle of an
// answer, upstream streams the answer as fragment messages plus a merged
// answer message and alternates frames between them, each text piece once
// per message.
type Decoder struct {
	cur      *messageState
	lastPath string
	byIndex  map[int64]*messageState
	// execs are the container.exec call messages by id, in creation order.
	execs     map[string]*messageState
	execOrder []string
}

// NewDecoder returns a decoder for one conversation stream.
func NewDecoder() *Decoder {
	return &Decoder{byIndex: map[int64]*messageState{}, execs: map[string]*messageState{}}
}

// ContainerExecCommands returns the commands of the built-in container.exec
// calls whose message finished successfully, in message order. A message
// that is still in progress (or failed) is not returned; replacements are
// applied, so each command is the final content of its message.
func (d *Decoder) ContainerExecCommands() []ExecCommand {
	var out []ExecCommand
	for _, id := range d.execOrder {
		m := d.execs[id]
		if m == nil || !strings.EqualFold(m.status, "finished_successfully") {
			continue
		}
		if m.execLost {
			// Keep the position so a later command is not taken first.
			out = append(out, ExecCommand{MessageID: m.id})
			continue
		}
		out = append(out, ExecCommand{MessageID: m.id, Command: string(m.execText)})
	}
	return out
}

// trackExec records a container.exec call message. A resend of the same id
// replaces the earlier state; an empty resend keeps the command seen so far.
func (d *Decoder) trackExec(m *messageState) {
	if !m.isContainerExec() {
		return
	}
	key := m.id
	if key == "" {
		key = fmt.Sprintf("#%d", len(d.execOrder))
	}
	prev, seen := d.execs[key]
	if !seen {
		d.execOrder = append(d.execOrder, key)
	} else if len(m.execText) == 0 && prev != nil {
		m.execText = append([]byte(nil), prev.execText...)
		m.execLost = prev.execLost
	}
	d.execs[key] = m
}

// frameIndex returns the message index "c" of a frame.
func frameIndex(obj map[string]any) (int64, bool) {
	c, ok := obj["c"].(float64)
	if !ok || c < 0 || c != float64(int64(c)) {
		return 0, false
	}
	return int64(c), true
}

// isAddFrame reports whether a frame adds a message.
func isAddFrame(obj map[string]any) bool {
	v, ok := obj["v"].(map[string]any)
	if !ok {
		return false
	}
	_, ok = v["message"].(map[string]any)
	return ok
}

// FeedLine decodes one SSE line. Lines other than "data:" are ignored.
func (d *Decoder) FeedLine(line string) []Event {
	line = strings.TrimRight(line, "\r")
	if !strings.HasPrefix(line, "data:") {
		return nil
	}
	return d.FeedData([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))))
}

// FeedData decodes the payload of one "data:" line.
func (d *Decoder) FeedData(data []byte) []Event {
	s := strings.TrimSpace(string(data))
	if s == "" {
		return nil
	}
	if s == "[DONE]" {
		return []Event{{Kind: EventDone}}
	}
	var v any
	if errUnmarshal := json.Unmarshal([]byte(s), &v); errUnmarshal != nil {
		return nil
	}
	obj, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	if ev, isErr := errorFrame(obj); isErr {
		return []Event{ev}
	}
	if typ, _ := obj["type"].(string); typ != "" {
		if typ == "message_stream_complete" {
			return []Event{{Kind: EventStreamComplete}}
		}
		if _, hasV := obj["v"]; !hasV {
			// Typed side-channel events (input_message echo, title, ads, metadata).
			return nil
		}
	}
	idx, hasIdx := frameIndex(obj)
	add := isAddFrame(obj)
	if hasIdx {
		// Address the message with this index; an unknown index keeps the
		// current message.
		if m := d.byIndex[idx]; m != nil {
			d.cur = m
		}
	}
	events := d.applyOp(obj, true)
	if hasIdx && add && d.cur != nil {
		d.byIndex[idx] = d.cur
	}
	return events
}

// errorFrame detects {"type":"error"} frames and non-empty top-level error/error_code.
func errorFrame(obj map[string]any) (Event, bool) {
	typ, _ := obj["type"].(string)
	errVal, hasErr := obj["error"]
	codeVal, _ := obj["error_code"].(string)
	nonEmptyErr := hasErr && errVal != nil && errVal != "" && errVal != false
	if typ != "error" && !nonEmptyErr && codeVal == "" {
		return Event{}, false
	}
	ev := Event{Kind: EventStreamError, Code: codeVal}
	switch e := errVal.(type) {
	case string:
		ev.Message = e
	case map[string]any:
		if c, _ := e["code"].(string); c != "" && ev.Code == "" {
			ev.Code = c
		}
		if m, _ := e["message"].(string); m != "" {
			ev.Message = m
		}
	}
	if ev.Code == "" {
		if c, _ := obj["code"].(string); c != "" {
			ev.Code = c
		}
	}
	if ev.Message == "" {
		if m, _ := obj["message"].(string); m != "" {
			ev.Message = m
		}
	}
	// The usage limit is classified before the default code is filled in:
	// only an upstream code usage_limit, or no upstream code at all with the
	// limit message, is the account limit; an explicit stream_error or any
	// other business code is not.
	ev.UpstreamCode = ev.Code != ""
	switch {
	case strings.EqualFold(strings.TrimSpace(ev.Code), UsageLimitCode):
		ev.UsageLimit = true
		ev.Code = UsageLimitCode
	case !ev.UpstreamCode && strings.Contains(ev.Message, usageLimitMessage):
		ev.UsageLimit = true
		ev.Code = UsageLimitCode
	}
	if ev.Code == "" {
		ev.Code = "stream_error"
	}
	classifyStreamError(&ev)
	return ev, true
}

// UsageLimitCode is the upstream (and internal log) code of the in-stream
// account usage limit.
const UsageLimitCode = "usage_limit"

// usageLimitMessage identifies the in-stream usage limit without a code.
const usageLimitMessage = "已达到限额"

func classifyStreamError(ev *Event) {
	lowerCode := strings.ToLower(ev.Code)
	lowerMsg := strings.ToLower(ev.Message)
	ev.LengthExceeded = lowerCode == LengthExceededCode || strings.Contains(lowerMsg, LengthExceededCode)
	ev.ModelNotFound = lowerCode == "model_not_found" || strings.Contains(lowerMsg, "model_not_found") || strings.Contains(lowerMsg, "model not found")
}

// applyOp applies one patch object ({p,o,v}, a batch, or a new message).
func (d *Decoder) applyOp(op map[string]any, top bool) []Event {
	path, hasPath := op["p"].(string)
	if hasPath {
		d.lastPath = path
	} else {
		path = d.lastPath
	}
	operation, _ := op["o"].(string)
	value := op["v"]

	// A new message object is a new message even when the frame inherited
	// the path of a content operation on the current one: it is never a
	// content change of a container.exec call or a visible message.
	if val, ok := value.(map[string]any); ok {
		if msg, okMsg := val["message"].(map[string]any); okMsg && (path == "" || operation == "add" || !hasPath) {
			return d.newMessage(msg)
		}
	}
	// A batch of patch operations is dispatched before any content handler:
	// a batch frame without "p" inherits the path of the previous frame
	// (for example search metadata) and must not be taken as that path's
	// content, which would drop the text appends and status it carries.
	if list, ok := value.([]any); ok && (operation == "patch" || (!hasPath && isPatchList(list))) {
		return d.applyBatch(list)
	}
	if d.cur.isContainerExec() && operation != "patch" && d.applyExecContent(path, operation, value) {
		return nil
	}
	if d.cur.visible() && operation != "patch" {
		if events, consumed := d.applyVisibleContent(path, operation, value); consumed {
			return events
		}
	}
	if events, consumed := d.applySideContent(path, operation, value); consumed {
		return events
	}

	switch val := value.(type) {
	case map[string]any:
		// New message objects were handled above.
		return nil
	case []any:
		if isPatchList(val) {
			return d.applyBatch(val)
		}
		return nil
	case string:
		return d.applyString(path, operation, val)
	default:
		return nil
	}
}

// applyBatch applies each patch operation of a batch in order.
func (d *Decoder) applyBatch(list []any) []Event {
	var out []Event
	for _, x := range list {
		sub, ok := x.(map[string]any)
		if !ok {
			continue
		}
		out = append(out, d.applyOp(sub, false)...)
	}
	return out
}

// isPatchList reports whether a list value is a batch of patch operations.
// An operation carries "p", "o" or "v"; a "remove" operation has no "v", so a
// batch containing one is still a batch (dropping it would lose the text
// appends it carries).
func isPatchList(list []any) bool {
	if len(list) == 0 {
		return false
	}
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			return false
		}
		_, hasP := m["p"]
		_, hasO := m["o"]
		_, hasV := m["v"]
		if !hasP && !hasO && !hasV {
			return false
		}
	}
	return true
}

func (d *Decoder) applyString(path, operation, value string) []Event {
	if d.cur == nil {
		return nil
	}
	switch path {
	case "/message/status":
		d.cur.status = value
		return d.statusEvent()
	case codeTextPath:
		d.applyExecText(operation, value)
		return nil
	case visiblePartPath:
		if d.cur.isContainerExec() {
			d.applyExecText(operation, value)
			return nil
		}
		if !d.cur.visible() {
			return nil
		}
		if operation == "replace" {
			return d.setText(value)
		}
		if value == "" {
			return nil
		}
		d.cur.text = append(d.cur.text, value...)
		out := []Event{{Kind: EventTextDelta, MsgID: d.cur.id, Text: value}}
		if d.cur.diverged {
			d.cur.final = append(d.cur.final, value...)
			out = append(out, d.finalEvent())
		}
		return out
	default:
		return nil
	}
}

// execContentPath is the content object of a message.
const execContentPath = "/message/content"

// applyExecContent keeps the command of the current container.exec call
// message equal to its content for operations other than string appends and
// replacements of the command text (handled by applyString): a removal
// empties the command, a replacement of the content object or parts list
// sets it, and any other change of the command text makes it unknown. It
// reports whether the operation was consumed.
func (d *Decoder) applyExecContent(path, operation string, value any) bool {
	textPath := path == codeTextPath || path == visiblePartPath
	switch {
	case operation == "remove":
		switch path {
		case codeTextPath, visiblePartPath, execContentPath + "/parts", execContentPath:
			d.cur.execText = d.cur.execText[:0]
			d.cur.execLost = false
			return true
		}
		return strings.HasPrefix(path, execContentPath+"/")
	case path == execContentPath:
		content, ok := value.(map[string]any)
		if !ok || (operation != "replace" && operation != "add") {
			return false
		}
		code, _ := content["text"].(string)
		if code == "" {
			if parts, okParts := content["parts"].([]any); okParts && len(parts) > 0 {
				code, _ = parts[0].(string)
			}
		}
		d.cur.execText = append(d.cur.execText[:0], code...)
		d.cur.execLost = false
		return true
	case path == execContentPath+"/parts":
		parts, ok := value.([]any)
		if !ok || isPatchList(parts) || (operation != "replace" && operation != "add") {
			return false
		}
		var code string
		if len(parts) > 0 {
			code, _ = parts[0].(string)
		}
		d.cur.execText = append(d.cur.execText[:0], code...)
		d.cur.execLost = false
		return true
	case textPath:
		if _, isString := value.(string); isString && (operation == "" || operation == "append" || operation == "add" || operation == "replace") {
			return false
		}
		d.cur.execLost = true
		return true
	}
	return false
}

// applyVisibleContent keeps the final content of the current visible message
// equal to what upstream left for operations the text events do not express:
// a removal of the text, part, parts or content empties it, a replacement of
// the content object or parts list sets it, a truncation of ASCII text cuts
// it, and any other operation on the text makes it unknown. String appends
// and replacements of the visible part are left to applyString. The text
// events (and so streaming output) are unchanged; the new content is reported
// with EventFinalText. It reports whether the operation was consumed.
func (d *Decoder) applyVisibleContent(path, operation string, value any) ([]Event, bool) {
	m := d.cur
	switch {
	case operation == "remove":
		switch path {
		case codeTextPath, visiblePartPath, execContentPath + "/parts", execContentPath:
			d.setFinal("", false)
			return []Event{d.finalEvent()}, true
		}
		return nil, strings.HasPrefix(path, execContentPath+"/")
	case path == execContentPath:
		content, ok := value.(map[string]any)
		if !ok || (operation != "replace" && operation != "add") {
			return nil, false
		}
		var text string
		if parts, okParts := content["parts"].([]any); okParts && len(parts) > 0 {
			text, _ = parts[0].(string)
		}
		d.setFinal(text, false)
		return []Event{d.finalEvent()}, true
	case path == execContentPath+"/parts":
		parts, ok := value.([]any)
		if !ok || isPatchList(parts) || (operation != "replace" && operation != "add") {
			return nil, false
		}
		var text string
		if len(parts) > 0 {
			text, _ = parts[0].(string)
		}
		d.setFinal(text, false)
		return []Event{d.finalEvent()}, true
	case path == visiblePartPath:
		switch v := value.(type) {
		case string:
			if operation == "" || operation == "append" || operation == "add" || operation == "replace" {
				return nil, false
			}
		case map[string]any:
			if _, isMsg := v["message"]; isMsg {
				// A new message frame that inherited the path.
				return nil, false
			}
		case []any:
			if isPatchList(v) {
				return nil, false
			}
		}
		current := m.text
		if m.diverged {
			current = m.final
		}
		if n, ok := value.(float64); ok && operation == "truncate" && !m.finalLost && n >= 0 && n == float64(int(n)) && isASCII(current) {
			if int(n) < len(current) {
				d.setFinal(string(current[:int(n)]), false)
				return []Event{d.finalEvent()}, true
			}
			return nil, true
		}
		d.setFinal("", true)
		return []Event{d.finalEvent()}, true
	}
	return nil, false
}

// setFinal sets the final content of the current visible message.
func (d *Decoder) setFinal(text string, lost bool) {
	d.cur.diverged = true
	d.cur.final = append(d.cur.final[:0], text...)
	d.cur.finalLost = lost
}

// finalEvent reports the final content of the current visible message.
func (d *Decoder) finalEvent() Event {
	return Event{Kind: EventFinalText, MsgID: d.cur.id, Text: string(d.cur.final), Lost: d.cur.finalLost}
}

// isASCII reports whether b holds only ASCII bytes, where byte, rune and
// UTF-16 lengths agree.
func isASCII(b []byte) bool {
	for _, c := range b {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// applyExecText appends to or replaces the command of the current
// container.exec call message.
func (d *Decoder) applyExecText(operation, value string) {
	if !d.cur.isContainerExec() {
		return
	}
	if operation == "replace" {
		d.cur.execText = append(d.cur.execText[:0], value...)
		d.cur.execLost = false
		return
	}
	d.cur.execText = append(d.cur.execText, value...)
}

// setText sets the full text of the current visible message: content that
// extends the text seen so far is an append of the suffix, anything else is
// reported as EventReplaceText.
func (d *Decoder) setText(value string) []Event {
	out := d.setTextEvents(value)
	if d.cur.diverged {
		d.setFinal(value, false)
		out = append(out, d.finalEvent())
	}
	return out
}

func (d *Decoder) setTextEvents(value string) []Event {
	seen := d.cur.text
	if len(value) >= len(seen) && value[:len(seen)] == string(seen) {
		delta := value[len(seen):]
		if delta == "" {
			return nil
		}
		d.cur.text = append(d.cur.text, delta...)
		return []Event{{Kind: EventTextDelta, MsgID: d.cur.id, Text: delta}}
	}
	d.cur.text = append(d.cur.text[:0], value...)
	return []Event{{Kind: EventReplaceText, MsgID: d.cur.id, Text: value}}
}

func (d *Decoder) statusEvent() []Event {
	if d.cur == nil || d.cur.failed {
		return nil
	}
	switch strings.ToLower(d.cur.status) {
	case "failed", "cancelled", "canceled", "error":
		d.cur.failed = true
		ev := Event{Kind: EventStreamError, MsgID: d.cur.id, Code: "message_" + strings.ToLower(d.cur.status), Message: "upstream message ended with status " + d.cur.status}
		classifyStreamError(&ev)
		return []Event{ev}
	}
	return nil
}

func (d *Decoder) newMessage(msg map[string]any) []Event {
	d.lastPath = ""
	author, _ := msg["author"].(map[string]any)
	content, _ := msg["content"].(map[string]any)
	metadata, _ := msg["metadata"].(map[string]any)
	m := &messageState{}
	m.id, _ = msg["id"].(string)
	m.role, _ = author["role"].(string)
	m.recipient, _ = msg["recipient"].(string)
	if m.recipient == "" {
		m.recipient = "all"
	}
	m.contentType, _ = content["content_type"].(string)
	m.status, _ = msg["status"].(string)
	m.channel, _ = msg["channel"].(string)
	var side []Event
	if refs := collectRefs(metadata["search_result_groups"], nil); len(refs) > 0 {
		side = append(side, Event{Kind: EventSearchRefs, MsgID: m.id, Refs: refs})
	}
	if metadata != nil {
		m.fragment, _ = metadata["is_message_fragment"].(bool)
		m.slug, _ = metadata["model_slug"].(string)
		if m.slug == "" {
			m.slug, _ = metadata["resolved_model_slug"].(string)
		}
	}
	var first string
	if parts, ok := content["parts"].([]any); ok && len(parts) > 0 {
		first, _ = parts[0].(string)
	}
	if m.isContainerExec() {
		code, _ := content["text"].(string)
		if code == "" {
			code = first
		}
		m.execText = []byte(code)
		d.trackExec(m)
	}
	if prev := d.cur; m.visible() && prev.visible() && m.id != "" && prev.id == m.id {
		// The same visible message sent again in full: an update of its
		// content, not a new message. An empty part keeps the text seen.
		m.text = prev.text
		m.diverged, m.final, m.finalLost = prev.diverged, prev.final, prev.finalLost
		if m.channel == "" {
			m.channel = prev.channel
		}
		out := side
		if m.slug == "" {
			m.slug = prev.slug
		} else if m.slug != prev.slug {
			out = append(out, Event{Kind: EventMessageSlug, MsgID: m.id, Slug: m.slug})
		}
		d.cur = m
		if first != "" {
			out = append(out, d.setText(first)...)
		}
		return append(out, d.statusEvent()...)
	}
	prev := d.cur
	d.cur = m

	out := side
	switch {
	case m.visible():
		out = append(out, Event{Kind: EventNewAssistantMessage, MsgID: m.id, Slug: m.slug, Channel: m.channel})
		if first != "" {
			m.text = []byte(first)
			out = append(out, Event{Kind: EventTextDelta, MsgID: m.id, Text: first})
		}
	case m.role == RoleAssistant && m.contentType == thoughtsContentType:
		entries, _ := content["thoughts"].([]any)
		if prev != nil && prev.id != "" && prev.id == m.id && prev.contentType == thoughtsContentType {
			// The same thoughts message sent again: only new content counts.
			m.thoughts = prev.thoughts
			out = append(out, m.thoughtEvents(entries, 0)...)
		} else if len(entries) == 0 {
			out = append(out, Event{Kind: EventReasoningSeen, MsgID: m.id})
		} else {
			out = append(out, m.thoughtEvents(entries, 0)...)
		}
	case m.role == RoleAssistant && m.contentType == reasoningRecapContentType:
		seconds, hidden := recapTiming(metadata)
		out = append(out, Event{Kind: EventReasoningSeen, MsgID: m.id, Recap: true, RecapSeconds: seconds, RecapHidden: hidden})
	case m.role == RoleAssistant && m.recipient != "all":
		out = append(out, Event{Kind: EventBuiltinToolCall, MsgID: m.id, Slug: m.slug, Text: m.recipient})
	}
	return append(out, d.statusEvent()...)
}

// recapTiming reads the thinking time and the hidden flag of a
// reasoning_recap message: the time is reasoning_end_time minus
// reasoning_start_time when both are present and ordered, else
// finished_duration_sec; hidden is the recap type "hide_all".
func recapTiming(metadata map[string]any) (seconds float64, hidden bool) {
	if metadata == nil {
		return 0, false
	}
	start, _ := metadata["reasoning_start_time"].(float64)
	end, _ := metadata["reasoning_end_time"].(float64)
	if start > 0 && end > start {
		seconds = end - start
	} else if duration, _ := metadata["finished_duration_sec"].(float64); duration > 0 {
		seconds = duration
	}
	kind, _ := metadata["reasoning_recap_type"].(string)
	return seconds, strings.EqualFold(strings.TrimSpace(kind), "hide_all")
}

// Content types of upstream reasoning messages.
const (
	thoughtsContentType       = "thoughts"
	reasoningRecapContentType = "reasoning_recap"
	thoughtsPath              = "/message/content/thoughts"
	metadataPath              = "/message/metadata"
	searchGroupsKey           = "search_result_groups"
)

// applySideContent handles operations that never change visible text: new
// entries of a thoughts message (reasoning) and search results added to a
// message's metadata (citation references). It reports whether the operation
// was consumed.
func (d *Decoder) applySideContent(path, operation string, value any) ([]Event, bool) {
	switch {
	case path == thoughtsPath && d.cur != nil && d.cur.role == RoleAssistant && d.cur.contentType == thoughtsContentType:
		m := d.cur
		switch operation {
		case "append", "":
			switch v := value.(type) {
			case []any:
				return m.thoughtEvents(v, len(m.thoughts)), true
			case map[string]any:
				return m.thoughtEvents([]any{v}, len(m.thoughts)), true
			}
		case "replace", "add":
			// The whole array: entries reported before are not repeated.
			if v, ok := value.([]any); ok {
				return m.thoughtEvents(v, 0), true
			}
		}
		return nil, true
	case path == metadataPath:
		meta, ok := value.(map[string]any)
		if !ok {
			return nil, false
		}
		return refsEvent(d.cur, collectRefs(meta[searchGroupsKey], nil)), true
	case strings.HasPrefix(path, metadataPath+"/"+searchGroupsKey):
		if operation == "remove" {
			return nil, true
		}
		return refsEvent(d.cur, collectRefs(value, nil)), true
	}
	return nil, false
}

func refsEvent(m *messageState, refs map[string]citeRef) []Event {
	if len(refs) == 0 {
		return nil
	}
	ev := Event{Kind: EventSearchRefs, Refs: refs}
	if m != nil {
		ev.MsgID = m.id
	}
	return []Event{ev}
}

// thoughtEvents reports the entries of a thoughts message placed at entry
// index start on: an entry with content is reasoning text (titled by its
// summary line); a status-only entry ("Searched 6 sites", repeats in past
// tense) only marks that reasoning happened. An entry whose content was
// already reported (m.thoughts) is skipped, and a status-only entry at a
// known index is not reported again.
func (m *messageState) thoughtEvents(entries []any, start int) []Event {
	out := make([]Event, 0, len(entries))
	for k, raw := range entries {
		i := start + k
		known := i < len(m.thoughts)
		for len(m.thoughts) <= i {
			m.thoughts = append(m.thoughts, false)
		}
		entry, _ := raw.(map[string]any)
		title, _ := entry["summary"].(string)
		text, _ := entry["content"].(string)
		if strings.TrimSpace(text) == "" {
			if !known {
				out = append(out, Event{Kind: EventReasoningSeen, MsgID: m.id})
			}
			continue
		}
		if m.thoughts[i] {
			continue
		}
		m.thoughts[i] = true
		out = append(out, Event{Kind: EventReasoning, MsgID: m.id, Title: strings.TrimSpace(title), Text: text})
	}
	return out
}

// maxRefDepth bounds the walk over search result metadata.
const maxRefDepth = 8

// collectRefs gathers the search_result entries (with their ref_id) found in
// v into refs, keyed like the citation markers: turn<turn_index><ref_type>
// <ref_index>, for example "turn649375news1".
func collectRefs(v any, refs map[string]citeRef) map[string]citeRef {
	return collectRefsDepth(v, refs, 0)
}

func collectRefsDepth(v any, refs map[string]citeRef, depth int) map[string]citeRef {
	if depth > maxRefDepth {
		return refs
	}
	switch x := v.(type) {
	case []any:
		for _, item := range x {
			refs = collectRefsDepth(item, refs, depth+1)
		}
	case map[string]any:
		if typ, _ := x["type"].(string); typ == "search_result" {
			if key := refKey(x["ref_id"]); key != "" {
				url, _ := x["url"].(string)
				title, _ := x["title"].(string)
				if url != "" {
					if refs == nil {
						refs = map[string]citeRef{}
					}
					refs[key] = citeRef{URL: url, Title: title}
				}
			}
		}
		for k, item := range x {
			if k == "ref_id" {
				continue
			}
			if _, nested := item.([]any); nested {
				refs = collectRefsDepth(item, refs, depth+1)
			} else if _, nestedObj := item.(map[string]any); nestedObj {
				refs = collectRefsDepth(item, refs, depth+1)
			}
		}
	}
	return refs
}

// refKey renders a ref_id object as the marker reference string.
func refKey(v any) string {
	ref, ok := v.(map[string]any)
	if !ok {
		return ""
	}
	turn, okTurn := ref["turn_index"].(float64)
	typ, _ := ref["ref_type"].(string)
	index, okIndex := ref["ref_index"].(float64)
	if !okTurn || !okIndex || typ == "" || turn < 0 || index < 0 {
		return ""
	}
	return fmt.Sprintf("turn%d%s%d", int64(turn), typ, int64(index))
}
