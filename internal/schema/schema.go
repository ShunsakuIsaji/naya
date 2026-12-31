// Package schema implements the fixed JSON Schema 2020-12 subset of SPEC §4.
//
// The same Schema value drives both validation and OpenAPI generation, so the
// published contract cannot drift from the enforced one.
package schema

import (
	"cmp"
	"encoding/json"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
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

	// Derived from the fields above on first use; they must not change later.
	once     sync.Once
	min, max *number
	scalars  map[any]bool // enum members by scalarKey
	compound []any        // enum members that are arrays or objects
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
func (s *Schema) Validate(v any) *Violation {
	bad, _ := s.ValidateTick(v, func() error { return nil })
	return bad
}

// ValidateTick is Validate for large values. It calls tick for every element
// and gives up when tick returns an error.
func (s *Schema) ValidateTick(v any, tick func() error) (*Violation, error) {
	c := checker{tick: tick}
	bad := c.check(s, v)
	if c.err != nil {
		return nil, c.err
	}
	return bad, nil
}

func (s *Schema) prepare() {
	if s.Minimum != nil {
		n := parseNumber(*s.Minimum)
		s.min = &n
	}
	if s.Maximum != nil {
		n := parseNumber(*s.Maximum)
		s.max = &n
	}
	s.scalars = map[any]bool{}
	for _, e := range s.Enum {
		if k, ok := scalarKey(e); ok {
			s.scalars[k] = true
		} else {
			s.compound = append(s.compound, e)
		}
	}
}

type checker struct {
	tick func() error
	err  error
}

// within prefixes a violation with the member it was found in. Paths are
// built only for failures, as formatting one per element is costly.
func within(name string, bad *Violation) *Violation {
	if bad.Field == "" {
		bad.Field = name
	} else {
		bad.Field = name + "." + bad.Field
	}
	return bad
}

func (c *checker) check(s *Schema, v any) *Violation {
	fail := func(rule string) *Violation { return &Violation{Rule: rule} }
	if c.err = c.tick(); c.err != nil {
		return fail("")
	}
	s.once.Do(s.prepare)
	var num number
	if n, ok := v.(json.Number); ok {
		num = parseNumber(n)
		v = num
	}
	if !s.matchesType(v) {
		return fail("type")
	}
	if s.HasConst && !equal(v, s.Const) {
		return fail("const")
	}
	if s.Enum != nil {
		k, scalar := scalarKey(v)
		if scalar && !s.scalars[k] || !scalar && !slices.ContainsFunc(s.compound, func(e any) bool { return equal(v, e) }) {
			return fail("enum")
		}
	}
	switch v := v.(type) {
	case string:
		if s.MinLength != nil || s.MaxLength != nil {
			n := utf8.RuneCountInString(v)
			if s.MinLength != nil && n < *s.MinLength {
				return fail("minLength")
			}
			if s.MaxLength != nil && n > *s.MaxLength {
				return fail("maxLength")
			}
		}
		if s.Pattern != nil && !s.Pattern.MatchString(v) {
			return fail("pattern")
		}
		for _, re := range s.Not {
			if re.MatchString(v) {
				return fail("not")
			}
		}
	case number:
		if s.min != nil && num.cmp(*s.min) < 0 {
			return fail("minimum")
		}
		if s.max != nil && num.cmp(*s.max) > 0 {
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
				if bad := c.check(s.Items, e); bad != nil {
					return within(strconv.Itoa(i), bad)
				}
			}
		}
	case map[string]any:
		for _, name := range s.Required {
			if _, ok := v[name]; !ok {
				return &Violation{Field: name, Rule: "required"}
			}
		}
		known := 0
		for _, p := range s.Properties {
			e, ok := v[p.Name]
			if !ok {
				continue
			}
			known++
			if bad := c.check(p.Schema, e); bad != nil {
				return within(p.Name, bad)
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
	case number:
		return s.HasType("number") || s.HasType("integer") && v.isInt()
	}
	return false
}

// EmptyRange names the lower bound that exceeds its upper bound, if any.
func (s *Schema) EmptyRange() string {
	switch {
	case s.MinLength != nil && s.MaxLength != nil && *s.MinLength > *s.MaxLength:
		return "minLength"
	case s.MinItems != nil && s.MaxItems != nil && *s.MinItems > *s.MaxItems:
		return "minItems"
	case s.Minimum != nil && s.Maximum != nil && parseNumber(*s.Minimum).cmp(parseNumber(*s.Maximum)) > 0:
		return "minimum"
	}
	return ""
}

// number is a parsed json.Number: an int64 where possible, else a rational.
type number struct {
	i int64
	r *big.Rat // nil if i holds the value
}

func parseNumber(n json.Number) number {
	if i, err := strconv.ParseInt(n.String(), 10, 64); err == nil {
		return number{i: i}
	}
	r, ok := new(big.Rat).SetString(n.String())
	if !ok {
		return number{}
	}
	if r.IsInt() && r.Num().IsInt64() {
		return number{i: r.Num().Int64()}
	}
	return number{r: r}
}

// IsInt64 reports whether the value of n is a signed 64-bit integer.
func IsInt64(n json.Number) bool { return parseNumber(n).r == nil }

func (n number) isInt() bool { return n.r == nil || n.r.IsInt() }

func (n number) rat() *big.Rat {
	if n.r != nil {
		return n.r
	}
	return new(big.Rat).SetInt64(n.i)
}

func (n number) cmp(m number) int {
	if n.r == nil && m.r == nil {
		return cmp.Compare(n.i, m.i)
	}
	return n.rat().Cmp(m.rat())
}

type nullKey struct{}
type ratKey string

// scalarKey maps equal scalars to equal map keys. It reports false for
// arrays and objects.
func scalarKey(v any) (any, bool) {
	switch v := v.(type) {
	case nil:
		return nullKey{}, true
	case bool, string:
		return v, true
	case json.Number:
		return scalarKey(parseNumber(v))
	case number:
		if v.r == nil {
			return v.i, true
		}
		return ratKey(v.r.RatString()), true
	}
	return nil, false
}

// UsableNumber reports whether n is a JSON number that can be compared
// exactly at bounded cost. A few bytes such as 1e999999999 would otherwise
// expand to gigabytes.
func UsableNumber(n json.Number) bool {
	s := n.String()
	if len(s) > 1000 {
		return false
	}
	digits := func() bool {
		i := 0
		for i < len(s) && s[i] >= '0' && s[i] <= '9' {
			i++
		}
		s = s[i:]
		return i > 0
	}
	s = strings.TrimPrefix(s, "-")
	if rest, zero := strings.CutPrefix(s, "0"); zero {
		s = rest
	} else if !digits() {
		return false
	}
	if rest, ok := strings.CutPrefix(s, "."); ok {
		if s = rest; !digits() {
			return false
		}
	}
	if s == "" {
		return true
	}
	if s[0] != 'e' && s[0] != 'E' {
		return false
	}
	e, err := strconv.Atoi(s[1:])
	return err == nil && e <= 400 && e >= -400
}

// equal compares two JSON values, treating numbers mathematically.
func equal(a, b any) bool {
	switch a := a.(type) {
	case []any:
		b, ok := b.([]any)
		return ok && slices.EqualFunc(a, b, equal)
	case map[string]any:
		b, ok := b.(map[string]any)
		if !ok || len(a) != len(b) {
			return false
		}
		for k, v := range a {
			w, ok := b[k]
			if !ok || !equal(v, w) {
				return false
			}
		}
		return true
	}
	ka, _ := scalarKey(a)
	kb, ok := scalarKey(b)
	return ok && ka == kb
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
