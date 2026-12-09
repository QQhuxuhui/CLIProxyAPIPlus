package webtext

import (
	"strings"
	"unicode/utf8"
)

// Citation rendering (spec 4.5, R2-4). Search references are display only:
// the ACTION decision and the tool segmenter see the markers in their minimal
// form, and only the cleaner of delivered text renders links from refs.

// maxLinkTitle bounds a rendered link title (runes).
const maxLinkTitle = 200

// isWebURL reports whether u is an http or https URL.
func isWebURL(u string) bool {
	lower := strings.ToLower(u)
	return strings.HasPrefix(lower, "http://") || strings.HasPrefix(lower, "https://")
}

var (
	linkTitleEscaper = strings.NewReplacer(`\`, `\\`, `[`, `\[`, `]`, `\]`)
	linkURLEscaper   = strings.NewReplacer("(", "%28", ")", "%29", " ", "%20")
	lineBreaks       = strings.NewReplacer("\r\n", " ", "\n", " ", "\r", " ")
)

// markdownLink renders [title](url): the title on one line, at most
// maxLinkTitle runes, with '[', ']' and '\' escaped; '(', ')' and spaces of
// the URL percent-encoded. An empty title shows the URL.
func markdownLink(title, url string) string {
	url = linkURLEscaper.Replace(strings.TrimSpace(url))
	title = strings.TrimSpace(lineBreaks.Replace(title))
	if title == "" {
		title = url
	}
	if utf8.RuneCountInString(title) > maxLinkTitle {
		runes := []rune(title)
		title = strings.TrimSpace(string(runes[:maxLinkTitle]))
	}
	return "[" + linkTitleEscaper.Replace(title) + "](" + url + ")"
}

// navList renders a navlist marker's comma-separated references as Markdown
// list lines of links; unresolved references are left out.
func navList(arg string, refs map[string]citeRef) string {
	var lines []string
	for _, key := range strings.Split(arg, ",") {
		ref, ok := refs[strings.TrimSpace(key)]
		if !ok || !isWebURL(ref.URL) {
			continue
		}
		lines = append(lines, "- "+markdownLink(ref.Title, ref.URL))
	}
	return strings.Join(lines, "\n")
}

// citationLabels are the (lower-case) label words of a source line such as
// "来源：" or "Sources:" that is dropped when all its citation markers render
// to nothing.
var citationLabels = []string{
	"来源", "参考来源", "资料来源", "信息来源", "数据来源", "引用来源", "参考资料", "参考链接", "引用", "出处",
	"sources", "source", "references", "reference", "citations", "citation",
}

// labelDecor are the characters allowed around a label (indentation,
// heading, quote, list and emphasis markers).
const labelDecor = " \t#>*_-"

// asciiLower lower-cases ASCII letters only, so byte offsets stay unchanged.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// labelState reports whether line can still become a citation label line
// (ok) and whether it already is one (complete): decoration, a label word,
// optional emphasis, a colon and only decoration after it.
func labelState(line string) (ok, complete bool) {
	rest := strings.TrimLeft(line, labelDecor)
	if rest == "" {
		return true, false
	}
	lower := asciiLower(rest)
	for _, w := range citationLabels {
		if len(lower) <= len(w) {
			if strings.HasPrefix(w, lower) {
				return true, false
			}
			continue
		}
		if !strings.HasPrefix(lower, w) {
			continue
		}
		tail := strings.TrimLeft(rest[len(w):], "*_")
		switch {
		case tail == "":
			return true, false
		case strings.HasPrefix(tail, ":"):
			tail = tail[1:]
		case strings.HasPrefix(tail, "："):
			tail = tail[len("："):]
		default:
			continue
		}
		if strings.Trim(tail, labelDecor) == "" {
			return true, true
		}
	}
	return false, false
}

// outShaper shapes the cleaner output:
//   - trailing spaces and tabs are held until the next character is known,
//     so the whitespace before a marker that renders to nothing is dropped
//     with it, even when the space and the marker arrive in different
//     chunks (spaces before a line break, such as a Markdown hard break,
//     are kept);
//   - the start of a line that can still become a citation label ("来源：",
//     "Sources:") is held until the line shows otherwise; a label line whose
//     markers all rendered to nothing is dropped with its line break.
type outShaper struct {
	// partial holds an incomplete UTF-8 sequence at the end of a chunk.
	partial string
	ws      []byte
	// midLine is set once the current line was released.
	midLine bool
	line    string
	// lineRunes counts the runes of line; a line longer than maxLabelLine
	// is never a label, which keeps the label check bounded per character.
	lineRunes int
	label     bool
	dropped   bool
}

// maxLabelLine bounds the held start of a line that can still become a
// citation label line (runes).
const maxLabelLine = 40

func isHSpace(s string) bool { return s == " " || s == "\t" }

// put writes one character through the whitespace hold.
func (s *outShaper) put(out *strings.Builder, ch string) {
	if isHSpace(ch) {
		s.ws = append(s.ws, ch...)
		return
	}
	out.Write(s.ws)
	s.ws = s.ws[:0]
	out.WriteString(ch)
	if ch == "\n" {
		s.midLine = false
	}
}

// putAll writes text through the whitespace hold.
func (s *outShaper) putAll(out *strings.Builder, text string) {
	for text != "" {
		_, size := utf8.DecodeRuneInString(text)
		s.put(out, text[:size])
		text = text[size:]
	}
}

func (s *outShaper) resetLine() {
	s.line, s.lineRunes, s.label, s.dropped = "", 0, false, false
}

// write passes cleaner output t on.
func (s *outShaper) write(out *strings.Builder, t string) {
	if s.partial != "" {
		t = s.partial + t
		s.partial = ""
	}
	for t != "" {
		if !utf8.FullRuneInString(t) {
			s.partial = t
			return
		}
		_, size := utf8.DecodeRuneInString(t)
		ch := t[:size]
		t = t[size:]
		if !s.midLine {
			if ch == "\n" {
				if !(s.label && s.dropped) {
					s.putAll(out, s.line)
					s.put(out, ch)
				}
				s.resetLine()
				continue
			}
			if s.lineRunes < maxLabelLine {
				if ok, complete := labelState(s.line + ch); ok {
					s.line += ch
					s.lineRunes++
					s.label = complete
					continue
				}
			}
			held := s.line
			s.resetLine()
			s.midLine = true
			s.putAll(out, held)
		}
		s.put(out, ch)
	}
}

// holds reports whether text is still held that will be released: an
// incomplete character, trailing whitespace or the start of a line (a
// possible label line) other than an orphan label that will be dropped.
func (s *outShaper) holds() bool {
	return s.partial != "" || len(s.ws) > 0 || (!s.midLine && s.line != "" && !(s.label && s.dropped))
}

// markerDropped reports a marker that rendered to nothing.
func (s *outShaper) markerDropped() {
	s.ws = s.ws[:0]
	if s.midLine {
		return
	}
	s.line = strings.TrimRight(s.line, " \t")
	s.lineRunes = utf8.RuneCountInString(s.line)
	_, s.label = labelState(s.line)
	if s.label {
		s.dropped = true
	}
}

// flush returns everything held (an orphan label line is dropped).
func (s *outShaper) flush() string {
	var out strings.Builder
	if s.partial != "" {
		partial := s.partial
		s.partial = ""
		s.midLine = true
		s.putAll(&out, s.line+partial)
		s.resetLine()
	}
	if !s.midLine && s.line != "" {
		if !(s.label && s.dropped) {
			s.putAll(&out, s.line)
			s.midLine = true
		}
		s.resetLine()
	}
	out.Write(s.ws)
	s.ws = s.ws[:0]
	return out.String()
}
