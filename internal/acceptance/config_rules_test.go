package acceptance

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

const op0 = "operations.0."

// SPEC §3.2, §3.3, §5, §7.2, §7.3, §8 and §13: every item that the tables
// call mandatory. CFG-10 and CFG-15 cover auth, credentials, read_only,
// timeout and the executor itself.
func TestCFG10_EveryMandatoryItem(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	var cases []badCase
	missing := func(base func() M, op int, paths ...string) {
		for _, path := range paths {
			name := path[strings.LastIndexByte(path, '.')+1:]
			cases = append(cases, badCase{name: strings.TrimPrefix(path, op0), base: base, break_: del(path), op: op, words: []string{name}})
		}
	}
	missing(baseHTTP, -1, "server", "operations")
	missing(baseHTTP, 0, op0+"id", op0+"description", op0+"route", op0+"route.method", op0+"route.path", op0+"output",
		op0+"response", op0+"response.format", op0+"response.extract", op0+"http.method", op0+"http.base_url", op0+"http.path",
		op0+"input.type", op0+"output.type", op0+"input.properties.id.type")
	// Without a placeholder, nothing but the item itself is wrong.
	missing(func() M { return config(httpOp("get", "/get", deadBase, "/x", nil)) }, 0, op0+"input")
	missing(baseCLI(d), 0, op0+"cli.command", op0+"cli.args")

	bearer, header, server := baseHTTP, baseHTTP, baseHTTP
	bearer = func() M {
		c := baseHTTP()
		setPath(c, op0+"http.credentials", M{"bearer": M{"secret_env": "TOKEN_A"}})
		return c
	}
	header = func() M {
		c := baseHTTP()
		setPath(c, op0+"http.credentials", M{"header": M{"name": "X-API-Key", "secret_env": "TOKEN_A"}})
		return c
	}
	server = func() M {
		c := baseHTTP()
		setPath(c, "server.auth", M{"bearer": M{"secret_env": "TOKEN_A"}})
		return c
	}
	missing(bearer, 0, op0+"http.credentials.bearer.secret_env")
	missing(header, 0, op0+"http.credentials.header.secret_env", op0+"http.credentials.header.name")
	missing(server, -1, "server.auth.bearer.secret_env")
	// The name of a mandatory item without its map is as good as nothing.
	for name, c := range map[string]badCase{
		"empty_auth":             {base: server, break_: set("server.auth", M{}), op: -1, words: []string{"auth"}},
		"unknown_auth":           {base: server, break_: set("server.auth", "basic"), op: -1, words: []string{"auth"}},
		"empty_credentials":      {base: bearer, break_: set(op0+"http.credentials", M{}), words: []string{"credentials"}},
		"unknown_credentials":    {base: bearer, break_: set(op0+"http.credentials", "ambient"), words: []string{"credentials"}},
		"two_credentials":        {base: bearer, break_: set(op0+"http.credentials.header", M{"name": "X-K", "secret_env": "TOKEN_A"}), words: []string{"credentials"}},
		"cli_unknown_credential": {base: baseCLI(d), break_: set(op0+"cli.credentials", "none"), words: []string{"credentials"}},
	} {
		c.name = name
		cases = append(cases, c)
	}
	for i := range cases {
		if cases[i].name == "id" {
			cases[i].words = nil // too short to tell anything
		}
	}
	runBad(t, map[string]string{"TOKEN_A": unique("tok-")}, cases)
}

// SPEC §3.4, §4.1, §4.2, §7.2, §8 and §10.3: values that must be refused.
func TestCFG_RefusedValues(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	cli := func() M {
		c := baseCLI(d)()
		setPath(c, op0+"cli.env.EXTRA", M{"value": "fixed"})
		setPath(c, op0+"response.on_empty_stdout", nil)
		return c
	}
	web := func() M {
		c := baseHTTP()
		setPath(c, op0+"http.headers", M{"X-Fixed": "a"})
		setPath(c, op0+"http.query", M{"q": "a"})
		setPath(c, op0+"output", object(M{"o": object(M{"s": M{"type": "string"}})}))
		return c
	}
	keyed := func() M {
		c := baseHTTP()
		setPath(c, op0+"http.credentials", M{"header": M{"name": "X-API-Key", "secret_env": "KEY"}})
		return c
	}
	plain := func() M { return config(httpOp("get", "/get", deadBase, "/x", nil)) }
	secret := M{"secret_env": "KEY"}
	runBad(t, map[string]string{"KEY": unique("key-")}, []badCase{
		// §3.4: the only token character of RFC 9110 that is not allowed.
		{name: "backtick_in_header", base: web, break_: set(op0+"http.headers", M{"X`A": "a"}), words: []string{"headers"}},
		{name: "backtick_in_credentials", base: keyed, break_: set(op0+"http.credentials.header.name", "X`A"), words: []string{"credentials"}},
		// §4.1: true or false, not a schema or anything else.
		{name: "additional_is_schema", base: web, break_: set(op0+"output.additionalProperties", M{"type": "string"}), words: []string{"additionalProperties"}},
		{name: "additional_is_empty_schema", base: web, break_: set(op0+"output.additionalProperties", M{}), words: []string{"additionalProperties"}},
		{name: "additional_is_text", base: web, break_: set(op0+"output.additionalProperties", "false"), words: []string{"additionalProperties"}},
		{name: "additional_is_number", base: web, break_: set(op0+"output.additionalProperties", 0), words: []string{"additionalProperties"}},
		{name: "additional_is_null", base: web, break_: set(op0+"output.additionalProperties", nil), words: []string{"additionalProperties"}},
		{name: "additional_is_schema_inside", base: web, break_: set(op0+"output.properties.o.additionalProperties", M{"type": "string"}), words: []string{"additionalProperties"}},
		{name: "additional_is_schema_in_input", base: web, break_: set(op0+"input.additionalProperties", M{"type": "string"}), words: []string{"additionalProperties"}},
		// §4.2: the top of input is an object.
		{name: "input_is_string", base: plain, break_: set(op0+"input", M{"type": "string", "maxLength": 1}), words: []string{"input"}},
		{name: "input_is_integer", base: plain, break_: set(op0+"input", M{"type": "integer"}), words: []string{"input"}},
		{name: "input_is_array", base: plain, break_: set(op0+"input", M{"type": "array", "items": M{"type": "string"}}), words: []string{"input"}},
		{name: "input_may_be_null", base: plain, break_: set(op0+"input.type", A{"object", "null"}), words: []string{"input"}},
		// §7.2
		{name: "insecure_false", base: web, break_: set(op0+"http.allow_insecure_http", false), words: []string{"allow_insecure_http|base_url"}},
		{name: "insecure_missing", base: web, break_: del(op0 + "http.allow_insecure_http"), words: []string{"allow_insecure_http|base_url"}},
		// §8: null is the only value.
		{name: "on_empty_text", base: cli, break_: set(op0+"response.on_empty_stdout", "null"), words: []string{"on_empty_stdout"}},
		{name: "on_empty_blank", base: cli, break_: set(op0+"response.on_empty_stdout", ""), words: []string{"on_empty_stdout"}},
		{name: "on_empty_false", base: cli, break_: set(op0+"response.on_empty_stdout", false), words: []string{"on_empty_stdout"}},
		{name: "on_empty_list", base: cli, break_: set(op0+"response.on_empty_stdout", A{}), words: []string{"on_empty_stdout"}},
		{name: "on_empty_with_http", base: web, break_: set(op0+"response.on_empty_stdout", nil), words: []string{"on_empty_stdout"}},
		{name: "on_empty_text_with_http", base: web, break_: set(op0+"response.on_empty_stdout", "x"), words: []string{"on_empty_stdout"}},
		// §10.3: secret_env is for credentials and cli.env.
		{name: "secret_in_args", base: cli, break_: set(op0+"cli.args.0", secret), words: []string{"args"}},
		{name: "secret_in_literal", base: cli, break_: set(op0+"cli.args.0", M{"literal": secret}), words: []string{"args"}},
		{name: "secret_in_headers", base: web, break_: set(op0+"http.headers.X-Fixed", secret), words: []string{"headers"}},
		{name: "secret_in_query", base: web, break_: set(op0+"http.query.q", secret), words: []string{"query"}},
		{name: "secret_in_env_value", base: cli, break_: set(op0+"cli.env.EXTRA", M{"value": secret}), words: []string{"env"}},
		{name: "secret_beside_env_value", base: cli, break_: set(op0+"cli.env.EXTRA", M{"value": "fixed", "secret_env": "KEY"}), words: []string{"env"}},
		{name: "secret_in_command", base: cli, break_: set(op0+"cli.command", secret), words: []string{"command"}},
	})
}

// SPEC §3.2: with `auth: none`, every loopback host may be used.
func TestCFG11_NoAuthOnLoopback(t *testing.T) {
	t.Parallel()
	for _, listen := range []string{"[::1]:8080", "127.0.0.1:8080", "localhost:8080", "127.0.0.2:8080", "127.255.255.254:8080"} {
		c := baseHTTP()
		setPath(c, "server.listen", listen)
		// Whether the machine has IPv6 does not matter, as nothing listens.
		for _, args := range [][]string{{"validate"}, {"validate", "--check-env"}, {"openapi"}} {
			args = append([]string{args[0], "-c", writeConfig(t, toYAML(t, c))}, args[1:]...)
			if code, _, errOut := runCLI(t, nil, args...); code != 0 {
				t.Errorf("%s: naya %s: exit code = %d, want 0\n%s", listen, args[0], code, errOut)
			}
		}
	}
	p := start(t, baseHTTPOn("localhost:PORT"), options{})
	wantOK(t, p.do(t, request{target: "/openapi.json", host: "localhost" + p.addr[strings.LastIndexByte(p.addr, ':'):]}))
}

func baseHTTPOn(listen string) M {
	c := baseHTTP()
	setPath(c, "server.listen", listen)
	return c
}

// SPEC §3.2 and §10.2: 127.0.0.1 is not the only loopback address. The Host
// check still knows only the three names of §10.2.
func TestCFG11_NoAuthServesOnAnotherLoopbackAddress(t *testing.T) {
	t.Parallel()
	p := launch(t, toYAML(t, baseHTTPOn("127.0.0.2:0")), 0, options{})
	var ports []int
	waitFor(t, 15*time.Second, "naya listens or exits", func() bool {
		ports = p.listenPorts()
		return len(ports) > 0 || !p.running()
	})
	if len(ports) != 1 {
		t.Fatalf("naya listens on %v, want one port:\n%s", ports, p.stderr)
	}
	p.addr = "127.0.0.2:" + strconv.Itoa(ports[0])
	wantOK(t, p.do(t, request{target: "/openapi.json", host: "127.0.0.1:" + strconv.Itoa(ports[0])}))
}

// SPEC §3.4 and §13: an undefined item is refused wherever the configuration
// has a map with fixed items. TestCFG02_UnknownVersionAndFields has the others.
func TestCFG02_UnknownFieldsAtEveryLevel(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	web := func(path string, v any) func() M {
		return func() M { c := baseHTTP(); setPath(c, path, v); return c }
	}
	ref := func() M { return M{"secret_env": "TOKEN_A"} }
	cli := func() M {
		c := baseCLI(d)()
		setPath(c, op0+"cli.args.0", M{"literal": "{{x}}"})
		setPath(c, op0+"cli.env.FROM", M{"from_env": "PLAIN"})
		setPath(c, op0+"cli.env.SECRET", ref())
		return c
	}
	schemas := func() M {
		c := baseHTTP()
		setPath(c, op0+"output", object(M{"list": M{"type": "array", "items": object(M{"s": M{"type": "string"}})}}))
		return c
	}
	var cases []badCase
	for _, c := range []struct {
		name string
		base func() M
		at   string
		op   int
	}{
		{"server_auth", web("server.auth", M{"bearer": ref()}), "server.auth", -1},
		{"server_auth_bearer", web("server.auth", M{"bearer": ref()}), "server.auth.bearer", -1},
		{"credentials_beside_bearer", web(op0+"http.credentials", M{"bearer": ref()}), op0 + "http.credentials", 0},
		{"credentials_beside_header", web(op0+"http.credentials", M{"header": M{"name": "X-K", "secret_env": "TOKEN_A"}}), op0 + "http.credentials", 0},
		{"credentials_header", web(op0+"http.credentials", M{"header": M{"name": "X-K", "secret_env": "TOKEN_A"}}), op0 + "http.credentials.header", 0},
		{"literal_argument", cli, op0 + "cli.args.0", 0},
		{"env_from_env", cli, op0 + "cli.env.FROM", 0},
		{"env_secret_env", cli, op0 + "cli.env.SECRET", 0},
		{"input_schema", schemas, op0 + "input", 0},
		{"input_item_schema", schemas, op0 + "input.properties.id", 0},
		{"output_schema", schemas, op0 + "output", 0},
		{"array_schema", schemas, op0 + "output.properties.list", 0},
		{"array_items_schema", schemas, op0 + "output.properties.list.items", 0},
		{"schema_inside_items", schemas, op0 + "output.properties.list.items.properties.s", 0},
	} {
		cases = append(cases, badCase{name: c.name, base: c.base, break_: set(c.at+".extra_field", "x"), op: c.op, words: []string{"extra_field"}})
	}
	runBad(t, map[string]string{"TOKEN_A": unique("tok-"), "PLAIN": "x"}, cases)
}

// SPEC §4.2: only enum or pattern makes a string fit for an argument or a
// path, and only enum or maxLength bounds it. A const replaces neither.
func TestCFG07_ConstIsNoSubstitute(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const prop = op0 + "input.properties.id"
	schema := func(keys ...string) M {
		s := M{"type": "string", "const": "a"}
		for _, k := range keys {
			s[k] = map[string]any{"pattern": "^[a-z]+$", "maxLength": 9, "enum": A{"a"}}[k]
		}
		return s
	}
	with := func(base func() M, s M) func() M {
		return func() M { c := base(); setPath(c, prop, s); return c }
	}
	query := func() M {
		op := httpOp("find", "/find", deadBase, "/x", idInput())
		op["http"].(M)["query"] = M{"q": "{{id}}"}
		return config(op)
	}
	var cases []badCase
	for name, base := range map[string]func() M{"cli_arg": baseCLI(d), "url_path": baseHTTP} {
		good := with(base, schema("pattern", "maxLength"))
		cases = append(cases,
			badCase{name: name + "/without_pattern", base: good, break_: set(prop, schema("maxLength")), words: []string{"pattern|enum"}},
			badCase{name: name + "/without_maxLength", base: good, break_: set(prop, schema("pattern")), words: []string{"maxLength|enum"}},
			badCase{name: name + "/alone", base: with(base, schema("enum")), break_: set(prop, schema()), words: []string{"pattern|maxLength|enum"}})
	}
	// A query value needs no pattern, but it does need a bound.
	cases = append(cases, badCase{name: "query/alone", base: with(query, schema("maxLength")), break_: set(prop, schema()), words: []string{"maxLength|enum"}})
	runBad(t, nil, cases)
}
