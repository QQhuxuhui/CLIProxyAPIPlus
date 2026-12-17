package webtext

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/router-for-me/CLIProxyAPI/v7/internal/runtime/executor/webimage"
	"github.com/tidwall/gjson"
)

// Source format identifiers (same values as sdk/translator formats).
const (
	formatOpenAI    = "openai"
	formatResponses = "openai-response"
	formatClaude    = "claude"
	formatGemini    = "gemini"
)

// continuePrompt is appended when the conversation would otherwise end with an
// assistant turn, which makes the web model repeat its previous answer.
const continuePrompt = "请继续。"

// compactionSummaryPrefix introduces a restored compaction summary.
const compactionSummaryPrefix = "以下是此前对话的摘要：\n"

// Web message roles.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
)

// Message is one web conversation message.
type Message struct {
	ID         string
	Role       string
	Text       string
	CreateTime float64
}

// Request is the web conversation built from one codex Responses request.
type Request struct {
	Messages         []Message
	PromptForPrepare string
	Tools            *ToolSet
	// Protocol is the tool calling protocol of the request.
	Protocol Protocol
	// HistoryCalls is set when the normalized history holds at least one
	// client tool call (enables the buffered <tool_call> mode and give-up
	// detection).
	HistoryCalls bool
	// Terminal is the ACTION name that ends the task (ProtocolAction only).
	Terminal string
	// ParallelActions is set when an ACTION reply may carry several
	// actions (ProtocolAction only, BuildOptions.ParallelActions).
	ParallelActions bool
	// MaxOutputTokens is the proxy-side output budget (0 = unlimited).
	MaxOutputTokens int
	// Stop holds the Chat Completions stop sequences (Chat source only).
	Stop []string
	// ReasoningEffort is reasoning.effort of the codex body.
	ReasoningEffort string
	// HistoryIDs are the ids of every message sent upstream (echo detection).
	HistoryIDs map[string]struct{}
	// HistoryAssistantTexts are the assistant texts sent upstream (possible_echo counter).
	HistoryAssistantTexts []string
	// Language is the upstream request language tag (OAI-Language), set by
	// the executor from RequestLanguage.
	Language string
	// PublicTexts are the client's own texts (instructions, messages, tool
	// history and tool declarations) before any injected head, protocol
	// text or reminder: the source of the public input token count (R2-7).
	PublicTexts []string
	// UserTexts are the client's real user message texts in order (no tool
	// results, no client context blocks); language choice and the
	// announce-only plan exclusion read them.
	UserTexts []string

	// Images are the distinct input images of the request in placeholder
	// order ("[Image #n]" in the message texts). They are uploaded per
	// account and attached to the last user message.
	Images []webimage.InputImage
	// Archive is the zip attachment that carries the request images instead
	// of Images (requests above the inline image limit). It is uploaded per
	// account as a file and attached to the last user message.
	Archive *webimage.InputFile

	// newID regenerates message ids for the ACTION retry request.
	newID func() string
}

// WebMessages returns the message objects for webimage.ConversationRequest.
// Uploaded images, when given, are attached to the last user message.
func (r *Request) WebMessages(images ...webimage.UploadedRef) []map[string]any {
	out := make([]map[string]any, 0, len(r.Messages))
	lastUser := -1
	for i, m := range r.Messages {
		if m.Role == RoleUser {
			lastUser = i
		}
		out = append(out, map[string]any{
			"id":          m.ID,
			"author":      map[string]any{"role": m.Role},
			"create_time": m.CreateTime,
			"content":     map[string]any{"content_type": "text", "parts": []any{m.Text}},
			"metadata":    map[string]any{},
		})
	}
	if len(images) > 0 && lastUser >= 0 {
		parts := make([]any, 0, len(images)+1)
		attachments := make([]any, 0, len(images))
		for _, ref := range images {
			// A file attachment has no content part: it is referenced from
			// the message metadata only.
			if ref.Part != nil {
				parts = append(parts, ref.Part)
			}
			attachments = append(attachments, ref.Attachment)
		}
		if len(parts) > 0 {
			parts = append(parts, r.Messages[lastUser].Text)
			out[lastUser]["content"] = map[string]any{"content_type": "multimodal_text", "parts": parts}
		}
		out[lastUser]["metadata"] = map[string]any{"attachments": attachments}
	}
	return out
}

// Texts returns the text of every message (input for limits and token counts).
func (r *Request) Texts() []string {
	out := make([]string, 0, len(r.Messages))
	for _, m := range r.Messages {
		out = append(out, m.Text)
	}
	return out
}

// BuildOptions are the inputs of Build.
type BuildOptions struct {
	// SourceFormat is the client request format (opts.SourceFormat).
	SourceFormat string
	// Original is the client request before any CPA rewrite. It provides the
	// source tool declarations (strict + schema) and the Chat stop sequences.
	// When empty, Body is used.
	Original []byte
	// Body is the final codex Responses body: translated, thinking applied,
	// payload rules applied, max_output_tokens restored.
	Body []byte
	// Parallel is the final parallel_tool_calls value after
	// RestoreCodexClientParallelToolCalls + NormalizeCodexParallelToolCalls
	// (see ParallelToolCalls).
	Parallel bool
	// ParallelActions lets an ACTION reply carry several independent
	// actions (alias parallel-tool-calls with Parallel). It has no effect on
	// the <tool_call> protocol, which follows Parallel.
	ParallelActions bool
	// GatewayStatus is the configured web-text error-status.
	GatewayStatus int
	// ToolProtocol is the alias tool-protocol setting ("", auto, tool_call
	// or action). See selectProtocol.
	ToolProtocol string
	// MaxImages is web-text.max-images: the number of distinct input images
	// a request may carry inline (0 = images are rejected).
	MaxImages int
	// ZipImages sends the request images as one zip attachment (see
	// PlanImages); ZipMaxImages and ZipMaxBytes are its limits.
	ZipImages    bool
	ZipMaxImages int
	ZipMaxBytes  int
	// Now and NewID are optional hooks for deterministic tests.
	Now   func() time.Time
	NewID func() string
}

// ParallelToolCalls returns parallel_tool_calls of a codex body; a missing
// field means true, as in the Responses API.
func ParallelToolCalls(body []byte) bool {
	v := gjson.GetBytes(body, "parallel_tool_calls")
	if !v.Exists() {
		return true
	}
	return v.Type != gjson.False
}

// ValidateOriginal runs every history and input check on the client request
// before any translator or payload rule can drop items: previous_response_id,
// conversation, compaction_trigger, the Responses input item and content block
// whitelists, and attachments of each source format.
func ValidateOriginal(source string, original []byte, gatewayStatus int) error {
	return ValidateOriginalWithImages(source, original, gatewayStatus, 0)
}

// ValidateOriginalWithImages is ValidateOriginal with up to maxImages distinct
// base64 images allowed in Responses and Chat Completions requests.
func ValidateOriginalWithImages(source string, original []byte, gatewayStatus, maxImages int) error {
	if len(original) == 0 || !gjson.ValidBytes(original) {
		return nil
	}
	root := gjson.ParseBytes(original)
	switch source {
	case formatOpenAI:
		return validateChatAttachments(root, maxImages > 0)
	case formatClaude:
		return validateClaudeAttachments(root)
	case formatGemini:
		return validateGeminiAttachments(root)
	case formatResponses:
		if errRef := validateSessionReferences(root, gatewayStatus); errRef != nil {
			return errRef
		}
		return validateResponsesInput(root.Get("input"), gatewayStatus, newImageCollector(maxImages, false))
	default:
		return nil
	}
}

// validateSessionReferences rejects top-level previous_response_id and
// conversation references of a Responses body. It runs on the client request
// and again on the final body, where interceptors or payload rules may have
// added them.
func validateSessionReferences(root gjson.Result, gatewayStatus int) error {
	if id := root.Get("previous_response_id"); id.Exists() && strings.TrimSpace(id.String()) != "" {
		return NewUnsupportedHistory(gatewayStatus, "previous_response_id is not supported")
	}
	if hasConversationReference(root.Get("conversation")) {
		return NewUnsupportedHistory(gatewayStatus, "conversation references are not supported")
	}
	return nil
}

func hasConversationReference(conv gjson.Result) bool {
	switch {
	case conv.Type == gjson.String:
		return strings.TrimSpace(conv.String()) != ""
	case conv.IsObject():
		return strings.TrimSpace(conv.Get("id").String()) != ""
	default:
		return false
	}
}

// validateResponsesInput applies the input item whitelist without converting.
func validateResponsesInput(input gjson.Result, gatewayStatus int, imgs *imageCollector) error {
	if !input.IsArray() {
		return nil
	}
	for _, item := range input.Array() {
		if _, errItem := convertItem(item, gatewayStatus, imgs); errItem != nil {
			return errItem
		}
	}
	return nil
}

func validateChatAttachments(root gjson.Result, allowImages bool) error {
	for _, msg := range root.Get("messages").Array() {
		content := msg.Get("content")
		if content.Type == gjson.String && msg.Get("role").String() == "tool" {
			if parsed := gjson.Parse(content.String()); parsed.IsArray() {
				if errParts := chatPartsAttachment(parsed, allowImages); errParts != nil {
					return errParts
				}
			}
		}
		if errParts := chatPartsAttachment(content, allowImages); errParts != nil {
			return errParts
		}
	}
	return nil
}

// chatPartsAttachment rejects attachments of a Chat content. Images pass when
// allowed: their count and form are checked on the translated body.
func chatPartsAttachment(content gjson.Result, allowImages bool) error {
	if !content.IsArray() {
		return nil
	}
	for _, part := range content.Array() {
		switch t := part.Get("type").String(); t {
		case "image_url", "input_image":
			if !allowImages {
				return NewUnsupportedInput(t + " content")
			}
		case "input_audio", "file", "input_file":
			return NewUnsupportedInput(t + " content")
		}
	}
	return nil
}

func validateClaudeAttachments(root gjson.Result) error {
	var check func(blocks gjson.Result) error
	check = func(blocks gjson.Result) error {
		if !blocks.IsArray() {
			return nil
		}
		for _, block := range blocks.Array() {
			switch t := block.Get("type").String(); t {
			case "image", "document":
				return NewUnsupportedInput(t + " content")
			case "tool_result":
				if errNested := check(block.Get("content")); errNested != nil {
					return errNested
				}
			}
		}
		return nil
	}
	for _, msg := range root.Get("messages").Array() {
		if errMsg := check(msg.Get("content")); errMsg != nil {
			return errMsg
		}
	}
	return nil
}

// geminiMediaKeys are the Gemini Part fields that carry media.
var geminiMediaKeys = []string{"inlineData", "inline_data", "fileData", "file_data"}

// validateGeminiAttachments rejects media at Gemini Part level only:
// contents[].parts[] and the parts of a functionResponse. Fields with the same
// names inside functionCall.args or functionResponse.response are business
// JSON and are not inspected.
func validateGeminiAttachments(root gjson.Result) error {
	mediaKey := func(parts gjson.Result) string {
		for _, part := range parts.Array() {
			for _, key := range geminiMediaKeys {
				if part.Get(key).Exists() {
					return key
				}
			}
		}
		return ""
	}
	for _, content := range root.Get("contents").Array() {
		parts := content.Get("parts")
		found := mediaKey(parts)
		if found == "" {
			for _, part := range parts.Array() {
				for _, name := range []string{"functionResponse", "function_response"} {
					if found = mediaKey(part.Get(name).Get("parts")); found != "" {
						break
					}
				}
				if found != "" {
					break
				}
			}
		}
		if found != "" {
			return NewUnsupportedInput(found + " content")
		}
	}
	return nil
}

// fragment kinds used while merging adjacent pieces.
const (
	fragPlain = iota
	fragToolCall
	fragToolResult
)

type fragment struct {
	role string
	text string
	kind int
	// call fields for history tool calls (resolved to prompt names later).
	callID    string
	callName  string
	callNS    string
	callArgs  gjson.Result
	callInput string
	isCustom  bool
	// result fields.
	output string
	// summary marks a restored compaction summary (role system).
	summary bool
	// agent marks a message between agents: a user-role turn that is not
	// the user's own words.
	agent bool
}

// convertItem converts one Responses input item into fragments, enforcing the
// whitelist. It returns no fragments for ignored items.
func convertItem(item gjson.Result, gatewayStatus int, imgs *imageCollector) ([]fragment, error) {
	typ := item.Get("type").String()
	if typ == "" && item.Get("role").Exists() {
		typ = "message"
	}
	switch typ {
	case "message":
		text, errContent := contentText(item.Get("content"), gatewayStatus, imgs)
		if errContent != nil {
			return nil, errContent
		}
		role := strings.ToLower(item.Get("role").String())
		switch role {
		case "developer", "system":
			role = RoleSystem
		case "assistant":
			role = RoleAssistant
		default:
			role = RoleUser
		}
		return []fragment{{role: role, text: text, kind: fragPlain}}, nil
	case "function_call":
		return []fragment{{
			role: RoleAssistant, kind: fragToolCall,
			callID: item.Get("call_id").String(), callName: item.Get("name").String(), callNS: item.Get("namespace").String(),
			callArgs: item.Get("arguments"),
		}}, nil
	case "custom_tool_call":
		return []fragment{{
			role: RoleAssistant, kind: fragToolCall, isCustom: true,
			callID: item.Get("call_id").String(), callName: item.Get("name").String(), callNS: item.Get("namespace").String(),
			callInput: item.Get("input").String(),
		}}, nil
	case "function_call_output", "custom_tool_call_output":
		output, errOutput := toolOutputText(item.Get("output"), gatewayStatus, imgs)
		if errOutput != nil {
			return nil, errOutput
		}
		return []fragment{{role: RoleUser, kind: fragToolResult, callID: item.Get("call_id").String(), output: output}}, nil
	case "reasoning", "additional_tools":
		return nil, nil
	case "configuration_update", "web_search_call", "tool_search_call", "tool_search_output":
		// Records without conversation content of their own: a settings
		// change, a past built-in web search (its findings are in the
		// assistant text that follows) and the client's tool discovery.
		return nil, nil
	case "agent_message":
		text, ok := agentMessageText(item)
		if !ok {
			return nil, NewUnsupportedHistory(gatewayStatus, "agent_message with unreadable content is not supported")
		}
		return []fragment{{role: RoleUser, text: text, kind: fragPlain, agent: true}}, nil
	case "compaction", "compaction_summary":
		summary := compactionSummary(item)
		if summary == "" {
			return nil, NewUnsupportedHistory(gatewayStatus, typ+" without a readable summary")
		}
		return []fragment{{role: RoleSystem, text: compactionSummaryPrefix + summary, kind: fragPlain, summary: true}}, nil
	case "compaction_trigger":
		return nil, NewUnsupportedHistory(gatewayStatus, "compaction_trigger input items are not supported")
	default:
		return nil, NewUnsupportedHistory(gatewayStatus, fmt.Sprintf("input item type %q is not supported", typ))
	}
}

// agentMessageText returns the readable text of a message between agents
// (Codex multi-agent sessions): the client's own header (message type, task,
// sender) and payload, introduced by the sender and the recipient. ok is false
// when a part is not text (an encrypted payload cannot be recovered) or the
// message is empty.
func agentMessageText(item gjson.Result) (string, bool) {
	var parts []string
	for _, part := range item.Get("content").Array() {
		switch part.Get("type").String() {
		case "input_text", "output_text", "text":
			parts = append(parts, part.Get("text").String())
		default:
			return "", false
		}
	}
	body := strings.TrimSpace(strings.Join(parts, ""))
	if body == "" {
		return "", false
	}
	return fmt.Sprintf("[Message between agents, from %s to %s]\n%s", item.Get("author").String(), item.Get("recipient").String(), body), true
}

// contentText concatenates whitelisted text blocks of a message content. An
// image block becomes its "[Image #n]" placeholder when imgs accepts it.
func contentText(content gjson.Result, gatewayStatus int, imgs *imageCollector) (string, error) {
	switch {
	case !content.Exists() || content.Type == gjson.Null:
		return "", nil
	case content.Type == gjson.String:
		return content.String(), nil
	case content.IsArray():
		parts := make([]string, 0, len(content.Array()))
		for _, block := range content.Array() {
			switch t := block.Get("type").String(); t {
			case "input_text", "output_text", "text":
				parts = append(parts, block.Get("text").String())
			case "input_image":
				placeholder, errImage := imgs.add(block)
				if errImage != nil {
					return "", errImage
				}
				if imgs != nil && imgs.meter != nil {
					// Metering mode: the image is counted by the meter
					// and is not part of the text.
					continue
				}
				parts = append(parts, placeholder)
			case "input_file", "input_audio":
				return "", NewUnsupportedInput(t + " content")
			default:
				return "", NewUnsupportedHistory(gatewayStatus, fmt.Sprintf("content block type %q is not supported", t))
			}
		}
		return strings.Join(parts, "\n"), nil
	default:
		return "", NewUnsupportedHistory(gatewayStatus, "message content must be a string or a list of text blocks")
	}
}

// toolOutputText extracts the text of a tool output (string or block list).
func toolOutputText(output gjson.Result, gatewayStatus int, imgs *imageCollector) (string, error) {
	switch {
	case !output.Exists() || output.Type == gjson.Null:
		return "", nil
	case output.Type == gjson.String:
		return output.String(), nil
	case output.IsArray():
		return contentText(output, gatewayStatus, imgs)
	default:
		return output.Raw, nil
	}
}

// compactionSummary extracts readable summary text from a compaction item.
func compactionSummary(item gjson.Result) string {
	var parts []string
	collect := func(v gjson.Result) {
		switch {
		case v.Type == gjson.String:
			if s := strings.TrimSpace(v.String()); s != "" {
				parts = append(parts, s)
			}
		case v.IsArray():
			for _, x := range v.Array() {
				if x.Type == gjson.String {
					if s := strings.TrimSpace(x.String()); s != "" {
						parts = append(parts, s)
					}
					continue
				}
				if s := strings.TrimSpace(x.Get("text").String()); s != "" {
					parts = append(parts, s)
				}
			}
		case v.IsObject():
			if s := strings.TrimSpace(v.Get("text").String()); s != "" {
				parts = append(parts, s)
			}
		}
	}
	collect(item.Get("summary"))
	collect(item.Get("text"))
	collect(item.Get("content"))
	return strings.Join(parts, "\n")
}

// Build converts the final codex Responses body into web messages. The client
// original request must already have passed ValidateOriginal; Build applies
// the same whitelist again on the final body.
func Build(opts BuildOptions) (*Request, error) {
	body := opts.Body
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil, NewUnsupportedHistory(opts.GatewayStatus, "request body is not valid JSON")
	}
	original := opts.Original
	if len(original) == 0 {
		original = body
	}
	now := time.Now
	if opts.Now != nil {
		now = opts.Now
	}
	newID := uuid.NewString
	if opts.NewID != nil {
		newID = opts.NewID
	}
	root := gjson.ParseBytes(body)
	if errRef := validateSessionReferences(root, opts.GatewayStatus); errRef != nil {
		return nil, errRef
	}

	tools := collectToolDecls(root)
	tools.Parallel = opts.Parallel
	tools.bindSourceDeclarations(sourceDeclarations(opts.SourceFormat, original))
	if errChoice := tools.applyToolChoice(root.Get("tool_choice")); errChoice != nil {
		return nil, errChoice
	}
	if errSchemas := tools.PrepareSchemas(); errSchemas != nil {
		return nil, errSchemas
	}

	imgs := newImageCollector(opts.MaxImages, true)
	if opts.ZipImages {
		imgs = &imageCollector{max: opts.ZipMaxImages, decode: true, zip: true, budget: opts.ZipMaxBytes}
	}
	frags, errFrags := requestFragments(root, opts.GatewayStatus, imgs)
	if errFrags != nil {
		return nil, errFrags
	}

	protocol := selectProtocol(tools.Active(), opts.SourceFormat, opts.ToolProtocol)
	var texts []roleText
	var promptForPrepare, terminal string
	switch protocol {
	case ProtocolAction:
		terminal = terminalName(tools)
		texts, promptForPrepare = buildActionTexts(frags, tools, terminal, opts.ParallelActions)
	default:
		texts = renderFragments(frags)
		if len(texts) == 0 || texts[len(texts)-1].role != RoleUser {
			texts = append(texts, roleText{role: RoleUser, text: continuePrompt})
		}
		// The prepare request carries the client's own last user text.
		promptForPrepare = texts[len(texts)-1].text
		texts = injectToolPrompt(texts, tools)
	}

	texts = injectIdentity(texts)

	// The zip attachment: only for requests without active client tools,
	// whose protocols forbid the upstream code tools that open the archive.
	var archive *webimage.InputFile
	if opts.ZipImages && imgs != nil && len(imgs.images) > 0 {
		if tools.Active() {
			return nil, NewUnsupportedInput(fmt.Sprintf("more than %d images in one request", opts.MaxImages))
		}
		packed, errArchive := buildImageArchive(imgs.images, opts.ZipMaxBytes)
		if errArchive != nil {
			return nil, errArchive
		}
		archive = packed
		// injectIdentity guarantees a leading system text.
		texts[0].text += "\n\n" + zipImagesNote(len(imgs.images))
	}

	historyCalls := false
	for _, f := range frags {
		if f.kind == fragToolCall {
			historyCalls = true
			break
		}
	}
	req := &Request{
		HistoryCalls:    historyCalls,
		Tools:           tools,
		Protocol:        protocol,
		Terminal:        terminal,
		ParallelActions: protocol == ProtocolAction && opts.ParallelActions,
		ReasoningEffort: strings.ToLower(strings.TrimSpace(root.Get("reasoning.effort").String())),
		HistoryIDs:      map[string]struct{}{},
		PublicTexts:     publicTexts(frags, clientToolDeclarations(root)),
		UserTexts:       userTexts(frags),
		newID:           newID,
	}
	if archive != nil {
		req.Archive = archive
	} else if imgs != nil {
		req.Images = imgs.images
	}
	if v := root.Get("max_output_tokens"); v.Exists() && v.Int() > 0 && float64(v.Int()) == v.Float() {
		req.MaxOutputTokens = int(v.Int())
	}
	if opts.SourceFormat == formatOpenAI {
		req.Stop = chatStopSequences(gjson.GetBytes(original, "stop"))
	}
	base := float64(now().UnixMilli()) / 1000
	req.setMessages(texts, base)
	req.PromptForPrepare = promptForPrepare
	return req, nil
}

// requestFragments converts the instructions and input of a Responses-form
// body into fragments.
func requestFragments(root gjson.Result, gatewayStatus int, imgs *imageCollector) ([]fragment, error) {
	var frags []fragment
	if instr := strings.TrimSpace(root.Get("instructions").String()); instr != "" {
		frags = append(frags, fragment{role: RoleSystem, text: root.Get("instructions").String(), kind: fragPlain})
	}
	input := root.Get("input")
	switch {
	case input.Type == gjson.String:
		frags = append(frags, fragment{role: RoleUser, text: input.String(), kind: fragPlain})
	case input.IsArray():
		for _, item := range input.Array() {
			converted, errItem := convertItem(item, gatewayStatus, imgs)
			if errItem != nil {
				return nil, errItem
			}
			frags = append(frags, converted...)
		}
	}
	return frags, nil
}

// ClientTexts returns the public texts (R2-7) and the real user texts (R3-3,
// R2-8) of the client's own request. body is that request translated to the
// Responses form before thinking, admin payload rules and request
// interceptors, so none of them changes the reported input tokens or the
// user's last words. The tool declarations are counted as the client
// submitted them in source (the original body in the source protocol), not
// as the translator rewrote them.
func ClientTexts(body []byte, sourceFormat string, source []byte, gatewayStatus int) (public, user []string, err error) {
	// Images only leave their placeholder in the public token count.
	public, user, _, err = clientTexts(body, sourceFormat, source, gatewayStatus, &imageCollector{lenient: true})
	return public, user, err
}

// ShapeInput is what the codex-shape input count is made of, all read from
// one version of the request.
type ShapeInput struct {
	// Texts are the public texts without image placeholders.
	Texts []string
	// ImageTokens are the tokens of every input_image block.
	ImageTokens int64
	// HasSystem reports instructions or a system/developer message with
	// text (the base-instructions prefix is not applied then).
	HasSystem bool
	// ToolText is the compact text of the tool declarations
	// (renderToolDeclarations) and ToolCount their number.
	ToolText  string
	ToolCount int
}

// ClientShapeInput returns the codex-shape input parts of a request, with
// the arguments of ClientTexts. Images are counted by size and detail
// instead of leaving a placeholder.
func ClientShapeInput(body []byte, sourceFormat string, source []byte, gatewayStatus int) (ShapeInput, error) {
	meter := &imageMeter{}
	public, _, info, err := clientTexts(body, sourceFormat, source, gatewayStatus, &imageCollector{lenient: true, meter: meter})
	if err != nil {
		return ShapeInput{}, err
	}
	return ShapeInput{Texts: public, ImageTokens: meter.tokens, HasSystem: info.hasSystem, ToolText: info.toolText, ToolCount: info.toolCount}, nil
}

// clientInfo is what clientTexts learns besides the texts.
type clientInfo struct {
	hasSystem bool
	// toolText and toolCount are only set in metering mode.
	toolText  string
	toolCount int
}

func clientTexts(body []byte, sourceFormat string, source []byte, gatewayStatus int, imgs *imageCollector) (public, user []string, info clientInfo, err error) {
	if len(body) == 0 || !gjson.ValidBytes(body) {
		return nil, nil, info, NewUnsupportedHistory(gatewayStatus, "request body is not valid JSON")
	}
	root := gjson.ParseBytes(body)
	frags, errFrags := requestFragments(root, gatewayStatus, imgs)
	if errFrags != nil {
		return nil, nil, info, errFrags
	}
	for _, f := range frags {
		if f.role == RoleSystem && f.kind == fragPlain && !f.summary && strings.TrimSpace(f.text) != "" {
			info.hasSystem = true
			break
		}
	}
	tools := clientToolDeclarations(root)
	publicFrags := frags
	user = userTexts(frags)
	var results []string
	if len(source) > 0 && gjson.ValidBytes(source) {
		src := gjson.ParseBytes(source)
		tools = sourceToolDeclarations(sourceFormat, src)
		if texts, ok := sourceUserTexts(sourceFormat, src); ok {
			user = texts
		}
		if raw, ok := sourceToolResults(sourceFormat, src); ok {
			// The tool results are counted as submitted, not as the
			// translator shortened them.
			publicFrags = make([]fragment, 0, len(frags))
			for _, f := range frags {
				if f.kind != fragToolResult {
					publicFrags = append(publicFrags, f)
				}
			}
			results = raw
		}
	}
	if imgs != nil && imgs.meter != nil {
		// Metering mode: the tools are counted from their compact text in
		// the Responses form, not from the raw declarations.
		info.toolText, info.toolCount = renderToolDeclarations(clientToolDeclarations(root))
		tools = nil
	}
	return append(publicTexts(publicFrags, tools), results...), user, info, nil
}

// sourceUserTexts returns the user message texts of a client body in its own
// protocol when the translator splits one message: a Gemini content becomes
// one message per text part, so its parts are joined back into one text
// (thought parts, tool results and other non-text parts skipped). ok is false
// for the other protocols, whose translated messages are read.
func sourceUserTexts(sourceFormat string, root gjson.Result) (out []string, ok bool) {
	if sourceFormat != formatGemini {
		return nil, false
	}
	for _, content := range root.Get("contents").Array() {
		if role := content.Get("role").String(); role != "" && role != "user" {
			continue
		}
		var parts []string
		for _, part := range content.Get("parts").Array() {
			text := part.Get("text")
			if text.Type != gjson.String || part.Get("thought").Bool() {
				continue
			}
			if t := realUserText(text.String()); strings.TrimSpace(t) != "" {
				parts = append(parts, t)
			}
		}
		if len(parts) > 0 {
			out = append(out, strings.Join(parts, "\n\n"))
		}
	}
	return out, true
}

// sourceToolResults returns the tool results of a client body in its own
// protocol when the translator keeps only part of them: Gemini
// functionResponse.response objects (the translator copies only
// response.result when present). ok is false for the other protocols, whose
// translated results are counted.
func sourceToolResults(sourceFormat string, root gjson.Result) (out []string, ok bool) {
	if sourceFormat != formatGemini {
		return nil, false
	}
	for _, content := range root.Get("contents").Array() {
		for _, part := range content.Get("parts").Array() {
			fr := part.Get("functionResponse")
			if !fr.Exists() {
				fr = part.Get("function_response")
			}
			if !fr.Exists() {
				continue
			}
			if resp := fr.Get("response"); resp.Exists() {
				out = append(out, resp.Raw)
			}
		}
	}
	return out, true
}

// sourceToolDeclarations returns the raw tool declarations of a client body
// in its own protocol: Claude tools, Chat tools and functions, Gemini
// functionDeclarations, Responses tools and additional_tools items.
func sourceToolDeclarations(sourceFormat string, root gjson.Result) []string {
	var out []string
	addRaw := func(v gjson.Result) {
		if v.IsArray() && len(v.Array()) > 0 {
			out = append(out, v.Raw)
		}
	}
	switch sourceFormat {
	case formatClaude:
		addRaw(root.Get("tools"))
	case formatOpenAI:
		addRaw(root.Get("tools"))
		addRaw(root.Get("functions"))
	case formatGemini:
		for _, tool := range root.Get("tools").Array() {
			addRaw(tool.Get("functionDeclarations"))
			addRaw(tool.Get("function_declarations"))
		}
	default:
		out = clientToolDeclarations(root)
	}
	return out
}

// clientToolDeclarations returns the raw tool declarations of a Responses-form
// body: the top-level tools and the tools of every input[] additional_tools
// item, as toolcall.go reads them for the upstream request.
func clientToolDeclarations(root gjson.Result) []string {
	var out []string
	if tools := root.Get("tools"); tools.IsArray() && len(tools.Array()) > 0 {
		out = append(out, tools.Raw)
	}
	if input := root.Get("input"); input.IsArray() {
		for _, item := range input.Array() {
			if item.Get("type").String() != "additional_tools" {
				continue
			}
			if tools := item.Get("tools"); tools.IsArray() && len(tools.Array()) > 0 {
				out = append(out, tools.Raw)
			}
		}
	}
	return out
}

// publicTexts returns the client's own content of a request: every fragment
// as the client gave it (text, call name with arguments or input, result
// output) and the raw tool declarations. Nothing the proxy adds (identity,
// protocol heads, tool block, continue prompts, reminders, the compaction
// summary prefix) is included.
func publicTexts(frags []fragment, tools []string) []string {
	out := make([]string, 0, len(frags)+len(tools))
	for _, f := range frags {
		switch f.kind {
		case fragToolCall:
			args := f.callInput
			if !f.isCustom {
				args = f.callArgs.String()
			}
			out = append(out, promptNameOf(f.callNS, f.callName)+args)
		case fragToolResult:
			out = append(out, f.output)
		default:
			text := f.text
			if f.summary {
				// The compaction summary prefix is proxy text.
				text = strings.TrimPrefix(text, compactionSummaryPrefix)
			}
			out = append(out, text)
		}
	}
	return append(out, tools...)
}

// userTexts returns the texts of the client's real user messages in order:
// plain user fragments only, without tool results and without the context
// blocks clients inject (clientContextBlockRe, the Codex AGENTS.md
// instructions). A message wrapped in another tag (<task>...</task>) is the
// user's own text: its inner text is kept.
func userTexts(frags []fragment) []string {
	var out []string
	for _, f := range frags {
		if f.role != RoleUser || f.kind != fragPlain || f.agent {
			continue
		}
		if text := realUserText(f.text); text != "" {
			out = append(out, text)
		}
	}
	return out
}

// clientContextBlockRe matches the context blocks Codex CLI, OpenCode and
// Claude Code inject as user messages (environment, instructions, shell
// command echoes, aborted-turn notes, reminders); they are not the user's
// words.
var clientContextBlockRe = regexp.MustCompile(`(?is)<(?:environment_context|user_instructions|user_shell_command|turn_aborted|instructions|system-reminder|system_reminder|ide_context|skill)(?:\s[^>]*)?>.*?</(?:environment_context|user_instructions|user_shell_command|turn_aborted|instructions|system-reminder|system_reminder|ide_context|skill)>`)

// maxUnwrapTags bounds how many wrapping tags realUserText removes.
const maxUnwrapTags = 8

// unwrapSingleTag returns the inner text of s when s is wrapped as a whole in
// one XML-like tag (<name attrs>inner</name>). Only the open tag and the
// suffix are inspected, so the cost does not depend on the inner length.
func unwrapSingleTag(s string) (string, bool) {
	if len(s) < 2 || s[0] != '<' || !isASCIILetter(s[1]) {
		return "", false
	}
	i := 2
	for i < len(s) && (isASCIILetter(s[i]) || (s[i] >= '0' && s[i] <= '9') || strings.IndexByte("_.:-", s[i]) >= 0) {
		i++
	}
	name := s[1:i]
	if i >= len(s) {
		return "", false
	}
	switch s[i] {
	case '>':
	case ' ', '\t', '\n', '\r', '\f':
		end := strings.IndexByte(s[i:], '>')
		if end < 0 {
			return "", false
		}
		i += end
	default:
		return "", false
	}
	openEnd := i + 1
	closing := "</" + name + ">"
	if !strings.HasSuffix(s, closing) || len(s)-len(closing) < openEnd {
		return "", false
	}
	return s[openEnd : len(s)-len(closing)], true
}

func isASCIILetter(c byte) bool { return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') }

// realUserText returns the user's own text of a user message: "" for an
// injected context block, the inner text of a message wrapped in one tag, the
// text itself otherwise.
func realUserText(text string) string {
	trimmed := strings.TrimSpace(text)
	if strings.HasPrefix(trimmed, "# AGENTS.md instructions") {
		return ""
	}
	if !strings.Contains(trimmed, "<") {
		return text
	}
	stripped := strings.TrimSpace(clientContextBlockRe.ReplaceAllString(trimmed, ""))
	if stripped == "" {
		return ""
	}
	if stripped != trimmed {
		text = stripped
	}
	for range maxUnwrapTags {
		inner, ok := unwrapSingleTag(stripped)
		if !ok {
			return text
		}
		stripped = strings.TrimSpace(inner)
		if stripped == "" {
			return ""
		}
		text = stripped
	}
	return text
}

// setMessages assigns ids and create times to texts and records the history
// ids and assistant texts used for echo detection.
func (r *Request) setMessages(texts []roleText, base float64) {
	newID := r.newID
	if newID == nil {
		newID = uuid.NewString
	}
	r.Messages = r.Messages[:0]
	r.HistoryIDs = map[string]struct{}{}
	r.HistoryAssistantTexts = nil
	for i, t := range texts {
		id := newID()
		r.Messages = append(r.Messages, Message{ID: id, Role: t.role, Text: t.text, CreateTime: base - float64(len(texts)-i)})
		r.HistoryIDs[id] = struct{}{}
		if t.role == RoleAssistant && strings.TrimSpace(t.text) != "" {
			r.HistoryAssistantTexts = append(r.HistoryAssistantTexts, t.text)
		}
	}
}

func chatStopSequences(stop gjson.Result) []string {
	var out []string
	switch {
	case stop.Type == gjson.String:
		if stop.String() != "" {
			out = append(out, stop.String())
		}
	case stop.IsArray():
		for _, s := range stop.Array() {
			if s.Type == gjson.String && s.String() != "" {
				out = append(out, s.String())
			}
		}
	}
	return out
}

type roleText struct {
	role string
	text string
}

// renderFragments pairs tool calls and results by call_id, renders the
// protocol text and merges adjacent assistant pieces and adjacent results.
func renderFragments(frags []fragment) []roleText {
	callNames := map[string]string{}
	for _, f := range frags {
		if f.kind != fragToolCall || f.callID == "" {
			continue
		}
		if _, exists := callNames[f.callID]; !exists {
			callNames[f.callID] = promptNameOf(f.callNS, f.callName)
		}
	}
	var out []roleText
	lastKind := -1
	for _, f := range frags {
		var text string
		switch f.kind {
		case fragToolCall:
			text = renderToolCall(f)
		case fragToolResult:
			name, ok := callNames[f.callID]
			if !ok || name == "" {
				name = "unknown"
			}
			text = fmt.Sprintf(`<tool_result name="%s" call_id="%s">%s</tool_result>`, escapeAttr(name), escapeAttr(f.callID), f.output)
		default:
			text = f.text
		}
		mergeable := len(out) > 0 && out[len(out)-1].role == f.role &&
			((f.role == RoleAssistant) || (f.kind == fragToolResult && lastKind == fragToolResult))
		if mergeable {
			out[len(out)-1].text += "\n" + text
		} else {
			out = append(out, roleText{role: f.role, text: text})
		}
		lastKind = f.kind
	}
	return out
}

func renderToolCall(f fragment) string {
	name := promptNameOf(f.callNS, f.callName)
	var payload []byte
	if f.isCustom {
		payload, _ = marshalNoEscape(struct {
			Name   string `json:"name"`
			CallID string `json:"call_id"`
			Input  string `json:"input"`
		}{name, f.callID, f.callInput})
	} else {
		args := json.RawMessage(`{}`)
		raw := f.callArgs
		switch {
		case raw.Type == gjson.String && gjson.Valid(raw.String()):
			args = compactJSON(raw.String())
		case raw.Type == gjson.String:
			quoted, _ := marshalNoEscape(raw.String())
			args = quoted
		case raw.Exists() && raw.Type != gjson.Null:
			args = compactJSON(raw.Raw)
		}
		payload, _ = marshalNoEscape(struct {
			Name      string          `json:"name"`
			CallID    string          `json:"call_id"`
			Arguments json.RawMessage `json:"arguments"`
		}{name, f.callID, args})
	}
	return "<tool_call>" + string(payload) + "</tool_call>"
}

func compactJSON(s string) json.RawMessage {
	var v any
	dec := json.NewDecoder(strings.NewReader(s))
	dec.UseNumber()
	if errDecode := dec.Decode(&v); errDecode != nil {
		quoted, _ := marshalNoEscape(s)
		return quoted
	}
	out, errMarshal := marshalNoEscape(v)
	if errMarshal != nil {
		quoted, _ := marshalNoEscape(s)
		return quoted
	}
	return out
}

func escapeAttr(s string) string {
	s = strings.ReplaceAll(s, "&", "&amp;")
	s = strings.ReplaceAll(s, `"`, "&quot;")
	s = strings.ReplaceAll(s, "<", "&lt;")
	return strings.ReplaceAll(s, ">", "&gt;")
}

// The web model treats tool lists in the system message (headings such as
// "# Tools") as its own native tools and calls them through its built-in
// tool channel instead of writing <tool_call> text, so the declarations and
// the call protocol go into the last user message (live A/B 2026-12-08:
// valid text calls 11/12 there vs 0/12 with "# Tools" in system and 3-4/12
// with neutral system headings). The system message only carries the
// decision-module head (toolCallHead) in front of the client's own text.

// Delimiters of the tool block prepended to the last user message.
const (
	toolBlockOpen  = "<client_functions>"
	toolBlockClose = "</client_functions>"
)

// injectToolPrompt puts the decision-module head in front of the first
// system message (creating one when missing) and prepends the tool block to the last
// message, which the caller guarantees is a user message. A forced tool
// choice also appends a reminder after the client text: without it the web
// model answered a greeting under tool_choice=required in plain text (live
// 2026-12-08: 0/5 without, 5/5 with the trailing reminder).
func injectToolPrompt(texts []roleText, tools *ToolSet) []roleText {
	if !tools.Active() || len(texts) == 0 {
		return texts
	}
	last := &texts[len(texts)-1]
	last.text = ToolPrompt(tools) + "\n\n" + last.text + forcedToolReminder(tools)
	if texts[0].role == RoleSystem {
		texts[0].text = toolCallHead + "\n\n" + texts[0].text
		return texts
	}
	return append([]roleText{{role: RoleSystem, text: toolCallHead}}, texts...)
}

// forcedToolReminder returns the reminder appended after the client text of
// the last user message for a forced tool choice ("" otherwise).
func forcedToolReminder(tools *ToolSet) string {
	switch tools.Mode {
	case ChoiceRequired:
		return "\n\n(The client requires a function call for this message: reply with a <tool_call> block.)"
	case ChoiceSpecific:
		return fmt.Sprintf("\n\n(The client requires a call to the function `%s` for this message: reply with a <tool_call> block.)", tools.Specific.PromptName)
	}
	return ""
}

// ToolPrompt renders the delimited block with the tool declarations and the
// call protocol. It avoids headings that read as a native tool list.
func ToolPrompt(tools *ToolSet) string {
	var b strings.Builder
	b.WriteString(toolBlockOpen + "\nClient-side functions (run by the client application, called with text tags). Each line is one function declaration:\n<tools>\n")
	for _, d := range tools.Allowed {
		entry := map[string]any{"name": d.PromptName, "type": d.Type}
		if d.Description != "" {
			entry["description"] = d.Description
		}
		if d.Type == ToolTypeCustom {
			if len(d.Format) > 0 {
				entry["format"] = json.RawMessage(d.Format)
			}
		} else if len(d.Parameters) > 0 {
			entry["parameters"] = json.RawMessage(d.Parameters)
		}
		line, errMarshal := marshalNoEscape(entry)
		if errMarshal != nil {
			continue
		}
		b.Write(line)
		b.WriteString("\n")
	}
	b.WriteString("</tools>\n\nCall format:\n")
	b.WriteString("- To call a function tool, output exactly: <tool_call>{\"name\":\"TOOL_NAME\",\"arguments\":{...}}</tool_call> where arguments is a JSON object matching the tool parameters.\n")
	b.WriteString("- To call a custom tool, output exactly: <tool_call>{\"name\":\"TOOL_NAME\",\"input\":\"RAW INPUT\"}</tool_call> where input is a JSON string.\n")
	b.WriteString("- When you call tools, output only the <tool_call>...</tool_call> block(s) for the calls; never wrap them in code blocks.\n")
	b.WriteString("- Tool results come back in later user messages as <tool_result name=\"...\" call_id=\"...\">...</tool_result>; a result belongs to the earlier call with the same call_id.\n")
	b.WriteString("- Do not use any built-in tools (web browsing, code execution, image generation, canvas, memory or similar). Only the tools listed above exist.\n")
	if tools.Parallel {
		b.WriteString("- You may call several tools in one reply by outputting several <tool_call> blocks.\n")
	} else {
		b.WriteString("- Call at most one tool per reply.\n")
	}
	switch tools.Mode {
	case ChoiceRequired:
		b.WriteString("- In this reply you must call at least one of the tools above; a reply without a <tool_call> block is invalid.\n")
	case ChoiceSpecific:
		fmt.Fprintf(&b, "- In this reply you must call the tool `%s`; a reply without a <tool_call> block for it is invalid.\n", tools.Specific.PromptName)
	default:
		b.WriteString("- Call a tool only when it is needed; otherwise answer normally.\n")
	}
	b.WriteString(toolBlockClose)
	return b.String()
}
