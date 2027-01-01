package acceptance

import (
	"net"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

// raw is a YAML scalar that is written exactly as given, without quotes.
func raw(text string) *yaml.Node { return &yaml.Node{Kind: yaml.ScalarNode, Value: text} }

// SPEC §3.4: an anchor is an error on a key as well as on a value.
func TestCFG02_AnchorOnKeyIsRefused(t *testing.T) {
	t.Parallel()
	for name, c := range map[string][2]string{
		"top_level":        {"version: \"1\"\n", "&v version: \"1\"\n"},
		"server":           {"\n    auth: none\n", "\n    &a auth: none\n"},
		"operation":        {"\n      id: get_item\n", "\n      &i id: get_item\n"},
		"operation_quoted": {"\n      id: get_item\n", "\n      &i \"id\": get_item\n"},
		"explicit_key":     {"\n      id: get_item\n", "\n      ? &i id\n      : get_item\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			good, port := prepare(t, baseHTTP())
			if strings.Count(good, c[0]) != 1 {
				t.Fatalf("%q is not unique in the configuration:\n%s", c[0], good)
			}
			startText(t, good, port, options{})
			port2 := freePort(t)
			bad := strings.ReplaceAll(strings.Replace(good, c[0], c[1], 1), addrOf(port), addrOf(port2))
			out := refused(t, bad, port2, nil)
			if !lineNumber.MatchString(out) {
				t.Errorf("error has no position: %s", out)
			}
			if code, _, _ := runCLI(t, nil, "validate", "-c", writeConfig(t, bad)); code != 1 {
				t.Errorf("validate: exit code = %d, want 1", code)
			}
		})
	}
}

// SPEC §7.2: Trailer is reserved, in any letter case.
func TestCFG_TrailerHeaderIsReserved(t *testing.T) {
	t.Parallel()
	const web = "operations.0.http."
	fixed := func() M { c := baseHTTP(); setPath(c, web+"headers", M{"X-Fixed": "a"}); return c }
	secret := func() M {
		c := baseHTTP()
		setPath(c, web+"credentials", M{"header": M{"name": "X-API-Key", "secret_env": "KEY"}})
		return c
	}
	var cases []badCase
	for _, name := range []string{"Trailer", "trailer", "TRAILER", "tRaILeR"} {
		cases = append(cases,
			badCase{name: "headers_" + name, base: fixed, break_: set(web+"headers", M{name: "a"}), words: []string{"headers"}},
			badCase{name: "credentials_" + name, base: secret, break_: set(web+"credentials.header.name", name), words: []string{"credentials"}})
	}
	runBad(t, map[string]string{"KEY": unique("key-")}, cases)
}

// SPEC §3.4 and §7.1: a query name may hold any character, and its value may
// hold a placeholder.
func TestHTP02_QueryNameWithNewline(t *testing.T) {
	t.Parallel()
	for form, c := range map[string]struct{ yaml, name string }{
		"quoted":           {`"first\nsecond": '{{x}}'`, "first\nsecond"},
		"quoted_embedded":  {`"first\nsecond": 'v-{{x}}'`, "first\nsecond"},
		"quoted_crlf":      {`"first\r\nsecond": '{{x}}'`, "first\r\nsecond"},
		"trailing_newline": {`"first\n": '{{x}}'`, "first\n"},
		"block":            {"? |-\n          first\n          second\n        : '{{x}}'", "first\nsecond"},
	} {
		t.Run(form, func(t *testing.T) {
			t.Parallel()
			u := newUpstream(t, nil)
			op := httpOp("search", "/search", u.URL, "/s", M{"x": M{"type": "string", "maxLength": 64}})
			op["http"].(M)["query"] = M{"QNAME": "{{x}}", "limit": "10"}
			text, port := prepare(t, config(op))
			i := strings.Index(text, "QNAME:")
			if i < 0 || strings.Count(text, "QNAME") != 1 {
				t.Fatalf("no unique query name in the configuration:\n%s", text)
			}
			begin := strings.LastIndexByte(text[:i], '\n') + 1
			end := i + strings.IndexByte(text[i:], '\n')
			indent := text[begin:i]
			entry := strings.ReplaceAll(c.yaml, "\n        ", "\n"+indent)
			p := startText(t, text[:begin]+indent+entry+text[end:], port, options{})
			for _, v := range []string{"abc", "a b&c=d", "x\u00e9+"} {
				wantOK(t, p.get(t, "/search?x="+pct(v)))
				target, err := url.ParseRequestURI(u.last(t).uri)
				if err != nil {
					t.Fatal(err)
				}
				value := v
				if form == "quoted_embedded" {
					value = "v-" + v
				}
				got, err := url.ParseQuery(target.RawQuery)
				if want := (url.Values{c.name: {value}, "limit": {"10"}}); err != nil || got.Encode() != want.Encode() {
					t.Errorf("upstream saw %q (%v), want %q", got, err, want)
				}
			}
		})
	}
}

// SPEC §10.3 with §4.3: U+0080 to U+009F are control characters, too.
func TestCFG13_HeaderSecretsWithC1Controls(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	place := func(path string, v any) func() M {
		return func() M { c := baseHTTP(); setPath(c, path, v); return c }
	}
	ref := M{"secret_env": "KEY"}
	const head, tail = "abcdefghij", "klmnopqrst"
	for name, cfg := range map[string]func() M{
		"server_auth": place("server.auth", M{"bearer": ref}),
		"bearer":      place("operations.0.http.credentials", M{"bearer": ref}),
		"header":      place("operations.0.http.credentials", M{"header": M{"name": "X-API-Key", "secret_env": "KEY"}}),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			// Other characters outside ASCII are not control characters.
			start(t, cfg(), options{env: map[string]string{"KEY": head + "\u00e9" + tail}})
			for kind, v := range map[string]string{
				"U+0080": head + "\u0080" + tail, "U+0085": head + "\u0085" + tail, "U+009F": head + "\u009f" + tail,
				"trailing_U+0085": head + tail + "\u0085", "leading_U+0080": "\u0080" + head + tail,
			} {
				t.Run(kind, func(t *testing.T) {
					env := map[string]string{"KEY": v}
					text, port := prepare(t, cfg())
					out := refused(t, text, port, env)
					if !strings.Contains(out, "KEY") && !strings.Contains(out, "secret_env") {
						t.Errorf("error does not name the variable: %s", out)
					}
					mustNotContain(t, "error output", out, head, tail)
					file := writeConfig(t, text)
					code, stdout, stderr := runCLI(t, env, "validate", "-c", file, "--check-env")
					if code != 1 {
						t.Errorf("validate --check-env: exit code = %d, want 1", code)
					}
					mustNotContain(t, "validate output", stdout+stderr, head, tail)
				})
			}
		})
	}
	t.Run("cli_env_may_hold_them", func(t *testing.T) {
		c := baseCLI(d)()
		setPath(c, "operations.0.cli.env.K", ref)
		start(t, c, options{env: map[string]string{"KEY": head + "\u0085" + tail}})
	})
}

const (
	int64Max = "9223372036854775807"
	int64Min = "-9223372036854775808"
	aboveMax = "9223372036854775808"
	belowMin = "-9223372036854775809"
)

// intOp sends the integer n in a query, where negative values are allowed.
func intOp(id, base string, schema M) M {
	schema["type"] = "integer"
	op := httpOp(id, "/"+id, base, "/"+id, M{"n": schema})
	op["http"].(M)["query"] = M{"n": "{{n}}"}
	return op
}

// SPEC §4.2: an input integer has 64 bits, in enum and const as well.
func TestCFG_InputIntegerValuesBeyond64Bits(t *testing.T) {
	t.Parallel()
	const n = "operations.0.input.properties.n."
	listed := func() M { return config(intOp("get", deadBase, M{"enum": A{1, 2}})) }
	fixed := func() M { return config(intOp("get", deadBase, M{"const": 1})) }
	var cases []badCase
	for name, v := range map[string]string{
		"above": aboveMax, "below": belowMin, "above_uint64": "18446744073709551616",
		"far_above": "1" + strings.Repeat("0", 40), "far_below": "-1" + strings.Repeat("0", 40),
	} {
		cases = append(cases,
			badCase{name: "enum_" + name, base: listed, break_: set(n+"enum", A{raw(v)}), words: []string{"enum"}},
			badCase{name: "enum_second_" + name, base: listed, break_: set(n+"enum", A{1, raw(v)}), words: []string{"enum"}},
			badCase{name: "const_" + name, base: fixed, break_: set(n+"const", raw(v)), words: []string{"const"}})
	}
	runBad(t, nil, cases)
}

func TestCFG_InputIntegerValuesAtTheLimits(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	p := start(t, config(
		intOp("listed", u.URL, M{"enum": A{raw(int64Min), 0, raw(int64Max)}}),
		intOp("highest", u.URL, M{"const": raw(int64Max)}),
		intOp("lowest", u.URL, M{"const": raw(int64Min)}),
	), options{})
	for _, c := range [][2]string{{"listed", int64Min}, {"listed", int64Max}, {"highest", int64Max}, {"lowest", int64Min}} {
		wantOK(t, p.get(t, "/"+c[0]+"?n="+c[1]))
		if got, want := u.last(t).uri, "/"+c[0]+"?n="+c[1]; got != want {
			t.Errorf("upstream received %s, want %s", got, want)
		}
	}
	before := u.count()
	for _, c := range [][2]string{
		{"listed", "-9223372036854775807"}, {"listed", "9223372036854775806"}, {"listed", aboveMax}, {"listed", belowMin},
		{"highest", int64Min}, {"lowest", int64Max},
	} {
		wantError(t, p.get(t, "/"+c[0]+"?n="+c[1]), 400, "INVALID_INPUT")
	}
	if got := u.count() - before; got != 0 {
		t.Errorf("upstream received %d refused requests, want 0", got)
	}
}

// The 64-bit rule is one for inputs. Outputs keep every digit (§8).
func TestCFG_OutputIntegerValuesBeyond64Bits(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{"above": `{"n":` + aboveMax + `}`, "below": `{"n":` + belowMin + `}`}
	for _, key := range []string{"enum", "const"} {
		t.Run(key, func(t *testing.T) {
			t.Parallel()
			p := scripted(t, bodies, func(op M) {
				v := raw(map[string]string{"above": aboveMax, "below": belowMin}[op["id"].(string)])
				s := M{"type": "integer", "const": v}
				if key == "enum" {
					s = M{"type": "integer", "enum": A{v}}
				}
				op["output"] = object(M{"n": s})
			})
			for name, want := range bodies {
				wantBody(t, p.get(t, "/"+name), want)
			}
		})
	}
}

// SPEC §10.3 and §13: the address is no exception from the rule on secrets.
func TestSEC01_SecretEqualToListenAddress(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	cfg := func(listen string) string {
		env := d.env(M{"stdout": `{"ok":true}`})
		env["K"] = M{"secret_env": "KEY"}
		c := config(cliOp("run", "/run", d.exe, A{}, env, nil))
		setPath(c, "server.listen", listen)
		return toYAML(t, c)
	}
	for name, c := range map[string]struct{ host, secret string }{
		"address": {"127.0.0.1", "127.0.0.1:PORT"}, "localhost": {"localhost", "localhost:PORT"},
		"host_only": {"127.0.0.1", "127.0.0.1"}, "resolved": {"localhost", "127.0.0.1:PORT"},
	} {
		secretFor := func(port int) string { return strings.ReplaceAll(c.secret, "PORT", strconv.Itoa(port)) }
		t.Run(name+"_in_use", func(t *testing.T) {
			t.Parallel()
			l, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer l.Close()
			port := l.Addr().(*net.TCPAddr).Port
			secret := secretFor(port)
			p := launch(t, cfg(c.host+":"+strconv.Itoa(port)), port, options{env: map[string]string{"KEY": secret}})
			waitExit(t, p, 10*time.Second)
			if code := p.cmd.ProcessState.ExitCode(); code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			out := p.stderr.String() + p.stdout.String()
			if strings.TrimSpace(out) == "" {
				t.Error("no error message")
			}
			mustNotContain(t, "error output", out, secret)
		})
		t.Run(name+"_listening", func(t *testing.T) {
			t.Parallel()
			var p *proc
			var secret string
			// Another process may take the port first. The secret depends on
			// the port, so startText cannot move to another one.
			for attempt := 1; p == nil; attempt++ {
				port := freePort(t)
				secret = secretFor(port)
				q := launch(t, cfg(c.host+":"+strconv.Itoa(port)), port, options{env: map[string]string{"KEY": secret}})
				waitFor(t, 15*time.Second, "naya listens or exits", func() bool { return q.accepts() || !q.running() })
				if q.running() {
					p = q
				} else if attempt == 5 {
					t.Fatalf("naya did not start:\n%s", q.stderr)
				}
			}
			if address, _ := p.startup(t)["address"].(string); address == "" {
				t.Error("the startup record has no address, not even a withheld one")
			}
			wantBody(t, p.get(t, "/run"), `{"ok":true}`)
			mustNotContain(t, "log", p.stderr.String()+p.stdout.String(), secret)
		})
	}
}

// SPEC §3.4: settings that count something take plain integers only. The base
// holds the same number in the right notation.
func TestCFG_CountsArePlainIntegers(t *testing.T) {
	t.Parallel()
	const in, out = "operations.0.input.properties.id.", "operations.0.output.properties."
	fields := map[string]struct {
		path string
		op   int
	}{
		"maxLength": {in + "maxLength", 0}, "minLength": {in + "minLength", 0},
		"output_maxLength": {out + "s.maxLength", 0}, "output_minLength": {out + "s.minLength", 0},
		"minItems": {out + "l.minItems", 0}, "maxItems": {out + "l.maxItems", 0},
		"max_bytes": {"operations.0.response.max_bytes", 0}, "max_concurrency": {"server.max_concurrency", -1},
	}
	var cases []badCase
	for name, f := range fields {
		for text, plain := range map[string]int{"10.0": 10, "1e3": 1000, "08": 8} {
			base := func() M {
				c := baseHTTP()
				setPath(c, in+"maxLength", 2000)
				setPath(c, "operations.0.output", object(M{
					"s": M{"type": "string", "maxLength": 2000}, "l": M{"type": "array", "items": integer(), "maxItems": 2000},
				}))
				setPath(c, f.path, plain)
				return c
			}
			word := f.path[strings.LastIndexByte(f.path, '.')+1:]
			cases = append(cases, badCase{name: name + "_" + text, base: base, break_: set(f.path, raw(text)), op: f.op, words: []string{word}})
		}
	}
	runBad(t, nil, cases)
}
