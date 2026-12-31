package config_test

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// ---- INV-002 and INV-003 for CLI arguments, without starting a process ----

func control(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r >= 0x7f && r <= 0x9f })
}

var canonicalInt = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)

// FuzzArguments checks that accepted values can only fill their own places in
// a fixed argument list, and that the rules of SPEC §4.3 decide acceptance.
func FuzzArguments(f *testing.F) {
	for _, s := range [][3]string{
		{"a", "b", "1"}, {"", "-x", "1"}, {"", "x", "-1"}, {"-x", "b", "0"}, {"--", "b", "0"}, {"{{b}}", "{{a}}", "7"}, {"", "", "0"},
		{"a b", "c;d", "9223372036854775807"}, {"$(id)", "`id`", "-9223372036854775808"}, {"a\x00", "b", "1"}, {"a", "b\n", "1"},
		{"é", "\u0085", "1"}, {"a\x7f", "b", "1"}, {"123456789", "b", "1"}, {"ああああああああ", "x", "1"}, {"\u2212x", "−", "5"}, {"}}", "{{", "5"},
	} {
		f.Add(s[0], s[1], s[2])
	}
	args := l{"fixed", "{{a}}", "{{a}}{{b}}", "--o={{a}},{{b}},{{n}}", "{{n}}", m{"literal": "{{a}}"}, "-f"}
	c := mustParse(f, cliDoc(args, m{
		"a": m{"type": "string", "maxLength": 8, "pattern": "^.*$"},
		"b": m{"type": "string", "maxLength": 8, "pattern": "^.*$"},
		"n": m{"type": "integer"},
	}))
	op := c.Operations[0]
	f.Fuzz(func(t *testing.T, a, b, n string) {
		if !utf8.ValidString(a) || !utf8.ValidString(b) || !canonicalInt.MatchString(n) {
			t.Skip() // refused while decoding, before the schema applies
		}
		i, err := strconv.ParseInt(n, 10, 64)
		if err != nil {
			t.Skip()
		}
		// Every value may come first in one of the arguments ("a" may be empty).
		want := i >= 0
		for _, s := range []string{a, b} {
			want = want && !control(s) && utf8.RuneCountInString(s) <= 8 && !strings.HasPrefix(s, "-")
		}
		got := op.Input.Validate(m{"a": a, "b": b, "n": json.Number(n)}) == nil
		if got != want {
			t.Fatalf("a=%q b=%q n=%s: accepted = %v, want %v", a, b, n, got, want)
		}
		if !got {
			return
		}
		if len(op.CLI.Args) != len(args) {
			t.Fatalf("%d arguments, want %d", len(op.CLI.Args), len(args))
		}
		expected := []string{"fixed", a, a + b, "--o=" + a + "," + b + "," + n, n, "{{a}}", "-f"}
		for k, tmpl := range op.CLI.Args {
			if s := tmpl.Expand(map[string]string{"a": a, "b": b, "n": n}); s != expected[k] {
				t.Fatalf("argument %d = %q, want %q", k, s, expected[k])
			}
		}
	})
}

// ---- the schema subset against an independent validator ----

// source turns fuzz bytes into choices; it yields zeros when exhausted.
type source struct{ b []byte }

func (s *source) n(limit int) int {
	if len(s.b) == 0 {
		return 0
	}
	v := int(s.b[0])
	s.b = s.b[1:]
	return v % limit
}

func pick[T any](s *source, from []T) T { return from[s.n(len(from))] }

var (
	kinds    = []string{"string", "integer", "number", "boolean", "null", "array", "object"}
	keys     = []string{"a", "b", "c d", "é"}
	texts    = []string{"", "a", "b", "ab", "A", "é", "éé", "😀", "e\u0301", "a\n", "1", "null", "-x", "a/b"}
	patterns = []string{"^a", "b$", "^[a-z]*$", "^(a|b)$", "^.$", "é", "^[^a]", "\\d", "^$"}
	numbers  = []string{"0", "-0", "1", "1.0", "1.5", "-1", "2", "10", "1e1", "1E+1", "0.1", "0.10", "1e-1", "9007199254740992", "9007199254740993",
		"9007199254740993.0", "9007199254740992.5", "9223372036854775807", "9223372036854775808", "-9223372036854775809",
		"123456789012345678901234567890", "1e30", "0.30000000000000004", "1e-30"}
)

func scalar(s *source) any {
	switch s.n(4) {
	case 0:
		return pick(s, texts)
	case 1:
		return json.Number(pick(s, numbers))
	case 2:
		return s.n(2) == 0
	}
	return nil
}

func value(s *source, depth int) any {
	k := s.n(8)
	switch {
	case k == 0 && depth > 0:
		out := l{}
		for range s.n(4) {
			out = append(out, value(s, depth-1))
		}
		return out
	case k <= 2 && depth > 0:
		out := m{}
		for range s.n(4) {
			out[pick(s, keys)] = value(s, depth-1)
		}
		return out
	}
	return scalar(s)
}

// valueOf generates a value of the given type, so that samples reach the
// keywords behind the type check.
func valueOf(s *source, schema m, depth int) any {
	if s.n(8) == 7 {
		return value(s, 2)
	}
	if e, ok := schema["enum"].(l); ok && s.n(3) == 0 {
		return pick(s, e)
	}
	if c, ok := schema["const"]; ok && s.n(2) == 0 {
		return c
	}
	types := l{schema["type"]}
	if many, ok := schema["type"].(l); ok {
		types = many
	}
	switch pick(s, types) {
	case "string":
		return pick(s, texts)
	case "integer", "number":
		return json.Number(pick(s, numbers))
	case "boolean":
		return s.n(2) == 0
	case "array":
		out := l{}
		items, _ := schema["items"].(m)
		for range s.n(5) {
			if items == nil || depth == 0 {
				out = append(out, scalar(s))
			} else {
				out = append(out, valueOf(s, items, depth-1))
			}
		}
		return out
	case "object":
		out := m{}
		props, _ := schema["properties"].(m)
		for _, k := range keys {
			if p, ok := props[k].(m); ok && s.n(4) != 3 {
				out[k] = valueOf(s, p, depth-1)
			} else if s.n(6) == 5 {
				out[k] = scalar(s)
			}
		}
		return out
	}
	return nil
}

func schemaOf(s *source, depth int) m {
	limit := len(kinds)
	if depth == 0 {
		limit -= 2
	}
	types := l{}
	seen := map[string]bool{}
	for range 1 + s.n(3) {
		if k := kinds[s.n(limit)]; !seen[k] {
			seen[k] = true
			types = append(types, k)
		}
	}
	out := m{"type": types}
	if len(types) == 1 {
		out["type"] = types[0]
	}
	if seen["string"] {
		if s.n(3) == 1 {
			out["pattern"] = pick(s, patterns)
		}
		if s.n(3) == 1 {
			out["minLength"] = s.n(3)
		}
		if s.n(3) == 1 {
			out["maxLength"] = 2 + s.n(2)
		}
	}
	if seen["integer"] || seen["number"] {
		if s.n(3) == 1 {
			out["minimum"] = json.Number(pick(s, numbers))
		}
		if s.n(3) == 1 {
			out["maximum"] = json.Number(pick(s, numbers))
		}
	}
	if seen["array"] {
		if s.n(4) != 3 {
			out["items"] = schemaOf(s, depth-1)
		}
		if s.n(3) == 1 {
			out["minItems"] = s.n(3)
		}
		if s.n(3) == 1 {
			out["maxItems"] = 2 + s.n(2)
		}
	}
	if seen["object"] {
		out["additionalProperties"] = s.n(2) == 0
		props, req := m{}, l{}
		for _, k := range keys {
			if s.n(2) == 1 {
				props[k] = schemaOf(s, depth-1)
				if s.n(2) == 1 {
					req = append(req, k)
				}
			}
		}
		out["properties"] = props
		if len(req) > 0 {
			out["required"] = req
		}
	}
	if s.n(5) == 1 {
		e := l{}
		for range 1 + s.n(3) {
			e = append(e, valueOf(s, out, 1))
		}
		out["enum"] = e
	}
	if s.n(8) == 1 {
		out["const"] = valueOf(s, out, 1)
	}
	return out
}

func toJSON(tb testing.TB, v any) string {
	tb.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		tb.Fatal(err)
	}
	return string(b)
}

func reference(tb testing.TB, text string) *jsonschema.Schema {
	tb.Helper()
	d, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
	if err != nil {
		tb.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	if err := c.AddResource("mem:///s.json", d); err != nil {
		tb.Fatalf("%v: %s", err, text)
	}
	s, err := c.Compile("mem:///s.json")
	if err != nil {
		tb.Fatalf("%v: %s", err, text)
	}
	return s
}

// compare parses the schema as an output contract. Both the written schema and
// the published one must agree with naya's own verdict on every value.
func compare(t *testing.T, schema m, values l) (parsed bool) {
	t.Helper()
	written := toJSON(t, schema)
	// JSON is YAML; this keeps numbers exactly as written.
	text := fmt.Sprintf(`{"version": "1", "server": {"auth": "none"}, "operations": [{"id": "op", "description": "d",
 "route": {"method": "GET", "path": "/op"}, "read_only": true, "timeout": "1s",
 "input": {"type": "object", "additionalProperties": false, "properties": {}},
 "cli": {"command": "tool", "args": [], "credentials": "explicit"},
 "response": {"format": "json", "extract": "."}, "output": %s}]}`, written)
	c, err := parseText(text)
	if err != nil {
		return false // naya may refuse contradictory schemas
	}
	out := c.Operations[0].Output
	ref, pub := reference(t, written), reference(t, toJSON(t, out.JSON()))
	for _, v := range values {
		got := out.Validate(v) == nil
		if want := ref.Validate(v) == nil; got != want {
			t.Fatalf("schema %s\nvalue %s\nnaya accepts = %v, reference = %v", written, toJSON(t, v), got, want)
		}
		if want := pub.Validate(v) == nil; got != want {
			t.Fatalf("published schema %s\nvalue %s\nnaya accepts = %v, reference = %v", toJSON(t, out.JSON()), toJSON(t, v), got, want)
		}
	}
	return true
}

func FuzzSchemaAgreesWithReference(f *testing.F) {
	for i := range 200 {
		b := make([]byte, 96)
		x := uint32(i*2654435761 + 1)
		for j := range b {
			x ^= x << 13
			x ^= x >> 17
			x ^= x << 5
			b[j] = byte(x >> 8)
		}
		f.Add(b[:48], b[48:])
	}
	f.Fuzz(func(t *testing.T, schemaBytes, valueBytes []byte) {
		schema := schemaOf(&source{schemaBytes}, 2)
		s := &source{valueBytes}
		var values l
		for range 8 {
			values = append(values, valueOf(s, schema, 2))
		}
		compare(t, schema, values)
	})
}

// TestSchemaAgreesWithReference fixes the comparisons that matter most, and
// guards against a fuzz target whose schemas are all refused.
func TestSchemaAgreesWithReference(t *testing.T) {
	all := l{}
	for _, s := range texts {
		all = append(all, s)
	}
	for _, n := range numbers {
		all = append(all, json.Number(n))
	}
	all = append(all, nil, true, false, l{}, m{}, l{"a"}, l{json.Number("1"), json.Number("1.0")}, m{"a": "a"}, m{"a": json.Number("1.0")}, m{"b": nil})
	for _, text := range []string{
		`{"type":"integer"}`, `{"type":"number","minimum":0.1}`, `{"type":"number","maximum":9007199254740992.5}`, `{"type":["integer","null"],"minimum":9007199254740993}`,
		`{"type":["string","number","null","boolean"],"enum":[1.0,"a",null,true,9007199254740993]}`, `{"type":"number","const":1e1}`, `{"type":["string","null"],"const":null}`,
		`{"type":"string","minLength":2,"maxLength":2}`, `{"type":"string","pattern":"b$"}`, `{"type":["string","integer"],"pattern":"^a","maximum":1}`,
		`{"type":"array"}`, `{"type":"array","minItems":1,"items":{"type":["integer","string"]}}`, `{"type":["array","string"],"maxItems":1,"minLength":1}`,
		`{"type":"object","additionalProperties":false}`, `{"type":"object","additionalProperties":true,"required":["a"],"properties":{"a":{"type":["string","integer"]}}}`,
		`{"type":["object","array"],"additionalProperties":false,"properties":{"a":{"type":"integer","const":1}}}`,
	} {
		v, err := jsonschema.UnmarshalJSON(strings.NewReader(text))
		if err != nil {
			t.Fatal(err)
		}
		if !compare(t, v.(m), all) {
			t.Errorf("schema is refused: %s", text)
		}
	}
	accepted := 0
	for i := range 256 {
		b := make([]byte, 64)
		for j := range b {
			b[j] = byte((i + 1) * (j*31 + 7) >> 2)
		}
		if compare(t, schemaOf(&source{b}, 2), nil) {
			accepted++
		}
	}
	if accepted < 128 {
		t.Errorf("only %d of 256 generated schemas are usable", accepted)
	}
}
