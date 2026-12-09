package webtext

import "strings"

// joinedDeltas joins the streamed text deltas of a Chat (choices.0.delta.content),
// Responses (response.output_text.delta) or Claude (text_delta) stream.
func joinedDeltas(text string) string {
	var b strings.Builder
	for _, p := range dataPayloads(text) {
		switch {
		case p.Get("choices.0.delta.content").Exists():
			b.WriteString(p.Get("choices.0.delta.content").String())
		case p.Get("type").String() == "response.output_text.delta":
			b.WriteString(p.Get("delta").String())
		case p.Get("delta.type").String() == "text_delta":
			b.WriteString(p.Get("delta.text").String())
		}
	}
	return b.String()
}

// withoutReasoning drops the reasoning ops.
func withoutReasoning(ops []Op) []Op {
	var out []Op
	for _, op := range ops {
		if op.Kind == OpReasoning || op.Kind == OpReasoningSeen {
			continue
		}
		out = append(out, op)
	}
	return out
}

// opKinds renders the op sequence as letters: T text, C call, R reasoning
// (with text), S reasoning seen; consecutive text ops are merged.
func opKinds(ops []Op) string {
	var b strings.Builder
	for _, op := range ops {
		var c byte
		switch op.Kind {
		case OpText:
			c = 'T'
		case OpCall:
			c = 'C'
		case OpReasoning:
			c = 'R'
		case OpReasoningSeen:
			c = 'S'
		}
		if c == 'T' && b.Len() > 0 && b.String()[b.Len()-1] == 'T' {
			continue
		}
		b.WriteByte(c)
	}
	return b.String()
}
