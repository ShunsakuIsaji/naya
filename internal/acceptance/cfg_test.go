package acceptance

import (
	"os"
	"strings"
	"testing"
)

// Nothing connects to this address in configuration tests.
const deadBase = "http://127.0.0.1:9"

func idInput() M { return M{"id": str("^[a-z0-9]+$")} }

func baseHTTP() M {
	return config(httpOp("get_item", "/items/{id}", deadBase, "/v1/{{id}}", idInput()))
}

func baseCLI(d *dummy) func() M {
	return func() M {
		return config(cliOp("run_item", "/run/{id}", d.exe, A{"show", "--id={{id}}"}, d.env(nil), idInput()))
	}
}

func set(path string, v any) func(M) { return func(c M) { setPath(c, path, v) } }
func del(path string) func(M)        { return func(c M) { delPath(c, path) } }

// specExample returns the YAML block of SPEC §3.1.
func specExample(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	_, rest, ok1 := strings.Cut(string(b), "### 3.1 Example")
	_, rest, ok2 := strings.Cut(rest, "```yaml\n")
	text, _, ok3 := strings.Cut(rest, "\n```")
	if !ok1 || !ok2 || !ok3 {
		t.Fatal("SPEC.md has no example in §3.1")
	}
	return text + "\n"
}

func TestCFG01_SpecExampleValidates(t *testing.T) {
	t.Parallel()
	code, out, errOut := runCLI(t, nil, "validate", "-c", writeConfig(t, specExample(t)))
	if code != 0 {
		t.Errorf("exit code = %d, want 0\n%s%s", code, out, errOut)
	}
}

func TestCFG02_MalformedYAML(t *testing.T) {
	t.Parallel()
	good, port := prepare(t, baseHTTP())
	startText(t, good, port, options{})
	cases := []struct {
		name, text string
		words      string // alternatives; a line number is always accepted
	}{
		{"invalid_yaml", good + "broken: [1, 2\n", ""},
		{"bad_indentation", good + "  stray: 1\n x: 2\n", ""},
		{"duplicate_top_level_key", good + "version: \"1\"\n", "version"},
		{"duplicate_nested_key", strings.Replace(good, "read_only: true", "read_only: true\n      read_only: true", 1), "read_only"},
		{"multiple_documents", good + "---\n" + good, "document"},
		{"second_document_empty_map", good + "---\n{}\n", "document"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			if c.text == good {
				t.Fatal("test did not modify the configuration")
			}
			// The port is free again only for a new number.
			p := freePort(t)
			text := strings.ReplaceAll(c.text, addrOf(port), addrOf(p))
			out := refused(t, text, p, nil)
			if !lineNumber.MatchString(out) && (c.words == "" || !strings.Contains(out, c.words)) {
				t.Errorf("error has no position: %s", out)
			}
			if code, _, _ := runCLI(t, nil, "validate", "-c", writeConfig(t, text)); code != 1 {
				t.Errorf("validate: exit code = %d, want 1", code)
			}
		})
	}
}

func TestCFG02_UnknownVersionAndFields(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	cli := baseCLI(d)
	withBearer := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.http.credentials", M{"bearer": M{"secret_env": "TOKEN_A"}})
		return c
	}
	runBad(t, map[string]string{"TOKEN_A": unique("tok-")}, []badCase{
		{name: "version_2", base: baseHTTP, break_: set("version", "2"), op: -1, words: []string{"version"}},
		{name: "version_text", base: baseHTTP, break_: set("version", "latest"), op: -1, words: []string{"version"}},
		{name: "version_not_a_string", base: baseHTTP, break_: set("version", 1), op: -1, words: []string{"version"}},
		{name: "version_missing", base: baseHTTP, break_: del("version"), op: -1, words: []string{"version"}},
		{name: "top_level", base: baseHTTP, break_: set("extra_field", 1), op: -1, words: []string{"extra_field"}},
		{name: "server", base: baseHTTP, break_: set("server.extra_field", 1), op: -1, words: []string{"extra_field"}},
		{name: "operation", base: baseHTTP, break_: set("operations.0.extra_field", 1), words: []string{"extra_field"}},
		{name: "route", base: baseHTTP, break_: set("operations.0.route.extra_field", 1), words: []string{"extra_field"}},
		{name: "http", base: baseHTTP, break_: set("operations.0.http.extra_field", 1), words: []string{"extra_field"}},
		{name: "http_credentials", base: withBearer, break_: set("operations.0.http.credentials.bearer.extra_field", "x"), words: []string{"extra_field"}},
		{name: "response", base: baseHTTP, break_: set("operations.0.response.extra_field", 1), words: []string{"extra_field"}},
		{name: "cli", base: cli, break_: set("operations.0.cli.extra_field", 1), words: []string{"extra_field"}},
		{name: "cli_env_entry", base: cli, break_: set("operations.0.cli.env.DUMMY.extra_field", "x"), words: []string{"extra_field"}},
	})
}

func addrOf(port int) string { return strings.TrimPrefix(deadBaseWith(port), "http://") }

func TestCFG03_DuplicateOperationID(t *testing.T) {
	t.Parallel()
	base := func() M {
		return config(
			httpOp("get_item", "/items/{id}", deadBase, "/v1/{{id}}", idInput()),
			httpOp("get_other", "/others/{id}", deadBase, "/v1/{{id}}", idInput()))
	}
	runBad(t, nil, []badCase{
		{name: "same_id", base: base, break_: set("operations.1.id", "get_item"), op: 1, words: []string{"get_item|id"}},
	})
}

func TestCFG04_ConflictingRoutes(t *testing.T) {
	t.Parallel()
	fixed := func(route string) M { return httpOp("second", route, deadBase, "/v1/fixed", nil) }
	param := func(route string) M { return httpOp("second", route, deadBase, "/v1/{{id}}", idInput()) }
	pair := func(first, second M) func() M {
		return func() M { return config(first, second) }
	}
	conflict := func(first, other, second M) badCase {
		return badCase{base: pair(first, other), break_: set("operations.1", second), op: 1, words: []string{"route|path"}}
	}
	first := func() M { return httpOp("first", "/devices/{id}", deadBase, "/v1/{{id}}", idInput()) }

	same := conflict(first(), param("/other/{id}"), param("/devices/{id}"))
	same.name = "identical_route"
	literal := conflict(first(), fixed("/other/latest"), fixed("/devices/latest"))
	literal.name = "variable_and_literal"
	renamed := httpOp("second", "/devices/{name}", deadBase, "/v1/{{name}}", M{"name": str("^[a-z]+$")})
	variable := conflict(first(), param("/other/{id}"), renamed)
	variable.name = "different_variable_names"
	crossed := conflict(first(), param("/{id}/latest/x"), param("/{id}/latest"))
	crossed.name = "crossed_segments"
	reserved := badCase{name: "reserved_openapi_json", op: 1, words: []string{"openapi.json|route"},
		base: pair(first(), fixed("/spec.json")), break_: set("operations.1.route.path", "/openapi.json")}
	wildcard := conflict(first(), param("/spec/{id}"), param("/{id}")) // matches /openapi.json
	wildcard.name = "variable_covers_reserved_path"
	runBad(t, nil, []badCase{same, literal, variable, crossed, reserved, wildcard})
}

func TestCFG05_UnsupportedSchemaKeywords(t *testing.T) {
	t.Parallel()
	base := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.output", object(M{"name": M{"type": "string"}}))
		return c
	}
	var cases []badCase
	for _, where := range []struct{ name, object, property string }{
		{"input", "operations.0.input", "operations.0.input.properties.id"},
		{"output", "operations.0.output", "operations.0.output.properties.name"},
	} {
		cases = append(cases,
			badCase{name: where.name + "_requird", base: base, break_: set(where.object+".requird", A{"x"}), words: []string{"requird"}},
			badCase{name: where.name + "_format", base: base, break_: set(where.property+".format", "uuid"), words: []string{"format"}},
			badCase{name: where.name + "_ref", base: base, break_: set(where.property+".$ref", "#/$defs/x"), words: []string{"$ref"}})
	}
	runBad(t, nil, cases)
}

func TestCFG06_IncompleteContracts(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	base := func() M {
		c := baseCLI(d)()
		setPath(c, "operations.0.output", object(M{"inner": object(M{"n": M{"type": "integer"}})}))
		return c
	}
	two := func() M {
		c := base()
		setPath(c, "operations.0.input", input(M{"id": str("^[a-z]+$"), "extra_item": str("^[a-z]+$")}))
		setPath(c, "operations.0.cli.args", A{"--id={{id}}", "--extra={{extra_item}}"})
		return c
	}
	runBad(t, nil, []badCase{
		{name: "input_without_additionalProperties", base: base, break_: del("operations.0.input.additionalProperties"), words: []string{"additionalProperties"}},
		{name: "output_without_additionalProperties", base: base, break_: del("operations.0.output.additionalProperties"), words: []string{"additionalProperties"}},
		{name: "nested_output_without_additionalProperties", base: base, break_: del("operations.0.output.properties.inner.additionalProperties"), words: []string{"additionalProperties"}},
		{name: "input_item_not_required", base: two, break_: set("operations.0.input.required", A{"id"}), words: []string{"extra_item|required"}},
		{name: "input_item_not_referenced", base: two, break_: set("operations.0.cli.args", A{"--id={{id}}", "--extra=fixed"}), words: []string{"extra_item"}},
		{name: "input_allows_additional", base: base, break_: set("operations.0.input.additionalProperties", true), words: []string{"additionalProperties"}},
		{name: "string_without_bound", base: base, break_: del("operations.0.input.properties.id.maxLength"), words: []string{"maxLength|enum"}},
	})
}

func TestCFG07_StringsNeedWholeValuePattern(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const prop = "operations.0.input.properties.id"
	var cases []badCase
	for name, base := range map[string]func() M{"cli_arg": baseCLI(d), "url_path": baseHTTP} {
		cases = append(cases, badCase{name: name + "/no_pattern_no_enum", base: base, break_: del(prop + ".pattern"), words: []string{"pattern|enum"}})
		for label, p := range map[string]string{
			"unanchored":         `[a-z]+`,
			"top_level_or":       `^a|b$`,
			"top_level_or_both":  `^a$|^b$`,
			"no_end_anchor":      `^[a-z]+`,
			"no_start_anchor":    `[a-z]+$`,
			"escaped_end_dollar": `^a\$`,
			"flag_before_anchor": `(?m)^[a-z]+$`,
		} {
			cases = append(cases, badCase{name: name + "/" + label, base: base, break_: set(prop+".pattern", p), words: []string{"pattern"}})
		}
	}
	runBad(t, nil, cases)

	// The opposite side of the boundary: constrained values are accepted.
	for name, base := range map[string]func() M{"cli_arg": baseCLI(d), "url_path": baseHTTP} {
		for label, s := range map[string]M{
			"enum_only":        {"type": "string", "enum": A{"a", "b"}},
			"grouped_or":       str(`^(a|b)$`),
			"or_in_char_class": str(`^[a|b]$`),
			"escaped_or":       str(`^a\|b$`),
		} {
			t.Run(name+"/accepts_"+label, func(t *testing.T) {
				t.Parallel()
				c := base()
				setPath(c, prop, s)
				start(t, c, options{})
			})
		}
	}
}

func TestCFG08_Placeholders(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	// An executable really exists at this path, so only the placeholder is wrong.
	odd := newDummy(t, "{{id}}")
	cli := baseCLI(d)
	base := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.http.query", M{"q": "{{id}}"})
		setPath(c, "operations.0.http.headers", M{"X-Fixed": "fixed"})
		return c
	}
	cliEnv := func() M {
		c := cli()
		setPath(c, "operations.0.cli.env.EXTRA", M{"value": "fixed"})
		return c
	}
	runBad(t, nil, []badCase{
		{name: "undefined_in_args", base: cli, break_: set("operations.0.cli.args.1", "--id={{id}}{{nope}}"), words: []string{"args|nope"}},
		{name: "undefined_in_path", base: base, break_: set("operations.0.http.path", "/v1/{{id}}/{{nope}}"), words: []string{"path|nope"}},
		{name: "undefined_in_query", base: base, break_: set("operations.0.http.query.q", "{{id}}{{nope}}"), words: []string{"query|nope"}},
		{name: "in_command", base: cli, break_: set("operations.0.cli.command", odd.exe), words: []string{"command"}},
		{name: "in_base_url", base: base, break_: set("operations.0.http.base_url", "http://{{id}}"), words: []string{"base_url"}},
		{name: "in_headers", base: base, break_: set("operations.0.http.headers.X-Fixed", "{{id}}"), words: []string{"headers"}},
		{name: "in_env", base: cliEnv, break_: set("operations.0.cli.env.EXTRA.value", "{{id}}"), words: []string{"env"}},
		{name: "partial_path_segment", base: base, break_: set("operations.0.http.path", "/v1/x-{{id}}"), words: []string{"path"}},
		{name: "unescaped_template_in_args", base: cli, break_: set("operations.0.cli.args.0", "{{.Names}}"), words: []string{"args"}},
	})
}

func TestCFG09_UncompilableExtract(t *testing.T) {
	t.Parallel()
	const p = "operations.0.response.extract"
	runBad(t, nil, []badCase{
		{name: "syntax", base: baseHTTP, break_: set(p, ".a |"), words: []string{"extract"}},
		{name: "undefined_function", base: baseHTTP, break_: set(p, "no_such_function(.)"), words: []string{"extract"}},
		{name: "undefined_variable", base: baseHTTP, break_: set(p, "$nope"), words: []string{"extract"}},
	})
}

func TestCFG10_MissingMandatoryFields(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	runBad(t, nil, []badCase{
		{name: "server_auth", base: baseHTTP, break_: del("server.auth"), op: -1, words: []string{"auth"}},
		{name: "http_credentials", base: baseHTTP, break_: del("operations.0.http.credentials"), words: []string{"credentials"}},
		{name: "cli_credentials", base: baseCLI(d), break_: del("operations.0.cli.credentials"), words: []string{"credentials"}},
		{name: "read_only", base: baseHTTP, break_: del("operations.0.read_only"), words: []string{"read_only"}},
		{name: "timeout", base: baseHTTP, break_: del("operations.0.timeout"), words: []string{"timeout"}},
		{name: "timeout_zero", base: baseHTTP, break_: set("operations.0.timeout", "0s"), words: []string{"timeout"}},
		{name: "timeout_negative", base: baseHTTP, break_: set("operations.0.timeout", "-1s"), words: []string{"timeout"}},
		{name: "timeout_over_5m", base: baseHTTP, break_: set("operations.0.timeout", "5m1s"), words: []string{"timeout"}},
	})
}

func TestCFG11_NoAuthRequiresLoopback(t *testing.T) {
	t.Parallel()
	words := []string{"listen|auth"}
	runBad(t, nil, []badCase{
		{name: "ipv4_any", base: baseHTTP, break_: set("server.listen", "0.0.0.0:PORT"), op: -1, words: words},
		{name: "ipv6_any", base: baseHTTP, break_: set("server.listen", "[::]:PORT"), op: -1, words: words},
		{name: "no_host", base: baseHTTP, break_: set("server.listen", ":PORT"), op: -1, words: words},
		// The machine lacks these addresses, so a serve that accepted them would
		// fail anyway; the plain validate of runBad tells the difference.
		{name: "ipv4_documentation", base: baseHTTP, break_: set("server.listen", "192.0.2.1:PORT"), op: -1, words: words},
		{name: "ipv4_private", base: baseHTTP, break_: set("server.listen", "10.0.0.1:PORT"), op: -1, words: words},
		{name: "ipv4_below_loopback", base: baseHTTP, break_: set("server.listen", "126.255.255.255:PORT"), op: -1, words: words},
		{name: "ipv4_above_loopback", base: baseHTTP, break_: set("server.listen", "128.0.0.1:PORT"), op: -1, words: words},
		{name: "ipv6_documentation", base: baseHTTP, break_: set("server.listen", "[2001:db8::1]:PORT"), op: -1, words: words},
		{name: "ipv6_link_local", base: baseHTTP, break_: set("server.listen", "[fe80::1]:PORT"), op: -1, words: words},
	})
	t.Run("bearer_may_listen_elsewhere", func(t *testing.T) {
		t.Parallel()
		c := baseHTTP()
		setPath(c, "server", M{"listen": "0.0.0.0:PORT", "auth": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}})
		start(t, c, options{env: map[string]string{"NAYA_TOKEN": unique("tok-")}})
	})
}

func TestCFG12_AmbientWithSecretEnv(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	base := func() M {
		c := baseCLI(d)()
		setPath(c, "operations.0.cli.env.API_KEY", M{"secret_env": "KEY_A"})
		return c
	}
	runBad(t, map[string]string{"KEY_A": unique("key-")}, []badCase{
		{name: "ambient_and_secret_env", base: base, break_: set("operations.0.cli.credentials", "ambient"), words: []string{"credentials|secret_env"}},
	})
}

func TestCFG13_SecretsMustBeUsable(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(cred any) func() M {
		return func() M { c := baseHTTP(); setPath(c, "operations.0.http.credentials", cred); return c }
	}
	places := []struct {
		name string
		cfg  func() M
		op   int
		min  int
	}{
		{"http_bearer", op(M{"bearer": M{"secret_env": "SECRET_X"}}), 0, 8},
		{"http_header", op(M{"header": M{"name": "X-API-Key", "secret_env": "SECRET_X"}}), 0, 8},
		{"cli_env", func() M {
			c := baseCLI(d)()
			setPath(c, "operations.0.cli.env.KEY", M{"secret_env": "SECRET_X"})
			return c
		}, 0, 8},
		{"server_auth", func() M {
			c := baseHTTP()
			setPath(c, "server.auth", M{"bearer": M{"secret_env": "SECRET_X"}})
			return c
		}, -1, 16},
	}
	for _, p := range places {
		long := unique("Zq") // more than 16 bytes
		for name, v := range map[string]*string{
			"unset": nil, "empty": ptr(""), "too_short": ptr(long[:p.min-1]),
		} {
			t.Run(p.name+"/"+name, func(t *testing.T) {
				t.Parallel()
				start(t, p.cfg(), options{env: map[string]string{"SECRET_X": long[:p.min]}}) // shortest valid

				env := map[string]string{}
				if v != nil {
					env["SECRET_X"] = *v
				}
				cfg := p.cfg()
				text, port := prepare(t, cfg)
				out := refused(t, text, port, env)
				wantLocated(t, cfg, out, p.op, []string{"SECRET_X|secret_env"})
				if v != nil && *v != "" {
					mustNotContain(t, "error output", out, *v)
				}
			})
		}
	}
}

func ptr[T any](v T) *T { return &v }

func TestCFG13_UnresolvableEnvironment(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	plain := d.path("not-executable")
	if err := os.WriteFile(plain, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	const cmd = "operations.0.cli.command"
	runBad(t, nil, []badCase{
		{name: "command_name_not_found", base: baseCLI(d), break_: set(cmd, "naya-no-such-command"), words: []string{"command"}, envErr: true},
		{name: "command_path_not_found", base: baseCLI(d), break_: set(cmd, d.path("missing")), words: []string{"command"}, envErr: true},
		{name: "command_not_executable", base: baseCLI(d), break_: set(cmd, plain), words: []string{"command"}, envErr: true},
		{name: "from_env_unset", base: baseCLI(d), break_: set("operations.0.cli.env.EXTRA", M{"from_env": "NAYA_UNSET_VAR"}), words: []string{"NAYA_UNSET_VAR|from_env|EXTRA"}, envErr: true},
	})
}

func TestCFG14_ReadOnlyGET(t *testing.T) {
	t.Parallel()
	runBad(t, nil, []badCase{
		{name: "route_POST", base: baseHTTP, break_: set("operations.0.route.method", "POST"), words: []string{"method"}},
		{name: "route_HEAD", base: baseHTTP, break_: set("operations.0.route.method", "HEAD"), words: []string{"method"}},
		{name: "http_POST", base: baseHTTP, break_: set("operations.0.http.method", "POST"), words: []string{"method"}},
		{name: "http_DELETE", base: baseHTTP, break_: set("operations.0.http.method", "DELETE"), words: []string{"method"}},
		{name: "read_only_false", base: baseHTTP, break_: set("operations.0.read_only", false), words: []string{"read_only"}},
	})
}

func TestCFG15_ExactlyOneExecutor(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	both := func(c M) {
		setPath(c, "operations.0.cli", M{"command": d.exe, "args": A{"--id={{id}}"}, "credentials": "explicit", "env": d.env(nil)})
	}
	runBad(t, nil, []badCase{
		{name: "both", base: baseHTTP, break_: both, words: []string{"http|cli"}},
		{name: "neither", base: baseHTTP, break_: del("operations.0.http"), words: []string{"http|cli"}},
	})
}

func TestCFG16_OneBadOperationBlocksAll(t *testing.T) {
	t.Parallel()
	base := func() M {
		return config(
			httpOp("good_one", "/one/{id}", deadBase, "/v1/{{id}}", idInput()),
			httpOp("bad_one", "/two/{id}", deadBase, "/v1/{{id}}", idInput()),
			httpOp("good_two", "/three/{id}", deadBase, "/v1/{{id}}", idInput()))
	}
	runBad(t, nil, []badCase{
		{name: "middle_operation", base: base, break_: del("operations.1.timeout"), op: 1, words: []string{"timeout"}},
	})
}

func TestCFG17_WithoutSecrets(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	cfg := config(
		httpOp("get_item", "/items/{id}", deadBase, "/v1/{{id}}", idInput()),
		cliOp("run_item", "/run/{id}", d.exe, A{"--id={{id}}"}, M{"KEY": M{"secret_env": "SECRET_B"}}, idInput()))
	setPath(cfg, "operations.0.http.credentials", M{"bearer": M{"secret_env": "SECRET_A"}})
	setPath(cfg, "server.auth", M{"bearer": M{"secret_env": "NAYA_TOKEN"}})
	full := map[string]string{"SECRET_A": unique("a-"), "SECRET_B": unique("b-"), "NAYA_TOKEN": unique("t-")}

	run := func(t *testing.T, path string, env map[string]string, want int, args ...string) {
		t.Helper()
		args = append([]string{args[0], "-c", path}, args[1:]...)
		if code, out, errOut := runCLI(t, env, args...); code != want {
			t.Errorf("naya %v: exit code = %d, want %d\n%s%s", args, code, want, out, errOut)
		}
	}
	path := writeConfig(t, toYAML(t, cfg))
	run(t, path, nil, 0, "validate")
	run(t, path, nil, 0, "openapi")
	run(t, path, nil, 1, "validate", "--check-env")
	run(t, path, full, 0, "validate", "--check-env")

	// SPEC §3.1 needs both a secret and an installed command.
	aws := newDummy(t, "aws")
	example := writeConfig(t, specExample(t))
	run(t, example, nil, 0, "validate")
	run(t, example, nil, 0, "openapi")
	run(t, example, map[string]string{"PATH": aws.dir}, 1, "validate", "--check-env")
	token := unique("d-")
	run(t, example, map[string]string{"PATH": t.TempDir(), "DEVICE_API_TOKEN": token}, 1, "validate", "--check-env")
	run(t, example, map[string]string{"PATH": aws.dir, "DEVICE_API_TOKEN": token}, 0, "validate", "--check-env")
}

func TestCFG17_UsageErrorsExitWith2(t *testing.T) {
	t.Parallel()
	path := writeConfig(t, toYAML(t, baseHTTP()))
	for name, args := range map[string][]string{
		"no_command":      {},
		"unknown_command": {"no-such-command"},
		"unknown_flag":    {"validate", "-c", path, "--no-such-flag"},
	} {
		if code, _, _ := runCLI(t, nil, args...); code != 2 {
			t.Errorf("%s: exit code = %d, want 2", name, code)
		}
	}
}

func TestCFG18_AmbientOperationsAreListed(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(id, cred string) M {
		o := cliOp(id, "/"+id, d.exe, A{"x"}, d.env(nil), nil)
		o["cli"].(M)["credentials"] = cred
		return o
	}
	cfg := config(op("uses_ambient_a", "ambient"), op("uses_explicit", "explicit"), op("uses_ambient_b", "ambient"),
		httpOp("uses_http", "/uses_http", deadBase, "/x", nil))
	others := []string{"uses_explicit", "uses_http"}
	ids := []string{"uses_ambient_a", "uses_ambient_b"}

	code, out, errOut := runCLI(t, nil, "validate", "-c", writeConfig(t, toYAML(t, cfg)))
	if code != 0 {
		t.Fatalf("validate: exit code = %d\n%s", code, errOut)
	}
	for _, id := range ids {
		if !strings.Contains(out+errOut, id) {
			t.Errorf("validate output does not list %s:\n%s%s", id, out, errOut)
		}
	}
	mustNotContain(t, "validate output", out+errOut, others...)
	p := start(t, cfg, options{})
	if got := p.startup(t)["ambient_operations"]; mustJSON(got) != mustJSON(ids) {
		t.Errorf("ambient_operations = %s, want exactly %s", mustJSON(got), mustJSON(ids))
	}
}
