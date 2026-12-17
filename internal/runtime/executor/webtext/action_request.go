package webtext

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/tidwall/gjson"
)

// Protocol is the tool calling protocol of one web text request.
type Protocol int

const (
	// ProtocolNone: no active tools; messages are built as before the tool
	// protocols existed.
	ProtocolNone Protocol = iota
	// ProtocolToolCall: <client_functions> block and <tool_call> replies.
	ProtocolToolCall
	// ProtocolAction: decision-module ACTION replies (Responses sources only).
	ProtocolAction
)

func (p Protocol) String() string {
	switch p {
	case ProtocolToolCall:
		return "tool_call"
	case ProtocolAction:
		return "action"
	default:
		return "none"
	}
}

// Alias tool-protocol values (config.WebTextModel.ToolProtocol).
const (
	toolProtocolAuto     = "auto"
	toolProtocolToolCall = "tool_call"
	toolProtocolAction   = "action"
)

// selectProtocol decides the protocol of a request. Requests without active
// tools keep the plain construction. ACTION is only used for Responses
// sources (Codex CLI); every other source uses <tool_call> whatever the alias
// configures. For Responses sources tool_call selects <tool_call>, and auto
// (also empty or unknown values) or action selects ACTION.
func selectProtocol(active bool, source, toolProtocol string) Protocol {
	if !active {
		return ProtocolNone
	}
	if source != formatResponses {
		return ProtocolToolCall
	}
	if strings.EqualFold(strings.TrimSpace(toolProtocol), toolProtocolToolCall) {
		return ProtocolToolCall
	}
	return ProtocolAction
}

// The ACTION and <tool_call> heads (actionHead, toolCallHead) are the v3
// identity texts in identity.go. Both keep the sentence that the client
// functions or actions are always available, so the model does not claim
// the tools are unavailable in the middle of a task.

// terminalPlaceholder is replaced by the terminal action name.
const terminalPlaceholder = "<TERMINAL>"

// actionFormatTemplate is the reply format of the ACTION protocol.
const actionFormatTemplate = "Reply format (strict):\n" +
	"ACTION: <action name>\n" +
	"```json\n" +
	"<one JSON object with the action's arguments>\n" +
	"```\n" +
	"For an action whose input is raw text, use a ```text block containing exactly the raw input instead of JSON.\n" +
	"or, only when the whole task is complete (or truly impossible):\n" +
	"ACTION: " + terminalPlaceholder + "\n" +
	"<final message to the user, in the user's language: what you changed and how it was verified>\n" +
	"\n" +
	"Rules:\n" +
	"- You may put one short sentence before ACTION explaining the step. Nothing after the closing fence.\n" +
	"- Exactly one ACTION per reply. Never claim an action ran before you have seen its result.\n" +
	"- Inspect files before editing them; after editing, run the relevant tests or checks and read the result."

// actionParallelRule replaces the "Exactly one ACTION per reply" rule of
// actionFormatTemplate when a reply may carry several actions.
const (
	actionOneRule      = "- You may put one short sentence before ACTION explaining the step. Nothing after the closing fence.\n- Exactly one ACTION per reply."
	actionParallelRule = "- You may put one short sentence before the first ACTION explaining the step. Nothing after the last closing fence.\n- When the next step consists of several independent actions whose arguments do not depend on each other's results (for example several lookups or reads the user asked for together), write one ACTION block for each of them in this same reply, one after another, each with its own fenced block; they run together and all their results come back in the next message. Actions that need an earlier result go in a later reply."
	// actionParallelAction replaces actionOneAction in actionHead.
	actionOneAction      = "performs exactly ONE action you choose from the list below, and sends you its result in the next message."
	actionParallelAction = "performs the action you choose from the list below (or several independent actions written together), and sends you the results in the next message."
	actionParallelRetry  = "(Your previous reply did not contain a valid ACTION. Reply with ACTION blocks in the required format.)"
)

// ACTION protocol texts placed in user messages.
const (
	actionInstructionsPrefix = "Instructions from the client application (follow them; you act only through ACTION replies):"
	actionListHeader         = "Available actions (name: purpose; arguments as JSON schema):"
	actionContinueNext       = "Continue: next ACTION."
	actionContinueResults    = "Continue: write the next ACTION, or ACTION: " + terminalPlaceholder + " when the task is complete."
	actionRequiredReminder   = "(This reply must be an ACTION calling one of the listed actions; ACTION: " + terminalPlaceholder + " is not allowed.)"
	actionSpecificReminder   = "(This reply must be ACTION: %s.)"
	actionRetryReminder      = "(Your previous reply did not contain a valid ACTION. Reply with exactly one ACTION block in the required format.)"
	// toolCallRetryReminder is the reminder of the <tool_call> retry.
	toolCallRetryReminder    = "(Your previous reply did not call a function. Call the function you need with a <tool_call> block; the client functions are available.)"
	actionDescriptionMaxRune = 300
)

// defaultTerminal is the terminal action name unless a client tool uses it.
const (
	defaultTerminal  = "done"
	fallbackTerminal = "task_complete"
)

// terminalName returns the terminal action name: "done", or "task_complete"
// (then "task_complete_1", ...) when the client declares a tool of that name.
func terminalName(tools *ToolSet) string {
	taken := func(name string) bool {
		if tools == nil {
			return false
		}
		for _, d := range tools.Decls {
			if strings.EqualFold(d.PromptName, name) || strings.EqualFold(d.Name, name) {
				return true
			}
		}
		return false
	}
	if !taken(defaultTerminal) {
		return defaultTerminal
	}
	if !taken(fallbackTerminal) {
		return fallbackTerminal
	}
	for i := 1; ; i++ {
		name := fmt.Sprintf("%s_%d", fallbackTerminal, i)
		if !taken(name) {
			return name
		}
	}
}

func withTerminal(s, terminal string) string {
	return strings.ReplaceAll(s, terminalPlaceholder, terminal)
}

// actionSystemText is the system message of an ACTION request; parallel
// allows several independent actions per reply.
func actionSystemText(terminal string, parallel bool) string {
	if !parallel {
		return actionHead + "\n\n" + withTerminal(actionFormatTemplate, terminal)
	}
	head := strings.Replace(actionHead, actionOneAction, actionParallelAction, 1)
	format := strings.Replace(actionFormatTemplate, actionOneRule, actionParallelRule, 1)
	return head + "\n\n" + withTerminal(format, terminal)
}

// fence wraps content in a code fence whose backtick run is longer than any
// run inside the content (at least three).
func fence(lang, content string) string {
	marker := fenceMarker(content)
	body := content
	if !strings.HasSuffix(body, "\n") {
		body += "\n"
	}
	return marker + lang + "\n" + body + marker
}

// fenceMarker returns a backtick run longer than any run inside content (at
// least three), so a fence made of it cannot be closed by the content.
func fenceMarker(content string) string {
	longest, run := 0, 0
	for i := 0; i < len(content); i++ {
		if content[i] == '`' {
			run++
			longest = max(longest, run)
			continue
		}
		run = 0
	}
	return strings.Repeat("`", max(longest+1, 3))
}

// compactRaw removes insignificant whitespace from a JSON document while
// keeping its key order (falls back to compactJSON for invalid input).
func compactRaw(s string) []byte {
	var buf bytes.Buffer
	if errCompact := json.Compact(&buf, []byte(s)); errCompact != nil {
		return compactJSON(s)
	}
	return buf.Bytes()
}

// renderActionCall renders a history call as an ACTION block.
func renderActionCall(f fragment) string {
	name := promptNameOf(f.callNS, f.callName)
	if f.isCustom {
		return "ACTION: " + name + "\n" + fence("text", f.callInput)
	}
	args := "{}"
	raw := f.callArgs
	switch {
	case raw.Type == gjson.String && gjson.Valid(raw.String()):
		args = string(compactRaw(raw.String()))
	case raw.Type == gjson.String:
		quoted, _ := marshalNoEscape(raw.String())
		args = string(quoted)
	case raw.Exists() && raw.Type != gjson.Null:
		args = string(compactRaw(raw.Raw))
	}
	return "ACTION: " + name + "\n" + fence("json", args)
}

// renderActionResult renders one history result.
func renderActionResult(name, callID, output string) string {
	return fmt.Sprintf("Result of %s (call %s):\n", name, callID) + fence("", output)
}

// firstLine returns the first line of s, cut to max runes.
func firstLine(s string, max int) string {
	line, _, _ := strings.Cut(strings.TrimSpace(s), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) <= max {
		return line
	}
	runes := []rune(line)
	return string(runes[:max])
}

// actionList renders the allowed actions.
func actionList(tools *ToolSet) string {
	var b strings.Builder
	b.WriteString(actionListHeader)
	for _, d := range tools.Allowed {
		b.WriteString("\n- ")
		b.WriteString(d.PromptName)
		b.WriteString(":")
		if desc := firstLine(d.Description, actionDescriptionMaxRune); desc != "" {
			b.WriteString(" ")
			b.WriteString(desc)
		}
		if d.Type == ToolTypeCustom {
			b.WriteString(" Input: raw text")
			if len(d.Format) > 0 {
				b.WriteString(" Format: ")
				b.Write(compactRaw(string(d.Format)))
			}
			continue
		}
		schema := json.RawMessage(`{}`)
		if len(d.Parameters) > 0 {
			schema = compactRaw(string(d.Parameters))
		}
		b.WriteString(" Arguments: ")
		b.Write(schema)
	}
	return b.String()
}

// actionForcedReminder is appended to the last user message for a forced
// tool choice ("" otherwise).
func actionForcedReminder(tools *ToolSet, terminal string) string {
	switch tools.Mode {
	case ChoiceRequired:
		return "\n\n" + withTerminal(actionRequiredReminder, terminal)
	case ChoiceSpecific:
		return "\n\n" + fmt.Sprintf(actionSpecificReminder, tools.Specific.PromptName)
	}
	return ""
}

// buildActionTexts builds the ACTION conversation:
//   - system: decision head + reply format;
//   - first user message: the client instructions (instructions,
//     system/developer messages, in order) followed by restored compaction
//     summaries; it is never merged with the next message;
//   - the remaining user/assistant messages in order, adjacent same-role
//     pieces merged; history calls as ACTION blocks, results as
//     "Result of" blocks with one Continue line after each run of results;
//   - "Continue: next ACTION." when the conversation does not end with a
//     user message; the action list in front of the last user message and
//     the forced-choice sentence after it.
//
// The prepare prompt is taken from the original fragments before the
// instructions move and the merging: the last user text, the rendered last
// result, or the Continue line after an assistant turn.
func buildActionTexts(frags []fragment, tools *ToolSet, terminal string, parallel bool) ([]roleText, string) {
	callNames := map[string]string{}
	for _, f := range frags {
		if f.kind == fragToolCall && f.callID != "" {
			if _, exists := callNames[f.callID]; !exists {
				callNames[f.callID] = promptNameOf(f.callNS, f.callName)
			}
		}
	}
	resultName := func(callID string) string {
		if name, ok := callNames[callID]; ok && name != "" {
			return name
		}
		return "unknown"
	}

	var instructions, summaries []string
	var rest []fragment
	for _, f := range frags {
		switch {
		case f.role == RoleSystem && f.summary:
			summaries = append(summaries, f.text)
		case f.role == RoleSystem:
			instructions = append(instructions, f.text)
		default:
			rest = append(rest, f)
		}
	}

	// The prepare prompt comes from the last original (non-instruction) fragment.
	prompt := actionContinueNext
	if n := len(rest); n > 0 {
		last := rest[n-1]
		switch {
		case last.kind == fragToolResult:
			prompt = renderActionResult(resultName(last.callID), last.callID, last.output)
		case last.role == RoleUser:
			prompt = last.text
		}
	}

	var texts []roleText
	var lead []string
	if len(instructions) > 0 {
		lead = append(lead, actionInstructionsPrefix+"\n\n"+strings.Join(instructions, "\n\n"))
	}
	lead = append(lead, summaries...)
	if len(lead) > 0 {
		texts = append(texts, roleText{role: RoleUser, text: strings.Join(lead, "\n\n")})
	}
	leadCount := len(texts)

	continueResults := withTerminal(actionContinueResults, terminal)
	for i, f := range rest {
		var text string
		switch f.kind {
		case fragToolCall:
			text = renderActionCall(f)
		case fragToolResult:
			text = renderActionResult(resultName(f.callID), f.callID, f.output)
			if i+1 >= len(rest) || rest[i+1].kind != fragToolResult {
				text += "\n" + continueResults
			}
		default:
			text = f.text
		}
		if len(texts) > leadCount && texts[len(texts)-1].role == f.role {
			texts[len(texts)-1].text += "\n\n" + text
			continue
		}
		texts = append(texts, roleText{role: f.role, text: text})
	}
	if len(texts) == leadCount || texts[len(texts)-1].role != RoleUser {
		texts = append(texts, roleText{role: RoleUser, text: actionContinueNext})
	}
	last := &texts[len(texts)-1]
	last.text = actionList(tools) + "\n\n" + last.text + actionForcedReminder(tools, terminal)
	texts = append([]roleText{{role: RoleSystem, text: actionSystemText(terminal, parallel)}}, texts...)
	return texts, prompt
}

// RetryRequest returns the request of the internal retry of a buffered tool
// request (BufferedTools): the same conversation with the retry reminder of
// its protocol after the last user message and new message ids. It returns
// nil for other requests.
func (r *Request) RetryRequest() *Request {
	if r == nil || !r.BufferedTools() || len(r.Messages) == 0 {
		return nil
	}
	reminder := actionRetryReminder
	if r.ParallelActions {
		reminder = actionParallelRetry
	}
	if r.Protocol == ProtocolToolCall {
		reminder = toolCallRetryReminder
	}
	out := *r
	texts := make([]roleText, len(r.Messages))
	lastUser := -1
	for i, m := range r.Messages {
		texts[i] = roleText{role: m.Role, text: m.Text}
		if m.Role == RoleUser {
			lastUser = i
		}
	}
	if lastUser >= 0 {
		texts[lastUser].text += "\n\n" + reminder
	}
	base := r.Messages[len(r.Messages)-1].CreateTime + 1
	out.Messages = nil
	out.setMessages(texts, base)
	return &out
}

// BufferedTools reports whether the request uses the buffered tool mode:
// nothing reaches the client before the complete reply is decided, every
// conversation draws from the send budget, and a reply without a valid call
// can enter the fallback (one reminder retry). ACTION requests always use
// it; <tool_call> requests once the history holds a client tool call (D1).
// First-turn <tool_call> and tool-less requests keep streaming.
func (r *Request) BufferedTools() bool {
	if r == nil {
		return false
	}
	switch r.Protocol {
	case ProtocolAction:
		return true
	case ProtocolToolCall:
		return r.HistoryCalls
	default:
		return false
	}
}

// GiveUpCheck reports whether give-up detection applies: the request has
// active tools and its normalized history already holds a client tool call
// (Chat tool_calls, Responses function_call/custom_tool_call, Claude
// tool_use all become one). Tool declarations alone do not count.
func (r *Request) GiveUpCheck() bool {
	return r != nil && r.Protocol != ProtocolNone && r.HistoryCalls
}
