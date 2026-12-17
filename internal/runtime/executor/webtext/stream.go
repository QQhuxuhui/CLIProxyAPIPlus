package webtext

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/config"
)

// OpKind is the kind of an output operation produced by the Processor.
type OpKind int

const (
	// OpText appends visible text to the current message output item.
	OpText OpKind = iota + 1
	// OpCall emits one tool call output item (it closes the current message item).
	OpCall
	// OpReasoning adds one reasoning summary entry (Title, Text) to the
	// current reasoning item, opening one (and closing an open message) when
	// needed. It is never visible text and never commits a reply.
	OpReasoning
	// OpReasoningSeen opens a reasoning item without summary text.
	OpReasoningSeen
)

// Op is one ordered output operation.
type Op struct {
	Kind OpKind
	Text string
	Call *ToolCall
	// Title is the summary line of an OpReasoning entry.
	Title string
	// Seconds is the thinking time of an OpReasoningSeen that came from a
	// counted reasoning recap (codex-shape; 0 otherwise).
	Seconds float64
	// Phase is the Codex message phase ("commentary" or "final_answer") of
	// the upstream message an OpText came from; it labels the message item
	// the text opens.
	Phase string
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
	// UITags and UnknownTags are the cleaner's per-name tag counts.
	UITags      map[string]int
	UnknownTags map[string]int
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
	// StreamLimit marks an in-stream account usage limit.
	StreamLimit bool
	Counters    Counters
}

// ProcessorOptions configure one stream processor.
type ProcessorOptions struct {
	Request        *Request
	GatewayStatus  int
	CandidateModel string
	// NewCallID generates call ids for emitted function/custom calls (nil = random).
	NewCallID func() string
	// Buffered holds every operation until Finish (non-stream requests), so
	// upstream text replacements can still be applied.
	Buffered bool
	// ActionFinal marks the last attempt of a buffered tool request (the
	// internal retry, ACTION or <tool_call>): a reply without a valid call
	// fails with tool_protocol_error instead of asking for the fallback.
	ActionFinal bool
	// Shape is the codex-shape block of the alias (nil = off): reasoning
	// events without real reasoning are dropped and recaps carry their
	// thinking time.
	Shape *config.WebTextCodexShape
}

// Processor turns decoded web events into ordered output operations,
// implementing echo removal, tool segment cutting, UI cleaning, tool call
// validation, stop and output budget, and the commit rules.
type Processor struct {
	opts   ProcessorOptions
	tools  *ToolSet
	forced bool
	// action is set for ProtocolAction requests: nothing is released before
	// Finish, which decides the result from the complete reply.
	action bool
	// perMessage is set for the buffered tool modes (ACTION, and <tool_call>
	// with history calls): each visible message is tracked with its final
	// content, and the reply is decided on those texts at Finish.
	perMessage bool
	// recordOnly holds the output pipeline: text is only recorded in texts.
	// ACTION keeps it until Finish decides; buffered <tool_call> replays the
	// final texts through the pipeline at Finish.
	recordOnly bool
	// lostTail is set when the Finish replay stopped at a message whose
	// content is unknown (buffered <tool_call>).
	lostTail bool
	maxStop  int
	seg      toolSegmenter
	ui       uiCleaner
	counters Counters

	queue []Op
	// tail accumulates the text after the last queued operation; it becomes
	// one OpText at a tool call boundary or on release, so buffered streams do
	// not copy the accumulated text on each delta.
	tail      strings.Builder
	committed bool
	delivered bool
	finished  bool

	// texts is the raw text of each visible (non-echo) message, kept to
	// rebuild the output when upstream replaces a message before delivery.
	texts []messageText
	// order holds the visible (non-echo) messages in creation order
	// (perMessage mode), so text of an earlier message is kept in its place.
	order []messageRef

	// current upstream message
	curID      string
	curSlug    string
	curEcho    bool
	curStarted bool
	curRaw     strings.Builder
	curEchoHit bool
	anyText    bool

	stopHold string
	// Output budget stage (max_output_tokens): budgetText is all text that
	// entered the stage since the last hard boundary (a tool call), of which
	// budgetSent bytes were delivered. budgetBase is the last o200k piece
	// boundary that later text cannot move, budgetTokens the token count of
	// budgetText[:budgetBase] and budgetPrior the tokens of earlier text
	// segments. budgetScan is the next position to examine for a boundary.
	budgetText   strings.Builder
	budgetSent   int
	budgetBase   int
	budgetTokens int
	budgetPrior  int
	budgetScan   int
	proxyEnd     EndReason
	upstream     bool
	complete     bool
	streamErr    *Event
	visible      bool
	invalid      bool
	calls        int
	visSlug      string
	visSlugSet   bool
	callSlug     string
	// visMsg and callMsg are the ids of the messages that carried the last
	// visible text and the last valid call, so a slug that arrives later for
	// the same message updates visSlug/callSlug.
	visMsg  string
	callMsg string

	// Reasoning and citations (timeline.go). refs are the search references
	// of this attempt, shared with every output cleaner (display only).
	refs map[string]citeRef
	// curPhase is the Codex phase of the current upstream message and
	// tailPhase the phase of the text that opened the held tail.
	curPhase  string
	tailPhase string
	// timeline records reasoning and built-in call entries in arrival order
	// with their position among the visible messages.
	timeline []timelineEntry
	// timelineNext is the first timeline entry not yet placed by the
	// buffered <tool_call> replay.
	timelineNext int
	// recaps holds the message ids of the reasoning recaps already counted
	// (codex-shape): a recap counts once, with its first counted values.
	recaps map[string]struct{}
	// reasoned is set when reasoning arrived after the last message text: the
	// next message opens a new output item without the "\n\n" separator.
	reasoned bool
	// textOpen is set while the open output message item holds text that
	// entered the stop stage since the last item boundary (a call or a
	// reasoning item). The inter-message separator is only inserted then.
	textOpen bool
}

type messageRef struct {
	id    string
	slug  string
	phase string
}

type messageText struct {
	id    string
	slug  string
	phase string
	text  textBuf
	// lost is set when upstream changed the message content in a way that
	// left it unknown (perMessage mode only).
	lost bool
}

// CodeUpstreamContentReplaced reports that upstream replaced text that was
// already delivered to the client.
const CodeUpstreamContentReplaced = "upstream_content_replaced"

// NewProcessor creates a processor for one request.
func NewProcessor(opts ProcessorOptions) *Processor {
	p := &Processor{opts: opts, refs: map[string]citeRef{}}
	p.ui = uiCleaner{refs: p.refs}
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
		p.action = opts.Request.Protocol == ProtocolAction
		p.perMessage = opts.Request.BufferedTools()
		p.recordOnly = p.perMessage
	}
	return p
}

// Committed reports whether the first output was released. Before that every
// failure is returned as a function error; afterwards as an in-stream error.
func (p *Processor) Committed() bool { return p.committed }

// StreamLimited reports whether the stream ended with the in-stream account
// usage limit.
func (p *Processor) StreamLimited() bool { return p.streamErr != nil && p.streamErr.UsageLimit }

// Produced reports whether the reply produced any visible content or call
// (released or still buffered). Text that leaves nothing visible after UI
// cleaning (whitespace only, removed UI tags) and echo messages do not count,
// so such a reply can still refund its send.
func (p *Processor) Produced() bool {
	return p.committed || p.delivered || p.visible || p.calls > 0 || p.pendingVisible()
}

// pendingVisible reports whether a recorded (non-echo) message text, possibly
// still held by the buffered stages, has visible content after UI cleaning. A
// lost message counts as visible: its content is unknown.
func (p *Processor) pendingVisible() bool {
	toolCall := p.opts.Request != nil && p.opts.Request.Protocol == ProtocolToolCall
	for i := range p.texts {
		if p.texts[i].lost {
			return true
		}
		raw := p.texts[i].text.String()
		if strings.TrimSpace(raw) == "" {
			continue
		}
		// The attempt's search references render a resolvable navigation
		// list as visible links, as the delivered text would show it.
		// In the ToolCall protocol the tool segmenter discards an
		// unterminated marker before the cleaner sees it.
		c := uiCleaner{codeFence: fenceMarker(raw), refs: p.refs, dropUnclosed: toolCall}
		if strings.TrimSpace(c.Push(raw)+c.Flush()) != "" {
			return true
		}
	}
	return false
}

// Handle processes one decoded event. It returns the operations released for
// delivery and whether reading should stop (upstream done, stream error, stop
// or budget reached).
func (p *Processor) Handle(ev Event) ([]Op, bool) {
	if p.finished {
		return nil, true
	}
	switch ev.Kind {
	case EventNewAssistantMessage:
		if p.perMessage && p.reopenMessage(ev) {
			break
		}
		p.curID = ev.MsgID
		p.curSlug = ev.Slug
		p.curPhase = channelPhase(ev.Channel)
		p.curStarted = false
		p.curRaw.Reset()
		p.curEchoHit = false
		_, p.curEcho = p.historyIDs()[ev.MsgID]
		if p.curEcho {
			p.counters.EchoMessagesDropped++
		} else if p.perMessage {
			p.order = append(p.order, messageRef{id: ev.MsgID, slug: ev.Slug, phase: p.curPhase})
		}
	case EventTextDelta:
		if p.perMessage && ev.MsgID != p.curID {
			p.applyEarlierText(ev)
			break
		}
		if p.curEcho || ev.Text == "" {
			break
		}
		text := ev.Text
		if !p.curStarted {
			p.curStarted = true
			if p.anyText && !p.reasoned && p.separatorNeeded() {
				text = "\n\n" + text
			}
			p.anyText, p.reasoned = true, false
			p.texts = append(p.texts, messageText{id: p.curID, slug: p.curSlug, phase: p.curPhase})
		}
		p.texts[len(p.texts)-1].text.WriteString(ev.Text)
		p.observeEcho(ev.Text)
		p.feed(text)
	case EventReplaceText:
		if p.perMessage && ev.MsgID != p.curID {
			p.applyEarlierText(ev)
			break
		}
		if p.curEcho || ev.MsgID != p.curID {
			break
		}
		p.replaceCurrent(ev.Text)
	case EventMessageSlug:
		if p.curEcho || ev.MsgID != p.curID {
			break
		}
		p.updateSlug(ev.Slug)
	case EventFinalText:
		if p.perMessage {
			p.setFinalText(ev)
		}
	case EventBuiltinToolCall:
		p.counters.BuiltinToolCalls++
		p.noteBuiltin(ev.MsgID)
	case EventReasoning, EventReasoningSeen:
		p.reasoningEvent(ev)
	case EventSearchRefs:
		for key, ref := range ev.Refs {
			p.refs[key] = ref
		}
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
	return p.release(false), p.finished
}

// replaceCurrent applies a full replacement of the current message text.
// Before any operation was delivered the output is rebuilt from the raw
// message texts; afterwards the request fails, because delivered text cannot
// be taken back and must not end in a success terminal.
func (p *Processor) replaceCurrent(text string) {
	if p.delivered {
		p.streamErr = &Event{Kind: EventStreamError, MsgID: p.curID, Code: CodeUpstreamContentReplaced, Message: "upstream replaced already delivered text"}
		p.finished = true
		return
	}
	if p.curStarted {
		p.texts = p.texts[:len(p.texts)-1]
	}
	p.curStarted = text != ""
	if p.curStarted {
		p.texts = append(p.texts, messageText{id: p.curID, slug: p.curSlug, phase: p.curPhase})
		p.texts[len(p.texts)-1].text.WriteString(text)
	}
	p.curRaw.Reset()
	p.curRaw.WriteString(text)

	// Reset the pipeline and replay every message from scratch, with the
	// reasoning entries at their places.
	curID, curSlug, curPhase := p.curID, p.curSlug, p.curPhase
	p.resetPipeline()
	p.anyText = len(p.texts) > 0
	next := 0
	for i := range p.texts {
		if p.proxyEnd != EndNone {
			break
		}
		reasoned := p.emitTimelineBefore(&next, i)
		p.curID, p.curSlug, p.curPhase = p.texts[i].id, p.texts[i].slug, p.texts[i].phase
		replay := p.texts[i].text.String()
		if i > 0 && !reasoned && p.separatorNeeded() {
			replay = "\n\n" + replay
		}
		p.feed(replay)
	}
	p.curID, p.curSlug, p.curPhase = curID, curSlug, curPhase
	p.reasoned = p.proxyEnd == EndNone && p.emitTimelineBefore(&next, len(p.texts))
}

// resetPipeline clears the output pipeline state so the recorded message
// texts can be replayed from scratch.
func (p *Processor) resetPipeline() {
	p.seg = toolSegmenter{}
	p.ui = uiCleaner{refs: p.refs}
	p.queue = nil
	p.tail.Reset()
	p.committed = false
	p.stopHold = ""
	p.resetBudget()
	p.budgetPrior = 0
	p.visible, p.invalid = false, false
	p.textOpen = false
	p.calls = 0
	p.visSlug, p.visSlugSet, p.callSlug = "", false, ""
	p.visMsg, p.callMsg = "", ""
	p.counters.MalformedToolCall = 0
	p.counters.ExtraToolCallDropped = 0
	p.counters.UITagsRemoved = 0
	p.counters.UITags, p.counters.UnknownTags = nil, nil
}

// replayFinalTexts runs the final text of each visible message, in creation
// order, through the output pipeline (buffered <tool_call> mode), so calls
// that upstream withdrew or replaced before the end are never delivered. It
// stops at a message whose content is unknown and marks lostTail.
func (p *Processor) replayFinalTexts() {
	p.recordOnly = false
	p.resetPipeline()
	first := true
	for i := range p.texts {
		if p.proxyEnd != EndNone {
			break
		}
		if p.texts[i].lost {
			p.lostTail = true
			break
		}
		text := p.texts[i].text.String()
		if text == "" {
			continue
		}
		reasoned := p.emitTimelineBefore(&p.timelineNext, p.orderIndex(p.texts[i].id))
		p.curID, p.curSlug, p.curPhase = p.texts[i].id, p.texts[i].slug, p.texts[i].phase
		if !first && !reasoned && p.separatorNeeded() {
			text = "\n\n" + text
		}
		first = false
		p.feed(text)
	}
}

// setFinalText records the final content of a visible message in perMessage
// mode (EventFinalText), so the reply is decided on what upstream left in each
// message rather than on the accumulated deltas.
func (p *Processor) setFinalText(ev Event) {
	if _, echo := p.historyIDs()[ev.MsgID]; echo {
		return
	}
	for i := len(p.texts) - 1; i >= 0; i-- {
		if p.texts[i].id == ev.MsgID {
			p.texts[i].text.Reset()
			p.texts[i].text.WriteString(ev.Text)
			p.texts[i].lost = ev.Lost
			return
		}
	}
	if ev.Text == "" && !ev.Lost {
		return
	}
	if ev.MsgID != p.curID {
		i := p.insertText(ev.MsgID)
		p.texts[i].text.WriteString(ev.Text)
		p.texts[i].lost = ev.Lost
		return
	}
	mt := messageText{id: ev.MsgID, lost: ev.Lost, slug: p.curSlug, phase: p.curPhase}
	p.curStarted = true
	p.anyText = true
	mt.text.WriteString(ev.Text)
	p.texts = append(p.texts, mt)
}

// textBuf is a message text buffer that stays valid when the messageText
// holding it is copied (append growth, slice rebuilds, value appends): the
// builder lives behind a pointer, so no strings.Builder is ever copied by
// value after it was written. The zero value is an empty buffer.
type textBuf struct {
	b *strings.Builder
}

func (t *textBuf) WriteString(s string) {
	if t.b == nil {
		t.b = new(strings.Builder)
	}
	t.b.WriteString(s)
}

func (t *textBuf) String() string {
	if t.b == nil {
		return ""
	}
	return t.b.String()
}

func (t *textBuf) Reset() {
	if t.b != nil {
		t.b.Reset()
	}
}

// reopenMessage handles a full snapshot of a visible message that was
// already registered (ACTION mode): the decoder reports it as a new message
// when another message came in between, and its following text is the
// message's complete content again. The message keeps its creation order and
// its text is replaced in place instead of being registered a second time.
func (p *Processor) reopenMessage(ev Event) bool {
	if ev.MsgID == "" {
		return false
	}
	if _, echo := p.historyIDs()[ev.MsgID]; echo {
		return false
	}
	k := p.orderIndex(ev.MsgID)
	if k < 0 {
		return false
	}
	if ev.Slug != "" {
		p.order[k].slug = ev.Slug
		if ev.MsgID == p.curID {
			p.curSlug = ev.Slug
		}
	}
	for i := range p.texts {
		if p.texts[i].id == ev.MsgID {
			p.texts[i].text.Reset()
			p.texts[i].lost = false
			if ev.Slug != "" {
				p.texts[i].slug = ev.Slug
			}
		}
	}
	return true
}

// applyEarlierText applies a text delta or replacement addressed to a
// visible message other than the current one (ACTION mode): the decoder can
// switch back to an earlier message index, and its text must stay in that
// message's entry so the reply is decided on each message's final text.
func (p *Processor) applyEarlierText(ev Event) {
	if _, echo := p.historyIDs()[ev.MsgID]; echo {
		return
	}
	i := -1
	for j := len(p.texts) - 1; j >= 0; j-- {
		if p.texts[j].id == ev.MsgID {
			i = j
			break
		}
	}
	if i < 0 {
		if ev.Text == "" {
			return
		}
		i = p.insertText(ev.MsgID)
	}
	if ev.Kind == EventReplaceText {
		p.texts[i].text.Reset()
	}
	p.texts[i].text.WriteString(ev.Text)
}

// insertText adds an empty entry for a message that is not the current one,
// placed by message creation order, and returns its index. The current
// message is always the latest created, so its entry stays last.
func (p *Processor) insertText(id string) int {
	pos, slug, phase := -1, "", ""
	for k, ref := range p.order {
		if ref.id == id {
			pos, slug, phase = k, ref.slug, ref.phase
			break
		}
	}
	at := len(p.texts)
	if p.curStarted && at > 0 {
		at-- // keep the current message's entry last
	}
	if pos >= 0 {
		for j := range p.texts {
			if p.orderIndex(p.texts[j].id) > pos {
				at = j
				break
			}
		}
	}
	p.texts = append(p.texts, messageText{})
	copy(p.texts[at+1:], p.texts[at:])
	p.texts[at] = messageText{id: id, slug: slug, phase: phase}
	return at
}

// orderIndex returns the creation position of a message (-1 when unknown).
func (p *Processor) orderIndex(id string) int {
	for k, ref := range p.order {
		if ref.id == id {
			return k
		}
	}
	return -1
}

// updateSlug applies a model slug that a later snapshot of the current
// message carried: text and calls of this message, delivered or still held,
// report the latest slug.
func (p *Processor) updateSlug(slug string) {
	p.curSlug = slug
	if p.curStarted {
		p.texts[len(p.texts)-1].slug = slug
	}
	if p.visSlugSet && p.visMsg == p.curID {
		p.visSlug = slug
	}
	if p.calls > 0 && p.callMsg == p.curID {
		p.callSlug = slug
	}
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
	if p.recordOnly {
		// Buffered tool replies are only recorded (p.texts) until Finish.
		return
	}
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
		if p.proxyEnd != EndNone {
			return
		}
		if !p.tools.Parallel && p.calls >= 1 {
			p.flushStop()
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
			// The segment falls back to text: the stop matcher keeps its held
			// tail, so a stop sequence spanning it and this text still matches.
			p.emitText(seg.text)
			return
		}
		// Only a valid call is a tool boundary that settles the stop tail and
		// the held budget text.
		p.flushStop()
		p.flushBudget()
		if p.proxyEnd != EndNone {
			return
		}
		p.calls++
		p.callSlug, p.callMsg = p.curSlug, p.curID
		p.committed = true
		p.flushTail()
		p.queue = append(p.queue, Op{Kind: OpCall, Call: call})
		p.textOpen = false
	}
}

// separatorNeeded reports whether the previous upstream message left text in
// the still open output message item (R2-2): delivered or still held by the
// tool segmenter (outside a call) or the UI cleaner, including the text its
// output shaper holds (a possible citation label line, trailing whitespace).
// After a message that produced only calls, or after an item boundary, no
// separator is inserted.
func (p *Processor) separatorNeeded() bool {
	return p.textOpen || (p.seg.state == stText && !p.seg.skipMarker && p.seg.pending != "") || (p.ui.pending != "" && !p.ui.skipMarker) || p.ui.shape.holds()
}

func (p *Processor) flushUI() {
	p.emitClean(p.ui.Flush())
}

// emitClean records visible text after UI cleaning and passes it on.
func (p *Processor) emitClean(s string) {
	p.counters.UITagsRemoved = p.ui.Removed
	p.counters.UITags, p.counters.UnknownTags = p.ui.Tags, p.ui.Unknown
	p.emitText(s)
}

// emitText runs the stop stage, then the budget stage.
func (p *Processor) emitText(s string) {
	if s == "" || p.proxyEnd != EndNone {
		return
	}
	p.textOpen = true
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
		p.flushBudget()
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

// budgetCount counts tokens for the output budget stage (a variable so tests
// can measure the tokenizer work).
var budgetCount = CountTokens

func (p *Processor) budgetLimit() int {
	if p.opts.Request == nil {
		return 0
	}
	return p.opts.Request.MaxOutputTokens
}

// budget applies max_output_tokens to the delivered text. The result equals
// truncating the full text with one o200k encoding, while each byte is
// tokenized about once:
//   - o200k splits text into pieces with a regular expression and encodes each
//     piece on its own, so tokens before a piece boundary that later text
//     cannot move (stableBoundary) are final and counted once;
//   - every token starts at a distinct byte, so text after that boundary is
//     delivered while the final tokens plus its byte length stay within the
//     budget; the rest is held until it is decided.
func (p *Processor) budget(s string) {
	if s == "" || p.proxyEnd != EndNone {
		return
	}
	limit := p.budgetLimit()
	if limit <= 0 {
		p.out(s)
		return
	}
	p.budgetText.WriteString(s)
	p.advanceBudget(limit, false)
}

// flushBudget decides the held text once no more text follows it: at the end
// of the stream, a stop sequence or a tool call (a hard boundary).
func (p *Processor) flushBudget() {
	limit := p.budgetLimit()
	if limit <= 0 || p.proxyEnd != EndNone {
		return
	}
	p.advanceBudget(limit, true)
	if p.proxyEnd == EndNone {
		p.budgetPrior += p.budgetTokens
		p.resetBudget()
	}
}

func (p *Processor) resetBudget() {
	p.budgetText.Reset()
	p.budgetSent, p.budgetBase, p.budgetTokens, p.budgetScan = 0, 0, 0, 0
}

func (p *Processor) advanceBudget(limit int, final bool) {
	all := p.budgetText.String()
	remaining := limit - p.budgetPrior
	if len(all) <= remaining {
		// Fewer bytes than tokens left: the text fits whatever follows.
		p.sendBudget(all, len(all))
		if final {
			p.budgetTokens = p.countBudget(all, len(all))
		}
		return
	}
	if b := lastStableBoundary(all, p.budgetScan, p.budgetBase); b > p.budgetBase {
		n, errCount := budgetCount(all[p.budgetBase:b])
		if errCount != nil {
			p.sendBudget(all, len(all))
			return
		}
		p.budgetTokens += n
		p.budgetBase = b
	}
	// A long run without a stable boundary advances at the same forced
	// segment cuts CountTokens uses, so the held tail stays bounded.
	for len(all)-p.budgetBase > maxTokenSegment {
		cut := p.budgetBase + nextSegmentCut(all[p.budgetBase:])
		n, errCount := budgetCount(all[p.budgetBase:cut])
		if errCount != nil {
			p.sendBudget(all, len(all))
			return
		}
		p.budgetTokens += n
		p.budgetBase = cut
	}
	p.budgetScan = len(all)
	if final {
		n, errCount := budgetCount(all[p.budgetBase:])
		if errCount != nil {
			p.sendBudget(all, len(all))
			return
		}
		p.budgetTokens += n
		p.budgetBase = len(all)
		if p.budgetTokens > remaining {
			p.truncateBudget(all, remaining)
			return
		}
		p.sendBudget(all, len(all))
		return
	}
	if p.budgetTokens > remaining {
		// The budget ends inside the final pieces.
		p.truncateBudget(all[:p.budgetBase], remaining)
		return
	}
	q := p.budgetBase + remaining - p.budgetTokens
	if q > len(all) {
		q = len(all)
	}
	for q > p.budgetSent && q < len(all) && !utf8.RuneStart(all[q]) {
		q--
	}
	p.sendBudget(all, q)
}

// countBudget counts the tokens of all[:end] (0 on error).
func (p *Processor) countBudget(all string, end int) int {
	n, errCount := budgetCount(all[:end])
	if errCount != nil {
		return 0
	}
	return n
}

// sendBudget delivers all[budgetSent:end].
func (p *Processor) sendBudget(all string, end int) {
	if end > p.budgetSent {
		chunk := all[p.budgetSent:end]
		p.budgetSent = end
		p.out(chunk)
	}
}

// truncateBudget delivers the first n tokens of text (a prefix whose
// encoding is final) and ends the stream on the budget.
func (p *Processor) truncateBudget(text string, n int) {
	truncated, errTruncate := truncateToTokens(text, n)
	sent := p.budgetText.String()[:p.budgetSent]
	if errTruncate == nil && strings.HasPrefix(truncated, sent) {
		p.out(truncated[len(sent):])
	}
	p.end(EndProxyBudget)
}

// lastStableBoundary returns the last stable piece boundary b with
// base < b < len(s), examining positions from from on (base if none).
func lastStableBoundary(s string, from, base int) int {
	last := base
	b := from
	if b <= base {
		b = base + 1
	}
	for b < len(s) && !utf8.RuneStart(s[b]) {
		b++
	}
	for b < len(s) {
		r, size := utf8.DecodeRuneInString(s[b:])
		if r == utf8.RuneError && size <= 1 {
			break
		}
		prev, _ := utf8.DecodeLastRuneInString(s[:b])
		if stableBoundary(prev, r) {
			last = b
		}
		b += size
	}
	return last
}

// stableBoundary reports whether a position between rune prev and rune next
// is always an o200k piece boundary, whatever text follows next, and no piece
// before it depends on text after next. The o200k split pattern is
//
//	[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]*[\p{Ll}\p{Lm}\p{Lo}\p{M}]+(?i:'s|'t|'re|'ve|'m|'ll|'d)?|
//	[^\r\n\p{L}\p{N}]?[\p{Lu}\p{Lt}\p{Lm}\p{Lo}\p{M}]+[\p{Ll}\p{Lm}\p{Lo}\p{M}]*(?i:'s|'t|'re|'ve|'m|'ll|'d)?|
//	\p{N}{1,3}| ?[^\s\p{L}\p{N}]+[\r\n/]*|\s*[\r\n]+|\s+(?!\S)|\s+
//
// with no look-behind, and a space can only be the first character of a
// non-whitespace piece. The boundaries used are:
//   - a space or tab after a non-whitespace rune;
//   - a non-whitespace rune other than '/' after a newline;
//   - after a letter, a rune that is not whitespace, a letter, a number, a
//     mark or an apostrophe (it cannot extend a letter piece).
func stableBoundary(prev, next rune) bool {
	switch {
	case next == ' ' || next == '\t':
		return !unicode.IsSpace(prev)
	case unicode.IsSpace(next):
		return false
	case prev == '\n':
		return next != '/'
	case unicode.IsLetter(prev):
		return !unicode.IsLetter(next) && !unicode.IsNumber(next) && !unicode.IsMark(next) && next != '\''
	}
	return false
}

func (p *Processor) out(s string) {
	if s == "" {
		return
	}
	if strings.TrimSpace(s) != "" {
		p.visible = true
		p.visSlug, p.visMsg = p.curSlug, p.curID
		p.visSlugSet = true
	}
	if p.tail.Len() == 0 {
		p.tailPhase = p.curPhase
	}
	p.tail.WriteString(s)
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

// flushTail materializes the accumulated tail text as one OpText.
func (p *Processor) flushTail() {
	if p.tail.Len() == 0 {
		return
	}
	p.queue = append(p.queue, Op{Kind: OpText, Text: p.tail.String(), Phase: p.tailPhase})
	p.tail.Reset()
}

func (p *Processor) release(final bool) []Op {
	if !p.committed || (p.opts.Buffered && !final) {
		return nil
	}
	p.flushTail()
	if len(p.queue) == 0 {
		return nil
	}
	ops := p.queue
	p.queue = nil
	p.delivered = true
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
		outcome.StreamLimit = p.streamErr.UsageLimit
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
		if p.action {
			return p.finishAction(outcome)
		}
		if p.recordOnly {
			p.replayFinalTexts()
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
		p.flushBudget()
		if p.perMessage && p.proxyEnd == EndNone {
			// Reasoning after the last replayed message follows its text.
			p.emitTimelineBefore(&p.timelineNext, len(p.order))
		}
	}
	outcome.Counters = p.counters
	end := p.proxyEnd
	if end == EndNone {
		end = EndUpstreamComplete
	}
	outcome.End = end
	outcome.Incomplete = end == EndProxyBudget
	outcome.ToolCalls = p.calls

	if errBuffered := p.finishBufferedToolCall(); errBuffered != nil {
		return nil, outcome, errBuffered
	}
	if p.forced && !p.committed {
		if p.visible || p.invalid {
			return nil, outcome, NewToolProtocolError(p.opts.GatewayStatus, "the forced tool choice was not satisfied")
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
	return p.release(true), outcome, nil
}

// finishBufferedToolCall decides a complete <tool_call> reply of the
// buffered tool mode without a valid call: on the retry (ActionFinal) it
// fails, otherwise a give-up reply (the model claims the client functions
// are unavailable while work is pending) asks for the fallback. A forced
// choice (required or a specific function) takes the same fallback; its
// requirement still holds on the retry, where only a valid allowed call
// succeeds. Other forced failures keep their own errors.
func (p *Processor) finishBufferedToolCall() error {
	req := p.opts.Request
	if req == nil || req.Protocol != ProtocolToolCall || !req.BufferedTools() || p.calls > 0 {
		return nil
	}
	if p.opts.ActionFinal {
		p.committed = false
		return NewToolProtocolError(p.opts.GatewayStatus, "the retry reply did not call a function")
	}
	if p.lostTail {
		// Unknown content may hold the call: the reply needs the fallback,
		// and only the reminder, since the unknown part may be a give-up.
		p.committed = false
		return &actionUnresolvedError{reason: "upstream changed a reply message in an unsupported way", noRewrite: true}
	}
	if p.proxyEnd.ProxyEnded() {
		// A stop sequence or the output budget already ended the reply: the
		// delivered text is its result, and text past the cut never decides
		// a retry.
		return nil
	}
	if req.givesUp(p.decisionText()) {
		p.committed = false
		return &actionUnresolvedError{reason: "the reply claimed the client functions are unavailable or only announced a step", noRewrite: true}
	}
	return nil
}

// decisionText joins the reply's message texts in the minimal marker form
// the decisions see (R2-4): search reference titles, URLs and navigation
// lists never change a give-up or announce-only decision.
func (p *Processor) decisionText() string {
	var parts []string
	for i := range p.texts {
		if p.texts[i].lost {
			break
		}
		raw := p.texts[i].text.String()
		c := uiCleaner{codeFence: fenceMarker(raw), decision: true}
		if text := c.Push(raw) + c.Flush(); strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	return strings.Join(parts, "\n\n")
}

// cleanActionTexts returns the message texts after UI cleaning (a fresh
// cleaner per message, flushed at its end), as the output path would show
// them, and records the cleaner counters. Messages from a lost one on are
// kept as they are: decideAction stops there.
func (p *Processor) cleanActionTexts() []messageText {
	out := make([]messageText, len(p.texts))
	for i := range p.texts {
		out[i].id, out[i].slug, out[i].lost, out[i].phase = p.texts[i].id, p.texts[i].slug, p.texts[i].lost, p.texts[i].phase
		if p.texts[i].lost {
			continue
		}
		raw := p.texts[i].text.String()
		// The whole message is known here: a <CodeBlock> fence longer than
		// any backtick run in it keeps every example inside the component
		// out of ParseActions (an inner ``` cannot close it).
		c := uiCleaner{codeFence: fenceMarker(raw), decision: true}
		out[i].text.WriteString(c.Push(raw))
		out[i].text.WriteString(c.Flush())
		p.counters.UITagsRemoved += c.Removed
		mergeTagCounts(&p.counters.UITags, c.Tags, 0)
		mergeTagCounts(&p.counters.UnknownTags, c.Unknown, maxUnknownTagNames)
	}
	return out
}

// mergeTagCounts adds the counts of src to *dst, keeping at most limit
// distinct names (0 = no limit).
func mergeTagCounts(dst *map[string]int, src map[string]int, limit int) {
	for name, n := range src {
		if *dst == nil {
			*dst = map[string]int{}
		}
		if _, ok := (*dst)[name]; !ok && limit > 0 && len(*dst) >= limit {
			continue
		}
		(*dst)[name] += n
	}
}

// actionPart is one delivered text of an ACTION reply and the index of the
// message it came from.
type actionPart struct {
	msg  int
	text string
}

// actionPlainParts returns the delivered text of each visible message of an
// ACTION reply without an action or a final answer (headers stripped, search
// references rendered), up to the first message with unknown content.
func (p *Processor) actionPlainParts(texts []messageText) []actionPart {
	terminal := p.opts.Request.Terminal
	var parts []actionPart
	for i := range texts {
		if texts[i].lost {
			break
		}
		// Emptiness is decided on the displayed text: a message that is only
		// a resolvable navlist is empty in the decision form (R2-4).
		text := texts[i].text.String()
		if i < len(p.texts) {
			raw := p.texts[i].text.String()
			c := uiCleaner{codeFence: fenceMarker(raw), refs: p.refs}
			text = c.Push(raw) + c.Flush()
		}
		text = stripActionHeaders(text, terminal)
		if strings.TrimSpace(text) == "" {
			continue
		}
		parts = append(parts, actionPart{msg: i, text: text})
	}
	return parts
}

// knownActionText joins the text of the reply messages before the first one
// with unknown content.
func knownActionText(texts []messageText) string {
	var parts []string
	for i := range texts {
		if texts[i].lost {
			break
		}
		if raw := texts[i].text.String(); strings.TrimSpace(raw) != "" {
			parts = append(parts, raw)
		}
	}
	return strings.Join(parts, "\n\n")
}

// finishAction decides the result of a complete ACTION reply (D2): one call
// for the first valid action, the final or plain text, or the fallback
// request. UI cleaning and the output budget apply to the final text only.
func (p *Processor) finishAction(outcome *Outcome) ([]Op, *Outcome, error) {
	outcome.End = EndUpstreamComplete
	// The reply is decided on the UI-cleaned text the client would see, so
	// an action shown inside a <CodeBlock> component (a fence after
	// cleaning) is an example, not a call.
	texts := p.cleanActionTexts()
	d := decideAction(texts, p.tools, p.opts.Request.Terminal, p.counters.BuiltinToolCalls, p.opts.NewCallID, p.opts.Request.ParallelActions)
	p.counters.MalformedToolCall += d.malformed
	p.counters.ExtraToolCallDropped += d.extra
	outcome.Counters = p.counters
	if n := len(texts); n > 0 {
		outcome.ModelSlug = texts[n-1].slug
	}
	if d.call != nil {
		outcome.ModelSlug = texts[d.callMsg].slug
		outcome.ModelUnknown = outcome.ModelSlug == ""
		calls := []Op{{Kind: OpCall, Call: d.call}}
		for _, call := range d.more {
			calls = append(calls, Op{Kind: OpCall, Call: call})
		}
		outcome.ToolCalls = len(calls)
		p.calls = len(calls)
		p.committed = true
		p.delivered = true
		return p.placeAt(p.orderIndex(texts[d.callMsg].id), calls...), outcome, nil
	}
	outcome.ModelUnknown = outcome.ModelSlug == ""
	if p.opts.ActionFinal {
		// The request already entered the fallback (D13): only a valid
		// call succeeds; text, a final marker or nothing is a failure.
		reason := d.reason
		if reason == "" {
			reason = "the retry reply did not contain a valid ACTION"
		}
		return nil, outcome, NewToolProtocolError(p.opts.GatewayStatus, reason)
	}
	if d.unresolved {
		// A give-up or announce-only reply (§4.5 #6, D14) or one with
		// unknown content goes to the reminder even when it also ran a
		// built-in command: that command is never rewritten.
		noRewrite := d.lost || p.opts.Request.givesUp(stripActionHeaders(knownActionText(texts), p.opts.Request.Terminal))
		return nil, outcome, &actionUnresolvedError{reason: d.reason, noRewrite: noRewrite}
	}
	// Protocol headers never reach the client as text (§4.5 (c)).
	d.text = stripActionHeaders(d.text, p.opts.Request.Terminal)
	if p.opts.Request.givesUp(d.text) {
		// A give-up or an announce-only reply is a reply without a valid
		// action (§4.5 #6, D14).
		return nil, outcome, &actionUnresolvedError{reason: "the reply claimed the actions are unavailable or only announced a step", noRewrite: true}
	}
	// The delivered parts: the final answer of a terminal action, or each
	// plain message at its own timeline position (R2-0) so its phase and the
	// reasoning between messages keep their order.
	var parts []actionPart
	if d.textMsg >= 0 {
		// Search references only change the delivered text (R2-4): the
		// decision above saw the markers in their minimal form.
		parts = []actionPart{{msg: d.textMsg, text: p.displayActionText(d, d.text)}}
	} else {
		parts = p.actionPlainParts(texts)
	}
	if len(parts) == 0 {
		if n := len(texts); n > 0 {
			p.curID, p.curSlug, p.curPhase = texts[n-1].id, texts[n-1].slug, texts[n-1].phase
		}
	}
	// The final text is already UI-cleaned; it runs through the stop and
	// budget stages. Reasoning keeps its place around the source messages.
	p.committed = true
	p.recordOnly = false
	next := 0
	for k, part := range parts {
		reasoned := p.emitTimelineBefore(&next, p.orderIndex(texts[part.msg].id))
		if p.proxyEnd != EndNone {
			break
		}
		p.curID, p.curSlug, p.curPhase = texts[part.msg].id, texts[part.msg].slug, texts[part.msg].phase
		text := part.text
		if k > 0 && !reasoned {
			text = "\n\n" + text
		}
		p.emitText(text)
		if p.proxyEnd != EndNone {
			break
		}
	}
	p.flushStop()
	p.flushBudget()
	if p.proxyEnd == EndNone {
		p.emitTimelineBefore(&next, len(p.order))
	}
	outcome.Counters = p.counters
	if !p.visible {
		p.committed = false
		return nil, outcome, NewEmptyResponse(p.opts.GatewayStatus, p.counters.BuiltinToolCalls > 0)
	}
	end := p.proxyEnd
	if end == EndNone {
		end = EndUpstreamComplete
	}
	outcome.End = end
	outcome.Incomplete = end == EndProxyBudget
	outcome.ModelSlug = p.visSlug
	outcome.ModelUnknown = outcome.ModelSlug == ""
	return p.release(true), outcome, nil
}
