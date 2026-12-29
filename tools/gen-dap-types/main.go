// Command gen-dap-types generates Go types for the canonical Debug Adapter
// Protocol JSON schema (draft-04) into internal/protocol/dap.
//
// The schema is generated manually rather than with an off-the-shelf generator
// because of two structural properties of debugAdapterProtocol.json:
//
//  1. It is draft-04 with no $id on definitions, so most generators fail to
//     resolve internal "#/definitions/X" refs.
//  2. Every request, response and event def is an allOf chain, and the
//     concrete defs are NOT reachable from the document root. Only 84 of the
//     192 definitions are reachable by walking refs from the root; the other
//     108 (every event, every ErrorResponse, every *Arguments body) hang off
//     nothing. A ref-walk generator silently emits nothing for them.
//
// This generator therefore drives off the definition *names* (the schema's
// own convention: StoppedEvent -> StoppedEventBody), not off reachability.
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"go/format"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

type schema struct {
	Definitions map[string]*def `json:"definitions"`
}

type def struct {
	Type        any               `json:"type"`
	Title       string            `json:"title"`
	Description string            `json:"description"`
	Ref         string            `json:"$ref"`
	Enum        []string          `json:"enum"`
	Properties  map[string]*prop  `json:"properties"`
	Required    []string          `json:"required"`
	AllOf       []*def            `json:"allOf"`
	Items       *def              `json:"items"`
	OneOf       []*def            `json:"oneOf"`
	AdditionalP map[string]any    `json:"additionalProperties"`
	X           map[string]string `json:"-"`
}

type prop struct {
	Type        any              `json:"type"`
	Description string           `json:"description"`
	Ref         string           `json:"$ref"`
	Enum        []string         `json:"enum"`
	Items       *prop            `json:"items"`
	Format      string           `json:"format"`
	Properties  map[string]*prop `json:"properties"`
	AllOf       []*prop          `json:"allOf"`
	Required    []string         `json:"required"`
}

// emitStruct writes a struct definition for props, used for the inline bodies
// the DAP schema does not give its own definition.
func emitStruct(w *strings.Builder, name, doc string, props map[string]*prop, required []string) {
	req := map[string]bool{}
	for _, r := range required {
		req[r] = true
	}
	keys := make([]string, 0, len(props))
	for k := range props {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	enums := map[string][]string{}
	for _, k := range keys {
		if v := props[k]; v != nil && len(v.Enum) > 0 {
			enums[k] = v.Enum
		}
	}
	enumKeys := make([]string, 0, len(enums))
	for k := range enums {
		enumKeys = append(enumKeys, k)
	}
	sort.Strings(enumKeys)
	for _, k := range enumKeys {
		tn := name + fieldName(k)
		fmt.Fprintf(w, "// %s enumerates the DAP values for the %q property.\n", tn, k)
		fmt.Fprintf(w, "type %s string\n\nconst (\n", tn)
		for _, val := range enums[k] {
			fmt.Fprintf(w, "\t%s%s %s = %q\n", tn, fieldName(val), tn, val)
		}
		w.WriteString(")\n\n")
	}

	fmt.Fprintf(w, "// %s: %s\n", name, oneLine(doc))
	fmt.Fprintf(w, "type %s struct {\n", name)
	for _, k := range keys {
		v := props[k]
		gt := goType(v)
		isEnum := false
		if e, ok := enums[k]; ok && len(e) > 0 {
			gt = name + fieldName(k)
			isEnum = true
		}
		gt = fieldGoType(gt, req[k], isEnum)
		fmt.Fprintf(w, "\t// %s\n", oneLine(strings.TrimSpace(v.Description)))
		fmt.Fprintf(w, "\t%s %s `json:\"%s\"`\n", fieldName(k), gt, jsonTag(k, req[k]))
	}
	w.WriteString("}\n\n")
}

// fieldGoType makes optional numeric, boolean, and struct fields pointers so
// zero values such as GDB's frameId: 0 or stopOnEntry: false serialize instead
// of being dropped by omitempty. Strings, enums, slices, maps, and any stay
// value types for ergonomic Go use.
func fieldGoType(gt string, required, isEnum bool) string {
	if required || isEnum {
		return gt
	}
	if gt == "string" || gt == "any" || strings.HasPrefix(gt, "[]") || strings.HasPrefix(gt, "map[") || strings.HasPrefix(gt, "*") {
		return gt
	}
	return "*" + gt
}

// notNeeded lists definitions that are abstract protocol bases. Emitting them
// would add unusable types; their fields are flattened into the concrete defs
// that reference them. Message is intentionally NOT excluded because
// ErrorResponseBody.Error references it directly.
var notNeeded = map[string]bool{
	"ProtocolMessage": true,
	"Request":         true,
	"Response":        true,
	"Event":           true,
}

// goScalar maps a schema scalar to its Go type. DAP 1.71.0 added
// format/minimum/maximum; every DAP id is format "int32".
func goScalar(p *prop) (string, bool) {
	switch t := p.Type.(type) {
	case string:
		switch t {
		case "integer":
			if p.Format == "int32" {
				return "int32", true
			}
			return "int64", true
		case "number":
			return "float64", true
		case "boolean":
			return "bool", true
		case "string":
			return "string", true
		case "object":
			return "map[string]any", true
		case "null":
			return "any", true
		}
	case []any:
		// e.g. "type": ["integer","string"] -> moduleId.
		parts := make([]string, 0, len(t))
		for _, x := range t {
			s, _ := x.(string)
			switch s {
			case "integer":
				parts = append(parts, "int64")
			case "string":
				parts = append(parts, "string")
			default:
				parts = append(parts, "any")
			}
		}
		sort.Strings(parts)
		if len(parts) == 1 {
			return parts[0], true
		}
		return "any", true
	}
	return "", false
}

func jsonTag(k string, required bool) string {
	if required {
		return k
	}
	return k + ",omitempty"
}

func oneLine(s string) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.ReplaceAll(s, "\t", " ")
	for strings.Contains(s, "  ") {
		s = strings.ReplaceAll(s, "  ", " ")
	}
	return strings.TrimSpace(s)
}

func isRequestResponseEvent(n string) bool {
	return strings.HasSuffix(n, "Request") || strings.HasSuffix(n, "Response") || strings.HasSuffix(n, "Event")
}

func goType(p *prop) string {
	if p.Ref != "" {
		return refName(p.Ref)
	}
	// A whole definition may itself be a bare $ref alias, e.g.
	// "AttachRequestArguments": {"$ref": "#/definitions/LaunchRequestArguments"}.
	if len(p.AllOf) == 1 && p.AllOf[0].Ref != "" && len(p.Properties) == 0 {
		return refName(p.AllOf[0].Ref)
	}
	if len(p.Enum) > 0 {
		return "string"
	}
	if p.Items != nil {
		return "[]" + goType(p.Items)
	}
	if s, ok := goScalar(p); ok {
		return s
	}
	return "any"
}

func refName(ref string) string {
	i := strings.LastIndex(ref, "/")
	if i < 0 {
		return ref
	}
	return toGo(ref[i+1:])
}

var initialisms = map[string]string{
	"ID":       "ID",
	"URL":      "URL",
	"URI":      "URI",
	"ANSI":     "ANSI",
	"Checksum": "Checksum",
}

func toGo(name string) string {
	var out strings.Builder
	for _, part := range splitWords(name) {
		if v, ok := initialisms[strings.ToUpper(part)]; ok && len(part) > 2 || part == "id" {
			out.WriteString(v)
			continue
		}
		if part == "" {
			continue
		}
		out.WriteString(strings.ToUpper(part[:1]) + part[1:])
	}
	return out.String()
}

var wordRe = regexp.MustCompile(`[A-Z][a-z0-9]*|[a-z0-9]+`)

func splitWords(s string) []string {
	return wordRe.FindAllString(s, -1)
}

func fieldName(s string) string {
	name := toGo(s)
	if name == "" {
		return name
	}
	if name[0] >= '0' && name[0] <= '9' {
		return "X" + name
	}
	return name
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		log.Fatalf("marshal: %v", err)
	}
	return string(b)
}

// flatten walks the allOf chain and merges properties, so InitializeRequest
// carries both the Request base fields and its own `command`.
//
// A definition whose allOf is a single $ref and which declares no properties of
// its own is a pure type alias (AttachRequestArguments -> LaunchRequestArguments);
// flatten resolves the alias so the emitted struct carries the real fields.
func flatten(d *def, s *schema) (props map[string]*prop, required []string, enums map[string][]string) {
	props = map[string]*prop{}
	enums = map[string][]string{}
	seenReq := map[string]bool{}
	if len(d.AllOf) == 1 && d.AllOf[0].Ref != "" && len(d.Properties) == 0 && len(d.Required) == 0 {
		base, ok := s.Definitions[refName(d.AllOf[0].Ref)]
		if !ok {
			log.Fatalf("unresolvable alias ref %q", d.AllOf[0].Ref)
		}
		return flatten(base, s)
	}
	for _, part := range d.AllOf {
		if part.Ref != "" {
			base, ok := s.Definitions[refName(part.Ref)]
			if !ok {
				log.Fatalf("unresolvable ref %q", part.Ref)
			}
			bp, br, be := flatten(base, s)
			for k, v := range bp {
				props[k] = v
			}
			for k, v := range be {
				enums[k] = v
			}
			for _, r := range br {
				if !seenReq[r] {
					seenReq[r] = true
					required = append(required, r)
				}
			}
			continue
		}
		for k, v := range part.Properties {
			props[k] = v
			if len(v.Enum) > 0 {
				enums[k] = v.Enum
			}
		}
		for _, r := range part.Required {
			if !seenReq[r] {
				seenReq[r] = true
				required = append(required, r)
			}
		}
	}
	// Merge properties declared directly on d (plain object definitions such as
	// ProtocolMessage, StackFrame, Variable, EvaluateArguments, Capabilities,
	// etc. do not use allOf).
	for k, v := range d.Properties {
		props[k] = v
		if len(v.Enum) > 0 {
			enums[k] = v.Enum
		}
	}
	for _, r := range d.Required {
		if !seenReq[r] {
			seenReq[r] = true
			required = append(required, r)
		}
	}
	if props == nil {
		props = map[string]*prop{}
	}
	return props, required, enums
}

func constValue(d *def) (field string, value string, ok bool) {
	for _, part := range d.AllOf {
		if part.Ref != "" {
			continue
		}
		for k, v := range part.Properties {
			if len(v.Enum) == 1 {
				return k, v.Enum[0], true
			}
		}
	}
	return "", "", false
}

type emitted struct {
	name   string
	body   string
	kind   string // "Request", "Response", "Event"
	constF string
	constV string
}

func main() {
	in := flag.String("in", "schema/dap/debugAdapterProtocol.json", "input schema")
	out := flag.String("out", "internal/protocol/dap", "output package dir")
	flag.Parse()

	raw, err := os.ReadFile(*in)
	if err != nil {
		log.Fatalf("read schema: %v", err)
	}
	var s schema
	if err := json.Unmarshal(raw, &s); err != nil {
		log.Fatalf("parse schema: %v", err)
	}

	names := make([]string, 0, len(s.Definitions))
	for n := range s.Definitions {
		names = append(names, n)
	}
	sort.Strings(names)

	var body strings.Builder
	body.WriteString("// Code generated by tools/gen-dap-types. DO NOT EDIT.\n")
	body.WriteString("// Source: schema/dap/debugAdapterProtocol.json (Debug Adapter Protocol 1.71.0).\n\n")
	body.WriteString("package dap\n\n")

	needMap := false
	emittedCount := 0

	for _, n := range names {
		d := s.Definitions[n]
		if notNeeded[n] {
			continue
		}
		// Launch/Attach arguments allow arbitrary adapter-specific properties
		// (JSON Schema default additionalProperties: true). Represent them as
		// open maps so Delve/GDB/Bash-specific keys round-trip without loss.
		if n == "LaunchRequestArguments" || n == "AttachRequestArguments" {
			tn := toGo(n)
			body.WriteString(fmt.Sprintf("// %s: %s\n", tn, oneLine(strings.TrimSpace(d.Description))))
			body.WriteString(fmt.Sprintf("type %s map[string]any\n\n", tn))
			emittedCount++
			continue
		}
		// Top-level enum defs become a named string type with constants.
		if len(d.Enum) > 0 && !isRequestResponseEvent(n) {
			tn := toGo(n)
			body.WriteString(fmt.Sprintf("// %s: %s\n", tn, oneLine(strings.TrimSpace(d.Description))))
			body.WriteString(fmt.Sprintf("type %s string\n\nconst (\n", tn))
			for _, val := range d.Enum {
				body.WriteString(fmt.Sprintf("\t%s%s %s = %q\n", tn, fieldName(val), tn, val))
			}
			body.WriteString(")\n\n")
			emittedCount++
			continue
		}
		props, required, enums := flatten(d, &s)
		if len(props) == 0 {
			// e.g. ConfigurationDoneArguments, which is an empty object.
			tn := toGo(n)
			body.WriteString(fmt.Sprintf("// %s: %s\n", tn, oneLine(strings.TrimSpace(d.Description))))
			body.WriteString(fmt.Sprintf("type %s struct{}\n\n", tn))
			emittedCount++
			continue
		}
		// Event and Response bodies are declared inline in the schema, so promote
		// each one to a named <Event|Response>Body type and point Body at it.
		if (strings.HasSuffix(n, "Event") && !strings.HasSuffix(n, "EventBody")) ||
			(strings.HasSuffix(n, "Response") && !strings.HasSuffix(n, "ResponseBody")) {
			if ip, ok := props["body"]; ok && ip != nil && len(ip.Properties) > 0 {
				kind := "response"
				if strings.HasSuffix(n, "Event") {
					kind = "event"
				}
				bodyType := toGo(n) + "Body"
				emitStruct(&body, bodyType, "Body of the "+n+" "+kind+".", ip.Properties, ip.Required)
				emittedCount++
				props["body"] = &prop{Ref: "#/definitions/" + bodyType}
			}
		}
		req := map[string]bool{}
		for _, r := range required {
			req[r] = true
		}

		enumNames := map[string]string{}
		keys := make([]string, 0, len(props))
		for k := range props {
			keys = append(keys, k)
		}
		sort.Strings(keys)

		tn := toGo(n)
		for _, k := range keys {
			if vals, ok := enums[k]; ok && len(vals) > 0 {
				enumNames[k] = tn + fieldName(k)
			}
		}

		// Enums first, so struct fields can reference them.
		enumKeys := make([]string, 0, len(enumNames))
		for k := range enumNames {
			enumKeys = append(enumKeys, k)
		}
		sort.Strings(enumKeys)
		for _, k := range enumKeys {
			tn := enumNames[k]
			body.WriteString(fmt.Sprintf("// %s enumerates the DAP values for the %q property.\n", tn, k))
			body.WriteString(fmt.Sprintf("type %s string\n\nconst (\n", tn))
			for _, val := range enums[k] {
				body.WriteString(fmt.Sprintf("\t%s%s %s = %q\n", tn, fieldName(val), tn, val))
			}
			body.WriteString(")\n\n")
		}

		desc := strings.TrimSpace(d.Description)
		if desc == "" {
			desc = n + " is a DAP " + strings.TrimSuffix(n, "") + " message."
		}
		body.WriteString(fmt.Sprintf("// %s: %s\n", tn, oneLine(desc)))
		body.WriteString(fmt.Sprintf("type %s struct {\n", tn))
		for _, k := range keys {
			v := props[k]
			gt := goType(v)
			isEnum := false
			if e := enumNames[k]; e != "" {
				gt = e
				isEnum = true
			}
			gt = fieldGoType(gt, req[k], isEnum)
			if gt == "map[string]any" {
				needMap = true
			}
			body.WriteString(fmt.Sprintf("\t// %s\n", oneLine(strings.TrimSpace(v.Description))))
			body.WriteString(fmt.Sprintf("\t%s %s %s\n", fieldName(k), gt, "`json:\""+jsonTag(k, req[k])+"\""+"`"))
		}
		body.WriteString("}\n\n")
		emittedCount++
	}
	_ = needMap

	formatted, err := format.Source([]byte(body.String()))
	if err != nil {
		os.WriteFile("/tmp/opencode/dap-types-broken.go", []byte(body.String()), 0o644)
		log.Fatalf("gofmt failed (raw output at /tmp/opencode/dap-types-broken.go): %v", err)
	}
	if err := os.MkdirAll(*out, 0o755); err != nil {
		log.Fatalf("mkdir: %v", err)
	}
	dst := filepath.Join(*out, "types.gen.go")
	if err := os.WriteFile(dst, formatted, 0o644); err != nil {
		log.Fatalf("write: %v", err)
	}
	log.Printf("wrote %s (%d types, %d definitions total)", dst, emittedCount, len(s.Definitions))
}
