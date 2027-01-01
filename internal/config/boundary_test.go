package config_test

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

type (
	m = map[string]any
	l = []any
)

func strSchema(pattern string) m { return m{"type": "string", "maxLength": 64, "pattern": pattern} }

func inputOf(props m) m {
	req := l{}
	for k := range props {
		req = append(req, k)
	}
	return m{"type": "object", "additionalProperties": false, "properties": props, "required": req}
}

func doc(op m) m { return m{"version": "1", "server": m{"auth": "none"}, "operations": l{op}} }

func operation(route string, props m) m {
	return m{"id": "op", "description": "d", "route": m{"method": "GET", "path": route}, "read_only": true, "timeout": "1s",
		"input": inputOf(props), "response": m{"format": "json", "extract": "."},
		"output": m{"type": "object", "additionalProperties": true, "properties": m{}}}
}

func cliDoc(args l, props m) m {
	op := operation("/op", props)
	op["cli"] = m{"command": "tool", "args": args, "credentials": "explicit"}
	return doc(op)
}

func httpDoc(route, path string, props m) m {
	op := operation(route, props)
	op["http"] = m{"method": "GET", "base_url": "https://api.example.com", "path": path, "credentials": "none"}
	return doc(op)
}

func parse(t testing.TB, d m) (*config.Config, error) {
	t.Helper()
	b, err := yaml.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	return config.Parse("naya.yaml", b)
}

func mustParse(t testing.TB, d m) *config.Config {
	t.Helper()
	c, err := parse(t, d)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// at returns the nested map that holds the last key of a dotted path below the
// only operation, or below the document if the path starts with "/".
func at(d m, path string) (m, string) {
	cur := d
	if p, ok := strings.CutPrefix(path, "/"); ok {
		path = p
	} else {
		cur = d["operations"].(l)[0].(m)
	}
	keys := strings.Split(path, ".")
	for _, k := range keys[:len(keys)-1] {
		cur = cur[k].(m)
	}
	return cur, keys[len(keys)-1]
}

func TestFieldBoundaries(t *testing.T) {
	web := func() m { return httpDoc("/op/{v}", "/x/{{v}}", m{"v": strSchema("^[a-z]+$")}) }
	cli := func() m { return cliDoc(l{"x", "{{v}}"}, m{"v": strSchema("^[a-z]+$")}) }
	const v = "input.properties.v"
	enum := func(values ...any) m { return m{"type": "string", "enum": l(values)} }
	for _, c := range []struct {
		name  string
		base  func() m
		path  string
		value any
		ok    bool
	}{
		{"version text", web, "/version", "1", true},
		{"version integer", web, "/version", 1, false},
		{"version float", web, "/version", 1.0, false},
		{"version null", web, "/version", nil, false},
		{"version empty", web, "/version", "", false},
		{"concurrency 1", web, "/server.max_concurrency", 1, true},
		{"concurrency 0", web, "/server.max_concurrency", 0, false},
		{"concurrency negative", web, "/server.max_concurrency", -1, false},
		{"id 64 characters", web, "id", "a" + strings.Repeat("0", 63), true},
		{"id 65 characters", web, "id", "a" + strings.Repeat("0", 64), false},
		{"id upper case", web, "id", "Op", false},
		{"id starting with digit", web, "id", "1op", false},
		{"id with trailing newline", web, "id", "op\n", false},
		{"timeout 5m", web, "timeout", "5m", true},
		{"timeout 5m0.001s", web, "timeout", "5m0.001s", false},
		{"timeout without unit", web, "timeout", "10", false},
		{"max_bytes 1", web, "response.max_bytes", 1, true},
		{"max_bytes 16 MiB", web, "response.max_bytes", 16 << 20, true},
		{"max_bytes over 16 MiB", web, "response.max_bytes", 16<<20 + 1, false},
		{"format unknown", web, "response.format", "yaml", false},
		{"route partial variable", web, "route.path", "/op/x{v}", false},
		{"route unknown variable", web, "route.path", "/op/{w}", false},
		{"route covers reserved path", web, "route.path", "/{v}", false},
		{"route with extra segment", web, "route.path", "/{v}/x", true},
		{"base_url with port", web, "http.base_url", "https://api.example.com:8443", true},
		{"base_url http", web, "http.base_url", "http://api.example.com", false},
		{"base_url with path", web, "http.base_url", "https://api.example.com/v1", false},
		{"base_url with query", web, "http.base_url", "https://api.example.com?x=1", false},
		{"base_url with user", web, "http.base_url", "https://u:p@api.example.com", false},
		{"base_url without host", web, "http.base_url", "https://", false},
		{"base_url other scheme", web, "http.base_url", "ftp://api.example.com", false},
		{"http path without slash", web, "http.path", "x/{{v}}", false},
		{"header allowed", web, "http.headers", m{"Accept": "x"}, true},
		{"header Authorization", web, "http.headers", m{"Authorization": "x"}, false},
		{"header authorization in lower case", web, "http.headers", m{"authorization": "x"}, false},
		{"header Host", web, "http.headers", m{"Host": "x"}, false},
		{"header Content-Length", web, "http.headers", m{"Content-Length": "1"}, false},
		{"header Transfer-Encoding", web, "http.headers", m{"Transfer-Encoding": "chunked"}, false},
		{"header Connection", web, "http.headers", m{"Connection": "close"}, false},
		{"header Accept-Encoding", web, "http.headers", m{"Accept-Encoding": "gzip"}, false},
		{"env HOME", cli, "cli.env", m{"HOME": m{"value": "/x"}}, false},
		{"env two sources", cli, "cli.env", m{"A": m{"value": "x", "from_env": "B"}}, false},
		{"env no source", cli, "cli.env", m{"A": m{}}, false},
		{"credentials unknown", cli, "cli.credentials", "none", false},
		{"input type number", cli, v, m{"type": "number"}, false},
		{"input type array", cli, v, m{"type": "array", "items": m{"type": "string"}}, false},
		{"input type list", cli, v, m{"type": l{"string", "null"}, "enum": l{"a"}}, false},
		{"input without type", cli, v, m{"enum": l{"a"}}, false},
		{"input enum", cli, v, enum("a", "b"), true},
		{"input enum with dash at head", cli, v, enum("a", "-b"), false},
		{"input enum with control character", cli, v, enum("a", "a\tb"), false},
		{"input integer enum negative at head", cli, v, m{"type": "integer", "enum": l{1, -1}}, false},
		{"input pattern not RE2", cli, v, strSchema("^(?=a)a$"), false},
		{"input pattern invalid", cli, v, strSchema("^[a$"), false},
		{"path enum with slash", web, v, enum("a", "a/b"), false},
		{"path enum with dot", web, v, enum("a", "."), false},
		{"path enum with dash", web, v, enum("a", "-b"), true},
		{"output required but undefined", web, "output.required", l{"nope"}, false},
		{"output without type", web, "output.properties", m{"a": m{"enum": l{1}}}, false},
		{"output unknown type", web, "output.properties", m{"a": m{"type": "date"}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := c.base()
			mustParse(t, d)
			holder, key := at(d, c.path)
			holder[key] = c.value
			if _, err := parse(t, d); (err == nil) != c.ok {
				t.Errorf("accepted = %v, want %v (%v)", err == nil, c.ok, err)
			}
		})
	}
	t.Run("version missing", func(t *testing.T) {
		d := web()
		delete(d, "version")
		if _, err := parse(t, d); err == nil {
			t.Error("accepted")
		}
	})
	t.Run("input name", func(t *testing.T) {
		for name, ok := range map[string]bool{"_a1": true, "A": true, "1a": false, "a-b": false, "é": false} {
			d := cliDoc(l{"x={{" + name + "}}"}, m{name: strSchema("^[a-z]+$")})
			if _, err := parse(t, d); (err == nil) != ok {
				t.Errorf("%q: accepted = %v, want %v (%v)", name, err == nil, ok, err)
			}
		}
	})
}

func TestTemplateSyntax(t *testing.T) {
	for arg, want := range map[any]string{ // want is empty if the configuration must be refused
		"{{a}}": "V", "x{{a}}y{{a}}z": "xVyVz", "{{a}}}": "V}", "{a}{{a}}": "{a}V", "}}{{a}}": "}}V",
		"{{a}}{{": "", "{{a": "", "{{ a }}{{a}}": "", "{{}}{{a}}": "", "{{.a}}{{a}}": "", "{{A}}{{a}}": "", "{{a}}{{a-b}}": "",
	} {
		c, err := parse(t, cliDoc(l{arg}, m{"a": strSchema("^[A-Z]+$")}))
		switch {
		case want == "" && err == nil:
			t.Errorf("%v: accepted", arg)
		case want != "" && err != nil:
			t.Errorf("%v: %v", arg, err)
		case want != "":
			if got := c.Operations[0].CLI.Args[0].Expand(map[string]string{"a": "V"}); got != want {
				t.Errorf("%v expands to %q, want %q", arg, got, want)
			}
		}
	}
	c := mustParse(t, cliDoc(l{m{"literal": "{{a}}"}, "{{a}}"}, m{"a": strSchema("^.+$")}))
	for i, want := range []string{"{{a}}", "{{b}}"} {
		if got := c.Operations[0].CLI.Args[i].Expand(map[string]string{"a": "{{b}}", "b": "no"}); got != want {
			t.Errorf("argument %d = %q, want %q", i, got, want)
		}
	}
}

// TestHeadConstraintCoversFollowingValues is SPEC §4.3: whatever can end up at
// the head of an argument must not look like an option.
func TestHeadConstraintCoversFollowingValues(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  l
		a, b  m
		dashB bool // "-x" or -1 is acceptable for b
	}{
		{"empty by pattern", l{"{{a}}{{b}}"}, strSchema("^[a-z]*$"), strSchema("^.*$"), false},
		{"empty by enum", l{"{{a}}{{b}}"}, m{"type": "string", "enum": l{"", "x"}}, strSchema("^.*$"), false},
		{"empty before integer", l{"{{a}}{{b}}"}, strSchema("^[a-z]*$"), m{"type": "integer"}, false},
		{"alone", l{"{{a}}", "{{b}}"}, strSchema("^[a-z]*$"), strSchema("^.*$"), false},
		{"one of several uses", l{"{{a}}", "x={{b}}", "{{b}}"}, strSchema("^[a-z]*$"), strSchema("^.*$"), false},
		{"never empty by enum", l{"{{a}}{{b}}"}, m{"type": "string", "enum": l{"x"}}, strSchema("^.*$"), true},
		{"never empty by pattern", l{"{{a}}{{b}}"}, strSchema("^[a-z]+$"), strSchema("^.*$"), true},
		{"never empty by minLength", l{"{{a}}{{b}}"}, m{"type": "string", "pattern": "^[a-z]*$", "minLength": 1, "maxLength": 9}, strSchema("^.*$"), true},
		{"after an integer", l{"{{a}}{{b}}"}, m{"type": "integer"}, strSchema("^.*$"), true},
		{"after a boolean", l{"{{a}}{{b}}"}, m{"type": "boolean"}, strSchema("^.*$"), true},
		{"after fixed text", l{"{{a}}", "x{{b}}"}, strSchema("^[a-z]*$"), strSchema("^.*$"), true},
	} {
		t.Run(c.name, func(t *testing.T) {
			in := mustParse(t, cliDoc(c.args, m{"a": c.a, "b": c.b})).Operations[0].Input.Property("b")
			var dash, plain any = "-x", "x"
			if c.b["type"] == "integer" {
				dash, plain = json.Number("-1"), json.Number("1")
			}
			if got := in.Validate(dash) == nil; got != c.dashB {
				t.Errorf("b = %v accepted = %v, want %v", dash, got, c.dashB)
			}
			if in.Validate(plain) != nil {
				t.Errorf("b = %v is rejected", plain)
			}
		})
	}
}

func TestLargeNumbersAreExact(t *testing.T) {
	const text = `version: "1"
server: {auth: none}
operations:
  - id: op
    description: d
    route: {method: GET, path: /op}
    read_only: true
    timeout: 1s
    input:
      type: object
      required: [e, lo, hi]
      additionalProperties: false
      properties:
        e: {type: integer, enum: [9007199254740993, -9223372036854775808]}
        lo: {type: integer, minimum: 9007199254740993}
        hi: {type: integer, maximum: 9223372036854775806}
    cli: {command: tool, args: ["e={{e}}", "lo={{lo}}", "hi={{hi}}"], credentials: explicit}
    response: {format: json, extract: "."}
    output: {type: integer, const: 123456789012345678901234567891}
`
	c, err := config.Parse("naya.yaml", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	op := c.Operations[0]
	for _, k := range []struct {
		field, value string
		ok           bool
	}{
		{"e", "9007199254740993", true}, {"e", "9007199254740992", false}, {"e", "9007199254740994", false},
		{"e", "-9223372036854775808", true}, {"e", "-9223372036854775807", false},
		{"lo", "9007199254740993", true}, {"lo", "9007199254740992", false},
		{"hi", "9223372036854775806", true}, {"hi", "9223372036854775807", false},
		{"", "123456789012345678901234567891", true}, {"", "123456789012345678901234567890", false},
	} {
		s := op.Output
		if k.field != "" {
			s = op.Input.Property(k.field)
		}
		if got := s.Validate(json.Number(k.value)) == nil; got != k.ok {
			t.Errorf("%s %s: accepted = %v, want %v", k.field, k.value, got, k.ok)
		}
		b, err := json.Marshal(s.JSON())
		if err != nil {
			t.Fatal(err)
		}
		if k.ok && k.field != "hi" && !strings.Contains(string(b), k.value) && k.field != "" {
			t.Errorf("published schema %s lost precision: %s", k.field, b)
		}
	}
}

func TestAmbientEnvironmentWithoutBaseVariables(t *testing.T) {
	command, err := os.Executable() // any program that exists
	if err != nil {
		t.Fatal(err)
	}
	d := cliDoc(l{"x"}, m{})
	holder, _ := at(d, "cli.credentials")
	holder["credentials"], holder["command"] = "ambient", command
	c := mustParse(t, d)
	lookup := func(k string) (string, bool) { return "leaked", strings.HasPrefix(k, "AWS_") }
	if err := c.ResolveEnv(lookup); err != nil {
		t.Fatal(err)
	}
	// os/exec treats a nil environment as "inherit everything".
	if e := c.Operations[0].CLI.Environ; e == nil || slices.ContainsFunc(e, func(s string) bool { return strings.Contains(s, "leaked") }) {
		t.Errorf("Environ = %#v, want an empty, non-nil list", e)
	}
}

func parseText(text string) (*config.Config, error) {
	return config.Parse("naya.yaml", []byte(text))
}
