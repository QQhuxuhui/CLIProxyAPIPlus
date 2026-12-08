package webtext

import (
	"encoding/json"
	"strings"
	"testing"
)

func jsonLine(v any) string {
	b, _ := json.Marshal(v)
	return "data: " + string(b)
}

func msgLine(id, role, recipient, contentType, text, slug string) string {
	msg := map[string]any{
		"id":        id,
		"author":    map[string]any{"role": role},
		"recipient": recipient,
		"content":   map[string]any{"content_type": contentType, "parts": []any{text}},
		"status":    "in_progress",
		"metadata":  map[string]any{"model_slug": slug},
	}
	return jsonLine(map[string]any{"p": "", "o": "add", "v": map[string]any{"message": msg}})
}

func assistantMsg(id, text, slug string) string {
	return msgLine(id, "assistant", "all", "text", text, slug)
}

func appendLine(text string) string {
	return jsonLine(map[string]any{"p": visiblePartPath, "o": "append", "v": text})
}

func contLine(text string) string { return jsonLine(map[string]any{"v": text}) }

func decodeAll(lines ...string) []Event {
	d := NewDecoder()
	var out []Event
	for _, l := range lines {
		out = append(out, d.FeedLine(l)...)
	}
	return out
}

func visibleText(events []Event) string {
	var b strings.Builder
	for _, e := range events {
		if e.Kind == EventTextDelta {
			b.WriteString(e.Text)
		}
	}
	return b.String()
}

func TestDecoderBasicDeltasAndInheritedPath(t *testing.T) {
	events := decodeAll(
		`data: "v1"`,
		`event: delta`,
		assistantMsg("m1", "", "gpt-6"),
		appendLine("Hel"),
		contLine("lo"),
		contLine(" world"),
		`data: [DONE]`,
	)
	if visibleText(events) != "Hello world" {
		t.Fatalf("text = %q", visibleText(events))
	}
	if events[0].Kind != EventNewAssistantMessage || events[0].MsgID != "m1" || events[0].Slug != "gpt-6" {
		t.Fatalf("first = %+v", events[0])
	}
	if events[len(events)-1].Kind != EventDone {
		t.Fatalf("last = %+v", events[len(events)-1])
	}
}

func TestDecoderBatchedPatches(t *testing.T) {
	batch := jsonLine(map[string]any{"o": "patch", "v": []any{
		map[string]any{"p": visiblePartPath, "o": "append", "v": "a"},
		map[string]any{"v": "b"},
		map[string]any{"p": "/message/status", "o": "replace", "v": "finished_successfully"},
	}})
	events := decodeAll(assistantMsg("m1", "", ""), batch)
	if visibleText(events) != "ab" {
		t.Fatalf("text = %q", visibleText(events))
	}
	for _, e := range events {
		if e.Kind == EventStreamError {
			t.Fatalf("unexpected error %+v", e)
		}
	}
}

func TestDecoderInitialFullAnswer(t *testing.T) {
	events := decodeAll(assistantMsg("m1", "complete answer", "s"), `data: {"type":"message_stream_complete"}`)
	if visibleText(events) != "complete answer" || events[len(events)-1].Kind != EventStreamComplete {
		t.Fatalf("events = %+v", events)
	}
}

func TestDecoderPathResetOnNewMessage(t *testing.T) {
	events := decodeAll(
		assistantMsg("m1", "", ""), appendLine("x"),
		msgLine("t1", "assistant", "all", "thoughts", "", ""),
		contLine("hidden"),
	)
	if visibleText(events) != "x" {
		t.Fatalf("text = %q", visibleText(events))
	}
}

func TestDecoderDropsThoughtsAndCountsBuiltin(t *testing.T) {
	events := decodeAll(
		msgLine("t1", "assistant", "all", "thoughts", "", ""),
		appendLine("thinking..."),
		msgLine("r1", "assistant", "all", "reasoning_recap", "recap", ""),
		msgLine("b1", "assistant", "web.run", "code", "{}", "slug"),
		appendLine("search"),
		msgLine("u1", "user", "all", "text", "user echo", ""),
		appendLine("more echo"),
	)
	if visibleText(events) != "" {
		t.Fatalf("text = %q", visibleText(events))
	}
	builtin := 0
	for _, e := range events {
		if e.Kind == EventBuiltinToolCall {
			builtin++
			if e.Text != "web.run" {
				t.Fatalf("recipient = %q", e.Text)
			}
		}
	}
	if builtin != 1 {
		t.Fatalf("builtin = %d", builtin)
	}
}

func TestDecoderIgnoresInputMessageEcho(t *testing.T) {
	events := decodeAll(`data: {"type":"input_message","input_message":{"id":"x","author":{"role":"user"},"content":{"content_type":"text","parts":["hi"]}}}`)
	if len(events) != 0 {
		t.Fatalf("events = %+v", events)
	}
}

func TestDecoderStatusPatchFailed(t *testing.T) {
	events := decodeAll(
		assistantMsg("m1", "", ""), appendLine("par"),
		`data: {"o":"patch","v":[{"p":"/message/status","o":"replace","v":"failed"}]}`,
	)
	last := events[len(events)-1]
	if last.Kind != EventStreamError || last.Code != "message_failed" {
		t.Fatalf("last = %+v", last)
	}
	single := decodeAll(assistantMsg("m1", "", ""), `data: {"p":"/message/status","o":"replace","v":"cancelled"}`)
	if single[len(single)-1].Kind != EventStreamError {
		t.Fatalf("single = %+v", single)
	}
}

func TestDecoderErrorFrames(t *testing.T) {
	cases := []struct {
		line           string
		code           string
		modelNotFound  bool
		lengthExceeded bool
	}{
		{`data: {"type":"error","error":{"code":"message_length_exceeds_limit","message":"too long"}}`, LengthExceededCode, false, true},
		{`data: {"error":"Model not found","error_code":"model_not_found"}`, "model_not_found", true, false},
		{`data: {"type":"error","message":"boom"}`, "stream_error", false, false},
		{`data: {"error":{"message":"rate"},"code":"rate_limited"}`, "rate_limited", false, false},
	}
	for _, tc := range cases {
		events := decodeAll(tc.line)
		if len(events) != 1 || events[0].Kind != EventStreamError {
			t.Fatalf("%s: events = %+v", tc.line, events)
		}
		e := events[0]
		if e.Code != tc.code || e.ModelNotFound != tc.modelNotFound || e.LengthExceeded != tc.lengthExceeded {
			t.Fatalf("%s: got %+v", tc.line, e)
		}
	}
	if events := decodeAll(`data: {"type":"ads","error":null,"content":null}`); len(events) != 0 {
		t.Fatalf("null error must be ignored: %+v", events)
	}
}

func TestDecoderReplaceExtendsText(t *testing.T) {
	events := decodeAll(assistantMsg("m1", "ab", ""), jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": "abcd"}))
	if visibleText(events) != "abcd" {
		t.Fatalf("text = %q", visibleText(events))
	}
}

func TestDecoderE14Evidence(t *testing.T) {
	// Shapes from evidence/raw/E14_native_exec_raw_events.json.
	lines := []string{
		`data: "v1"`,
		`data: {"type":"resume_conversation_token","kind":"topic","token":"<redacted>","conversation_id":"c"}`,
		`data: {"p":"","o":"add","v":{"message":{"id":"s1","author":{"role":"system","name":null,"metadata":{}},"content":{"content_type":"text","parts":[""]},"status":"finished_successfully","metadata":{}}}}`,
		`data: {"v":{"message":{"id":"a1","author":{"role":"assistant","name":null,"metadata":{}},"content":{"content_type":"text","parts":[""]},"status":"in_progress","metadata":{"model_slug":"gpt-6-t-mini"}}}}`,
		`data: {"p":"/message/content/parts/0","o":"append","v":"Hi"}`,
		`data: {"o":"patch","v":[{"p":"/message/status","o":"replace","v":"finished_successfully"},{"p":"/message/end_turn","o":"replace","v":false}]}`,
		`data: {"type":"message_stream_complete","conversation_id":"c"}`,
		`data: [DONE]`,
	}
	events := decodeAll(lines...)
	if visibleText(events) != "Hi" {
		t.Fatalf("text = %q", visibleText(events))
	}
	for _, e := range events {
		if e.Kind == EventStreamError {
			t.Fatalf("unexpected error %+v", e)
		}
	}
}

func TestDecoderReplaceNonPrefixReportsReplacement(t *testing.T) {
	events := decodeAll(assistantMsg("m1", "abc", ""), jsonLine(map[string]any{"p": visiblePartPath, "o": "replace", "v": "xyz"}), assistantMsg("m1", "xyz!", ""))
	if len(events) != 4 || events[2].Kind != EventReplaceText || events[2].Text != "xyz" || events[3].Kind != EventTextDelta || events[3].Text != "!" {
		t.Fatalf("events = %+v", events)
	}
}
