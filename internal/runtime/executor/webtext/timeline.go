package webtext

import "strings"

// Reasoning placement (spec 4.3, R2-0, R2-3, R3-4).
//
// Upstream interleaves visible messages, reasoning ("thoughts" and
// "reasoning_recap" messages) and built-in tool calls. Output items follow
// arrival order: a reasoning op ends the open message item and the next text
// opens a new one. Reasoning never commits a reply and never counts as
// produced content: in direct streaming it waits in the queue until the first
// text or call commits; a reply that ends with reasoning only keeps the empty
// response handling and its reasoning is discarded.
//
// Every attempt records a timeline of reasoning and built-in call entries,
// each with its position among the visible messages (pos: the number of
// messages that existed when it arrived). Buffered modes (ACTION, buffered
// <tool_call>, the container.exec rewrite) and replays place the entries back
// at their positions around the delivered content, so a reasoning op is
// emitted before every message created after it.

// timelineEntry is one reasoning op or built-in call in arrival order.
type timelineEntry struct {
	// op is the reasoning op (nil for a built-in call entry).
	op *Op
	// builtin is the upstream message id of a built-in call entry.
	builtin string
	// pos is the number of visible messages (p.order in buffered modes,
	// p.texts in direct mode) that existed when the entry arrived.
	pos int
}

// channelPhase maps an upstream message channel to the Codex message phase.
func channelPhase(channel string) string {
	if strings.EqualFold(strings.TrimSpace(channel), "commentary") {
		return "commentary"
	}
	return "final_answer"
}

// reasoningEvent records a reasoning event and, in direct mode, queues it
// after the text that arrived before it.
func (p *Processor) reasoningEvent(ev Event) {
	if ev.MsgID != "" {
		if _, echo := p.historyIDs()[ev.MsgID]; echo {
			return
		}
	}
	op := Op{Kind: OpReasoningSeen}
	if ev.Kind == EventReasoning {
		op = Op{Kind: OpReasoning, Title: ev.Title, Text: ev.Text}
	} else if shape := p.opts.Shape; shape != nil {
		// codex-shape: a status-only event is not reasoning. Only a recap
		// with a counted thinking time opens a reasoning item, once per
		// recap message (the first counted values stand; later sends of
		// the same message are ignored).
		if !ev.Recap || (ev.RecapHidden && !shape.ReasoningCountHidden) || ev.RecapSeconds <= 0 || ev.RecapSeconds < shape.ReasoningMinSeconds {
			return
		}
		if _, counted := p.recaps[ev.MsgID]; counted {
			return
		}
		if p.recaps == nil {
			p.recaps = map[string]struct{}{}
		}
		p.recaps[ev.MsgID] = struct{}{}
		op.Seconds = ev.RecapSeconds
	}
	pos := len(p.texts)
	if p.perMessage {
		pos = len(p.order)
	}
	p.timeline = append(p.timeline, timelineEntry{op: &op, pos: pos})
	if p.perMessage {
		// Placed when the reply is delivered.
		return
	}
	p.emitReasoning(op)
	if p.anyText {
		p.reasoned = true
	}
}

// noteBuiltin records the position of a built-in tool call (buffered modes),
// where a container.exec rewrite places its call.
func (p *Processor) noteBuiltin(id string) {
	if !p.perMessage {
		return
	}
	p.timeline = append(p.timeline, timelineEntry{builtin: id, pos: len(p.order)})
}

// emitReasoning queues a reasoning op after everything that came before it:
// the tool segmenter, cleaner, stop and budget stages are settled first, as at
// the end of a message, so text the segmenter still holds (a closing backtick)
// stays in the message the reasoning closes.
func (p *Processor) emitReasoning(op Op) {
	if p.recordOnly || p.proxyEnd != EndNone {
		return
	}
	if p.tools.Active() {
		for _, seg := range p.seg.Flush() {
			if p.proxyEnd != EndNone {
				return
			}
			p.handleSegment(seg)
		}
		p.seg = toolSegmenter{}
	}
	p.flushUI()
	p.flushStop()
	p.flushBudget()
	if p.proxyEnd != EndNone {
		return
	}
	p.flushTail()
	p.queue = append(p.queue, op)
	p.textOpen = false
}

// emitTimelineBefore emits the reasoning entries from *next on whose position
// is at most key (they arrived before the message at position key was
// created) and advances *next. It reports whether any reasoning was emitted.
func (p *Processor) emitTimelineBefore(next *int, key int) bool {
	if p.recordOnly {
		return false
	}
	emitted := false
	for *next < len(p.timeline) && p.timeline[*next].pos <= key {
		e := p.timeline[*next]
		*next++
		if e.op == nil {
			continue
		}
		p.emitReasoning(*e.op)
		emitted = true
	}
	return emitted
}

// placeAt returns the ops of a delivered call parsed from the message at
// position key, with the reasoning entries before and after it.
func (p *Processor) placeAt(key int, calls ...Op) []Op {
	var out []Op
	placed := false
	for _, e := range p.timeline {
		if e.op == nil {
			continue
		}
		if !placed && e.pos > key {
			out = append(out, calls...)
			placed = true
		}
		out = append(out, *e.op)
	}
	if !placed {
		out = append(out, calls...)
	}
	return out
}

// PlaceRewrite returns the ops of a container.exec rewrite: the call takes the
// place of the built-in call message msgID in the reply's timeline, between
// the reasoning that came before and after it (R3-4). An unknown id puts the
// call after all reasoning.
func (p *Processor) PlaceRewrite(call *ToolCall, msgID string) []Op {
	callOp := Op{Kind: OpCall, Call: call}
	var out []Op
	placed := false
	for _, e := range p.timeline {
		if e.op == nil {
			if !placed && msgID != "" && e.builtin == msgID {
				out = append(out, callOp)
				placed = true
			}
			continue
		}
		out = append(out, *e.op)
	}
	if !placed {
		out = append(out, callOp)
	}
	return out
}

// displayActionText returns the delivered ACTION final answer (message
// d.textMsg) rendered with the search references (links, navigation lists).
// The decision itself was made on the minimal marker form; when the rendered
// message does not give the same terminal section the minimal text is kept.
func (p *Processor) displayActionText(d actionDecision, minimal string) string {
	if d.textMsg < 0 || d.textMsg >= len(p.texts) || p.texts[d.textMsg].lost {
		return minimal
	}
	raw := p.texts[d.textMsg].text.String()
	c := uiCleaner{codeFence: fenceMarker(raw), refs: p.refs}
	terminal := p.opts.Request.Terminal
	for _, a := range ParseActions(c.Push(raw)+c.Flush(), terminal) {
		if a.Terminal {
			return stripActionHeaders(a.Final, terminal)
		}
	}
	return minimal
}
