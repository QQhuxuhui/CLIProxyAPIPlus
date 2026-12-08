package webtext

import (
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

// uiKnownTags are ChatGPT UI elements that are always removed.
var uiKnownTags = map[string]struct{}{
	"badge": {}, "title": {}, "escape": {}, "writingblock": {}, "cite": {},
	"box": {}, "text": {}, "icon": {}, "row": {}, "divider": {},
}

// htmlTags are common HTML element names left untouched in prose.
var htmlTags = func() map[string]struct{} {
	names := `a abbr address area article aside audio b base bdi bdo blockquote body br button canvas caption code col
colgroup data datalist dd del details dfn dialog div dl dt em embed fieldset figcaption figure footer form h1 h2 h3 h4 h5 h6
head header hr html i iframe img input ins kbd label legend li link main map mark meta meter nav noscript object ol optgroup
option output p param picture pre progress q rp rt ruby s samp script section select slot small source span strong style
sub summary sup table tbody td template textarea tfoot th thead time tr track u ul var video wbr svg path g circle rect line
polyline polygon`
	out := map[string]struct{}{}
	for _, n := range strings.Fields(names) {
		out[n] = struct{}{}
	}
	return out
}()

var (
	uiTagRe  = regexp.MustCompile(`^<(/?)([A-Za-z][\w.:-]*)((?:\s+[^<>]*?)?)\s*(/?)>$`)
	uiAttrKV = regexp.MustCompile(`[\w:.-]+\s*=\s*(?:"[^"]*"|'[^']*'|\{[^}]*\}|[^\s>]+)`)
)

// maxPendingTag bounds how long an unclosed "<" is held back.
const maxPendingTag = 256

// isUITag decides whether a complete "<...>" candidate is UI markup. Unlike
// the prototype, paired unknown tags are kept to avoid deleting prose.
func isUITag(tag string, prev rune) bool {
	m := uiTagRe.FindStringSubmatch(tag)
	if m == nil {
		return false
	}
	closing, name, attrs, selfClose := m[1] != "", strings.ToLower(m[2]), m[3], m[4] != ""
	if !closing && prev != 0 && (prev == '<' || prev == '_' || unicode.IsLetter(prev) || unicode.IsDigit(prev)) {
		return false
	}
	if _, ok := uiKnownTags[name]; ok {
		return true
	}
	if strings.Contains(strings.ReplaceAll(attrs, " ", ""), "={") {
		return true
	}
	if _, ok := htmlTags[name]; ok {
		return false
	}
	return selfClose || uiAttrKV.MatchString(attrs)
}

// uiCleaner removes ChatGPT UI tags from plain text outside code, holding
// back an unclosed "<" until ">", a newline or 256 bytes.
type uiCleaner struct {
	code    codeState
	pending string
	prev    rune
	Removed int
}

// settledOutsideCode reports whether a '<' at the current position is outside code.
func (u *uiCleaner) settledOutsideCode() bool {
	u.code.settle()
	return !u.code.inCode()
}

// Push feeds text and returns the cleaned text that can be emitted.
func (u *uiCleaner) Push(s string) string { return u.run(s, false) }

// Flush returns everything still held back.
func (u *uiCleaner) Flush() string { return u.run("", true) }

func (u *uiCleaner) run(s string, final bool) string {
	buf := u.pending + s
	u.pending = ""
	var out strings.Builder
	emit := func(t string) {
		if t == "" {
			return
		}
		out.WriteString(t)
		r, _ := utf8.DecodeLastRuneInString(t)
		u.prev = r
	}
	i := 0
	for i < len(buf) {
		c := buf[i]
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
			i++
		case c == '<' && u.settledOutsideCode():
			end := -1
			stop := false
			for j := i + 1; j < len(buf) && j-i <= maxPendingTag; j++ {
				if buf[j] == '>' {
					end = j
					break
				}
				if buf[j] == '\n' || buf[j] == '<' {
					stop = true
					break
				}
			}
			if end < 0 {
				if !stop && !final && len(buf)-i <= maxPendingTag {
					u.pending = buf[i:]
					return out.String()
				}
				u.code.char(c)
				emit("<")
				i++
				continue
			}
			tag := buf[i : end+1]
			if isUITag(tag, u.prev) {
				u.Removed++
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
			buf := t.pending
			i := t.pos
			held := false
			for i < len(buf) {
				c := buf[i]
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
			if t.state != stText {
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
			for t.pos < len(t.pending) && isJSONSpace(t.pending[t.pos]) {
				t.pos++
			}
			rest := t.pending[t.pos:]
			if len(rest) < len(toolCloseTag) {
				if strings.HasPrefix(toolCloseTag, rest) && !final {
					return out
				}
				malformed(t.pos)
				continue
			}
			if !strings.HasPrefix(rest, toolCloseTag) {
				malformed(t.pos)
				continue
			}
			end := t.pos + len(toolCloseTag)
			out = append(out, segment{kind: segCall, text: t.pending[:end], json: t.pending[t.jsonStart:t.jsonEnd]})
			t.pending = t.pending[end:]
			t.state = stText
			t.pos = 0
		}
	}
}

func isJSONSpace(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
