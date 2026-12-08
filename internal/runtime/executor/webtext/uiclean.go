package webtext

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// codeState tracks Markdown fenced code blocks and `inline code` so markup
// inside code is kept. A fence is a run of >= 3 backticks or tildes at the
// start of a line (after optional indentation; deeper indentation is accepted
// so fences nested in list items are recognized). It closes only at the start
// of a line with a run of the same character at least as long as the opener
// that is followed only by spaces or tabs up to the end of the line; that
// candidate is held until the line ends, so the decision is streaming-safe.
// An inline code span opened by a run of N backticks closes only on a run of
// exactly N backticks (CommonMark). Like a CommonMark code span it may continue
// over single line breaks within a paragraph; a paragraph break (a blank or
// whitespace-only line) ends it, so an unmatched backtick stays literal text
// for later paragraphs, and a fence at line start interrupts it. The state
// persists across streaming chunks.
//
// Blockquote markers ('>' with optional spaces, possibly nested) before the
// first other character of a line are a container prefix: a fence may open or
// close after them, and a line with only the prefix and whitespace is blank.
// A fence closes only on a line with the same quote depth as its opener; a
// line with fewer markers ends the blockquote and with it the fence.
//
// Outside a fence, list item markers in the line prefix ("-", "*" or "+", or
// 1-9 digits followed by "." or ")", each followed by a space or tab) are a
// container prefix too, alone or combined with blockquote markers, so a fence
// may open after them. Such a fence closes on a later line with a matching
// run after any indentation.
type codeState struct {
	fenceChar byte // 0 = not in a fence
	fenceLen  int
	// fenceQuote is the blockquote depth of the line that opened the fence.
	fenceQuote int
	// quote counts the blockquote markers in the current line prefix.
	quote int
	// openLine is true while still on the line that opened a backtick fence;
	// a closing backtick run there means it was an inline code span instead.
	openLine bool
	// inline is the backtick run length that opened the inline code span (0 = none).
	inline int
	// midLine is true once a non-indentation character was seen on the line.
	midLine bool
	// closing is true after a closing-fence candidate run on the current line;
	// the fence closes at the end of the line unless other text follows.
	closing bool
	// marker tracks a list item marker being read in the line prefix.
	marker listMarkerState
	// markerDigits counts the digits of an ordered list marker.
	markerDigits int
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
		c.endPrefix()
		c.midLine = true
		c.closing = false
	}
}

func (c *codeState) inCode() bool { return c.fenceChar != 0 || c.inline > 0 }

// isMarkRun reports whether ch starts a backtick or tilde run.
func isMarkRun(ch byte) bool { return ch == '`' || ch == '~' }

// run applies one run of n backticks or tildes.
func (c *codeState) run(ch byte, n int) {
	c.listMarkerText()
	atStart := !c.midLine
	if atStart {
		c.endPrefix()
	}
	c.midLine = true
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
			c.fenceChar, c.fenceLen, c.openLine = 0, 0, false
			if n == c.inline {
				c.inline = 0
			}
			return
		}
		if atStart && n >= c.fenceLen && c.quote == c.fenceQuote {
			c.closing = true
		}
	case atStart && n >= 3:
		// A fence interrupts the paragraph, so an open inline span was unmatched.
		c.inline = 0
		c.fenceChar, c.fenceLen, c.openLine, c.fenceQuote = ch, n, ch == '`', c.quote
	case c.inline > 0:
		if ch == '`' && n == c.inline {
			c.inline = 0
		}
	case ch == '`':
		c.inline = n
	}
}

// char records one ordinary character for line-start tracking.
func (c *codeState) char(ch byte) {
	if ch == ' ' || ch == '\t' || ch == '\r' {
		switch c.marker {
		case markerNeedWS:
			// The list item marker is confirmed; the prefix continues.
			c.marker, c.markerDigits = markerNone, 0
		case markerDigit:
			c.listMarkerText()
		}
		return
	}
	if !c.midLine {
		switch c.marker {
		case markerNone:
			if ch == '>' {
				c.quote++
				return
			}
			if c.fenceChar == 0 {
				switch {
				case ch == '-' || ch == '*' || ch == '+':
					c.marker = markerNeedWS
					return
				case ch >= '0' && ch <= '9':
					c.marker, c.markerDigits = markerDigit, 1
					return
				}
			}
		case markerDigit:
			switch {
			case ch >= '0' && ch <= '9' && c.markerDigits < 9:
				c.markerDigits++
				return
			case ch == '.' || ch == ')':
				c.marker = markerNeedWS
				return
			}
			c.listMarkerText()
			return
		default:
			c.listMarkerText()
			return
		}
		c.endPrefix()
	}
	c.midLine = true
	c.closing = false
}

// endPrefix runs when the container prefix of a line is complete: a line with
// fewer blockquote markers than the fence opener ends the blockquote and the
// fence inside it.
func (c *codeState) endPrefix() {
	if c.fenceChar != 0 && c.quote < c.fenceQuote {
		c.fenceChar, c.fenceLen, c.fenceQuote, c.openLine, c.closing = 0, 0, 0, false, false
	}
}

// newline ends a line. An inline code span continues over a soft line break
// but ends at a blank (whitespace-only) line, which closes the paragraph.
func (c *codeState) newline() {
	// An unconfirmed list marker ("-", "12.") alone on a line is text.
	c.listMarkerText()
	if c.closing {
		c.fenceChar, c.fenceLen, c.fenceQuote, c.closing = 0, 0, 0, false
	}
	if !c.midLine {
		c.endPrefix()
		c.inline = 0
	}
	c.openLine = false
	c.midLine = false
	c.quote = 0
	c.marker, c.markerDigits = markerNone, 0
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
		case c == '<' && !u.code.inCode():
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
