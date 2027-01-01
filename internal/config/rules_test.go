package config_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

const (
	webText = `version: "1"
server: {auth: none}
operations:
  - id: op
    description: text
    route: {method: GET, path: "/op/{v}"}
    read_only: true
    timeout: 1s
    input: {type: object, required: [v], additionalProperties: false, properties: {v: {type: string, maxLength: 9, pattern: "^[a-z]+$"}}}
    http: {method: GET, base_url: "https://api.example.com", path: "/x/{{v}}", query: {q: "1"}, headers: {X-A: "1"}, credentials: none}
    response: {format: json, extract: "."}
    output: {type: string}
`
	cliText = `version: "1"
server: {auth: none}
operations:
  - id: op
    description: text
    route: {method: GET, path: "/op"}
    read_only: true
    timeout: 1s
    input: {type: object, required: [v], additionalProperties: false, properties: {v: {type: string, maxLength: 9, pattern: "^[a-z]+$"}}}
    cli: {command: tool, args: ["{{v}}"], env: {A: {value: "1"}}, credentials: explicit}
    response: {format: json, extract: "."}
    output: {type: string}
`
)

// check verifies the base and then the same text with one part replaced.
func check(t *testing.T, base, old, replacement string, ok bool) {
	t.Helper()
	if _, err := parseText(base); err != nil {
		t.Fatalf("the base is refused: %v", err)
	}
	if strings.Count(base, old) != 1 {
		t.Fatalf("%q does not occur exactly once", old)
	}
	if _, err := parseText(strings.Replace(base, old, replacement, 1)); (err == nil) != ok {
		t.Errorf("%s: accepted = %v, want %v (%v)", replacement, err == nil, ok, err)
	}
}

// TestYAMLRules is SPEC §3.4 on the text itself.
func TestYAMLRules(t *testing.T) {
	const out, desc = "output: {type: string}", "description: text"
	for _, c := range []struct {
		name, base, old, replacement string
		ok                           bool
	}{
		{"anchor", webText, desc, "description: &a text", false},
		{"anchor and alias", webText, out, "output: &o {type: array, items: {type: string}}\n    description: *o", false},
		{"anchor on a map", webText, out, "output: &o {type: string}", false},
		{"merge key", webText, out, "output: {<<: {type: string}}", false},
		{"integer key", webText, out, "output: {type: object, additionalProperties: true, properties: {1: {type: string}}}", false},
		{"boolean key", webText, out, "output: {type: object, additionalProperties: true, properties: {true: {type: string}}}", false},
		{"null key", webText, out, "output: {type: object, additionalProperties: true, properties: {null: {type: string}}}", false},
		{"quoted number as key", webText, out, `output: {type: object, additionalProperties: true, properties: {"1": {type: string}}}`, true},
		{"null as type", webText, out, "output: {type: [string, null]}", false},
		{"quoted null as type", webText, out, `output: {type: [string, "null"]}`, true},
		{"empty operations", webText, webText[strings.Index(webText, "operations:"):], "operations: []\n", false},
		{"null operations", webText, webText[strings.Index(webText, "operations:"):], "operations:\n", false},
		{"no operations", webText, webText[strings.Index(webText, "operations:"):], "", false},

		{"description blank", webText, desc, `description: "  "`, false},
		{"description other blanks", webText, desc, `description: "\t\n"`, false},
		{"description empty", webText, desc, `description: ""`, false},
		{"description integer", webText, desc, "description: 10", false},
		{"description quoted integer", webText, desc, `description: "10"`, true},
		{"description float", webText, desc, "description: 1.5", false},
		{"description 1e309", webText, desc, "description: 1e309", false},
		{"description quoted 1e309", webText, desc, `description: "1e309"`, true},
		{"description boolean", webText, desc, "description: true", false},
		{"description null", webText, desc, "description: null", false},
		{"query integer", webText, `{q: "1"}`, "{q: 1}", false},
		{"query boolean", webText, `{q: "1"}`, "{q: true}", false},
		{"query 1e309", webText, `{q: "1"}`, "{q: 1e309}", false},
		{"header integer", webText, `{X-A: "1"}`, "{X-A: 1}", false},
		{"header 1e309", webText, `{X-A: "1"}`, "{X-A: 1e309}", false},
		{"argument integer", cliText, `["{{v}}"]`, `["{{v}}", 5]`, false},
		{"argument boolean", cliText, `["{{v}}"]`, `["{{v}}", false]`, false},
		{"argument 1e309", cliText, `["{{v}}"]`, `["{{v}}", 1e309]`, false},
		{"argument -1e309", cliText, `["{{v}}"]`, `["{{v}}", -1e309]`, false},
		{"argument 401 digits", cliText, `["{{v}}"]`, `["{{v}}", ` + strings.Repeat("7", 401) + `]`, false},
		{"argument quoted 1e309", cliText, `["{{v}}"]`, `["{{v}}", "1e309"]`, true},
		{"literal 1e309", cliText, `["{{v}}"]`, `["{{v}}", {literal: 1e309}]`, false},
		{"env integer", cliText, `{value: "1"}`, "{value: 1}", false},
		{"env boolean", cliText, `{value: "1"}`, "{value: true}", false},
		{"env 1e309", cliText, `{value: "1"}`, "{value: 1e309}", false},
		{"schema description 1e309", webText, out, "output: {type: string, description: 1e309}", false},

		{"description date", webText, desc, "description: 2024-01-01", false},
		{"description quoted date", webText, desc, `description: "2024-01-01"`, true},
		{"description omitted value", webText, desc, "description:", false},
		{"argument date", cliText, `["{{v}}"]`, `["{{v}}", 2024-01-01]`, false},
		{"argument timestamp", cliText, `["{{v}}"]`, `["{{v}}", 2024-01-01T00:00:00Z]`, false},
		{"argument quoted date", cliText, `["{{v}}"]`, `["{{v}}", "2024-01-01"]`, true},
		{"argument null", cliText, `["{{v}}"]`, `["{{v}}", ~]`, false},
		{"enum date", webText, out, "output: {type: string, enum: [2024-01-01]}", false},
		{"enum quoted date", webText, out, `output: {type: string, enum: ["2024-01-01"]}`, true},
		{"const date", webText, out, "output: {type: string, const: 2024-01-01}", false},
		{"texts that look like numbers", cliText, `["{{v}}"]`, `["{{v}}", 0b3f9e1, 0b12, 0bff, -0b2, 0o89, 0xZZ, 0b_, 0x_, ._, .__, ._1, .1_, .0_e0, _1e400, ._1e400, 0x1p9999, yes, no, on, off, 1.2.3, 10.0.0.1, 1e, 1e3f]`, true},
		{"argument long hexadecimal", cliText, `["{{v}}"]`, `["{{v}}", 0x` + strings.Repeat("f", 24) + `]`, false},
		{"argument long binary", cliText, `["{{v}}"]`, `["{{v}}", 0b` + strings.Repeat("1", 80) + `]`, false},
		{"argument long octal", cliText, `["{{v}}"]`, `["{{v}}", 0o` + strings.Repeat("7", 40) + `]`, false},
		{"argument long uppercase hexadecimal", cliText, `["{{v}}"]`, `["{{v}}", 0X` + strings.Repeat("F", 24) + `]`, false},
		{"argument long uppercase binary", cliText, `["{{v}}"]`, `["{{v}}", 0B` + strings.Repeat("1", 80) + `]`, false},
		{"argument 1e4_00", cliText, `["{{v}}"]`, `["{{v}}", 1e4_00]`, false},
		{"argument +_1e400", cliText, `["{{v}}"]`, `["{{v}}", +_1e400]`, false},
		{"const 1e4_00", webText, out, "output: {type: number, const: 1e4_00}", false},
		{"const long uppercase hexadecimal", webText, out, "output: {type: number, const: 0X" + strings.Repeat("F", 24) + "}", false},
		{"argument +1e309", cliText, `["{{v}}"]`, `["{{v}}", +1e309]`, false},
		{"key 1e309", webText, out, "output: {type: object, additionalProperties: true, properties: {1e309: {type: string}}}", false},
		{"quoted key 1e309", webText, out, `output: {type: object, additionalProperties: true, properties: {"1e309": {type: string}}}`, true},
		{"argument .5e999", cliText, `["{{v}}"]`, `["{{v}}", .5e999]`, false},

		{"NUL in argument", cliText, `["{{v}}"]`, `["{{v}}", "a\0b"]`, false},
		{"NUL in literal", cliText, `["{{v}}"]`, `["{{v}}", {literal: "a\0b"}]`, false},
		{"brace before placeholder", cliText, `["{{v}}"]`, `["{{{v}}}"]`, false},
		{"brace before placeholder only", cliText, `["{{v}}"]`, `["{{{v}}"]`, false},
		{"brace before placeholder in query", webText, `{q: "1"}`, `{q: "{{{v}}}"}`, false},
		{"brace apart from placeholder", cliText, `["{{v}}"]`, `["{ {{v}}}"]`, true},
	} {
		t.Run(c.name, func(t *testing.T) { check(t, c.base, c.old, c.replacement, c.ok) })
	}
}

// TestSchemaNumberRange is SPEC §4.1 with §8: an unquoted number is a number in
// the whole range, and never a text.
func TestSchemaNumberRange(t *testing.T) {
	const out = "output: {type: string}"
	digits := func(n int) string { return "1" + strings.Repeat("7", n-1) }
	for name, c := range map[string]struct {
		number string
		ok     bool
	}{
		"1e309": {"1e309", true}, "-1e309": {"-1e309", true}, "1e400": {"1e400", true}, "1e-400": {"1e-400", true},
		"1e401": {"1e401", false}, "-1e401": {"-1e401", false}, "1e-401": {"1e-401", false}, "1e999999999": {"1e999999999", false},
		"1000 digits": {digits(1000), true}, "1001 digits": {digits(1001), false}, "400 digits": {digits(400), true},
	} {
		t.Run(name, func(t *testing.T) {
			for _, keyword := range []string{"minimum: %s", "maximum: %s", "enum: [%s]", "const: %s"} {
				check(t, webText, out, "output: {type: number, "+fmt.Sprintf(keyword, c.number)+"}", c.ok)
				if strings.HasPrefix(keyword, "m") {
					check(t, webText, out, `output: {type: number, `+fmt.Sprintf(keyword, `"`+c.number+`"`)+"}", false)
				}
			}
			if !c.ok {
				return
			}
			for _, k := range []struct {
				schema         string
				number, asText bool
			}{
				{fmt.Sprintf("{type: [number, string], enum: [%s]}", c.number), true, false},
				{fmt.Sprintf("{type: [number, string], enum: [%q]}", c.number), false, true},
				{fmt.Sprintf("{type: [number, string], const: %s}", c.number), true, false},
				{fmt.Sprintf("{type: [number, string], const: %q}", c.number), false, true},
				{fmt.Sprintf("{type: number, minimum: %s, maximum: %s}", c.number, c.number), true, false},
			} {
				cfg, err := parseText(strings.Replace(webText, out, "output: "+k.schema, 1))
				if err != nil {
					t.Fatalf("%v: %s", err, k.schema)
				}
				s := cfg.Operations[0].Output
				if got := s.Validate(json.Number(c.number)) == nil; got != k.number {
					t.Errorf("%.80s: the number is accepted = %v, want %v", k.schema, got, k.number)
				}
				if got := s.Validate(c.number) == nil; got != k.asText {
					t.Errorf("%.80s: the text is accepted = %v, want %v", k.schema, got, k.asText)
				}
				if s.Validate(json.Number("3")) == nil {
					t.Errorf("%.80s: 3 is accepted", k.schema)
				}
			}
		})
	}
}

// TestSchemaRules is SPEC §4.1 to §4.3.
func TestSchemaRules(t *testing.T) {
	const out, in = "output: {type: string}", `{type: string, maxLength: 9, pattern: "^[a-z]+$"}`
	obj := func(s string) string { return "output: {type: object, additionalProperties: true, " + s + "}" }
	for _, c := range []struct {
		name, base, old, replacement string
		ok                           bool
	}{
		// Keywords that do not fit the type.
		{"string with minimum", webText, out, "output: {type: string, minimum: 1}", false},
		{"string with maximum", webText, out, "output: {type: string, maximum: 1}", false},
		{"string with items", webText, out, "output: {type: string, items: {type: string}}", false},
		{"string with minItems", webText, out, "output: {type: string, minItems: 1}", false},
		{"string with properties", webText, out, "output: {type: string, properties: {}}", false},
		{"string with additionalProperties", webText, out, "output: {type: string, additionalProperties: false}", false},
		{"string with required", webText, out, "output: {type: string, required: []}", false},
		{"integer with maxLength", webText, out, "output: {type: integer, maxLength: 1}", false},
		{"integer with minLength", webText, out, "output: {type: integer, minLength: 1}", false},
		{"integer with pattern", webText, out, `output: {type: integer, pattern: "^1$"}`, false},
		{"boolean with minimum", webText, out, "output: {type: boolean, minimum: 0}", false},
		{"null with maxLength", webText, out, `output: {type: "null", maxLength: 1}`, false},
		{"array with maxLength", webText, out, "output: {type: array, items: {type: string}, maxLength: 1}", false},
		{"object with maxItems", webText, out, obj("maxItems: 1"), false},
		{"one type of several fits", webText, out, "output: {type: [string, integer], maxLength: 1, minimum: 1}", true},
		{"no type of several fits", webText, out, "output: {type: [string, boolean], minimum: 1}", false},
		{"input integer with maxLength", cliText, in, "{type: integer, maxLength: 3}", false},
		{"input boolean with pattern", cliText, in, `{type: boolean, pattern: "^t$"}`, false},

		{"required twice", webText, out, obj("properties: {a: {type: string}}, required: [a, a]"), false},
		{"required once", webText, out, obj("properties: {a: {type: string}}, required: [a]"), true},
		{"empty enum", webText, out, "output: {type: string, enum: []}", false},
		{"input empty enum", cliText, in, "{type: string, enum: []}", false},

		// Only inputs are checked against their own constraints.
		{"output enum breaks maxLength", webText, out, "output: {type: string, maxLength: 1, enum: [long]}", true},
		{"output enum breaks type", webText, out, "output: {type: integer, enum: [text]}", true},
		{"output const breaks pattern", webText, out, `output: {type: string, pattern: "^a$", const: b}`, true},
		{"output const breaks minimum", webText, out, "output: {type: integer, minimum: 5, const: 1}", true},
		{"input enum breaks maxLength", cliText, in, "{type: string, maxLength: 1, enum: [a, long]}", false},
		{"input enum breaks minLength", cliText, in, "{type: string, minLength: 2, enum: [a, long]}", false},
		{"input enum breaks pattern", cliText, in, `{type: string, pattern: "^a$", enum: [a, b]}`, false},
		{"input enum breaks type", cliText, in, "{type: string, enum: [a, 1]}", false},
		{"input enum breaks maximum", cliText, in, "{type: integer, maximum: 3, enum: [1, 4]}", false},
		{"input const breaks pattern", cliText, in, `{type: string, maxLength: 9, pattern: "^a$", const: b}`, false},
		{"input const breaks type", cliText, in, `{type: integer, const: "1"}`, false},
		{"input const outside enum", cliText, in, "{type: string, enum: [a], const: b}", false},
		{"input const inside enum", cliText, in, "{type: string, enum: [b], const: b}", true},
		{"input enum breaks const", cliText, in, "{type: string, enum: [a, b], const: b}", false},

		{"input top enum", cliText, "{type: object, required: [v]", "{type: object, enum: [{v: a}], required: [v]", false},
		{"input top const", cliText, "{type: object, required: [v]", "{type: object, const: {v: a}, required: [v]", false},

		// The range after the constraint of §4.3 has been added.
		{"maximum -1 at the head", cliText, in, "{type: integer, maximum: -1}", false},
		{"maximum 0 at the head", cliText, in, "{type: integer, maximum: 0}", true},
		{"negative range at the head", cliText, in, "{type: integer, minimum: -9, maximum: -1}", false},
		{"range across zero at the head", cliText, in, "{type: integer, minimum: -9, maximum: 1}", true},
		{"const -1 at the head", cliText, in, "{type: integer, const: -1}", false},
		{"const with slash in the path", webText, in, `{type: string, maxLength: 9, pattern: "^.+$", const: a/b}`, false},
		{"const with control character", cliText, in, `{type: string, maxLength: 9, pattern: "^.+$", const: "a\x07b"}`, false},
	} {
		t.Run(c.name, func(t *testing.T) { check(t, c.base, c.old, c.replacement, c.ok) })
	}
	t.Run("maximum -1 inside an argument", func(t *testing.T) {
		check(t, strings.Replace(cliText, `"{{v}}"`, `"n={{v}}"`, 1), in, "{type: integer, maximum: -1}", true)
	})
	t.Run("used by the route only", func(t *testing.T) {
		check(t, webText, `path: "/x/{{v}}"`, `path: "/x"`, false)
		check(t, webText, `path: "/x/{{v}}", query: {q: "1"}`, `path: "/x", query: {q: "{{v}}"}`, true)
	})
}

// TestNameAndAddressRules is SPEC §3.2, §3.4, §5, §7.2 and §7.3.
func TestNameAndAddressRules(t *testing.T) {
	type rule struct {
		value string
		ok    bool
	}
	run := func(name, base, old, format string, rules ...rule) {
		t.Run(name, func(t *testing.T) {
			for _, r := range rules {
				t.Run(r.value, func(t *testing.T) { check(t, base, old, fmt.Sprintf(format, r.value), r.ok) })
			}
		})
	}
	bearer := strings.Replace(webText, "{auth: none}", "{auth: {bearer: {secret_env: TOKEN}}}", 1)
	run("listen", bearer, "server: {", "server: {listen: %q, ",
		rule{"127.0.0.1:8080", true}, rule{"0.0.0.0:8080", true}, rule{"[::1]:8080", true}, rule{"[::]:8080", true}, rule{"localhost:8080", true},
		rule{":8080", true}, rule{"127.0.0.1:0", true}, rule{"example.com:8080", false}, rule{"naya:8080", false}, rule{"localhost.example:8080", false},
		rule{"127.0.0.1", false}, rule{"127.0.0.1:http", false}, rule{"127.0.0.1:65536", false}, rule{"127.0.0.1:-1", false}, rule{"http://127.0.0.1:8080", false})

	variables := []rule{{"_a1", true}, {"A", true}, {"a_B9", true}, {"1A", false}, {"A-B", false}, {"A.B", false}, {"A B", false}, {"é", false}, {"", false}, {"A=B", false}}
	run("env name", cliText, `A: {value: "1"}`, `%q: {value: "1"}`, variables...)
	run("from_env", cliText, `{value: "1"}`, "{from_env: %q}", variables...)
	run("secret_env in env", cliText, `{value: "1"}`, "{secret_env: %q}", variables...)
	run("secret_env in credentials", webText, "credentials: none", "credentials: {bearer: {secret_env: %q}}", variables...)
	run("secret_env in server.auth", bearer, "secret_env: TOKEN", "secret_env: %q", variables...)

	headers := []rule{{"X-B.c_1", true}, {"!#$%&'*+-.^_|~", true}, {"X B", false}, {"X:B", false}, {"X(B)", false}, {"é", false}, {"", false}, {"X\nB", false}, {"X/B", false}}
	run("header name", webText, `{X-A: "1"}`, `{%q: "1"}`, headers...)
	run("credentials header name", webText, "credentials: none", "credentials: {header: {name: %q, secret_env: S}}", append(headers,
		rule{"Authorization", true}, rule{"X-API-Key", true}, rule{"Host", false}, rule{"host", false}, rule{"Content-Length", false}, rule{"CONTENT-LENGTH", false},
		rule{"Transfer-Encoding", false}, rule{"transfer-encoding", false}, rule{"Connection", false}, rule{"connection", false},
		rule{"Accept-Encoding", false}, rule{"accept-encoding", false},
		rule{"X-A", false}, rule{"x-a", false})...) // X-A is in headers
	run("header repeated", webText, `{X-A: "1"}`, `{X-A: "1", %q: "2"}`, rule{"x-a", false}, rule{"X-a", false}, rule{"X-B", true})

	run("route", cliText, `path: "/op"`, "path: %q",
		rule{"/a.b_c~d-e/9", true}, rule{"/...", true}, rule{"/a/b", true}, rule{"/", false}, rule{"", false}, rule{"op", false}, rule{"/op/", false},
		rule{"//op", false}, rule{"/a//b", false}, rule{"/.", false}, rule{"/..", false}, rule{"/a/./b", false}, rule{"/a/../b", false}, rule{"/a%20b", false},
		rule{"/a b", false}, rule{"/é", false}, rule{"/a:b", false}, rule{"/a?b", false}, rule{"/a#b", false}, rule{"/a+b", false})
	run("route variable", webText, `path: "/op/{v}"`, "path: %q", rule{"/{v}/x", true}, rule{"/{v}/x/{v}", false}, rule{"/op/{v}/", false}, rule{"/op/{}", false})

	run("http path", webText, `path: "/x/{{v}}"`, "path: %q",
		rule{"/x/{{v}}/", true}, rule{"/{{v}}/a%20b", true}, rule{"/{{v}}/...", true}, rule{"/{{v}}/%2e%2e%2e", true},
		rule{"/{{v}}/.", false}, rule{"/{{v}}/..", false}, rule{"/./{{v}}", false}, rule{"/../{{v}}", false}, rule{"/%2e/{{v}}", false}, rule{"/%2E/{{v}}", false},
		rule{"/%2e%2e/{{v}}", false}, rule{"/%2E%2e/{{v}}", false}, rule{"/.%2e/{{v}}", false}, rule{"/%2e./{{v}}", false},
		rule{"//{{v}}", false}, rule{"/a//{{v}}", false}, rule{"/{{v}}//", false})

	t.Run("command", func(t *testing.T) {
		// The files exist, so only the form of the path is wrong.
		dir := t.TempDir()
		for _, name := range []string{"tool", "bin/tool"} {
			if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		t.Chdir(filepath.Join(dir, "bin"))
		for _, r := range []rule{{"./tool", false}, {"../tool", false}, {"../bin/tool", false}, {"", false}, {"tool", true}, {filepath.Join(dir, "tool"), true}} {
			t.Run(r.value, func(t *testing.T) { check(t, cliText, "command: tool", fmt.Sprintf("command: %q", r.value), r.ok) })
		}
	})
}

// TestNumberNotations is SPEC §3.4: how unquoted numbers are read.
func TestNumberNotations(t *testing.T) {
	for text, want := range map[string]string{
		"0x1F": "31", "0o17": "15", "010": "8", "08": "8", "0b11": "3", "1_000": "1000", "10": "10", "1.5": "1.5", "1e3": "1e3",
		"123456789012345678901234567890": "123456789012345678901234567890", "1e309": "1e309",
	} {
		t.Run(text, func(t *testing.T) {
			c, err := parseText(strings.Replace(webText, "output: {type: string}", "output: {type: number, const: "+text+"}", 1))
			if err != nil {
				t.Fatal(err)
			}
			if got := fmt.Sprint(c.Operations[0].Output.Const); got != want {
				t.Errorf("read as %s, want %s", got, want)
			}
		})
	}
}

// noPath returns an absolute path, as the system defines it, to nothing.
func noPath(elem ...string) string {
	root := "/"
	if runtime.GOOS == "windows" {
		root = `C:\`
	}
	return filepath.Join(append([]string{root, "none"}, elem...)...)
}

// quote writes a YAML text in which only the quote itself is special.
func quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// showsPath accepts the path as it is or quoted like a Go text.
func showsPath(err error, path string) bool {
	return strings.Contains(err.Error(), path) || strings.Contains(err.Error(), strings.Trim(strconv.Quote(path), `"`))
}

// TestErrorsDoNotShowSecrets is SPEC §10.3 and §13: a configuration that
// repeats a secret is refused without showing it.
func TestErrorsDoNotShowSecrets(t *testing.T) {
	const secret = "supersecret-1"
	const base = `env: {A: {value: "1"}}`
	for name, c := range map[string]struct{ env, command, value string }{
		"path":              {"env: {A: {secret_env: KEY}}", noPath(secret, "tool"), secret},
		"name":              {"env: {A: {secret_env: KEY}}", secret, secret},
		"surrounding space": {"env: {A: {secret_env: KEY}}", noPath(secret, "tool"), secret + "\n"},
	} {
		t.Run(name, func(t *testing.T) {
			text := strings.Replace(strings.Replace(cliText, base, c.env, 1), "command: tool", "command: "+quote(c.command), 1)
			cfg, err := parseText(text)
			if err != nil {
				t.Fatal(err)
			}
			err = cfg.ResolveEnv(func(k string) (string, bool) { return c.value, k == "KEY" })
			if err == nil {
				t.Fatal("the missing command is accepted")
			}
			if strings.Contains(err.Error(), secret) {
				t.Errorf("the error shows the secret: %v", err)
			}
		})
	}
	// SPEC §10.3: 8 bytes is the shortest value that is searched for.
	t.Run("shortest secret", func(t *testing.T) {
		const secret = "secret-8"
		cfg, err := parseText(strings.Replace(strings.Replace(cliText, base, "env: {A: {secret_env: KEY}}", 1), "command: tool", "command: "+quote(noPath(secret)), 1))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return secret, k == "KEY" })
		if err == nil || strings.Contains(err.Error(), secret) {
			t.Errorf("the error shows the secret: %v", err)
		}
		if !cfg.ContainsSecret("x" + secret) {
			t.Error("the secret is not searched for")
		}
	})
	t.Run("too short for a token", func(t *testing.T) {
		text := strings.Replace(cliText, "auth: none", "auth: {bearer: {secret_env: KEY}}", 1)
		cfg, err := parseText(strings.Replace(text, "command: tool", "command: "+quote(noPath(secret)), 1))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return secret, k == "KEY" })
		if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "KEY") {
			t.Errorf("want an error that names KEY without its value: %v", err)
		}
	})
	t.Run("quoted in the message", func(t *testing.T) {
		text := strings.Replace(cliText, base, "env: {A: {secret_env: KEY}}", 1)
		cfg, err := parseText(strings.Replace(text, "command: tool", "command: "+quote(noPath(`super"sec\ret-1`)), 1))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return `super"sec\ret-1`, k == "KEY" })
		if err == nil || strings.Contains(err.Error(), "ret-1") {
			t.Errorf("the error shows the secret: %v", err)
		}
	})
	t.Run("several errors", func(t *testing.T) {
		text := strings.Replace(strings.Replace(cliText, base, "env: {A: {secret_env: KEY}}", 1), "command: tool", "command: "+quote(noPath(secret)), 1)
		op := text[strings.Index(text, "  - id: op"):]
		for _, id := range []string{"second", "third"} {
			text += strings.NewReplacer("id: op", "id: "+id, `"/op"`, `"/`+id+`"`).Replace(op)
		}
		cfg, err := parseText(text)
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return secret, k == "KEY" })
		var list config.Errors
		if !errors.As(err, &list) || len(list) != 3 {
			t.Fatalf("want three errors: %v", err)
		}
		for _, e := range list {
			if strings.Contains(e.Error(), secret) || !strings.Contains(e.Error(), "withheld") {
				t.Errorf("want a note that the message is withheld: %v", e)
			}
		}
	})
	// SPEC §10.3: values below 8 bytes are refused but not searched for, or
	// a single letter would hide every error.
	t.Run("very short secret", func(t *testing.T) {
		cfg, err := parseText(strings.Replace(strings.Replace(cliText, base, "env: {A: {secret_env: KEY}}", 1), "command: tool", "command: "+quote(noPath("tool")), 1))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return "o", k == "KEY" })
		if err == nil || !showsPath(err, noPath("tool")) || !strings.Contains(err.Error(), "KEY") {
			t.Errorf("want readable errors: %v", err)
		}
	})
	t.Run("unsendable header secret", func(t *testing.T) {
		text := strings.Replace(webText, "credentials: none", "credentials: {bearer: {secret_env: KEY}}", 1)
		second := cliText[strings.Index(cliText, "  - id: op"):]
		second = strings.NewReplacer("id: op", "id: other", "/op", "/other", "command: tool", "command: "+quote(noPath(secret))).Replace(second)
		cfg, err := parseText(text + second)
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return secret + " ", k == "KEY" })
		if err == nil || strings.Contains(err.Error(), secret) || !strings.Contains(err.Error(), "KEY") {
			t.Errorf("want an error that names KEY without its value: %v", err)
		}
	})
	t.Run("other errors stay readable", func(t *testing.T) {
		cfg, err := parseText(strings.Replace(strings.Replace(cliText, base, "env: {A: {secret_env: KEY}}", 1), "command: tool", "command: "+quote(noPath("tool")), 1))
		if err != nil {
			t.Fatal(err)
		}
		err = cfg.ResolveEnv(func(k string) (string, bool) { return secret, k == "KEY" })
		if err == nil || !showsPath(err, noPath("tool")) {
			t.Errorf("the error does not name the command: %v", err)
		}
	})
}
