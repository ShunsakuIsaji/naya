package config

import (
	"encoding/json"
	"math"
	"regexp"
	"regexp/syntax"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ShunsakuIsaji/naya/internal/schema"
)

// keywordTypes maps each supported keyword to the types it constrains.
// An empty list means it applies to every type.
var keywordTypes = map[string][]string{
	"type": nil, "description": nil, "enum": nil, "const": nil,
	"properties": {"object"}, "required": {"object"}, "additionalProperties": {"object"},
	"items": {"array"}, "minItems": {"array"}, "maxItems": {"array"},
	"pattern": {"string"}, "minLength": {"string"}, "maxLength": {"string"},
	"minimum": {"integer", "number"}, "maximum": {"integer", "number"},
}

var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]*)(\.[0-9]+)?([eE][+-]?[0-9]+)?$`)

var schemaTypes = []string{"object", "array", "string", "integer", "number", "boolean", "null"}

func (d *decoder) schema(n *yaml.Node, path string) *schema.Schema {
	allowed := make([]string, 0, len(keywordTypes))
	for k := range keywordTypes {
		allowed = append(allowed, k)
	}
	f := d.fields(n, path, allowed...)
	if !d.require(n, path, f, "type") {
		return nil
	}
	s := &schema.Schema{Types: d.types(f["type"], child(path, "type"))}
	if s.Types == nil {
		return nil
	}
	for i := 0; i < len(n.Content); i += 2 {
		k := n.Content[i]
		types := keywordTypes[k.Value]
		if types != nil && !slices.ContainsFunc(types, s.HasType) {
			d.errorf(k, path, "%q does not apply to type %s", k.Value, strings.Join(s.Types, ", "))
		}
	}
	if v := f["description"]; v != nil {
		s.Description, _ = d.str(v, child(path, "description"))
	}
	if v := f["properties"]; v != nil {
		p := child(path, "properties")
		if v.Kind != yaml.MappingNode {
			d.errorf(v, p, "must be a mapping")
			return nil
		}
		s.Properties = []schema.Property{}
		for i := 0; i+1 < len(v.Content); i += 2 {
			name := v.Content[i].Value
			if c := d.schema(v.Content[i+1], child(p, name)); c != nil {
				s.Properties = append(s.Properties, schema.Property{Name: name, Schema: c})
			}
		}
	}
	if v := f["required"]; v != nil {
		p := child(path, "required")
		if v.Kind != yaml.SequenceNode {
			d.errorf(v, p, "must be a list")
			return nil
		}
		for _, e := range v.Content {
			name, ok := d.str(e, p)
			if !ok {
				continue
			}
			if !hasKey(f["properties"], name) {
				d.errorf(e, p, "%q is not in properties", name)
			}
			if slices.Contains(s.Required, name) {
				d.errorf(e, p, "%q is listed twice", name)
			}
			s.Required = append(s.Required, name)
		}
	}
	if v := f["additionalProperties"]; v != nil {
		if b, ok := d.boolean(v, child(path, "additionalProperties")); ok {
			s.AdditionalProperties = &b
		}
	} else if s.HasType("object") {
		d.errorf(n, path, "object schemas must state additionalProperties")
	}
	if v := f["items"]; v != nil {
		s.Items = d.schema(v, child(path, "items"))
	}
	if v := f["enum"]; v != nil {
		p := child(path, "enum")
		if v.Kind != yaml.SequenceNode || len(v.Content) == 0 {
			d.errorf(v, p, "must be a non-empty list")
			return nil
		}
		for _, e := range v.Content {
			if j, ok := d.jsonValue(e, p); ok {
				s.Enum = append(s.Enum, j)
			}
		}
	}
	if v := f["const"]; v != nil {
		s.Const, s.HasConst = d.jsonValue(v, child(path, "const"))
	}
	if v := f["pattern"]; v != nil {
		p := child(path, "pattern")
		if src, ok := d.str(v, p); ok {
			re, err := regexp.Compile(src)
			if err != nil {
				d.errorf(v, p, "%v", err)
			}
			s.Pattern = re
		}
	}
	for k, dst := range map[string]**int{"minLength": &s.MinLength, "maxLength": &s.MaxLength, "minItems": &s.MinItems, "maxItems": &s.MaxItems} {
		if v := f[k]; v != nil {
			if i, ok := d.integer(v, child(path, k), 0, math.MaxInt32); ok {
				*dst = &i
			}
		}
	}
	for k, dst := range map[string]**json.Number{"minimum": &s.Minimum, "maximum": &s.Maximum} {
		if v := f[k]; v != nil {
			j, ok := d.jsonValue(v, child(path, k))
			num, isNum := j.(json.Number)
			if ok && !isNum {
				d.errorf(v, child(path, k), "must be a number")
			} else if ok {
				*dst = &num
			}
		}
	}
	return s
}

func hasKey(n *yaml.Node, name string) bool {
	if n == nil {
		return false
	}
	for i := 0; i < len(n.Content); i += 2 {
		if n.Content[i].Value == name {
			return true
		}
	}
	return false
}

func (d *decoder) types(n *yaml.Node, path string) []string {
	nodes := []*yaml.Node{n}
	if n.Kind == yaml.SequenceNode {
		nodes = n.Content
	}
	var out []string
	for _, e := range nodes {
		if e.Kind != yaml.ScalarNode || !slices.Contains(schemaTypes, e.Value) || slices.Contains(out, e.Value) {
			d.errorf(e, path, `must be one or more distinct types of %s (quote "null")`, strings.Join(schemaTypes, ", "))
			return nil
		}
		if e.Tag != "!!str" {
			d.errorf(e, path, `quote "null"`)
			return nil
		}
		out = append(out, e.Value)
	}
	if out == nil {
		d.errorf(n, path, "must not be empty")
	}
	return out
}

// jsonValue converts a YAML node to the value types schema.Validate expects.
func (d *decoder) jsonValue(n *yaml.Node, path string) (any, bool) {
	switch n.Kind {
	case yaml.SequenceNode:
		out := []any{}
		for _, c := range n.Content {
			v, ok := d.jsonValue(c, path)
			if !ok {
				return nil, false
			}
			out = append(out, v)
		}
		return out, true
	case yaml.MappingNode:
		out := map[string]any{}
		for i := 0; i+1 < len(n.Content); i += 2 {
			v, ok := d.jsonValue(n.Content[i+1], path)
			if !ok {
				return nil, false
			}
			out[n.Content[i].Value] = v
		}
		return out, true
	}
	// Keep the written digits: YAML turns large integers into floats.
	if num := json.Number(n.Value); (n.Tag == "!!int" || n.Tag == "!!float") && jsonNumber.MatchString(n.Value) {
		if !schema.UsableNumber(num) {
			d.errorf(n, path, "number is out of the supported range")
			return nil, false
		}
		return num, true
	}
	switch n.Tag {
	case "!!str":
		return n.Value, true
	case "!!null":
		return nil, true
	case "!!bool":
		return d.boolean(n, path)
	case "!!int":
		var i int64
		if err := n.Decode(&i); err == nil {
			return json.Number(strconv.FormatInt(i, 10)), true
		}
	case "!!float":
		var f float64
		if err := n.Decode(&f); err == nil && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), true
		}
	}
	d.errorf(n, path, "unsupported value (quote it if it is a string)")
	return nil, false
}

// checkInput enforces the extra rules for input schemas (SPEC §4.2).
func (d *decoder) checkInput(n *yaml.Node, path string, s *schema.Schema) {
	if len(s.Types) != 1 || s.Types[0] != "object" {
		d.errorf(n, path, "input must have type object")
		return
	}
	if s.AdditionalProperties == nil || *s.AdditionalProperties {
		d.errorf(n, path, "input must set additionalProperties: false")
	}
	if s.HasConst || s.Enum != nil {
		d.errorf(n, path, "input must not use enum or const at the top level")
	}
	for _, p := range s.Properties {
		at := child(child(path, "properties"), p.Name)
		if !inputName.MatchString(p.Name) {
			d.errorf(n, at, "input names must match %s", inputName)
		}
		if !slices.Contains(s.Required, p.Name) {
			d.errorf(n, at, "every input must be listed in required")
		}
		c := p.Schema
		if len(c.Types) != 1 || !slices.Contains([]string{"string", "integer", "boolean"}, c.Types[0]) {
			d.errorf(n, at, "input type must be string, integer or boolean")
			continue
		}
		if c.HasType("integer") {
			for _, v := range append(slices.Clone(c.Enum), c.Const) {
				if num, ok := v.(json.Number); ok && !schema.IsInt64(num) {
					d.errorf(n, at, "enum and const values must be signed 64-bit integers")
				}
			}
		}
		if c.HasType("string") {
			if c.Enum == nil && c.MaxLength == nil {
				d.errorf(n, at, "string input needs enum or maxLength")
			}
			c.Forbid(`[\x00-\x1f\x7f-\x9f]`)
		}
	}
}

// anchored reports whether the pattern constrains the entire value.
func anchored(re *regexp.Regexp) bool {
	src := re.String()
	if !strings.HasPrefix(src, "^") || !strings.HasSuffix(src, "$") {
		return false
	}
	t, err := syntax.Parse(src, syntax.Perl)
	if err != nil || t.Op != syntax.OpConcat || len(t.Sub) < 2 {
		return false
	}
	return t.Sub[0].Op == syntax.OpBeginText && t.Sub[len(t.Sub)-1].Op == syntax.OpEndText
}

// checkValues rejects enum and const values that the effective schema can
// never accept.
func (d *decoder) checkValues(n *yaml.Node, path string, s *schema.Schema) {
	for _, p := range s.Properties {
		at := child(child(path, "properties"), p.Name)
		for i, v := range p.Schema.Enum {
			if bad := p.Schema.Validate(v); bad != nil {
				d.errorf(n, at, "enum value #%d violates %q where it is used", i+1, bad.Rule)
			}
		}
		if p.Schema.HasConst {
			if bad := p.Schema.Validate(p.Schema.Const); bad != nil {
				d.errorf(n, at, "const violates %q where it is used", bad.Rule)
			}
		}
	}
}

// checkRanges rejects bounds that no value can satisfy, including bounds
// raised because of where an input is used.
func (d *decoder) checkRanges(n *yaml.Node, path string, s *schema.Schema) {
	if k := s.EmptyRange(); k != "" {
		d.errorf(n, path, "%s exceeds its maximum", k)
	}
	for _, p := range s.Properties {
		d.checkRanges(n, child(child(path, "properties"), p.Name), p.Schema)
	}
	if s.Items != nil {
		d.checkRanges(n, child(path, "items"), s.Items)
	}
}
