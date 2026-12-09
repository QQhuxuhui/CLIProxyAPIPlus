package webtext

import (
	"encoding/json"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// codeState tracks Markdown fenced code blocks and `inline code` so markup
// inside code is kept. A fence is a run of >= 3 backticks or tildes at the
// start of a line, indented at most 3 columns relative to the content start of
// its container (tabs advance to the next multiple of 4 columns); with 4 or
// more columns the line is an indented code line or fence content, as in
// CommonMark. A fence closes only at the start of a line with a run of the same
// character at least as long as the opener, indented at most 3 columns relative
// to the content start of the opener's container, and followed only by spaces
// or tabs up to the end of the line; that candidate is held until the line
// ends, so the decision is streaming-safe.
// An inline code span opened by a run of N backticks closes only on a run of
// exactly N backticks (CommonMark). Like a CommonMark code span it may continue
// over single line breaks within a paragraph; a paragraph break (a blank or
// whitespace-only line) ends it, so an unmatched backtick stays literal text
// for later paragraphs, and a fence at line start interrupts it. The state
// persists across streaming chunks.
//
// Outside code, a backslash escapes the next character (CommonMark): a backtick
// or tilde preceded by an odd number of backslashes is a literal character and
// opens or closes no span or fence. Inside code spans and fences backslashes
// are literal. The backslash parity persists across streaming chunks.
//
// Blockquote markers ('>' plus one optional following space or tab column,
// possibly nested) before the first other character of a line are a container
// prefix: a fence may open or close after them, and a line with only the
// prefix and whitespace is blank. A fence closes only on a line with the same
// quote depth as its opener; a line with fewer markers ends the blockquote and
// with it the fence. Within a fence, a '>' beyond the opener's depth is content.
//
// Outside a fence, list item markers in the line prefix ("-", "*" or "+", or
// 1-9 digits followed by "." or ")", each followed by a space or tab and
// indented at most 3 columns relative to the enclosing content) are a container
// prefix too, alone or combined with blockquote markers. A list item's content
// starts after the marker and 1-4 columns of whitespace (one column when the
// whitespace is wider or the item is empty). Open list items are remembered
// across lines (per quote depth): a non-blank line indented less than an item's
// content start ends that item, so later lines and fences are measured against
// the innermost item that continues. A non-blank line inside a fence indented
// less than the content start of the fence's list item ends the item and with
// it the fence. Lazy paragraph continuation is not modelled.
//
// Outside a fence, a line whose content starts 4 or more columns right of its
// container's content start is an indented code line unless it continues a
// paragraph (the previous line was a non-blank paragraph line): the whole line
// is code. Consecutive such lines, with blank lines between them, form an
// indented code block; a non-blank line indented less than 4 columns ends it.
// ATX headings, thematic breaks and setext heading underlines are single-line
// blocks that leave no open paragraph, so an indented line after them is code;
// a thematic break also ends the list items opened on its line.
type codeState struct {
	fenceChar byte // 0 = not in a fence
	fenceLen  int
	// fenceQuote is the blockquote depth of the line that opened the fence.
	fenceQuote int
	// fenceBase is the content offset (columns after the blockquote content
	// start) of the list item containing the fence (0 = none).
	fenceBase int
	// quote counts the blockquote markers in the current line prefix.
	quote int
	// openLine is true while still on the line that opened a backtick fence;
	// a closing backtick run there means it was an inline code span instead.
	openLine bool
	// inline is the backtick run length that opened the inline code span (0 = none).
	inline int
	// escaped is true right after an odd number of backslashes outside code:
	// the next character is literal.
	escaped bool
	// midLine is true once a non-indentation character was seen on the line.
	midLine bool
	// closing is true after a closing-fence candidate run on the current line;
	// the fence closes at the end of the line unless other text follows.
	closing bool
	// marker tracks a list item marker being read in the line prefix.
	marker listMarkerState
	// markerDigits counts the digits of an ordered list marker.
	markerDigits int
	// markerCol is the column where the current list marker started.
	markerCol int

	// col is the column of the next character in the line prefix.
	col int
	// quoteCol is the column where the innermost blockquote content starts.
	quoteCol int
	// quoteSpace is true right after a '>' marker: one following space or tab
	// column belongs to the marker.
	quoteSpace bool
	// itemPending is true after a confirmed list marker until its content start
	// is known; itemEnd is the column right after the marker.
	itemPending bool
	itemEnd     int
	// lineInd is the line's indentation relative to quoteCol; lineBase is the
	// content offset of the innermost open list item on the line.
	lineInd  int
	lineBase int
	// lists holds the content offsets (relative to the blockquote content
	// start) of the open list items at quote depth listsQuote.
	lists      []int
	listsQuote int

	// para is true when the previous line was a paragraph line, so a line
	// indented 4+ columns continues it instead of starting indented code.
	para bool
	// codeLine is true on an indented code line; fenceLine is true on a line
	// that opened, continued or closed a fence.
	codeLine  bool
	fenceLine bool

	// scan classifies the current line as an ATX heading, thematic break or
	// setext underline (indented 0-3 columns, outside a fence); see feed.
	scan lineScan
}

// lineScan is the per-line state of the single-line block classifier.
type lineScan struct {
	state   uint8 // scanNone, scanActive or scanRejected
	ind     int   // line indentation relative to the blockquote content start
	hashes  int   // leading '#' count while hScan
	heading uint8 // hScan, hYes or hNo
	brkCh   byte  // thematic break character
	brkN    int   // thematic break character count
	brkOK   bool  // only brkCh, spaces and tabs so far
	setCh   byte  // setext underline character
	setext  uint8 // setNo, setRun or setTrail
}

const (
	scanNone uint8 = iota
	scanActive
	scanRejected
)

const (
	hScan uint8 = iota
	hYes
	hNo
)

const (
	setNo uint8 = iota
	setRun
	setTrail
)

func isLineSpace(ch byte) bool { return ch == ' ' || ch == '\t' || ch == '\r' }

// startScan starts classifying the line at its first content character ch.
func (c *codeState) startScan(ch byte) {
	if c.scan.state != scanNone {
		return
	}
	c.scan.state = scanRejected
	if c.fenceChar != 0 || c.indentedAt(c.col) {
		return
	}
	c.scan = lineScan{state: scanActive, ind: c.col - c.quoteCol, heading: hScan, brkCh: ch, brkOK: ch == '-' || ch == '*' || ch == '_', setCh: ch}
	if c.para && (ch == '=' || ch == '-') {
		c.scan.setext = setRun
	}
	c.feed(ch)
}

// feed advances the single-line block classifier by one line character.
func (c *codeState) feed(ch byte) {
	s := &c.scan
	if s.heading == hScan {
		switch {
		case ch == '#' && s.hashes < 6:
			s.hashes++
		case isLineSpace(ch) && s.hashes > 0:
			s.heading = hYes
			// An ATX heading interrupts the paragraph: an inline span left open
			// by earlier lines was unmatched.
			c.inline = 0
		default:
			s.heading = hNo
		}
	}
	if s.brkOK {
		if ch == s.brkCh {
			s.brkN++
		} else if !isLineSpace(ch) {
			s.brkOK = false
		}
	}
	switch s.setext {
	case setRun:
		if isLineSpace(ch) {
			s.setext = setTrail
		} else if ch != s.setCh {
			s.setext = setNo
		}
	case setTrail:
		if !isLineSpace(ch) {
			s.setext = setNo
		}
	}
}

// listMarkerState is the progress of a list item marker in the line prefix.
type listMarkerState uint8

const (
	markerNone   listMarkerState = iota
	markerDigit                  // reading the digits of an ordered marker
	markerNeedWS                 // marker complete; a space or tab must follow
)

// listMarkerText ends an unconfirmed list marker: its characters were text.
func (c *codeState) listMarkerText() {
	if c.marker != markerNone {
		c.marker, c.markerDigits = markerNone, 0
		c.startContent(c.markerCol)
		c.closing = false
	}
}

func (c *codeState) inCode() bool { return c.fenceChar != 0 || c.inline > 0 || c.codeLine }

// isMarkRun reports whether ch starts a backtick or tilde run.
func isMarkRun(ch byte) bool { return ch == '`' || ch == '~' }

// run applies one run of n backticks or tildes.
func (c *codeState) run(ch byte, n int) {
	if c.escaped {
		// The first character of the run is escaped: it is literal text, and the
		// rest of the run (if any) is a shorter run.
		c.char(ch)
		if n > 1 {
			c.run(ch, n-1)
		}
		return
	}
	if c.scan.state == scanActive {
		for k := 0; k < n; k++ {
			c.feed(ch)
		}
	} else {
		c.scan.state = scanRejected
	}
	c.listMarkerText()
	atStart := !c.midLine
	if atStart {
		c.startContent(c.col)
	}
	if c.codeLine {
		return
	}
	if c.closing {
		// Text after a closing-fence candidate makes the line fence content.
		c.closing = false
		return
	}
	switch {
	case c.fenceChar != 0:
		if ch != c.fenceChar {
			return
		}
		if c.openLine && ch == '`' {
			// A backtick fence opener cannot be followed by backticks on its
			// line, so the opener started an inline code span instead.
			c.inline = c.fenceLen
			c.endFence()
			c.fenceLine = false
			if n == c.inline {
				c.inline = 0
			}
			return
		}
		if atStart && n >= c.fenceLen && c.quote == c.fenceQuote && c.lineInd-c.fenceBase <= 3 {
			c.closing = true
		}
	case atStart && n >= 3 && c.lineInd-c.lineBase <= 3:
		// A fence interrupts the paragraph, so an open inline span was unmatched.
		c.inline = 0
		c.fenceChar, c.fenceLen, c.openLine, c.fenceQuote, c.fenceBase = ch, n, ch == '`', c.quote, c.lineBase
		c.fenceLine = true
	case c.inline > 0:
		if ch == '`' && n == c.inline {
			c.inline = 0
		}
	case ch == '`':
		c.inline = n
	}
}

// char records one ordinary character for line-start tracking and tracks
// backslash escapes outside code.
func (c *codeState) char(ch byte) {
	c.lineChar(ch)
	c.escaped = ch == '\\' && !c.escaped && !c.inCode()
}

// lineChar records one ordinary character for line-start tracking.
func (c *codeState) lineChar(ch byte) {
	if c.scan.state == scanActive {
		c.feed(ch)
	}
	if ch == ' ' || ch == '\t' || ch == '\r' {
		if c.midLine {
			return
		}
		switch c.marker {
		case markerNeedWS:
			// The list item marker is confirmed; the prefix continues.
			c.marker, c.markerDigits = markerNone, 0
			c.itemPending, c.itemEnd = true, c.col
		case markerDigit:
			c.listMarkerText()
			return
		}
		if c.quoteSpace && ch != '\r' {
			c.quoteSpace = false
			c.quoteCol++
		}
		c.advance(ch)
		return
	}
	if c.midLine {
		c.closing = false
		return
	}
	c.quoteSpace = false
	switch c.marker {
	case markerNone:
		c.finishItem(c.col, false)
		if ch == '>' && c.fenceChar != 0 && c.quote < c.fenceQuote {
			c.quoteMarker()
			return
		}
		c.containerEnd(c.col)
		if c.fenceChar == 0 && c.indentedAt(c.col) {
			// Content indented 4+ columns: neither a blockquote nor a list marker.
			break
		}
		if c.fenceChar == 0 {
			if ch == '>' {
				c.quoteMarker()
				return
			}
			c.startScan(ch)
			if ch == '-' || ch == '*' || ch == '+' || (ch >= '0' && ch <= '9') {
				c.popLists(c.col - c.quoteCol)
				if c.col-c.quoteCol-c.listTop() <= 3 {
					c.markerCol = c.col
					c.marker, c.markerDigits = markerNeedWS, 0
					if ch >= '0' && ch <= '9' {
						c.marker, c.markerDigits = markerDigit, 1
					}
					c.col++
					return
				}
			}
		}
	case markerDigit:
		switch {
		case ch >= '0' && ch <= '9' && c.markerDigits < 9:
			c.markerDigits++
			c.col++
			return
		case ch == '.' || ch == ')':
			c.marker = markerNeedWS
			c.col++
			return
		}
		c.listMarkerText()
		return
	default:
		c.listMarkerText()
		return
	}
	c.startScan(ch)
	c.startContent(c.col)
	c.closing = false
}

// advance moves the prefix column past one whitespace byte.
func (c *codeState) advance(ch byte) {
	switch ch {
	case '\t':
		c.col = (c.col/4 + 1) * 4
	case '\r':
	default:
		c.col++
	}
}

// quoteMarker records a '>' blockquote marker at the current column.
func (c *codeState) quoteMarker() {
	c.quote++
	c.col++
	c.quoteCol = c.col
	c.quoteSpace = true
}

// finishItem pushes a confirmed list item once its content start is known:
// the first non-whitespace column after the marker, or one column after the
// marker when the whitespace is wider than 4 columns or the item is blank.
func (c *codeState) finishItem(col int, blank bool) {
	if !c.itemPending {
		return
	}
	c.itemPending = false
	content := col
	if blank || col-c.itemEnd > 4 {
		content = c.itemEnd + 1
	}
	c.lists = append(c.lists, content-c.quoteCol)
	// The item's first line starts a new block, not a paragraph continuation.
	c.para = false
}

// popLists syncs the open list items with the quote depth of the line and
// ends the items whose content starts right of ind.
func (c *codeState) popLists(ind int) {
	if c.listsQuote != c.quote {
		c.lists, c.listsQuote = c.lists[:0], c.quote
	}
	for len(c.lists) > 0 && c.lists[len(c.lists)-1] > ind {
		c.lists = c.lists[:len(c.lists)-1]
	}
}

// listTop returns the content offset of the innermost open list item at the
// current quote depth (0 = none).
func (c *codeState) listTop() int {
	if c.listsQuote != c.quote || len(c.lists) == 0 {
		return 0
	}
	return c.lists[len(c.lists)-1]
}

// containerEnd ends a fence whose container does not continue on this line:
// fewer blockquote markers than the opener, or (at the same depth) content
// indented less than the fence's list item content start.
func (c *codeState) containerEnd(col int) {
	if c.fenceChar == 0 {
		return
	}
	if c.quote < c.fenceQuote || (c.quote == c.fenceQuote && col-c.quoteCol < c.fenceBase) {
		c.endFence()
	}
}

// startContent runs at the first content character of a line, at column col.
func (c *codeState) startContent(col int) {
	c.finishItem(col, false)
	c.containerEnd(col)
	c.lineInd = col - c.quoteCol
	if c.fenceChar == 0 {
		c.popLists(c.lineInd)
	}
	c.lineBase = c.listTop()
	c.codeLine = c.fenceChar == 0 && !c.para && c.lineInd-c.lineBase >= 4
	c.fenceLine = c.fenceLine || c.fenceChar != 0
	c.midLine = true
}

// indentedAt reports, without changing the open list items, whether content at
// column col would be indented 4+ columns relative to its container's content
// start: a paragraph continuation or, outside a paragraph, indented code.
func (c *codeState) indentedAt(col int) bool {
	ind := col - c.quoteCol
	top := 0
	if c.listsQuote == c.quote {
		for i := len(c.lists) - 1; i >= 0; i-- {
			if c.lists[i] <= ind {
				top = c.lists[i]
				break
			}
		}
	}
	return ind-top >= 4
}

// settle applies the container checks that a content character at the current
// prefix column triggers, so inCode is accurate for that character before it is
// recorded with char (a line that ends a fence's container may start a call).
func (c *codeState) settle() {
	if c.midLine || c.marker != markerNone {
		return
	}
	c.finishItem(c.col, false)
	c.containerEnd(c.col)
	c.codeLine = c.fenceChar == 0 && !c.para && c.indentedAt(c.col)
}

func (c *codeState) endFence() {
	c.fenceChar, c.fenceLen, c.fenceQuote, c.fenceBase, c.openLine, c.closing = 0, 0, 0, 0, false, false
}

// newline ends a line. An inline code span continues over a soft line break
// within a paragraph but ends at every block boundary that ends the paragraph:
// a blank (whitespace-only) line, an ATX heading, thematic break or setext
// underline line, a fence line or an indented code line.
func (c *codeState) newline() {
	// An unconfirmed list marker ("-", "12.") alone on a line is text.
	c.listMarkerText()
	if c.closing {
		c.endFence()
	}
	c.para = c.midLine && !c.codeLine && !c.fenceLine
	if c.midLine && !c.para {
		c.inline = 0
	}
	if s := c.scan; s.state == scanActive {
		heading := s.heading == hYes || (s.heading == hScan && s.hashes > 0)
		thematicBreak := s.brkOK && s.brkN >= 3
		if heading || thematicBreak || s.setext != setNo {
			c.para = false
			c.inline = 0
		}
		if thematicBreak {
			// List markers read on a thematic break line opened no items.
			c.popLists(s.ind)
		}
	}
	c.scan = lineScan{}
	if !c.midLine {
		c.finishItem(c.col, true)
		// A blank line with fewer blockquote markers ends the blockquote.
		if c.fenceChar != 0 && c.quote < c.fenceQuote {
			c.endFence()
		}
		c.inline = 0
	}
	c.openLine = false
	c.escaped = false
	c.midLine = false
	c.quote = 0
	c.marker, c.markerDigits = markerNone, 0
	c.col, c.quoteCol, c.quoteSpace = 0, 0, false
	c.lineInd, c.lineBase = 0, 0
	c.codeLine, c.fenceLine = false, false
}

// markRun returns the length of the run of s[i] starting at i.
func markRun(s string, i int) int {
	n := 0
	for i+n < len(s) && s[i+n] == s[i] {
		n++
	}
	return n
}

// uiKnownTags are ChatGPT UI elements that are always removed outside code
// (fences and inline code), with or without attributes. The list comes from
// live captures of the web line (weather, stock and search answers).
var uiKnownTags = map[string]struct{}{
	"badge": {}, "title": {}, "escape": {}, "writingblock": {}, "cite": {},
	"box": {}, "text": {}, "icon": {}, "row": {}, "divider": {},
	"grid": {}, "grid-item": {}, "entity": {}, "asyncimagegroup": {}, "stockchart": {},
	"weatherlivesource": {},
}

// uiGenericTags are UI component names that are also common words or
// HTML/SVG/XML element names. They are removed only with attributes or
// inside an open UI component, never as a bare tag in prose.
var uiGenericTags = map[string]struct{}{
	"title": {}, "text": {}, "box": {}, "row": {}, "icon": {}, "divider": {},
	"grid": {}, "cite": {}, "escape": {},
}

var (
	uiTagRe     = regexp.MustCompile(`^<(/?)([A-Za-z][\w.:-]*)((?:\s+[^<>]*?)?)\s*(/?)>$`)
	uiValueAttr = regexp.MustCompile(`(?:^|\s)value\s*=\s*(?:"([^"]*)"|'([^']*)')`)
)

// maxPendingTag bounds how long an unclosed "<" is held back (bytes). UI
// components carry JSON-like attributes (image queries, citation lists), so
// the bound is larger than a plain HTML tag needs.
const maxPendingTag = 1024

// maxPendingDirective bounds how long a template directive line
// ("{#each ...}") inside a UI block is held back (bytes).
const maxPendingDirective = 4096

// uiTag is the classification of a complete "<...>" candidate.
type uiTag struct {
	// name is the lower-case tag name ("" when tag is not a tag candidate
	// or is a bare generic like List<Text>).
	name   string
	remove bool
	// bare is true for an opening tag without attributes.
	bare bool
	// known is true for a name in uiKnownTags.
	known   bool
	closing bool
	self    bool
	// replace is the visible text that replaces the tag (an <Entity value="..."/>).
	replace string
}

// classifyUITag decides whether a complete "<...>" candidate is UI markup.
// Unlike the prototype, paired unknown tags are kept to avoid deleting prose.
// A bare opening tag (no attributes, not self-closing) right after a letter,
// digit or '_' is kept as prose (List<Text>); a tag with attributes is UI
// markup wherever it starts.
func classifyUITag(tag string, prev rune) uiTag {
	m := uiTagRe.FindStringSubmatch(tag)
	if m == nil {
		return uiTag{}
	}
	closing, name, attrs, selfClose := m[1] != "", strings.ToLower(m[2]), m[3], m[4] != ""
	bare := strings.TrimSpace(attrs) == "" && !selfClose
	if !closing && bare && prev != 0 && (prev == '<' || prev == '_' || unicode.IsLetter(prev) || unicode.IsDigit(prev)) {
		return uiTag{}
	}
	out := uiTag{name: name, closing: closing, self: selfClose, bare: bare}
	if _, ok := uiKnownTags[name]; ok {
		out.remove, out.known = true, true
		if name == "entity" && !closing {
			if v := uiValueAttr.FindStringSubmatch(attrs); v != nil {
				out.replace = v[1] + v[2]
			}
		}
		return out
	}
	// Unknown tags are always kept: downstream answers carry every kind of
	// markup (XML, JSX, Vue, Android layouts, SVG...), and deleting a user's
	// tag is worse than leaving an unrecognised UI tag visible.
	return uiTag{name: name, closing: closing, self: selfClose}
}

// isUITag reports whether a complete "<...>" candidate is UI markup.
func isUITag(tag string, prev rune) bool { return classifyUITag(tag, prev).remove }

// uiCleaner removes ChatGPT UI tags from plain text outside code, holding
// back an unclosed "<" until ">", a newline or maxPendingTag bytes.
//
// ChatGPT UI components are nested blocks ("<box>" containing "<row>"
// containing "<text>"...), indented by nesting depth. Inside a removed known
// component (depth > 0) the leading indentation of each line is dropped, so
// the nested lines are not taken for an indented code block, and template
// directive lines ({#each ...}, {/each}, {#if ...}, {:else}, {/if}) are
// dropped, together with the body of an {#each} loop (its lines only hold
// placeholders such as {h.t}). A line that held only removed tags is dropped with its line break.
// A blank source line ends every open component (like an HTML block).
type uiCleaner struct {
	code    codeState
	pending string
	prev    rune
	Removed int

	// depth counts the open known UI components.
	depth int
	// lead holds the leading spaces and tabs of the current line until the
	// line's first other character decides whether they are emitted.
	lead string
	// lineContent is true once the current line emitted a non-indentation
	// character; lineTag is true when a UI tag was removed before that.
	lineContent bool
	lineTag     bool
	// skip counts the open {#each} template loops whose body lines are dropped.
	skip int
	// svgDepth counts the open <svg>, <math> and <html> elements in prose.
	// Inside them every tag is kept: their element names (title, text,
	// linearGradient, stop...) overlap with UI component names, and a model
	// answering with a raw document outside a code fence must not lose them.
	svgDepth int
	// codeBlock is true inside a <CodeBlock> component, which ChatGPT uses
	// instead of a Markdown fence; its content is emitted unchanged inside a
	// fence. codeBlockStart drops the line break right after the opening tag.
	codeBlock      bool
	codeBlockStart bool
	// codeFence is the fence written around a <CodeBlock> component ("```"
	// when empty). A caller holding the whole text sets a run longer than
	// any inside it, so the component content cannot close the fence early.
	codeFence string

	// Tags counts removed UI tags (and converted <CodeBlock> components) by
	// lower-case name; Unknown counts the names of kept tags in prose that
	// are not UI components, so operators can spot new components.
	Tags    map[string]int
	Unknown map[string]int

	// writing is true inside a ":::writing{...}" document block (sent when
	// DIL markup is off); its lines are emitted unchanged. writingMid is true
	// when the current block line was partly emitted already.
	writing    bool
	writingMid bool

	// refs are the search references of the attempt (display rendering of
	// citation markers); nil renders markers in their minimal form.
	refs map[string]citeRef
	// decision renders markers in the form the ACTION decision sees (R2-4):
	// no titles, no URLs, navlist removed; only an entity keeps its name.
	decision bool
	// dropUnclosed discards an unterminated marker up to its end character
	// or the end of the stream, as the tool segmenter does, while complete
	// markers keep their display form (the ToolCall visibility check).
	dropUnclosed bool
	// shape holds trailing horizontal whitespace and possible orphan
	// citation label lines back from the output (citations.go).
	shape outShaper
	// skipMarker is set in decision mode while the body of an unterminated
	// marker is discarded up to its end character (see
	// toolSegmenter.skipMarker).
	skipMarker bool
}

// Private-use markers ChatGPT puts in answer text when DIL markup is off:
// \ue200<type>\ue202<arg>[\ue202<arg>...]\ue201 (citations, image groups,
// entities, links, widgets).
const (
	markerStart = "\ue200"
	markerSep   = "\ue202"
	markerEnd   = "\ue201"
	// maxPendingMarker bounds how long an unclosed marker is held back.
	maxPendingMarker = 4096
	writingOpen      = ":::writing"
)

// markerText returns the visible replacement for a complete marker body
// ("<type>\ue202<args...>"): an entity's display name, a link as Markdown
// (a reference target resolved through refs), a navigation list as Markdown
// link lines (refs only), nothing for citations, images and widgets. Without
// refs the markers keep their minimal form (titles of the text itself only).
func markerText(body string, refs map[string]citeRef) string {
	parts := strings.Split(body, markerSep)
	switch parts[0] {
	case "entity":
		if len(parts) > 1 {
			var fields []any
			if json.Unmarshal([]byte(parts[1]), &fields) == nil && len(fields) > 1 {
				if name, ok := fields[1].(string); ok {
					return name
				}
			}
		}
	case "url":
		if len(parts) > 2 {
			title, target := strings.TrimSpace(parts[1]), strings.TrimSpace(parts[2])
			if isWebURL(target) {
				return markdownLink(title, target)
			}
			if ref, ok := refs[target]; ok && isWebURL(ref.URL) {
				if title == "" {
					title = ref.Title
				}
				return markdownLink(title, ref.URL)
			}
			return strings.TrimSpace(lineBreaks.Replace(title))
		}
		if len(parts) > 1 {
			return strings.TrimSpace(lineBreaks.Replace(parts[1]))
		}
	case "navlist":
		if len(parts) > 2 && len(refs) > 0 {
			return navList(parts[2], refs)
		}
	}
	return ""
}

// atLineStart reports whether nothing of the current output line was emitted
// and the scan is outside code.
func (u *uiCleaner) atLineStart() bool {
	return !u.lineContent && u.lead == "" && (u.prev == 0 || u.prev == '\n') && u.settledOutsideCode()
}

// maxUnknownTagNames bounds the distinct unknown tag names one cleaner records.
const maxUnknownTagNames = 64

func countTag(m *map[string]int, name string, limit int) {
	if name == "" {
		return
	}
	if *m == nil {
		*m = map[string]int{}
	}
	if _, ok := (*m)[name]; !ok && limit > 0 && len(*m) >= limit {
		return
	}
	(*m)[name]++
}

var codeBlockLangAttr = regexp.MustCompile(`(?i)(?:^|\s)(?:language|lang)\s*=\s*(?:"([^"]*)"|'([^']*)')`)

// codeBlockOpen reports whether tag is an opening <CodeBlock ...> tag and
// returns its language attribute.
func codeBlockOpen(tag string) (string, bool) {
	m := uiTagRe.FindStringSubmatch(tag)
	if m == nil || m[1] != "" || m[4] != "" || !strings.EqualFold(m[2], "codeblock") {
		return "", false
	}
	lang := ""
	if v := codeBlockLangAttr.FindStringSubmatch(m[3]); v != nil {
		lang = strings.TrimSpace(v[1] + v[2])
	}
	if strings.ContainsAny(lang, "`\n") {
		lang = ""
	}
	return lang, true
}

const codeBlockClose = "</codeblock>"

// heldCloseSuffix returns the length of the longest suffix of s that is a
// case-insensitive prefix of "</codeblock>".
func heldCloseSuffix(s string) int {
	for n := min(len(s), len(codeBlockClose)-1); n > 0; n-- {
		if strings.EqualFold(s[len(s)-n:], codeBlockClose[:n]) {
			return n
		}
	}
	return 0
}

// classify is classifyUITag, except that nothing inside an open <svg>
// element is ever removed.
func (u *uiCleaner) classify(tag string) uiTag {
	if u.svgDepth > 0 {
		return uiTag{}
	}
	t := classifyUITag(tag, u.prev)
	if t.remove && u.depth == 0 && (t.bare || t.closing) {
		if _, generic := uiGenericTags[t.name]; generic {
			// A generic name (title, text, box...) outside any UI component
			// and without attributes is prose or user markup: "<title> 标签".
			t = uiTag{name: t.name, closing: t.closing, self: t.self, bare: t.bare}
		}
	}
	if !t.closing {
		if t.remove {
			countTag(&u.Tags, t.name, 0)
		} else {
			countTag(&u.Unknown, t.name, maxUnknownTagNames)
		}
	}
	return t
}

// blockFence returns the fence for <CodeBlock> components.
func (u *uiCleaner) blockFence() string {
	if u.codeFence == "" {
		return "```"
	}
	return u.codeFence
}

// openCodeBlock starts a Markdown fence for a <CodeBlock> component.
func (u *uiCleaner) openCodeBlock(lang string, emit func(string)) {
	if u.prev != 0 && u.prev != '\n' {
		emit("\n")
	}
	emit(u.blockFence() + lang + "\n")
	u.codeBlock, u.codeBlockStart = true, true
	u.Removed++
	countTag(&u.Tags, "codeblock", 0)
}

// svgTagAt reports whether buf[i:] starts a document element tag (svg, math
// or html): 1 for an opening tag, -1 for a closing tag, 0 otherwise (case-insensitive, the name must end at a space,
// '>' or '/'). hold is true when buf ends before that can be decided.
func svgTagAt(buf string, i int, final bool) (kind int, hold bool) {
	rest := buf[i:]
	for _, cand := range [...]struct {
		prefix string
		kind   int
	}{{"</svg", -1}, {"<svg", 1}, {"</math", -1}, {"<math", 1}, {"</html", -1}, {"<html", 1}} {
		n := len(cand.prefix)
		if len(rest) <= n {
			if !final && strings.HasPrefix(cand.prefix, strings.ToLower(rest)) {
				return 0, true
			}
			continue
		}
		if strings.EqualFold(rest[:n], cand.prefix) && strings.IndexByte(" \t\r\n>/", rest[n]) >= 0 {
			return cand.kind, false
		}
	}
	return 0, false
}

// svgTagStart reports whether buf[i:] starts an SVG tag; the indentation
// phase then leaves it to the main scan.
func svgTagStart(buf string, i int) bool {
	kind, _ := svgTagAt(buf, i, true)
	return kind != 0
}

// svgHold reports whether buf ends before an SVG tag at buf[i] can be told apart.
func svgHold(buf string, i int, final bool) bool {
	_, hold := svgTagAt(buf, i, final)
	return hold
}

// svgSelfClosing reports whether the complete tag starting at buf[i] ends
// with "/>" (an empty <svg/>, which opens nothing).
func svgSelfClosing(buf string, i int) bool {
	end := strings.IndexByte(buf[i:], '>')
	return end > 0 && buf[i+end-1] == '/'
}

// enterSVG updates the open <svg> depth for an SVG tag at buf[i]. It returns
// hold when buf ends before the tag can be classified, and handled when the
// '<' belongs to SVG content and must be emitted unchanged.
func (u *uiCleaner) enterSVG(buf string, i int, final bool) (handled, hold bool) {
	kind, hold := svgTagAt(buf, i, final)
	if hold {
		return false, true
	}
	switch {
	case kind == 1 && !svgSelfClosing(buf, i):
		if strings.IndexByte(buf[i:], '>') < 0 && !final && len(buf)-i <= maxPendingTag {
			// Wait for the end of the opening tag to tell <svg .../> apart.
			return false, true
		}
		u.svgDepth++
		return true, false
	case kind == -1 && u.svgDepth > 0:
		u.svgDepth--
		return true, false
	}
	return u.svgDepth > 0, false
}

// settledOutsideCode reports whether a '<' at the current position is outside code.
func (u *uiCleaner) settledOutsideCode() bool {
	u.code.settle()
	return !u.code.inCode()
}

// leadPhase reports whether the cleaner is reading the leading indentation
// of a line outside fences and inline code.
func (u *uiCleaner) leadPhase() bool {
	return !u.lineContent && u.code.fenceChar == 0 && u.code.inline == 0
}

// leadInCode reports whether a '<' right after the held indentation would be
// inside code (an indented code line), without consuming the indentation.
func (u *uiCleaner) leadInCode() bool {
	if u.depth > 0 {
		return false
	}
	tmp := u.code
	tmp.lists = append([]int(nil), u.code.lists...)
	for i := 0; i < len(u.lead); i++ {
		tmp.char(u.lead[i])
	}
	tmp.settle()
	return tmp.inCode()
}

// skipsMarkers reports whether marker bodies are kept out of the text the
// way the decision and the tool segmenter see it: an unterminated marker is
// discarded and a marker inside a writing block is handled like any other.
func (u *uiCleaner) skipsMarkers() bool { return u.decision || u.dropUnclosed }

// Push feeds text and returns the cleaned text that can be emitted.
func (u *uiCleaner) Push(s string) string { return u.run(s, false) }

// Flush returns everything still held back.
func (u *uiCleaner) Flush() string { return u.run("", true) }

// tagEnd finds the '>' closing the tag candidate at buf[i]. It returns -1
// with hold=true when more input may still complete it.
func tagEnd(buf string, i int, final bool) (end int, hold bool) {
	for j := i + 1; j < len(buf) && j-i <= maxPendingTag; j++ {
		if buf[j] == '>' {
			return j, false
		}
		if buf[j] == '\n' || buf[j] == '<' {
			return -1, false
		}
	}
	return -1, !final && len(buf)-i <= maxPendingTag
}

func (u *uiCleaner) run(s string, final bool) string {
	out := u.clean(s, final)
	if final {
		out += u.shape.flush()
	}
	return out
}

func (u *uiCleaner) clean(s string, final bool) string {
	buf := u.pending + s
	u.pending = ""
	var out strings.Builder
	emit := func(t string) {
		if t == "" {
			return
		}
		u.shape.write(&out, t)
		r, _ := utf8.DecodeLastRuneInString(t)
		u.prev = r
	}
	// endLead ends the indentation phase of the line: the held indentation is
	// dropped inside a UI component and emitted otherwise.
	endLead := func() {
		u.lineContent = true
		lead := u.lead
		u.lead = ""
		if u.depth > 0 || lead == "" {
			return
		}
		for k := 0; k < len(lead); k++ {
			u.code.char(lead[k])
		}
		emit(lead)
	}
	// removed applies a removed tag: depth tracking and replacement text.
	removed := func(t uiTag) {
		u.Removed++
		if t.known && !t.self {
			if t.closing {
				if u.depth > 0 {
					u.depth--
				}
			} else {
				u.depth++
			}
		}
		if t.replace != "" {
			if !u.lineContent {
				endLead()
			}
			for k := 0; k < len(t.replace); k++ {
				u.code.char(t.replace[k])
			}
			emit(t.replace)
		} else if !u.lineContent {
			u.lineTag = true
		}
	}
	i := 0
	for i < len(buf) {
		if u.skipMarker {
			if end := strings.Index(buf[i:], markerEnd); end >= 0 {
				u.skipMarker = false
				i += end + len(markerEnd)
				continue
			}
			if final {
				u.skipMarker = false
				i = len(buf)
				break
			}
			// Keep a possible split end character; the rest is discarded.
			keep := 0
			for n := min(len(buf)-i, len(markerEnd)-1); n > 0; n-- {
				if strings.HasPrefix(markerEnd, buf[len(buf)-n:]) {
					keep = n
					break
				}
			}
			u.pending = buf[len(buf)-keep:]
			return out.String()
		}
		if u.writing && !(u.skipsMarkers() && strings.HasPrefix(buf[i:], markerStart)) {
			rest := buf[i:]
			nl := strings.IndexByte(rest, '\n')
			if u.skipsMarkers() {
				// In the decision form a marker inside a writing block is
				// handled like one outside it (R2-4): the text before it
				// goes out, the marker takes the path below. A marker
				// start split at the end of the chunk waits for the rest.
				seg := rest
				if nl >= 0 {
					seg = rest[:nl]
				}
				ms := strings.Index(seg, markerStart)
				if ms < 0 && nl < 0 && !final {
					for n := min(len(seg), len(markerStart)-1); n > 0; n-- {
						if strings.HasPrefix(markerStart, seg[len(seg)-n:]) {
							ms = len(seg) - n
							break
						}
					}
				}
				if ms >= 0 {
					if ms > 0 {
						emit(rest[:ms])
						i += ms
					}
					u.writingMid = true
					if !strings.HasPrefix(buf[i:], markerStart) {
						// Only a split marker start is left.
						u.pending = buf[i:]
						return out.String()
					}
					continue
				}
			}
			if !u.writingMid {
				line := rest
				if nl >= 0 {
					line = rest[:nl]
				}
				trimmed := strings.TrimSpace(line)
				if nl < 0 && !final && strings.HasPrefix(":::", trimmed) {
					// Could still become the closing ":::" line.
					u.pending = rest
					return out.String()
				}
				if trimmed == ":::" {
					u.writing = false
					u.Removed++
					if nl < 0 {
						i = len(buf)
					} else {
						i += nl + 1
					}
					continue
				}
			}
			if nl < 0 {
				emit(rest)
				u.writingMid = true
				i = len(buf)
				continue
			}
			emit(rest[:nl+1])
			u.writingMid, u.lineContent = false, false
			i += nl + 1
			continue
		}
		if !final && len(buf)-i < len(markerStart) && strings.HasPrefix(markerStart, buf[i:]) {
			// The chunk ends inside the marker start character.
			u.pending = buf[i:]
			return out.String()
		}
		if strings.HasPrefix(buf[i:], markerStart) {
			end := strings.Index(buf[i:], markerEnd)
			if end < 0 && !final && len(buf)-i <= maxPendingMarker {
				u.pending = buf[i:]
				return out.String()
			}
			u.Removed++
			if end < 0 {
				// Unterminated marker (too long to hold, or at the end of
				// the stream). In decision mode it is discarded up to its end
				// character or the end of the stream, so its body never
				// reaches a decision (R2-4). For display only its start
				// character is dropped and the body stays visible text, so a
				// stray marker start does not lose the rest of the answer.
				if u.skipsMarkers() {
					u.skipMarker = true
				}
				i += len(markerStart)
				continue
			}
			body := buf[i+len(markerStart) : i+end]
			countTag(&u.Tags, "marker:"+strings.SplitN(body, markerSep, 2)[0], 0)
			text := ""
			if !u.decision {
				text = markerText(body, u.refs)
			} else if strings.HasPrefix(body, "entity"+markerSep) {
				// The decision form keeps an entity's name on one line: a
				// name never forms an ACTION header and its fenced block,
				// which need lines of their own (R2-4).
				text = strings.TrimSpace(lineBreaks.Replace(markerText(body, nil)))
			}
			if text != "" {
				endLead()
				emit(text)
				u.lineContent = true
			} else {
				// The inline whitespace before a removed marker goes with it;
				// a line that held only removed markers disappears.
				u.shape.markerDropped()
				if !u.lineContent {
					// Indentation before a removed marker at line start
					// would leave a whitespace-only line.
					u.lead = ""
				}
			}
			i += end + len(markerEnd)
			continue
		}
		if buf[i] == ':' && u.atLineStart() {
			rest := buf[i:]
			if len(rest) <= len(writingOpen) && !final && strings.HasPrefix(writingOpen+"{", rest) {
				u.pending = rest
				return out.String()
			}
			if strings.HasPrefix(rest, writingOpen+"{") {
				nl := strings.IndexByte(rest, '\n')
				if nl < 0 && !final && len(rest) <= maxPendingTag {
					u.pending = rest
					return out.String()
				}
				// Drop the header line; the block content follows unchanged.
				u.writing, u.writingMid = true, false
				u.Removed++
				countTag(&u.Tags, "writing", 0)
				if nl < 0 {
					i = len(buf)
				} else {
					i += nl + 1
				}
				continue
			}
		}
		if u.codeBlock {
			rest := buf[i:]
			idx := strings.Index(strings.ToLower(rest), codeBlockClose)
			content, closed := rest, idx >= 0
			if closed {
				content = rest[:idx]
			} else if !final {
				content = rest[:len(rest)-heldCloseSuffix(rest)]
			}
			if u.codeBlockStart && content != "" {
				content = strings.TrimPrefix(content, "\n")
				u.codeBlockStart = false
			}
			emit(content)
			if !closed && !final {
				u.pending = rest[len(rest)-heldCloseSuffix(rest):]
				return out.String()
			}
			if u.prev != '\n' {
				emit("\n")
			}
			emit(u.blockFence())
			u.codeBlock, u.codeBlockStart = false, false
			u.lineContent = true
			if !closed {
				return out.String()
			}
			i += idx + len(codeBlockClose)
			continue
		}
		c := buf[i]
		if u.leadPhase() && u.skip > 0 && c != '\n' && c != ' ' && c != '\t' {
			// Inside a template loop: the body lines are placeholders such as
			// {h.t}; drop whole lines until the matching {/each}.
			nl := strings.IndexByte(buf[i:], '\n')
			if nl < 0 && !final && len(buf)-i <= maxPendingDirective {
				u.pending = buf[i:]
				return out.String()
			}
			line := buf[i:]
			if nl >= 0 {
				line = buf[i : i+nl]
			}
			switch {
			case strings.HasPrefix(line, "{#each"):
				u.skip++
			case strings.HasPrefix(line, "{/each"):
				u.skip--
			}
			u.Removed++
			u.lead = ""
			if nl < 0 {
				i = len(buf)
			} else {
				i += nl + 1
			}
			continue
		}
		if u.leadPhase() {
			switch {
			case c == ' ' || c == '\t':
				u.lead += string(c)
				i++
				continue
			case c == '\n':
				if u.lineTag {
					// A line that held only removed tags disappears.
					u.lead, u.lineTag = "", false
					i++
					continue
				}
				// A blank source line ends every open UI component.
				u.depth, u.skip = 0, 0
				endLead()
				u.code.newline()
				emit("\n")
				u.lineContent = false
				i++
				continue
			case c == '{' && u.depth > 0:
				if i+1 == len(buf) && !final {
					u.pending = buf[i:]
					return out.String()
				}
				if i+1 < len(buf) && strings.IndexByte("#/:", buf[i+1]) >= 0 {
					nl := strings.IndexByte(buf[i:], '\n')
					if nl < 0 && !final && len(buf)-i <= maxPendingDirective {
						u.pending = buf[i:]
						return out.String()
					}
					if strings.HasPrefix(buf[i:], "{#each") {
						u.skip = 1
					}
					u.Removed++
					u.lead = ""
					if nl < 0 {
						i = len(buf)
					} else {
						i += nl + 1
					}
					continue
				}
			case c == '<' && !u.leadInCode() && u.svgDepth == 0 && svgHold(buf, i, final):
				// Too few bytes to tell an SVG tag apart: wait, still in the
				// indentation phase.
				u.pending = buf[i:]
				return out.String()
			case c == '<' && !u.leadInCode() && u.svgDepth == 0 && !svgTagStart(buf, i):
				end, hold := tagEnd(buf, i, final)
				if end < 0 && hold {
					u.pending = buf[i:]
					return out.String()
				}
				if end >= 0 && u.svgDepth == 0 {
					if lang, ok := codeBlockOpen(buf[i : end+1]); ok {
						u.lead = ""
						endLead()
						u.openCodeBlock(lang, emit)
						i = end + 1
						continue
					}
				}
				if end >= 0 {
					if t := u.classify(buf[i : end+1]); t.remove {
						removed(t)
						i = end + 1
						continue
					}
				}
			}
			endLead()
		}
		switch {
		case isMarkRun(c):
			n := markRun(buf, i)
			if i+n == len(buf) && !final {
				u.pending = buf[i:]
				return out.String()
			}
			u.code.run(c, n)
			emit(buf[i : i+n])
			i += n
		case c == '\n':
			u.code.newline()
			emit("\n")
			u.lineContent, u.lineTag, u.lead = false, false, ""
			i++
		case c == '<' && u.settledOutsideCode():
			// SVG content is emitted unchanged; an opening tag may span lines.
			if handled, hold := u.enterSVG(buf, i, final); hold {
				u.pending = buf[i:]
				return out.String()
			} else if handled {
				u.code.char(c)
				emit("<")
				i++
				continue
			}
			end, hold := tagEnd(buf, i, final)
			if end < 0 {
				if hold {
					u.pending = buf[i:]
					return out.String()
				}
				u.code.char(c)
				emit("<")
				i++
				continue
			}
			if lang, ok := codeBlockOpen(buf[i : end+1]); ok && u.svgDepth == 0 {
				u.openCodeBlock(lang, emit)
				i = end + 1
				continue
			}
			if t := u.classify(buf[i : end+1]); t.remove {
				removed(t)
				i = end + 1
				continue
			}
			u.code.char(c)
			emit("<")
			i++
		default:
			u.code.char(c)
			_, size := utf8.DecodeRuneInString(buf[i:])
			emit(buf[i : i+size])
			i += size
		}
	}
	if final {
		u.skipMarker = false
	}
	if final && u.codeBlock {
		// An unclosed <CodeBlock> still ends with a closed fence.
		if u.prev != '\n' {
			emit("\n")
		}
		emit(u.blockFence())
		u.codeBlock, u.codeBlockStart = false, false
	}
	if final && u.lead != "" {
		if u.lineTag {
			u.lead = ""
		} else {
			endLead()
		}
	}
	return out.String()
}

// segmentKind classifies the output of the tool segmenter.
type segmentKind int

const (
	segText segmentKind = iota + 1
	segCall
	segMalformed
)

type segment struct {
	kind segmentKind
	text string // text, raw call segment or malformed raw text
	json string // call JSON object
}

const (
	toolOpenTag  = "<tool_call"
	toolCloseTag = "</tool_call>"
)

type segState int

const (
	stText segState = iota
	stOpenTag
	stJSONStart
	stJSON
	stCloseTag
)

// toolSegmenter cuts <tool_call>{json}</tool_call> segments out of the text
// stream outside code fences and inline code. The JSON object is scanned with
// string/escape tracking, so a "</tool_call>" inside a JSON string does not
// end the segment.
type toolSegmenter struct {
	code      codeState
	pending   string
	state     segState
	pos       int
	depth     int
	inStr     bool
	esc       bool
	jsonStart int
	jsonEnd   int
	// skipMarker is set while the rest of a marker longer than
	// maxPendingMarker is discarded up to its end character. Discarding has
	// no byte cap: scanning resumes only after the end character or at the
	// end of the stream. Discarded bytes are not stored, so memory stays
	// bounded.
	skipMarker bool
}

// Push feeds text and returns the complete segments.
func (t *toolSegmenter) Push(s string) []segment { return t.run(s, false) }

// Flush ends the stream; an unfinished call segment becomes malformed text.
func (t *toolSegmenter) Flush() []segment { return t.run("", true) }

func (t *toolSegmenter) run(s string, final bool) []segment {
	t.pending += s
	var out []segment
	addText := func(text string) {
		if text == "" {
			return
		}
		if n := len(out); n > 0 && out[n-1].kind == segText {
			out[n-1].text += text
			return
		}
		out = append(out, segment{kind: segText, text: text})
	}
	malformed := func(at int) {
		if at <= 0 {
			at = len(toolOpenTag)
		}
		if at > len(t.pending) {
			at = len(t.pending)
		}
		out = append(out, segment{kind: segMalformed, text: t.pending[:at]})
		t.pending = t.pending[at:]
		t.state = stText
		t.pos = 0
	}
	for {
		switch t.state {
		case stText:
			if t.skipMarker {
				if end := strings.Index(t.pending, markerEnd); end >= 0 {
					t.pending = t.pending[end+len(markerEnd):]
					t.skipMarker, t.pos = false, 0
					continue
				}
				// Keep a possible split end character.
				keep := 0
				for n := min(len(t.pending), len(markerEnd)-1); n > 0; n-- {
					if strings.HasPrefix(markerEnd, t.pending[len(t.pending)-n:]) {
						keep = n
						break
					}
				}
				t.pending = t.pending[len(t.pending)-keep:]
				t.pos = 0
				if final {
					t.pending, t.skipMarker = "", false
				}
				return out
			}
			buf := t.pending
			i := t.pos
			held := false
			overflow := false
			for i < len(buf) {
				c := buf[i]
				if c == markerStart[0] {
					// A private-use marker is display content (R2-4): its
					// body (a citation title, a link) is never scanned for
					// tool calls. The cleaner renders it after segmentation.
					rest := buf[i:]
					if len(rest) < len(markerStart) && strings.HasPrefix(markerStart, rest) && !final {
						held = true
						break
					}
					if strings.HasPrefix(rest, markerStart) {
						end := strings.Index(rest, markerEnd)
						if end < 0 && !final && len(rest) <= maxPendingMarker {
							held = true
							break
						}
						for k := 0; k < len(markerStart); k++ {
							t.code.char(markerStart[k])
						}
						if end < 0 && !final {
							// Too long to hold: the marker is still skipped
							// as a whole, its content is discarded up to the
							// end character and never scanned for calls.
							addText(buf[:i])
							t.pending = buf[i+len(markerStart):]
							t.pos = 0
							t.skipMarker = true
							overflow = true
							break
						}
						if end < 0 {
							// Unterminated at the end of the stream (any
							// length): the rest is the marker's display
							// content and is dropped, never scanned for calls.
							addText(buf[:i])
							t.pending = ""
							t.pos = 0
							return out
						}
						i += end + len(markerEnd)
						continue
					}
				}
				if isMarkRun(c) {
					n := markRun(buf, i)
					if i+n == len(buf) && !final {
						held = true
						break
					}
					t.code.run(c, n)
					i += n
					continue
				}
				if c == '\n' {
					t.code.newline()
					i++
					continue
				}
				if c == '<' {
					t.code.settle()
				}
				if c == '<' && !t.code.inCode() {
					rest := buf[i:]
					if len(rest) <= len(toolOpenTag) {
						if strings.HasPrefix(toolOpenTag, rest) && !final {
							held = true
							break
						}
						t.code.char(c)
						i++
						continue
					}
					if strings.HasPrefix(rest, toolOpenTag) {
						next := rest[len(toolOpenTag)]
						if next == '>' || next == ' ' || next == '\t' || next == '\n' || next == '\r' {
							addText(buf[:i])
							t.pending = buf[i:]
							t.state = stOpenTag
							t.pos = len(toolOpenTag)
							t.code.char(c)
							break
						}
					}
				}
				t.code.char(c)
				i++
			}
			if overflow || t.state != stText {
				continue
			}
			if held {
				addText(buf[:i])
				t.pending = buf[i:]
				t.pos = 0
				return out
			}
			addText(buf)
			t.pending = ""
			t.pos = 0
			return out
		case stOpenTag:
			idx := strings.IndexByte(t.pending[t.pos:], '>')
			if idx < 0 {
				if final || len(t.pending) > maxPendingTag {
					malformed(len(toolOpenTag))
					continue
				}
				t.pos = len(t.pending)
				return out
			}
			t.pos += idx + 1
			t.state = stJSONStart
		case stJSONStart:
			for t.pos < len(t.pending) && isJSONSpace(t.pending[t.pos]) {
				t.pos++
			}
			if t.pos == len(t.pending) {
				if final {
					malformed(len(toolOpenTag))
					continue
				}
				return out
			}
			if t.pending[t.pos] != '{' {
				malformed(t.pos)
				continue
			}
			t.jsonStart = t.pos
			t.depth, t.inStr, t.esc = 0, false, false
			t.state = stJSON
		case stJSON:
			closed := false
			for t.pos < len(t.pending) {
				c := t.pending[t.pos]
				t.pos++
				if t.inStr {
					switch {
					case t.esc:
						t.esc = false
					case c == '\\':
						t.esc = true
					case c == '"':
						t.inStr = false
					}
					continue
				}
				switch c {
				case '"':
					t.inStr = true
				case '{', '[':
					t.depth++
				case '}', ']':
					t.depth--
					if t.depth == 0 {
						closed = true
					}
				}
				if closed {
					break
				}
			}
			if !closed {
				if final {
					malformed(len(toolOpenTag))
					continue
				}
				return out
			}
			t.jsonEnd = t.pos
			t.state = stCloseTag
		case stCloseTag:
			// Lenient tail (D12): only JSON whitespace and extra closing
			// braces may follow the first complete object (the web model
			// sometimes writes one "}" too many before </tool_call>).
			for t.pos < len(t.pending) && (isJSONSpace(t.pending[t.pos]) || t.pending[t.pos] == '}') {
				t.pos++
			}
			// badTail is where the malformed text starts: the first extra
			// brace, else the current position.
			badTail := t.pos
			if extra := strings.IndexByte(t.pending[t.jsonEnd:t.pos], '}'); extra >= 0 {
				badTail = t.jsonEnd + extra
			}
			rest := t.pending[t.pos:]
			if len(rest) < len(toolCloseTag) {
				if strings.HasPrefix(toolCloseTag, rest) && !final {
					return out
				}
				malformed(badTail)
				continue
			}
			if !strings.HasPrefix(rest, toolCloseTag) {
				malformed(badTail)
				continue
			}
			callJSON := t.pending[t.jsonStart:t.jsonEnd]
			if badTail < t.pos {
				trimmed, ok := lenientCallJSON(t.pending[t.jsonStart:t.pos])
				if !ok {
					malformed(badTail)
					continue
				}
				callJSON = trimmed
			}
			end := t.pos + len(toolCloseTag)
			out = append(out, segment{kind: segCall, text: t.pending[:end], json: callJSON})
			t.pending = t.pending[end:]
			t.state = stText
			t.pos = 0
		}
	}
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
