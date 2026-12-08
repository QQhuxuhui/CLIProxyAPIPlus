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
)

// Event is one decoded stream event.
type Event struct {
	Kind EventKind
	// MsgID is the upstream message id (new message and deltas).
	MsgID string
	// Slug is metadata.model_slug (or resolved_model_slug) of a new message.
	Slug string
	// Text is the delta text, or the recipient for EventBuiltinToolCall.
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
	text        string
	failed      bool
}

func (m *messageState) visible() bool {
	return m != nil && m.role == RoleAssistant && m.recipient == "all" && m.contentType == "text"
}

// Decoder decodes the ChatGPT web v1 delta SSE stream.
type Decoder struct {
	cur      *messageState
	lastPath string
}

// NewDecoder returns a decoder for one conversation stream.
func NewDecoder() *Decoder { return &Decoder{} }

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
	return d.applyOp(obj, true)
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

func isPatchList(list []any) bool {
	if len(list) == 0 {
		return false
	}
	for _, x := range list {
		m, ok := x.(map[string]any)
		if !ok {
			return false
		}
		if _, hasV := m["v"]; !hasV {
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
		delta := value
		if operation == "replace" {
			if !strings.HasPrefix(value, d.cur.text) {
				d.cur.text = value
				return nil
			}
			delta = value[len(d.cur.text):]
		}
		if delta == "" {
			return nil
		}
		d.cur.text += delta
		return []Event{{Kind: EventTextDelta, MsgID: d.cur.id, Text: delta}}
	default:
		return nil
	}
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
		m.slug, _ = metadata["model_slug"].(string)
		if m.slug == "" {
			m.slug, _ = metadata["resolved_model_slug"].(string)
		}
	}
	d.cur = m

	var out []Event
	switch {
	case m.visible():
		out = append(out, Event{Kind: EventNewAssistantMessage, MsgID: m.id, Slug: m.slug})
		if parts, ok := content["parts"].([]any); ok && len(parts) > 0 {
			if first, ok := parts[0].(string); ok && first != "" {
				m.text = first
				out = append(out, Event{Kind: EventTextDelta, MsgID: m.id, Text: first})
			}
		}
	case m.role == RoleAssistant && m.recipient != "all":
		out = append(out, Event{Kind: EventBuiltinToolCall, MsgID: m.id, Slug: m.slug, Text: m.recipient})
	}
	return append(out, d.statusEvent()...)
}
