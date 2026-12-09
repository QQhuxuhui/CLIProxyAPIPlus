package webtext

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

// kv is one key/value pair of an orderedObject.
type kv struct {
	k string
	v any
}

// orderedObject is a JSON object whose keys are written in slice order, so the
// Responses events keep the Codex field order (spec 4.4, A1). Values use the
// same encoding as marshalNoEscape (no HTML escaping).
type orderedObject []kv

// MarshalJSON writes the object with its keys in order.
func (o orderedObject) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, pair := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		key, errKey := marshalNoEscape(pair.k)
		if errKey != nil {
			return nil, errKey
		}
		buf.Write(key)
		buf.WriteByte(':')
		val, errVal := marshalNoEscape(pair.v)
		if errVal != nil {
			return nil, errVal
		}
		buf.Write(val)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

// rawJSON is a pre-encoded JSON value (for example "0.0").
type rawJSON = json.RawMessage

// emptyList is the JSON value [].
var emptyList = rawJSON("[]")

// emptyObject is the JSON value {}.
var emptyObject = rawJSON("{}")

// pyFloat formats a number the way the Codex backend prints floats: an
// integral value keeps one decimal ("1.0"), others the shortest form.
func pyFloat(f float64) rawJSON {
	if f == float64(int64(f)) {
		return rawJSON(strconv.FormatFloat(f, 'f', 1, 64))
	}
	return rawJSON(strconv.FormatFloat(f, 'g', -1, 64))
}

// ResponseEcho holds the request fields a Codex response object echoes
// (value rule "request" of the shape rules, testdata/codex_shape/rules.json):
// absent fields get the value the Codex samples show for a request that did
// not set them.
type ResponseEcho struct {
	Instructions      rawJSON
	Tools             rawJSON
	ToolChoice        rawJSON
	ParallelToolCalls rawJSON
	MaxOutputTokens   rawJSON
	Temperature       rawJSON
	TopP              rawJSON
	PromptCacheKey    string
	Text              orderedObject
	Reasoning         orderedObject
}

// defaultEcho is the echo of a request without any optional field.
func defaultEcho() ResponseEcho {
	return NewResponseEcho(nil)
}

// NewResponseEcho reads the echoed fields from a Responses-shaped request body.
func NewResponseEcho(body []byte) ResponseEcho {
	root := gjson.Result{}
	if len(body) > 0 && gjson.ValidBytes(body) {
		root = gjson.ParseBytes(body)
	}
	e := ResponseEcho{
		Instructions:      rawJSON("null"),
		Tools:             emptyList,
		ToolChoice:        rawJSON(`"auto"`),
		ParallelToolCalls: rawJSON("true"),
		MaxOutputTokens:   rawJSON("null"),
		Temperature:       pyFloat(1),
		TopP:              pyFloat(0.98),
	}
	if v := root.Get("instructions"); v.Type == gjson.String {
		e.Instructions = rawJSON(v.Raw)
	}
	if v := root.Get("tools"); v.IsArray() {
		e.Tools = echoTools(v)
	}
	if v := root.Get("tool_choice"); v.Exists() && v.Type != gjson.Null {
		e.ToolChoice = rawJSON(v.Raw)
	}
	if v := root.Get("parallel_tool_calls"); v.IsBool() {
		e.ParallelToolCalls = rawJSON(v.Raw)
	}
	if v := root.Get("max_output_tokens"); v.Type == gjson.Number {
		e.MaxOutputTokens = rawJSON(v.Raw)
	}
	if v := root.Get("temperature"); v.Type == gjson.Number {
		e.Temperature = pyFloat(v.Float())
	}
	if v := root.Get("top_p"); v.Type == gjson.Number {
		e.TopP = pyFloat(v.Float())
	}
	if v := root.Get("prompt_cache_key"); v.Type == gjson.String {
		e.PromptCacheKey = v.String()
	}
	format := any(orderedObject{{"type", "text"}})
	if v := root.Get("text.format"); v.IsObject() {
		format = rawJSON(v.Raw)
	}
	verbosity := "medium"
	if v := root.Get("text.verbosity"); v.Type == gjson.String && v.String() != "" {
		verbosity = v.String()
	}
	e.Text = orderedObject{{"format", format}, {"verbosity", verbosity}}
	e.Reasoning = echoReasoning(root.Get("reasoning"))
	return e
}

// echoReasoning normalizes the reasoning object like Codex: effort defaults
// to medium; summary "auto" becomes "detailed" (as the samples show), any
// other value is echoed, absent is null; context and mode take the sample
// values. A request that set effort or summary sees those keys first.
func echoReasoning(r gjson.Result) orderedObject {
	effort := "medium"
	if v := r.Get("effort"); v.Type == gjson.String && v.String() != "" {
		effort = v.String()
	}
	summary := any(nil)
	if v := r.Get("summary"); v.Type == gjson.String {
		if strings.EqualFold(v.String(), "auto") {
			summary = "detailed"
		} else {
			summary = v.String()
		}
	}
	if r.Get("effort").Exists() || r.Get("summary").Exists() {
		return orderedObject{{"effort", effort}, {"summary", summary}, {"context", "all_turns"}, {"mode", "standard"}}
	}
	return orderedObject{{"context", "all_turns"}, {"effort", effort}, {"summary", summary}, {"mode", "standard"}}
}

// echoTools normalizes function tools like Codex (output_schema null, strict
// true unless the request said otherwise); other tools are echoed unchanged.
func echoTools(tools gjson.Result) rawJSON {
	out := make([]any, 0, len(tools.Array()))
	for _, tool := range tools.Array() {
		if tool.Get("type").String() != "function" || !tool.Get("name").Exists() {
			out = append(out, rawJSON(tool.Raw))
			continue
		}
		strict := true
		if v := tool.Get("strict"); v.IsBool() {
			strict = v.Bool()
		}
		params := rawOrNil(tool.Get("parameters"))
		if strict && tool.Get("parameters").IsObject() && !tool.Get("parameters.additionalProperties").Exists() {
			// Strict schemas close the top-level object, as Codex echoes them.
			if closed, errSet := sjson.SetBytes(params, "additionalProperties", false); errSet == nil {
				params = closed
			}
		}
		obj := orderedObject{{"type", "function"}, {"name", tool.Get("name").String()}}
		obj = append(obj, kv{"description", rawOrNil(tool.Get("description"))})
		obj = append(obj, kv{"parameters", params})
		obj = append(obj, kv{"output_schema", nil})
		obj = append(obj, kv{"strict", strict})
		out = append(out, obj)
	}
	data, errMarshal := marshalNoEscape(out)
	if errMarshal != nil {
		return emptyList
	}
	return data
}

// promptCacheKeyFor returns the request key, or a fresh UUID-formatted key per
// response as Codex returns for a request without one.
func promptCacheKeyFor(e ResponseEcho) string {
	if e.PromptCacheKey != "" {
		return e.PromptCacheKey
	}
	id := uuid.New()
	id[6] = (id[6] & 0x0f) | 0x50
	return id.String()
}

// tokenPieces splits text into o200k token pieces for streaming deltas (A4):
// pieces that would split a UTF-8 character are merged, and their
// concatenation is the text byte for byte (otherwise the text is returned
// whole).
func tokenPieces(text string) []string {
	if text == "" {
		return nil
	}
	enc, errCodec := o200k()
	if errCodec != nil {
		return []string{text}
	}
	var pieces []string
	var pending strings.Builder
	errSeg := forEachTokenSegment(text, func(seg string) (bool, error) {
		_, tokens, errEncode := enc.Encode(seg)
		if errEncode != nil {
			return false, errEncode
		}
		for _, tok := range tokens {
			pending.WriteString(tok)
			if s := pending.String(); utf8.ValidString(s) {
				pieces = append(pieces, s)
				pending.Reset()
			}
		}
		return true, nil
	})
	if pending.Len() > 0 {
		pieces = append(pieces, pending.String())
	}
	if errSeg != nil || strings.Join(pieces, "") != text {
		return []string{text}
	}
	return pieces
}

// withEventLine prepends "event: <type>" to a Responses "data: {json}" frame
// (A2), as the Codex backend sends it. Frames that already start with an event
// line, and anything that is not a JSON data frame with a type, are unchanged.
func withEventLine(chunk []byte) []byte {
	trimmed := bytes.TrimLeft(chunk, " \t\r\n")
	if !bytes.HasPrefix(trimmed, []byte("data:")) {
		return chunk
	}
	payload := bytes.TrimSpace(trimmed[len("data:"):])
	typ := gjson.GetBytes(payload, "type")
	if typ.Type != gjson.String || typ.String() == "" || strings.ContainsAny(typ.String(), "\r\n") {
		return chunk
	}
	out := make([]byte, 0, len(chunk)+len(typ.String())+8)
	out = append(out, "event: "...)
	out = append(out, typ.String()...)
	out = append(out, '\n')
	return append(out, chunk...)
}
