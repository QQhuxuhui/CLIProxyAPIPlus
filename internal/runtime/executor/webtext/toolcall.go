package webtext

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"strings"

	claudetranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/claude"
	geminitranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/gemini"
	chattranslator "github.com/router-for-me/CLIProxyAPI/v7/internal/translator/codex/openai/chat-completions"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/tidwall/gjson"
)

// Tool declaration types handled by the prompt protocol.
const (
	ToolTypeFunction = "function"
	ToolTypeCustom   = "custom"
)

// ChoiceMode is the effective tool_choice of one request.
type ChoiceMode int

const (
	// ChoiceNone disables tool calling (no tools or tool_choice none).
	ChoiceNone ChoiceMode = iota
	// ChoiceAuto lets the model decide.
	ChoiceAuto
	// ChoiceRequired forces at least one call from the allowed set.
	ChoiceRequired
	// ChoiceSpecific forces one named tool.
	ChoiceSpecific
)

func (m ChoiceMode) String() string {
	switch m {
	case ChoiceAuto:
		return "auto"
	case ChoiceRequired:
		return "required"
	case ChoiceSpecific:
		return "specific"
	default:
		return "none"
	}
}

// Forced reports whether the mode requires a tool call before committing.
func (m ChoiceMode) Forced() bool { return m == ChoiceRequired || m == ChoiceSpecific }

// ToolDecl is one function or custom tool declared to the model.
type ToolDecl struct {
	// PromptName is the name shown to the model: "<namespace>.<name>" or "<name>".
	PromptName string
	Type       string // ToolTypeFunction or ToolTypeCustom
	Namespace  string
	// Name is the tool name in the codex Responses body (translated name). The
	// codex-to-client translators restore client names from it.
	Name        string
	Description string
	Parameters  json.RawMessage // function parameters from the codex body
	Format      json.RawMessage // custom tool format from the codex body
	// Strict and Schema come from the client source declaration when available.
	Strict bool
	Schema json.RawMessage

	compiled *jsonschema.Schema
}

// ToolSet holds the declarations of one request and the allowed subset.
type ToolSet struct {
	Decls    []*ToolDecl
	byPrompt map[string]*ToolDecl
	// Allowed lists the declarations the model may call this turn, in order.
	Allowed      []*ToolDecl
	allowedNames map[string]*ToolDecl
	Mode         ChoiceMode
	// Specific is the forced declaration when Mode is ChoiceSpecific.
	Specific *ToolDecl
	Parallel bool
	// NameConflicts counts declarations dropped because their prompt name was taken.
	NameConflicts int
}

// Active reports whether the tool prompt protocol is in effect.
func (t *ToolSet) Active() bool {
	return t != nil && t.Mode != ChoiceNone && len(t.Allowed) > 0
}

// Lookup returns the declaration for a prompt name (declared, not necessarily allowed).
func (t *ToolSet) Lookup(promptName string) *ToolDecl {
	if t == nil {
		return nil
	}
	return t.byPrompt[promptName]
}

// IsAllowed reports whether promptName is in the allowed set.
func (t *ToolSet) IsAllowed(promptName string) bool {
	if t == nil {
		return false
	}
	_, ok := t.allowedNames[promptName]
	return ok
}

func promptNameOf(namespace, name string) string {
	if namespace == "" {
		return name
	}
	return namespace + "." + name
}

func (t *ToolSet) add(d *ToolDecl) {
	if t.byPrompt == nil {
		t.byPrompt = map[string]*ToolDecl{}
	}
	if d.Name == "" {
		return
	}
	if _, exists := t.byPrompt[d.PromptName]; exists {
		t.NameConflicts++
		return
	}
	t.byPrompt[d.PromptName] = d
	t.Decls = append(t.Decls, d)
}

// collectToolDecls gathers function/custom declarations from the top-level
// tools array and every input[] additional_tools item, expanding namespaces.
func collectToolDecls(body gjson.Result) *ToolSet {
	set := &ToolSet{byPrompt: map[string]*ToolDecl{}}
	var walk func(tools gjson.Result, namespace string)
	walk = func(tools gjson.Result, namespace string) {
		if !tools.IsArray() {
			return
		}
		for _, tool := range tools.Array() {
			switch tool.Get("type").String() {
			case "namespace":
				if namespace == "" {
					walk(tool.Get("tools"), tool.Get("name").String())
				}
			case ToolTypeFunction:
				name := tool.Get("name").String()
				d := &ToolDecl{
					PromptName:  promptNameOf(namespace, name),
					Type:        ToolTypeFunction,
					Namespace:   namespace,
					Name:        name,
					Description: tool.Get("description").String(),
					Strict:      tool.Get("strict").Type == gjson.True,
				}
				if p := tool.Get("parameters"); p.Exists() {
					d.Parameters = json.RawMessage(p.Raw)
				}
				set.add(d)
			case ToolTypeCustom:
				name := tool.Get("name").String()
				d := &ToolDecl{
					PromptName:  promptNameOf(namespace, name),
					Type:        ToolTypeCustom,
					Namespace:   namespace,
					Name:        name,
					Description: tool.Get("description").String(),
				}
				if f := tool.Get("format"); f.Exists() {
					d.Format = json.RawMessage(f.Raw)
				}
				set.add(d)
			}
		}
	}
	walk(body.Get("tools"), "")
	if input := body.Get("input"); input.IsArray() {
		for _, item := range input.Array() {
			if item.Get("type").String() == "additional_tools" {
				walk(item.Get("tools"), "")
			}
		}
	}
	return set
}

// sourceDecl is the strict flag and schema of a client source declaration.
type sourceDecl struct {
	strict bool
	schema json.RawMessage
}

// sourceDeclarations maps translated (prompt) names to the client source
// declarations so strict flags and schemas survive translators that rename
// tools or reset strict.
func sourceDeclarations(source string, original []byte) map[string]sourceDecl {
	out := map[string]sourceDecl{}
	if len(original) == 0 || !gjson.ValidBytes(original) {
		return out
	}
	root := gjson.ParseBytes(original)
	switch source {
	case formatOpenAI:
		nameMap := chattranslator.CodexToolNameMap(original)
		for _, tool := range root.Get("tools").Array() {
			if tool.Get("type").String() != ToolTypeFunction {
				continue
			}
			name := tool.Get("function.name").String()
			if name == "" {
				continue
			}
			key := chattranslator.CodexToolName(nameMap, name)
			if _, exists := out[key]; exists {
				continue
			}
			out[key] = sourceDecl{strict: tool.Get("function.strict").Type == gjson.True, schema: rawOrNil(tool.Get("function.parameters"))}
		}
	case formatClaude:
		nameMap := claudetranslator.CodexToolNameMap(original)
		for _, tool := range root.Get("tools").Array() {
			if strings.HasPrefix(tool.Get("type").String(), "web_search") {
				continue
			}
			name := tool.Get("name").String()
			if name == "" {
				continue
			}
			key := claudetranslator.CodexToolName(nameMap, name)
			if _, exists := out[key]; exists {
				continue
			}
			out[key] = sourceDecl{strict: tool.Get("strict").Type == gjson.True, schema: rawOrNil(tool.Get("input_schema"))}
		}
	case formatGemini:
		nameMap := geminitranslator.CodexToolNameMap(original)
		for _, tool := range root.Get("tools").Array() {
			for _, fn := range tool.Get("functionDeclarations").Array() {
				name := fn.Get("name").String()
				if name == "" {
					continue
				}
				key := geminitranslator.CodexToolName(nameMap, name)
				if _, exists := out[key]; exists {
					continue
				}
				schema := fn.Get("parameters")
				if !schema.Exists() {
					schema = fn.Get("parametersJsonSchema")
				}
				out[key] = sourceDecl{schema: rawOrNil(schema)}
			}
		}
	default:
		// Responses (and any other Responses-shaped source): names are unchanged
		// and strict defaults to true as in the OpenAI Responses API.
		var walk func(tools gjson.Result, namespace string)
		walk = func(tools gjson.Result, namespace string) {
			for _, tool := range tools.Array() {
				switch tool.Get("type").String() {
				case "namespace":
					if namespace == "" {
						walk(tool.Get("tools"), tool.Get("name").String())
					}
				case ToolTypeFunction:
					key := promptNameOf(namespace, tool.Get("name").String())
					if _, exists := out[key]; exists {
						continue
					}
					strict := true
					if s := tool.Get("strict"); s.Exists() {
						strict = s.Type == gjson.True
					}
					out[key] = sourceDecl{strict: strict, schema: rawOrNil(tool.Get("parameters"))}
				}
			}
		}
		walk(root.Get("tools"), "")
		for _, item := range root.Get("input").Array() {
			if item.Get("type").String() == "additional_tools" {
				walk(item.Get("tools"), "")
			}
		}
	}
	return out
}

func rawOrNil(v gjson.Result) json.RawMessage {
	if !v.Exists() || v.Type == gjson.Null {
		return nil
	}
	return json.RawMessage(v.Raw)
}

// bindSourceDeclarations copies strict flags and schemas from the client
// source declarations onto the collected declarations.
func (t *ToolSet) bindSourceDeclarations(src map[string]sourceDecl) {
	for _, d := range t.Decls {
		if d.Type != ToolTypeFunction {
			continue
		}
		if s, ok := src[d.PromptName]; ok {
			d.Strict = s.strict
			if len(s.schema) > 0 {
				d.Schema = s.schema
			} else {
				d.Schema = d.Parameters
			}
			continue
		}
		d.Schema = d.Parameters
	}
}

// denyLoader refuses every external schema reference so client schemas can
// never make the compiler read files or fetch URLs.
type denyLoader struct{}

func (denyLoader) Load(url string) (any, error) {
	return nil, fmt.Errorf("external schema reference %q is not allowed", url)
}

// PrepareSchemas compiles the JSON Schema of every strict function tool. A
// schema that cannot be compiled fails the whole request with
// invalid_tool_schema (400) before anything is sent upstream.
func (t *ToolSet) PrepareSchemas() error {
	if t == nil {
		return nil
	}
	for _, d := range t.Decls {
		if d.Type != ToolTypeFunction || !d.Strict || d.compiled != nil {
			continue
		}
		schemaRaw := d.Schema
		if len(bytes.TrimSpace(schemaRaw)) == 0 {
			schemaRaw = json.RawMessage(`{"type":"object"}`)
		}
		doc, errDoc := jsonschema.UnmarshalJSON(bytes.NewReader(schemaRaw))
		if errDoc != nil {
			return NewInvalidToolSchema(d.PromptName, errDoc)
		}
		compiler := jsonschema.NewCompiler()
		compiler.UseLoader(denyLoader{})
		const loc = "mem://webtext/tool-schema.json"
		if errAdd := compiler.AddResource(loc, doc); errAdd != nil {
			return NewInvalidToolSchema(d.PromptName, errAdd)
		}
		compiled, errCompile := compiler.Compile(loc)
		if errCompile != nil {
			return NewInvalidToolSchema(d.PromptName, errCompile)
		}
		d.compiled = compiled
	}
	return nil
}

// applyToolChoice computes the allowed subset and the mode from tool_choice.
func (t *ToolSet) applyToolChoice(choice gjson.Result) error {
	t.allowedNames = map[string]*ToolDecl{}
	t.Allowed = nil
	t.Specific = nil
	allowAll := func() {
		for _, d := range t.Decls {
			t.Allowed = append(t.Allowed, d)
			t.allowedNames[d.PromptName] = d
		}
	}
	mode := ChoiceAuto
	switch {
	case !choice.Exists() || choice.Type == gjson.Null:
		allowAll()
	case choice.Type == gjson.String:
		switch strings.ToLower(strings.TrimSpace(choice.String())) {
		case "none":
			mode = ChoiceNone
		case "required":
			mode = ChoiceRequired
			allowAll()
		default:
			allowAll()
		}
	case choice.IsObject():
		switch choice.Get("type").String() {
		case ToolTypeFunction, ToolTypeCustom:
			d := t.matchChoice(choice)
			if d == nil {
				return NewInvalidToolChoice(fmt.Sprintf("tool %q is not declared", choice.Get("name").String()))
			}
			mode = ChoiceSpecific
			t.Specific = d
			t.Allowed = []*ToolDecl{d}
			t.allowedNames[d.PromptName] = d
		case "allowed_tools":
			for _, ref := range choice.Get("tools").Array() {
				d := t.matchChoice(ref)
				if d == nil {
					continue
				}
				if _, dup := t.allowedNames[d.PromptName]; dup {
					continue
				}
				t.Allowed = append(t.Allowed, d)
				t.allowedNames[d.PromptName] = d
			}
			if strings.EqualFold(choice.Get("mode").String(), "required") {
				mode = ChoiceRequired
			}
		default:
			// A forced built-in tool cannot be emulated on the web.
			return NewInvalidToolChoice(fmt.Sprintf("tool type %q cannot be forced on web text models", choice.Get("type").String()))
		}
	default:
		allowAll()
	}
	if len(t.Allowed) == 0 && mode.Forced() {
		// A required call with no function or custom tool to call cannot be
		// satisfied; reject before sending instead of silently dropping tools.
		return NewInvalidToolChoice("tool_choice requires a call but no function or custom tool is allowed")
	}
	if len(t.Allowed) == 0 {
		mode = ChoiceNone
		t.Allowed = nil
		t.allowedNames = map[string]*ToolDecl{}
		t.Specific = nil
	}
	t.Mode = mode
	return nil
}

// matchChoice resolves a {type, name, namespace} reference to one declaration.
func (t *ToolSet) matchChoice(ref gjson.Result) *ToolDecl {
	typ := ref.Get("type").String()
	name := ref.Get("name").String()
	if name == "" {
		name = ref.Get("function.name").String()
	}
	if name == "" || (typ != ToolTypeFunction && typ != ToolTypeCustom) {
		return nil
	}
	namespace := ref.Get("namespace").String()
	var candidates []*ToolDecl
	for _, d := range t.Decls {
		if d.Type != typ {
			continue
		}
		if d.Name == name && (namespace == "" || d.Namespace == namespace) {
			candidates = append(candidates, d)
			continue
		}
		if namespace == "" && d.PromptName == name {
			candidates = append(candidates, d)
		}
	}
	if len(candidates) == 0 {
		return nil
	}
	if len(candidates) == 1 {
		return candidates[0]
	}
	for _, d := range candidates {
		if d.Namespace == namespace {
			return d
		}
	}
	return nil
}

// ToolCall is one validated call parsed from a <tool_call> segment.
type ToolCall struct {
	Decl      *ToolDecl
	CallID    string
	Arguments string // function: compact JSON object string
	Input     string // custom: raw input
}

// Type returns the declaration type.
func (c *ToolCall) Type() string { return c.Decl.Type }

// errInvalidCall explains why a tool call segment was rejected.
type errInvalidCall struct{ reason string }

func (e *errInvalidCall) Error() string { return e.reason }

func invalidCall(format string, args ...any) error {
	return &errInvalidCall{reason: fmt.Sprintf(format, args...)}
}

// lenientCallJSON returns the first JSON object of raw when everything after
// it is JSON whitespace or extra closing braces (the lenient <tool_call>
// tail, D12). ACTION argument blocks do not use it and stay strict.
func lenientCallJSON(raw string) (string, bool) {
	dec := json.NewDecoder(strings.NewReader(raw))
	var obj json.RawMessage
	if errDecode := dec.Decode(&obj); errDecode != nil || len(obj) == 0 || obj[0] != '{' {
		return "", false
	}
	end := int(dec.InputOffset())
	for i := end; i < len(raw); i++ {
		if c := raw[i]; c != '}' && !isJSONSpace(c) {
			return "", false
		}
	}
	return strings.TrimSpace(raw[:end]), true
}

// ParseCall parses and validates the JSON of one <tool_call> segment against
// the allowed set. newCallID generates call ids (nil uses a random id).
func (t *ToolSet) ParseCall(raw string, newCallID func() string) (*ToolCall, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var obj map[string]any
	if errDecode := dec.Decode(&obj); errDecode != nil || obj == nil {
		return nil, invalidCall("tool call is not a JSON object")
	}
	name, _ := obj["name"].(string)
	if strings.TrimSpace(name) == "" {
		return nil, invalidCall("tool call has no name")
	}
	d := t.allowedNames[name]
	if d == nil {
		return nil, invalidCall("tool %q is not allowed", name)
	}
	if newCallID == nil {
		newCallID = randomCallID
	}
	call := &ToolCall{Decl: d, CallID: newCallID()}
	switch d.Type {
	case ToolTypeCustom:
		input, ok := obj["input"].(string)
		if !ok {
			return nil, invalidCall("custom tool %q needs a string input", name)
		}
		call.Input = input
	default:
		// arguments must be present and be a JSON object, or a string whose
		// entire content is exactly one JSON object.
		args, present := obj["arguments"]
		if !present || args == nil {
			return nil, invalidCall("arguments of %q are missing", name)
		}
		if s, isString := args.(string); isString {
			inner := json.NewDecoder(strings.NewReader(s))
			inner.UseNumber()
			var parsed any
			if errInner := inner.Decode(&parsed); errInner != nil {
				return nil, invalidCall("arguments of %q are not an object", name)
			}
			if _, errTrailing := inner.Token(); errTrailing != io.EOF {
				return nil, invalidCall("arguments of %q have trailing data", name)
			}
			args = parsed
		}
		argObj, ok := args.(map[string]any)
		if !ok {
			return nil, invalidCall("arguments of %q are not an object", name)
		}
		if d.Strict {
			if d.compiled == nil {
				if errPrepare := t.PrepareSchemas(); errPrepare != nil {
					return nil, invalidCall("schema of %q cannot be compiled", name)
				}
			}
			if errValidate := d.compiled.Validate(argObj); errValidate != nil {
				return nil, invalidCall("arguments of %q do not match the schema: %v", name, errValidate)
			}
		} else if errShallow := shallowValidate(d.Schema, argObj); errShallow != nil {
			return nil, invalidCall("arguments of %q are invalid: %v", name, errShallow)
		}
		encoded, errMarshal := marshalNoEscape(argObj)
		if errMarshal != nil {
			return nil, invalidCall("arguments of %q cannot be encoded", name)
		}
		call.Arguments = string(encoded)
	}
	return call, nil
}

// shallowValidate checks required fields and the declared types of top-level
// properties, matching the non-strict OpenAI tool semantics.
func shallowValidate(schema json.RawMessage, args map[string]any) error {
	if len(schema) == 0 {
		return nil
	}
	root := gjson.ParseBytes(schema)
	for _, req := range root.Get("required").Array() {
		if _, ok := args[req.String()]; !ok {
			return fmt.Errorf("missing required field %q", req.String())
		}
	}
	props := root.Get("properties")
	if !props.IsObject() {
		return nil
	}
	var errType error
	props.ForEach(func(key, prop gjson.Result) bool {
		value, ok := args[key.String()]
		if !ok {
			return true
		}
		typ := prop.Get("type")
		if !typ.Exists() {
			return true
		}
		var allowed []string
		if typ.IsArray() {
			for _, x := range typ.Array() {
				allowed = append(allowed, strings.ToLower(x.String()))
			}
		} else {
			allowed = []string{strings.ToLower(typ.String())}
		}
		for _, a := range allowed {
			if jsonTypeMatches(a, value) {
				return true
			}
		}
		errType = fmt.Errorf("field %q must be %s", key.String(), strings.Join(allowed, "|"))
		return false
	})
	return errType
}

func jsonTypeMatches(typ string, value any) bool {
	switch typ {
	case "string":
		_, ok := value.(string)
		return ok
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "null":
		return value == nil
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "integer":
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		if _, errInt := n.Int64(); errInt == nil {
			return true
		}
		f, errFloat := n.Float64()
		return errFloat == nil && f == math.Trunc(f)
	default:
		return true
	}
}

func marshalNoEscape(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if errEncode := enc.Encode(v); errEncode != nil {
		return nil, errEncode
	}
	return bytes.TrimRight(buf.Bytes(), "\n"), nil
}

func randomHex(n int) string {
	b := make([]byte, n)
	if _, errRead := rand.Read(b); errRead != nil {
		return strings.Repeat("0", n*2)
	}
	return hex.EncodeToString(b)
}

func randomCallID() string { return "call_" + randomHex(16) }

// isInvalidCall reports whether err came from tool call validation.
func isInvalidCall(err error) bool {
	var target *errInvalidCall
	return errors.As(err, &target)
}
