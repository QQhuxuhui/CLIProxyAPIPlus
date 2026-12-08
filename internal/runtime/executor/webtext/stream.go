package webtext

import (
	"strings"
	"unicode/utf8"
)

// OpKind is the kind of an output operation produced by the Processor.
type OpKind int

const (
	// OpText appends visible text to the current message output item.
	OpText OpKind = iota + 1
	// OpCall emits one tool call output item (it closes the current message item).
	OpCall
)

// Op is one ordered output operation.
type Op struct {
	Kind OpKind
	Text string
	Call *ToolCall
}

// EndReason says how a web stream ended.
type EndReason int

const (
	EndNone EndReason = iota
	// EndUpstreamComplete: [DONE], or message_stream_complete followed by EOF.
	EndUpstreamComplete
	// EndProxyStop: a Chat stop sequence matched; the proxy closed upstream.
	EndProxyStop
	// EndProxyBudget: max_output_tokens was reached; the proxy closed upstream.
	EndProxyBudget
	// EndAbnormalEOF: EOF or read error without a completion marker.
	EndAbnormalEOF
	// EndStreamError: an in-stream error frame or failed message status.
	EndStreamError
)

// ProxyEnded reports whether the proxy ended the stream itself (stop/budget).
func (r EndReason) ProxyEnded() bool { return r == EndProxyStop || r == EndProxyBudget }

// Counters are per-request observation counters; the caller aggregates them.
type Counters struct {
	BuiltinToolCalls     int
	MalformedToolCall    int
	ExtraToolCallDropped int
	PossibleEcho         int
	EchoMessagesDropped  int
	UITagsRemoved        int
}

// Outcome describes a finished stream.
type Outcome struct {
	End EndReason
	// Incomplete is true when the response ends as response.incomplete
	// (max_output_tokens).
	Incomplete bool
	// ModelSlug is the actual upstream model: the slug of the last message
	// carrying visible text, else of the message that emitted the last valid
	// call. Empty means unknown.
	ModelSlug    string
	ModelUnknown bool
	// ToolCalls is the number of delivered tool calls.
	ToolCalls int
	// Error details for EndStreamError.
	StreamErrorCode string
	ModelNotFound   bool
	LengthExceeded  bool
	Counters        Counters
}

// ProcessorOptions configure one stream processor.
type ProcessorOptions struct {
	Request        *Request
	GatewayStatus  int
	CandidateModel string
	// NewCallID generates call ids for emitted function/custom calls (nil = random).
	NewCallID func() string
}

// Processor turns decoded web events into ordered output operations,
// implementing echo removal, tool segment cutting, UI cleaning, tool call
// validation, stop and output budget, and the commit rules.
type Processor struct {
	opts     ProcessorOptions
	tools    *ToolSet
	forced   bool
	maxStop  int
	seg      toolSegmenter
	ui       uiCleaner
	counters Counters

	queue     []Op
	committed bool
	finished  bool

	// current upstream message
	curID      string
	curSlug    string
	curEcho    bool
	curStarted bool
	curRaw     strings.Builder
	curEchoHit bool
	anyText    bool

	stopHold   string
	emitted    strings.Builder
	proxyEnd   EndReason
	upstream   bool
	complete   bool
	streamErr  *Event
	visible    bool
	invalid    bool
	calls      int
	visSlug    string
	visSlugSet bool
	callSlug   string
}

// NewProcessor creates a processor for one request.
func NewProcessor(opts ProcessorOptions) *Processor {
	p := &Processor{opts: opts}
	if opts.Request != nil {
		p.tools = opts.Request.Tools
		for _, s := range opts.Request.Stop {
			if len(s) > p.maxStop {
				p.maxStop = len(s)
			}
		}
	}
	if p.tools.Active() {
		p.forced = p.tools.Mode.Forced()
	}
	return p
}

// Committed reports whether the first output was released. Before that every
// failure is returned as a function error; afterwards as an in-stream error.
func (p *Processor) Committed() bool { return p.committed }

// Handle processes one decoded event. It returns the operations released for
// delivery and whether reading should stop (upstream done, stream error, stop
// or budget reached).
func (p *Processor) Handle(ev Event) ([]Op, bool) {
	if p.finished {
		return nil, true
	}
	switch ev.Kind {
	case EventNewAssistantMessage:
		p.curID = ev.MsgID
		p.curSlug = ev.Slug
		p.curStarted = false
		p.curRaw.Reset()
		p.curEchoHit = false
		_, p.curEcho = p.historyIDs()[ev.MsgID]
		if p.curEcho {
			p.counters.EchoMessagesDropped++
		}
	case EventTextDelta:
		if p.curEcho || ev.Text == "" {
			break
		}
		text := ev.Text
		if !p.curStarted {
			p.curStarted = true
			if p.anyText {
				text = "\n\n" + text
			}
			p.anyText = true
		}
		p.observeEcho(ev.Text)
		p.feed(text)
	case EventBuiltinToolCall:
		p.counters.BuiltinToolCalls++
	case EventStreamError:
		e := ev
		p.streamErr = &e
		p.finished = true
	case EventStreamComplete:
		p.complete = true
	case EventDone:
		p.upstream = true
		p.finished = true
	}
	return p.release(), p.finished
}

func (p *Processor) historyIDs() map[string]struct{} {
	if p.opts.Request == nil {
		return nil
	}
	return p.opts.Request.HistoryIDs
}

// observeEcho counts a message whose prefix equals an earlier assistant text
// (>= 20 characters) without removing anything.
func (p *Processor) observeEcho(delta string) {
	if p.curEchoHit || p.opts.Request == nil || len(p.opts.Request.HistoryAssistantTexts) == 0 {
		return
	}
	p.curRaw.WriteString(delta)
	raw := p.curRaw.String()
	for _, h := range p.opts.Request.HistoryAssistantTexts {
		if utf8.RuneCountInString(h) < 20 || len(raw) < len(h) {
			continue
		}
		if strings.HasPrefix(raw, h) {
			p.counters.PossibleEcho++
			p.curEchoHit = true
			return
		}
	}
}

func (p *Processor) feed(text string) {
	if !p.tools.Active() {
		p.emitClean(p.ui.Push(text))
		return
	}
	for _, seg := range p.seg.Push(text) {
		if p.proxyEnd != EndNone {
			return
		}
		p.handleSegment(seg)
	}
}

func (p *Processor) handleSegment(seg segment) {
	switch seg.kind {
	case segText:
		p.emitClean(p.ui.Push(seg.text))
	case segMalformed:
		p.flushUI()
		p.counters.MalformedToolCall++
		if p.forced && !p.committed {
			p.invalid = true
			return
		}
		p.emitText(seg.text)
	case segCall:
		p.flushUI()
		p.flushStop()
		if p.proxyEnd != EndNone {
			return
		}
		if !p.tools.Parallel && p.calls >= 1 {
			p.counters.ExtraToolCallDropped++
			return
		}
		call, errCall := p.tools.ParseCall(seg.json, p.opts.NewCallID)
		if errCall != nil {
			p.counters.MalformedToolCall++
			if p.forced && !p.committed {
				p.invalid = true
				return
			}
			p.emitText(seg.text)
			return
		}
		p.calls++
		p.callSlug = p.curSlug
		p.committed = true
		p.queue = append(p.queue, Op{Kind: OpCall, Call: call})
	}
}

func (p *Processor) flushUI() {
	p.emitClean(p.ui.Flush())
}

// emitClean records visible text after UI cleaning and passes it on.
func (p *Processor) emitClean(s string) {
	p.counters.UITagsRemoved = p.ui.Removed
	p.emitText(s)
}

// emitText runs the stop stage, then the budget stage.
func (p *Processor) emitText(s string) {
	if s == "" || p.proxyEnd != EndNone {
		return
	}
	if p.maxStop == 0 {
		p.budget(s)
		return
	}
	buf := p.stopHold + s
	p.stopHold = ""
	idx := -1
	for _, stop := range p.opts.Request.Stop {
		if at := strings.Index(buf, stop); at >= 0 && (idx < 0 || at < idx) {
			idx = at
		}
	}
	if idx >= 0 {
		p.budget(buf[:idx])
		p.end(EndProxyStop)
		return
	}
	cut := len(buf) - (p.maxStop - 1)
	if cut < 0 {
		cut = 0
	}
	for cut > 0 && cut < len(buf) && !utf8.RuneStart(buf[cut]) {
		cut--
	}
	p.stopHold = buf[cut:]
	p.budget(buf[:cut])
}

func (p *Processor) flushStop() {
	if p.stopHold == "" {
		return
	}
	hold := p.stopHold
	p.stopHold = ""
	p.budget(hold)
}

// budget applies max_output_tokens to the delivered text.
func (p *Processor) budget(s string) {
	if s == "" || p.proxyEnd != EndNone {
		return
	}
	limit := 0
	if p.opts.Request != nil {
		limit = p.opts.Request.MaxOutputTokens
	}
	if limit <= 0 {
		p.out(s)
		return
	}
	prev := p.emitted.String()
	total := prev + s
	if len(total) > limit {
		n, errCount := CountTokens(total)
		if errCount == nil && n > limit {
			truncated, errTruncate := truncateToTokens(total, limit)
			if errTruncate == nil && strings.HasPrefix(truncated, prev) {
				p.out(truncated[len(prev):])
			}
			p.end(EndProxyBudget)
			return
		}
	}
	p.out(s)
}

func (p *Processor) out(s string) {
	if s == "" {
		return
	}
	p.emitted.WriteString(s)
	if strings.TrimSpace(s) != "" {
		p.visible = true
		p.visSlug = p.curSlug
		p.visSlugSet = true
	}
	if n := len(p.queue); n > 0 && p.queue[n-1].Kind == OpText {
		p.queue[n-1].Text += s
	} else {
		p.queue = append(p.queue, Op{Kind: OpText, Text: s})
	}
	if !p.forced && !p.committed && p.visible {
		p.committed = true
	}
}

func (p *Processor) end(reason EndReason) {
	if p.proxyEnd != EndNone {
		return
	}
	p.proxyEnd = reason
	p.finished = true
	if !p.forced {
		p.committed = true
	}
}

func (p *Processor) release() []Op {
	if !p.committed || len(p.queue) == 0 {
		return nil
	}
	ops := p.queue
	p.queue = nil
	return ops
}

// Finish ends the stream. readErr is the error that ended reading (nil for a
// clean EOF or after Handle reported done). It returns the remaining
// operations, the outcome (always non-nil) and the request error, if any.
// When an error is returned before commit it is the function error of
// Execute/ExecuteStream; after commit it is delivered as an in-stream error.
func (p *Processor) Finish(readErr error) ([]Op, *Outcome, error) {
	p.finished = true
	outcome := &Outcome{Counters: p.counters}
	if p.streamErr != nil {
		outcome.End = EndStreamError
		outcome.StreamErrorCode = p.streamErr.Code
		outcome.ModelNotFound = p.streamErr.ModelNotFound
		outcome.LengthExceeded = p.streamErr.LengthExceeded
		switch {
		case p.streamErr.LengthExceeded:
			return nil, outcome, NewContextLengthExceeded(p.opts.GatewayStatus, "upstream rejected the message length")
		case p.streamErr.ModelNotFound:
			return nil, outcome, NewCandidateUnavailable(p.opts.CandidateModel)
		default:
			return nil, outcome, &UpstreamFailure{Code: p.streamErr.Code, Message: "web upstream stream error: " + p.streamErr.Message}
		}
	}
	if p.proxyEnd == EndNone {
		if !p.upstream && !(p.complete && readErr == nil) {
			outcome.End = EndAbnormalEOF
			return nil, outcome, &UpstreamFailure{Code: CodeUpstreamStreamFailed, Message: "web upstream stream ended without a completion marker"}
		}
		if p.tools.Active() {
			for _, seg := range p.seg.Flush() {
				if p.proxyEnd != EndNone {
					break
				}
				p.handleSegment(seg)
			}
		}
		p.flushUI()
		p.flushStop()
	}
	outcome.Counters = p.counters
	end := p.proxyEnd
	if end == EndNone {
		end = EndUpstreamComplete
	}
	outcome.End = end
	outcome.Incomplete = end == EndProxyBudget
	outcome.ToolCalls = p.calls

	if p.forced && !p.committed {
		if p.visible || p.invalid {
			return nil, outcome, NewToolProtocolError("the forced tool choice was not satisfied")
		}
		return nil, outcome, NewEmptyResponse(p.opts.GatewayStatus, p.counters.BuiltinToolCalls > 0)
	}
	if !p.committed {
		if end == EndUpstreamComplete && !p.visible && p.calls == 0 {
			return nil, outcome, NewEmptyResponse(p.opts.GatewayStatus, p.counters.BuiltinToolCalls > 0)
		}
		p.committed = true
	}
	if p.visSlugSet {
		outcome.ModelSlug = p.visSlug
	} else if p.calls > 0 {
		outcome.ModelSlug = p.callSlug
	}
	outcome.ModelUnknown = outcome.ModelSlug == ""
	return p.release(), outcome, nil
}
