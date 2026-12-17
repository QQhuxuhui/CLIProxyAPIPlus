package webtext

import (
	"encoding/json"
	"path"
	"regexp"
	"strings"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/webtextclient"
	"github.com/tidwall/gjson"
)

// ParsedAction is one ACTION block found in a reply.
type ParsedAction struct {
	// Name is the action name after "ACTION:".
	Name string
	// Terminal is true for the terminal action; Final holds the text after it.
	Terminal bool
	Final    string
	// Lang is the info string of the argument fence; Body its raw content.
	Lang string
	Body string
	// Malformed is set when the header is not followed by one complete fence.
	Malformed bool
	Reason    string
}

// actionHeaderRe matches an ACTION header line at column 0 (no leading
// whitespace) at the top level.
var actionHeaderRe = regexp.MustCompile(`^ACTION:\s*([\w.\-:/]+)\s*$`)

// fenceOpen reports whether line opens a fence and returns the marker
// character, its run length and the info string.
func fenceOpen(line string) (byte, int, string, bool) {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 || len(trimmed) < 3 {
		return 0, 0, "", false
	}
	c := trimmed[0]
	if c != '`' && c != '~' {
		return 0, 0, "", false
	}
	n := 0
	for n < len(trimmed) && trimmed[n] == c {
		n++
	}
	if n < 3 {
		return 0, 0, "", false
	}
	info := strings.TrimSpace(trimmed[n:])
	if c == '`' && strings.Contains(info, "`") {
		return 0, 0, "", false
	}
	return c, n, info, true
}

// fenceCloses reports whether line closes a fence of marker c and length n.
// Like an opening fence (CommonMark), a closing fence has at most three
// spaces of indentation, a run of at least n marker characters c and only
// whitespace after it; a line indented by four or more spaces never closes.
func fenceCloses(line string, c byte, n int) bool {
	trimmed := strings.TrimLeft(line, " ")
	if len(line)-len(trimmed) > 3 {
		return false
	}
	run := 0
	for run < len(trimmed) && trimmed[run] == c {
		run++
	}
	if run < n {
		return false
	}
	return strings.TrimSpace(trimmed[run:]) == ""
}

// listFenceOpen reports whether line is a list item ("-", "*", "+", "N." or
// "N)" followed by spaces) whose content opens a fence. It returns the fence
// marker, its run length and the content indent of the item (leading spaces,
// marker and the spaces after it).
func listFenceOpen(line string) (byte, int, int, bool) {
	lead := len(line) - len(strings.TrimLeft(line, " "))
	rest := line[lead:]
	width := 0
	switch {
	case rest == "":
		return 0, 0, 0, false
	case rest[0] == '-' || rest[0] == '*' || rest[0] == '+':
		width = 1
	default:
		for width < len(rest) && width < 9 && rest[width] >= '0' && rest[width] <= '9' {
			width++
		}
		if width == 0 || width >= len(rest) || (rest[width] != '.' && rest[width] != ')') {
			return 0, 0, 0, false
		}
		width++
	}
	spaces := 0
	for width+spaces < len(rest) && rest[width+spaces] == ' ' {
		spaces++
	}
	// Five or more spaces after the marker start indented code, not a fence.
	if spaces == 0 || spaces > 4 {
		return 0, 0, 0, false
	}
	indent := lead + width + spaces
	c, n, _, ok := fenceOpen(line[indent:])
	if !ok {
		return 0, 0, 0, false
	}
	return c, n, indent, true
}

// indentedFenceCloses reports whether line closes a fence of marker c and
// length n opened inside a list item with the given content indent: the line
// starts with that indent and the rest is a closing fence.
func indentedFenceCloses(line string, c byte, n, indent int) bool {
	if len(line) < indent || strings.TrimLeft(line[:indent], " ") != "" {
		return false
	}
	return fenceCloses(line[indent:], c, n)
}

// ParseActions scans one reply message for ACTION blocks. A header is only
// recognized at the top level: at column 0 and outside any fence, including
// a fence opened inside a list item (closed by a matching fence at the item's
// content indent or by the end of the reply). Every header except the
// terminal one must be followed (blank lines allowed) by one fence, which is
// consumed up to its matching closing fence before the scan continues, so
// ACTION lines, nested backticks or the terminal name inside the argument
// block are never read as headers. The text after a terminal header is its
// final message and ends the scan.
func ParseActions(text, terminal string) []ParsedAction {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	var out []ParsedAction
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if c, n, _, ok := fenceOpen(line); ok {
			// A top-level fence that is not an argument block: skip it whole.
			j := i + 1
			for j < len(lines) && !fenceCloses(lines[j], c, n) {
				j++
			}
			i = j
			continue
		}
		if c, n, indent, ok := listFenceOpen(line); ok {
			j := i + 1
			for j < len(lines) && !indentedFenceCloses(lines[j], c, n, indent) {
				j++
			}
			i = j
			continue
		}
		m := actionHeaderRe.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		name := m[1]
		if strings.EqualFold(name, terminal) {
			final := strings.TrimSpace(strings.Join(lines[i+1:], "\n"))
			out = append(out, ParsedAction{Name: name, Terminal: true, Final: final})
			return out
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j >= len(lines) {
			out = append(out, ParsedAction{Name: name, Malformed: true, Reason: "ACTION has no argument block"})
			return out
		}
		c, n, info, ok := fenceOpen(lines[j])
		if !ok {
			out = append(out, ParsedAction{Name: name, Malformed: true, Reason: "ACTION is not followed by a fenced block"})
			// Continue scanning at the line after the header.
			continue
		}
		k := j + 1
		for k < len(lines) && !fenceCloses(lines[k], c, n) {
			k++
		}
		if k >= len(lines) {
			out = append(out, ParsedAction{Name: name, Malformed: true, Reason: "ACTION argument block is not closed"})
			return out
		}
		out = append(out, ParsedAction{Name: name, Lang: strings.ToLower(info), Body: strings.Join(lines[j+1:k], "\n")})
		i = k
	}
	return out
}

// stripActionHeaders removes the ACTION protocol from a final text that is
// delivered as plain text, using the same top-level scan as ParseActions: a
// non-terminal header at the top level is removed with its argument block
// (or alone when no block follows), a terminal header only loses its own
// line and the text after it (code blocks included) stays. Fences, also
// inside list items, are examples and stay as they are. A text without any
// top-level header is returned unchanged.
func stripActionHeaders(text, terminal string) string {
	lines := strings.Split(strings.ReplaceAll(text, "\r\n", "\n"), "\n")
	out := make([]string, 0, len(lines))
	removed := false
	keepFence := func(i, j int) int {
		end := min(j, len(lines)-1)
		out = append(out, lines[i:end+1]...)
		return j
	}
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if c, n, _, ok := fenceOpen(line); ok {
			j := i + 1
			for j < len(lines) && !fenceCloses(lines[j], c, n) {
				j++
			}
			i = keepFence(i, j)
			continue
		}
		if c, n, indent, ok := listFenceOpen(line); ok {
			j := i + 1
			for j < len(lines) && !indentedFenceCloses(lines[j], c, n, indent) {
				j++
			}
			i = keepFence(i, j)
			continue
		}
		m := actionHeaderRe.FindStringSubmatch(line)
		if m == nil {
			out = append(out, line)
			continue
		}
		removed = true
		if strings.EqualFold(m[1], terminal) {
			continue
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j < len(lines) {
			if c, n, _, ok := fenceOpen(lines[j]); ok {
				k := j + 1
				for k < len(lines) && !fenceCloses(lines[k], c, n) {
					k++
				}
				i = k
			}
		}
	}
	if !removed {
		return text
	}
	return strings.TrimSpace(strings.Join(out, "\n"))
}

// callJSON converts an action into the JSON form ToolSet.ParseCall validates.
func (a ParsedAction) callJSON(tools *ToolSet) (string, error) {
	d := tools.Lookup(a.Name)
	if d != nil && d.Type == ToolTypeCustom {
		out, errMarshal := marshalNoEscape(map[string]any{"name": a.Name, "input": a.Body})
		return string(out), errMarshal
	}
	body := strings.TrimSpace(a.Body)
	if !gjson.Valid(body) || !gjson.Parse(body).IsObject() {
		return "", invalidCall("arguments of %q are not a JSON object", a.Name)
	}
	out, errMarshal := marshalNoEscape(map[string]any{"name": a.Name, "arguments": json.RawMessage(body)})
	return string(out), errMarshal
}

// actionDecision is the result of reading one complete ACTION reply.
type actionDecision struct {
	// call is the first valid action; more holds the later valid actions
	// of a reply that may carry several (parallel), in reply order.
	call    *ToolCall
	callMsg int
	more    []*ToolCall
	// text is the reply text when no call was chosen (terminal final message
	// or plain text); textMsg the index of the message it came from (-1 for
	// joined plain text).
	text    string
	textMsg int
	// unresolved is set when the reply needs the fallback: no valid action
	// and a forced choice, a built-in tool call or a malformed ACTION.
	unresolved bool
	reason     string
	malformed  int
	extra      int
	// lost is set when a message before any valid action has unknown
	// content, so the first valid action cannot be known.
	lost bool
}

// decideAction picks the result of an ACTION reply from its visible messages
// in order: the first valid action of any message wins and every later
// action or terminal header is ignored (D12). With parallel, every later
// valid action is kept too (in d.more); later malformed actions and terminal
// headers are still ignored.
func decideAction(texts []messageText, tools *ToolSet, terminal string, builtin int, newCallID func() string, parallel bool) actionDecision {
	d := actionDecision{callMsg: -1, textMsg: -1}
	forced := tools.Mode.Forced()
	terminalFound := false
	var plain []string
	for i := range texts {
		if texts[i].lost {
			// Unknown content may hold an earlier action: only a call from
			// a previous message is still certainly the first.
			if d.call == nil {
				d.lost = true
			}
			break
		}
		raw := texts[i].text.String()
		if strings.TrimSpace(raw) != "" {
			plain = append(plain, raw)
		}
		for _, a := range ParseActions(raw, terminal) {
			if a.Terminal {
				if !terminalFound && d.call == nil {
					terminalFound = true
					d.text, d.textMsg = a.Final, i
				}
				continue
			}
			if d.call != nil && !parallel {
				d.extra++
				continue
			}
			if a.Malformed {
				d.malformed++
				d.reason = a.Reason
				continue
			}
			payload, errJSON := a.callJSON(tools)
			if errJSON != nil {
				d.malformed++
				d.reason = errJSON.Error()
				continue
			}
			call, errCall := tools.ParseCall(payload, newCallID)
			if errCall != nil {
				d.malformed++
				d.reason = errCall.Error()
				continue
			}
			if d.call != nil {
				d.more = append(d.more, call)
				continue
			}
			d.call, d.callMsg = call, i
		}
	}
	if d.call != nil {
		return d
	}
	switch {
	case d.lost:
		d.unresolved = true
		d.reason = "upstream changed a reply message in an unsupported way"
		return d
	case forced:
		d.unresolved = true
		if d.reason == "" {
			d.reason = "the forced tool choice was not satisfied"
		}
		return d
	case builtin > 0:
		d.unresolved = true
		d.reason = "the reply invoked built-in tools"
		return d
	case d.malformed > 0:
		d.unresolved = true
		return d
	}
	if !terminalFound {
		d.text = strings.Join(plain, "\n\n")
	}
	return d
}

// actionUnresolvedError reports an ACTION reply without a valid action that
// needs the fallback (rewrite or retry). It never leaves the executor.
// noRewrite marks a reply that claimed the client tools are unavailable (a
// give-up) or that holds unknown content (a lost message): it goes straight
// to the reminder retry, never to the container.exec rewrite.
type actionUnresolvedError struct {
	reason    string
	noRewrite bool
}

func (e *actionUnresolvedError) Error() string {
	return "no valid ACTION in the reply: " + e.reason
}

// WebTextClientCode classifies a leaked unresolved reply as unavailable.
func (e *actionUnresolvedError) WebTextClientCode() string {
	return webtextclient.CodeModelUnavailable
}

func isActionUnresolved(err error) bool {
	_, ok := err.(*actionUnresolvedError)
	return ok
}

// skipsExecRewrite reports whether err is an unresolved reply that must not
// take the container.exec rewrite (a give-up or unknown content).
func skipsExecRewrite(err error) bool {
	e, ok := err.(*actionUnresolvedError)
	return ok && e.noRewrite
}

// containerExecTool is the client tool that receives rewritten built-in
// container.exec commands.
const containerExecTool = "exec_command"

// rewriteContainerExec turns the first finished built-in container.exec
// command into an exec_command call when the conversion is lossless (D6):
//   - exec_command is allowed this turn and has a string "cmd" property;
//   - the command is (a) a plain command line not starting with a shell
//     wrapper, or (b) bash|sh -c|-lc with exactly one complete quoted
//     argument and nothing after it.
//
// The command is used verbatim (wrapper included) as cmd so the script runs
// under the shell it names. The call is validated by ParseCall. The upstream
// message id of the command is returned with the call, so the call takes that
// message's place among the reply's reasoning (R3-4).
func rewriteContainerExec(tools *ToolSet, cmds []ExecCommand, newCallID func() string) (*ToolCall, string) {
	if tools == nil || len(cmds) == 0 {
		return nil, ""
	}
	d := tools.allowedNames[containerExecTool]
	if d == nil || d.Type != ToolTypeFunction {
		return nil, ""
	}
	schema := d.Schema
	if len(schema) == 0 {
		schema = d.Parameters
	}
	if gjson.GetBytes(schema, "properties.cmd.type").String() != "string" {
		return nil, ""
	}
	cmd := strings.TrimSpace(cmds[0].Command)
	if cmd == "" || !losslessExecCommand(cmd) {
		return nil, ""
	}
	payload, errMarshal := marshalNoEscape(map[string]any{"name": containerExecTool, "arguments": map[string]any{"cmd": cmd}})
	if errMarshal != nil {
		return nil, ""
	}
	call, errCall := tools.ParseCall(string(payload), newCallID)
	if errCall != nil {
		return nil, ""
	}
	return call, cmds[0].MessageID
}

// shellWords are command names treated as shell wrappers.
var shellWords = map[string]bool{"bash": true, "sh": true, "zsh": true, "dash": true, "ksh": true, "fish": true, "csh": true, "tcsh": true}

// losslessExecCommand reports whether a container.exec command has one of
// the two forms whose argument boundary and execution semantics are clear.
func losslessExecCommand(cmd string) bool {
	first := cmd
	if idx := strings.IndexAny(cmd, " \t\n"); idx >= 0 {
		first = cmd[:idx]
	}
	if !shellWords[path.Base(first)] {
		return true // (a) a plain command line
	}
	// (b) bash|sh -c|-lc '<script>' or "<script>" and nothing else.
	if first != "bash" && first != "sh" {
		return false
	}
	rest := strings.TrimLeft(cmd[len(first):], " \t")
	if len(rest) == len(cmd[len(first):]) {
		return false
	}
	flag := rest
	if idx := strings.IndexAny(rest, " \t"); idx >= 0 {
		flag = rest[:idx]
	}
	if flag != "-c" && flag != "-lc" {
		return false
	}
	arg := strings.TrimLeft(rest[len(flag):], " \t")
	if len(arg) == len(rest[len(flag):]) || arg == "" {
		return false
	}
	end := quotedEnd(arg)
	if end < 0 {
		return false
	}
	return strings.TrimSpace(arg[end:]) == ""
}

// quotedEnd returns the index after the closing quote of the single- or
// double-quoted word at the start of s (-1 when s does not start with one
// complete quoted word).
func quotedEnd(s string) int {
	switch s[0] {
	case '\'':
		idx := strings.IndexByte(s[1:], '\'')
		if idx < 0 {
			return -1
		}
		return idx + 2
	case '"':
		for i := 1; i < len(s); i++ {
			switch s[i] {
			case '\\':
				i++
			case '"':
				return i + 1
			}
		}
		return -1
	default:
		return -1
	}
}
