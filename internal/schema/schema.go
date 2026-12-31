// Package schema implements the fixed JSON Schema 2020-12 subset of SPEC §4.
//
// The same Schema value drives both validation and OpenAPI generation, so the
// published contract cannot drift from the enforced one.
package schema

import (
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Property is a named member of an object schema, in declaration order.
type Property struct {
	Name   string
	Schema *Schema
}

// Schema is a compiled schema. Nil pointers mean the keyword is absent.
type Schema struct {
	Types                []string
	Description          string
	Properties           []Property
	Required             []string
	AdditionalProperties *bool
	Items                *Schema
	Enum                 []any
	Const                any
	HasConst             bool
	Pattern              *regexp.Regexp
	MinLength, MaxLength *int
	MinItems, MaxItems   *int
	Minimum, Maximum     *json.Number

	// Not holds patterns that naya derives from where a value is expanded.
	// They cannot be written in the configuration.
	Not []*regexp.Regexp
}

// Violation describes the first failed rule. It never carries the value.
type Violation struct {
	Field string // dotted path, empty for the root
	Rule  string // the violated keyword
}

// HasType reports whether t is one of the allowed types.
func (s *Schema) HasType(t string) bool { return slices.Contains(s.Types, t) }

// Property returns the schema of the named property, or nil.
func (s *Schema) Property(name string) *Schema {
	for _, p := range s.Properties {
		if p.Name == name {
			return p.Schema
		}
	}
	return nil
}

// Forbid adds a derived pattern that values must not match.
func (s *Schema) Forbid(pattern string) {
	for _, re := range s.Not {
		if re.String() == pattern {
			return
		}
	}
	s.Not = append(s.Not, regexp.MustCompile(pattern))
}

// Validate checks v, which must consist of nil, bool, string, json.Number,
// []any and map[string]any.
func (s *Schema) Validate(v any) *Violation { return s.validate(v, "") }

func join(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

func (s *Schema) validate(v any, path string) *Violation {
	fail := func(rule string) *Violation { return &Violation{Field: path, Rule: rule} }
	if !s.matchesType(v) {
		return fail("type")
	}
	if s.HasConst && !Equal(v, s.Const) {
		return fail("const")
	}
	if s.Enum != nil && !slices.ContainsFunc(s.Enum, func(e any) bool { return Equal(v, e) }) {
		return fail("enum")
	}
	switch v := v.(type) {
	case string:
		n := utf8.RuneCountInString(v)
		if s.MinLength != nil && n < *s.MinLength {
			return fail("minLength")
		}
		if s.MaxLength != nil && n > *s.MaxLength {
			return fail("maxLength")
		}
		if s.Pattern != nil && !s.Pattern.MatchString(v) {
			return fail("pattern")
		}
		for _, re := range s.Not {
			if re.MatchString(v) {
				return fail("not")
			}
		}
	case json.Number:
		if s.Minimum != nil && rat(v).Cmp(rat(*s.Minimum)) < 0 {
			return fail("minimum")
		}
		if s.Maximum != nil && rat(v).Cmp(rat(*s.Maximum)) > 0 {
			return fail("maximum")
		}
	case []any:
		if s.MinItems != nil && len(v) < *s.MinItems {
			return fail("minItems")
		}
		if s.MaxItems != nil && len(v) > *s.MaxItems {
			return fail("maxItems")
		}
		if s.Items != nil {
			for i, e := range v {
				if bad := s.Items.validate(e, join(path, strconv.Itoa(i))); bad != nil {
					return bad
				}
			}
		}
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := v[name]; !ok {
				return &Violation{Field: join(path, name), Rule: "required"}
			}
		}
		known := 0
		for _, p := range s.Properties {
			e, ok := v[p.Name]
			if !ok {
				continue
			}
			known++
			if bad := p.Schema.validate(e, join(path, p.Name)); bad != nil {
				return bad
			}
		}
		if s.AdditionalProperties != nil && !*s.AdditionalProperties && known < len(v) {
			return fail("additionalProperties")
		}
	}
	return nil
}

func (s *Schema) matchesType(v any) bool {
	switch v := v.(type) {
	case nil:
		return s.HasType("null")
	case bool:
		return s.HasType("boolean")
	case string:
		return s.HasType("string")
	case []any:
		return s.HasType("array")
	case map[string]any:
		return s.HasType("object")
	case json.Number:
		return s.HasType("number") || s.HasType("integer") && rat(v).IsInt()
	}
	return false
}

// UsableNumber reports whether n can be compared exactly at bounded cost.
// A few bytes such as 1e999999999 would otherwise expand to gigabytes.
func UsableNumber(n json.Number) bool {
	s := n.String()
	if len(s) > 1000 {
		return false
	}
	if i := strings.IndexAny(s, "eE"); i >= 0 {
		e, err := strconv.Atoi(s[i+1:])
		if err != nil || e > 400 || e < -400 {
			return false
		}
	}
	_, ok := new(big.Rat).SetString(s)
	return ok
}

func rat(n json.Number) *big.Rat {
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return new(big.Rat)
	}
	return r
}

// Equal compares two JSON values, treating numbers mathematically.
func Equal(a, b any) bool {
	switch a := a.(type) {
	case json.Number:
		b, ok := b.(json.Number)
		return ok && rat(a).Cmp(rat(b)) == 0
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, Equal)
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			w, ok := b[k]
			if !ok || !Equal(v, w) {
				return false
			}
		}
		return true
	}
	switch b.(type) {
	case json.Number, []any, map[string]any:
		return false
	}
	return a == b
}

// JSON renders the schema, including derived constraints, for OpenAPI.
func (s *Schema) JSON() map[string]any {
	m := map[string]any{}
	if len(s.Types) == 1 {
		m["type"] = s.Types[0]
	} else {
		m["type"] = s.Types
	}
	if s.Description != "" {
		m["description"] = s.Description
	}
	if s.Properties != nil {
		props := map[string]any{}
		for _, p := range s.Properties {
			props[p.Name] = p.Schema.JSON()
		}
		m["properties"] = props
	}
	if len(s.Required) > 0 {
		m["required"] = s.Required
	}
	if s.AdditionalProperties != nil {
		m["additionalProperties"] = *s.AdditionalProperties
	}
	if s.Items != nil {
		m["items"] = s.Items.JSON()
	}
	if s.Enum != nil {
		m["enum"] = s.Enum
	}
	if s.HasConst {
		m["const"] = s.Const
	}
	if s.Pattern != nil {
		m["pattern"] = s.Pattern.String()
	}
	for k, v := range map[string]*int{"minLength": s.MinLength, "maxLength": s.MaxLength, "minItems": s.MinItems, "maxItems": s.MaxItems} {
		if v != nil {
			m[k] = *v
		}
	}
	if s.Minimum != nil {
		m["minimum"] = *s.Minimum
	}
	if s.Maximum != nil {
		m["maximum"] = *s.Maximum
	}
	if len(s.Not) > 0 {
		all := make([]any, len(s.Not))
		for i, re := range s.Not {
			all[i] = map[string]any{"not": map[string]any{"pattern": re.String()}}
		}
		m["allOf"] = all
	}
	return m
}
