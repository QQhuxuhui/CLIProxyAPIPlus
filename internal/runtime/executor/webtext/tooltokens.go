package webtext

import (
	"strings"

	"github.com/tidwall/gjson"
)

// maxToolSchemaDepth bounds the nesting of a rendered tool schema.
const maxToolSchemaDepth = 16

// renderToolDeclarations returns the compact text the codex-shape input
// count uses for tool declarations and the number of tools. decls are the
// raw tools arrays of a Responses-form request (clientToolDeclarations).
// A function tool is written as
//
//	// description
//	type name = (_: {
//	// parameter description
//	parameter?: type,
//	}) => any;
//
// followed by an empty line; the token count of this text plus the fixed
// tools overhead matches the Codex line (measured 2026-12-14).
func renderToolDeclarations(decls []string) (text string, count int) {
	var out strings.Builder
	for _, raw := range decls {
		parsed := gjson.Parse(raw)
		if !parsed.IsArray() {
			continue
		}
		for _, tool := range parsed.Array() {
			count++
			renderTool(&out, tool)
		}
	}
	return out.String(), count
}

func renderTool(out *strings.Builder, tool gjson.Result) {
	typ := tool.Get("type").String()
	name := tool.Get("name").String()
	switch {
	case typ == "function" && name != "":
		writeComment(out, tool.Get("description").String())
		out.WriteString("type " + name + " = (_: ")
		params := tool.Get("parameters")
		if params.Get("properties").IsObject() {
			writeObjectType(out, params, 0)
		} else {
			out.WriteString("{\n}")
		}
		out.WriteString(") => any;\n\n")
	case typ == "custom" && name != "":
		writeComment(out, tool.Get("description").String())
		out.WriteString("type " + name + " = (FREEFORM) => any;\n\n")
	default:
		// Built-in tools, namespaces and unknown kinds count as sent.
		out.WriteString(tool.Raw)
		out.WriteString("\n\n")
	}
}

// writeComment writes every non-empty line of text as a "// " comment line.
func writeComment(out *strings.Builder, text string) {
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out.WriteString("// " + line + "\n")
		}
	}
}

// writeObjectType writes the properties of an object schema, one per line.
func writeObjectType(out *strings.Builder, schema gjson.Result, depth int) {
	required := map[string]struct{}{}
	for _, name := range schema.Get("required").Array() {
		required[name.String()] = struct{}{}
	}
	out.WriteString("{\n")
	schema.Get("properties").ForEach(func(key, value gjson.Result) bool {
		writeComment(out, value.Get("description").String())
		out.WriteString(key.String())
		if _, ok := required[key.String()]; !ok {
			out.WriteString("?")
		}
		out.WriteString(": ")
		writeSchemaType(out, value, depth+1)
		out.WriteString(",\n")
		return true
	})
	out.WriteString("}")
}

// writeSchemaType writes the type of a JSON schema node.
func writeSchemaType(out *strings.Builder, schema gjson.Result, depth int) {
	if depth > maxToolSchemaDepth || !schema.IsObject() {
		out.WriteString("any")
		return
	}
	for _, key := range []string{"anyOf", "oneOf"} {
		if branches := schema.Get(key); branches.IsArray() && len(branches.Array()) > 0 {
			for i, branch := range branches.Array() {
				if i > 0 {
					out.WriteString(" | ")
				}
				writeSchemaType(out, branch, depth+1)
			}
			return
		}
	}
	if enum := schema.Get("enum"); enum.IsArray() && len(enum.Array()) > 0 {
		for i, value := range enum.Array() {
			if i > 0 {
				out.WriteString(" | ")
			}
			out.WriteString(value.Raw)
		}
		return
	}
	typ := schema.Get("type")
	if typ.IsArray() {
		if len(typ.Array()) == 0 {
			out.WriteString("any")
			return
		}
		for i, one := range typ.Array() {
			if i > 0 {
				out.WriteString(" | ")
			}
			writeNamedType(out, one.String(), schema, depth)
		}
		return
	}
	writeNamedType(out, typ.String(), schema, depth)
}

func writeNamedType(out *strings.Builder, name string, schema gjson.Result, depth int) {
	switch name {
	case "string":
		out.WriteString("string")
	case "number", "integer":
		out.WriteString("number")
	case "boolean":
		out.WriteString("boolean")
	case "null":
		out.WriteString("null")
	case "array":
		writeSchemaType(out, schema.Get("items"), depth+1)
		out.WriteString("[]")
	case "object":
		if schema.Get("properties").IsObject() {
			writeObjectType(out, schema, depth)
		} else {
			out.WriteString("object")
		}
	default:
		out.WriteString("any")
	}
}
