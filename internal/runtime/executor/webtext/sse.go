package webtext

import (
	"encoding/json"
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
	// text accumulates the visible text; appends grow it in place.
	text   []byte
	failed bool
	// fragment is true for a message with metadata.is_message_fragment: a
	// piece of the answer whose text is also streamed into the merged
	// answer message (metadata.is_merged_message), so it is not visible.
	fragment bool
}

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
}

// NewDecoder returns a decoder for one conversation stream.
func NewDecoder() *Decoder { return &Decoder{byIndex: map[int64]*messageState{}} }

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
	if ev.Code == "" {
		ev.Code = "stream_error"
	}
	classifyStreamError(&ev)
	return ev, true
}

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

	switch val := value.(type) {
	case map[string]any:
		if msg, ok := val["message"].(map[string]any); ok && (path == "" || operation == "add" || !hasPath) {
			return d.newMessage(msg)
		}
		return nil
	case []any:
		if operation == "patch" || isPatchList(val) {
			var out []Event
			for _, x := range val {
				sub, ok := x.(map[string]any)
				if !ok {
					continue
				}
				out = append(out, d.applyOp(sub, false)...)
			}
			return out
		}
		return nil
	case string:
		return d.applyString(path, operation, val)
	default:
		return nil
	}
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
	case visiblePartPath:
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
		return []Event{{Kind: EventTextDelta, MsgID: d.cur.id, Text: value}}
	default:
		return nil
	}
}

// setText sets the full text of the current visible message: content that
// extends the text seen so far is an append of the suffix, anything else is
// reported as EventReplaceText.
func (d *Decoder) setText(value string) []Event {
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
	if prev := d.cur; m.visible() && prev.visible() && m.id != "" && prev.id == m.id {
		// The same visible message sent again in full: an update of its
		// content, not a new message. An empty part keeps the text seen.
		m.text = prev.text
		var out []Event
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
	d.cur = m

	var out []Event
	switch {
	case m.visible():
		out = append(out, Event{Kind: EventNewAssistantMessage, MsgID: m.id, Slug: m.slug})
		if first != "" {
			m.text = []byte(first)
			out = append(out, Event{Kind: EventTextDelta, MsgID: m.id, Text: first})
		}
	case m.role == RoleAssistant && m.recipient != "all":
		out = append(out, Event{Kind: EventBuiltinToolCall, MsgID: m.id, Slug: m.slug, Text: m.recipient})
	}
	return append(out, d.statusEvent()...)
}
