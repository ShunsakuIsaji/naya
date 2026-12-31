package acceptance

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// These tests cover rules that SPEC.md states beyond the wording of
// ACCEPTANCE.md. Each comment names the section.

// rawUpstream answers a request for /name with the bytes answers[name] and
// closes the connection.
func rawUpstream(t *testing.T, answers map[string]string) (url string, count *atomic.Int32) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	count = new(atomic.Int32)
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				r, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				count.Add(1)
				io.WriteString(c, answers[strings.TrimPrefix(r.URL.Path, "/")])
			}()
		}
	}()
	return "http://" + l.Addr().String(), count
}

// bothFormats exposes /json/<name> and /text/<name> for every upstream path.
func bothFormats(url string, names []string) []M {
	var ops []M
	for _, name := range names {
		for _, format := range []string{"json", "text"} {
			op := httpOp(name+"_"+format, "/"+format+"/"+name, url, "/"+name, nil)
			op["response"] = M{"format": format, "extract": "{got: .}"}
			ops = append(ops, op)
		}
	}
	return ops
}

func names[T any](m map[string]T) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

var gotDoc = map[string]string{"json": `{"got":{"v":1}}`, "text": `{"got":"{\"v\":1}"}`}

// §9: a cut or unintelligible answer is UPSTREAM_UNREACHABLE. The parts that
// did arrive are complete documents, so passing them on would look right.
func TestHTP06_INV006_BrokenAnswers(t *testing.T) {
	t.Parallel()
	const doc = `{"v":1}`
	answers := map[string]string{
		"complete":             "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\n" + doc,
		"complete_chunked":     "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n7\r\n" + doc + "\r\n0\r\n\r\n",
		"nothing":              "",
		"cut_status_line":      "HTTP/1.1 20",
		"cut_header":           "HTTP/1.1 200 OK\r\nContent-Le",
		"cut_before_body":      "HTTP/1.1 200 OK\r\nContent-Length: 7\r\n\r\n",
		"short_content_length": "HTTP/1.1 200 OK\r\nContent-Length: 100\r\n\r\n" + doc,
		"chunked_without_end":  "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n7\r\n" + doc + "\r\n",
		"cut_inside_chunk":     "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n20\r\n" + doc,
		"bad_chunk_size":       "HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n7\r\n" + doc + "\r\nzz\r\n",
		"not_http":             "hello there\r\n\r\n" + doc,
		"bad_status":           "HTTP/1.1 abc OK\r\nContent-Length: 7\r\n\r\n" + doc,
		"bad_header":           "HTTP/1.1 200 OK\r\nno colon here\r\nContent-Length: 7\r\n\r\n" + doc,
	}
	url, count := rawUpstream(t, answers)
	p := start(t, config(bothFormats(url, names(answers))...), options{})
	for name := range answers {
		for format, want := range gotDoc {
			t.Run(format+"_"+name, func(t *testing.T) {
				before := count.Load()
				r := p.get(t, "/"+format+"/"+name)
				if strings.HasPrefix(name, "complete") {
					wantBody(t, r, want)
				} else {
					wantError(t, r, 502, "UPSTREAM_UNREACHABLE")
				}
				if n := count.Load() - before; n != 1 {
					t.Errorf("the upstream received %d requests, want 1", n)
				}
			})
		}
	}
}

func gz(s string) string {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	io.WriteString(w, s)
	w.Close()
	return b.String()
}

// §7.2: gzip is the only encoding, and damage differs from an early end.
func TestHTP09_ContentEncodings(t *testing.T) {
	t.Parallel()
	const doc = `{"v":1}`
	whole := gz(doc)
	badSum := []byte(whole)
	badSum[len(badSum)-8] ^= 0xff // first byte of the CRC-32
	badData := []byte(gz(strings.Repeat(doc+" ", 50)))
	for i := 12; i < 20; i++ {
		badData[i] = 0xff
	}
	type answer struct{ encoding, body, code string }
	answers := map[string]answer{
		"plain":            {"", doc, ""},
		"identity":         {"identity", doc, ""},
		"gzip":             {"gzip", whole, ""},
		"br":               {"br", doc, "EXTRACTION_FAILED"},
		"deflate":          {"deflate", doc, "EXTRACTION_FAILED"},
		"zstd":             {"zstd", doc, "EXTRACTION_FAILED"},
		"unknown":          {"x-something", doc, "EXTRACTION_FAILED"},
		"gzip_twice":       {"gzip, gzip", gz(whole), "EXTRACTION_FAILED"},
		"gzip_not_gzip":    {"gzip", doc + strings.Repeat(" ", 20), "EXTRACTION_FAILED"},
		"gzip_bad_sum":     {"gzip", string(badSum), "EXTRACTION_FAILED"},
		"gzip_bad_data":    {"gzip", string(badData), "EXTRACTION_FAILED"},
		"gzip_cut_half":    {"gzip", whole[:len(whole)/2], "UPSTREAM_UNREACHABLE"},
		"gzip_cut_trailer": {"gzip", whole[:len(whole)-4], "UPSTREAM_UNREACHABLE"},
	}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		a := answers[strings.TrimPrefix(r.URL.Path, "/")]
		if a.encoding != "" {
			w.Header().Set("Content-Encoding", a.encoding)
		}
		io.WriteString(w, a.body)
	})
	p := start(t, config(bothFormats(u.URL, names(answers))...), options{})
	for name, a := range answers {
		for format, want := range gotDoc {
			t.Run(format+"_"+name, func(t *testing.T) {
				if r := p.get(t, "/"+format+"/"+name); a.code == "" {
					wantBody(t, r, want)
				} else {
					wantError(t, r, 502, a.code)
				}
			})
		}
	}
}

// §8: range of numbers, wherever they are in the document.
func TestRES07_NumberRange(t *testing.T) {
	t.Parallel()
	digits := func(n int) string { return "1" + strings.Repeat("7", n-1) }
	numbers := map[string]struct {
		text string
		ok   bool
	}{
		"chars_1000":          {digits(1000), true},
		"chars_1001":          {digits(1001), false},
		"chars_1000_negative": {"-" + digits(999), true},
		"chars_1001_negative": {"-" + digits(1000), false},
		"chars_1000_fraction": {"0." + digits(998), true},
		"chars_1001_fraction": {"0." + digits(999), false},
		"exp_400":             {"1e400", true},
		"exp_401":             {"1e401", false},
		"exp_plus_400":        {"1E+400", true},
		"exp_plus_401":        {"1E+401", false},
		"exp_minus_400":       {"1e-400", true},
		"exp_minus_401":       {"1e-401", false},
		"exp_huge":            {"1e999999999", false},
	}
	bodies := map[string]string{}
	for name, n := range numbers {
		bodies["used_"+name] = `{"n":` + n.text + `}`
		bodies["unused_"+name] = `{"n":1,"other":[{"x":` + n.text + `}]}`
	}
	p := scripted(t, bodies, func(op M) {
		op["response"].(M)["extract"] = "{n: .n}"
		op["output"] = object(M{"n": M{"type": "number"}})
	})
	for name, n := range numbers {
		t.Run(name, func(t *testing.T) {
			for _, use := range []string{"used_", "unused_"} {
				r := p.get(t, "/"+use+name)
				if !n.ok {
					wantError(t, r, 502, "EXTRACTION_FAILED")
					continue
				}
				want := map[string]string{"used_": n.text, "unused_": "1"}[use]
				got := fmt.Sprint(wantOK(t, r).(M)["n"])
				a, ok1 := new(big.Rat).SetString(got)
				b, ok2 := new(big.Rat).SetString(want)
				if !ok1 || !ok2 || a.Cmp(b) != 0 {
					t.Errorf("%s: number changed: got %s, want %s", use, got, want)
				}
			}
		})
	}
}

// §8: duplicate keys, nesting and integer arithmetic.
func TestRES02_DocumentRules(t *testing.T) {
	t.Parallel()
	arrays := func(n int) string { return strings.Repeat("[", n) + strings.Repeat("]", n) } // [] is one level
	objects := func(n int) string { return strings.Repeat(`{"a":`, n-1) + "{}" + strings.Repeat("}", n-1) }
	cases := map[string]struct{ body, extract, want string }{ // want is empty for EXTRACTION_FAILED
		"last_duplicate_wins":     {`{"a":1,"b":0,"a":2,"a":{"c":3,"c":4}}`, "{a: .a}", `{"a":{"c":4}}`},
		"arrays_10000":            {arrays(10000), "{ok: true}", `{"ok":true}`},
		"arrays_10001":            {arrays(10001), "{ok: true}", ""},
		"objects_10000":           {objects(10000), "{ok: true}", `{"ok":true}`},
		"objects_10001":           {objects(10001), "{ok: true}", ""},
		"result_10000":            {objects(9999), "{a: .}", `{"a":` + objects(9999) + `}`},
		"result_10001":            {objects(10000), "{a: .}", ""},
		"result_arrays_10000":     {strings.Repeat("[", 9999) + "1" + strings.Repeat("]", 9999), "{a: .}", `{"a":` + strings.Repeat("[", 9999) + "1" + strings.Repeat("]", 9999) + `}`},
		"result_arrays_10001":     {arrays(10000), "{a: .}", ""},
		"arrays_10000_with_value": {strings.Repeat("[", 10000) + "1" + strings.Repeat("]", 10000), "{ok: true}", `{"ok":true}`},
		"integer_addition":        {`{"a":9007199254740993,"b":2}`, "{r: (.a + .b)}", `{"r":9007199254740995}`},
		"integer_subtraction":     {`{"a":-9007199254740993,"b":2}`, "{r: (.a - .b)}", `{"r":-9007199254740995}`},
		"integer_product":         {`{"a":9007199254740993,"b":1000001}`, "{r: (.a * .b)}", ""},
		"integer_beyond_int64":    {`{"a":9223372036854775807,"b":9223372036854775807}`, "{r: (.a + .b)}", `{"r":18446744073709551614}`},
		"integer_comparison":      {`{"a":9007199254740993,"b":9007199254740992}`, "{gt: (.a > .b), eq: (.a == .b)}", `{"eq":false,"gt":true}`},
	}
	// Do not trust mental arithmetic for the product.
	product := new(big.Int).Mul(big.NewInt(9007199254740993), big.NewInt(1000001))
	c := cases["integer_product"]
	c.want = `{"r":` + product.String() + `}`
	cases["integer_product"] = c

	bodies := map[string]string{}
	for name, c := range cases {
		bodies[name] = c.body
	}
	p := scripted(t, bodies, func(op M) { op["response"].(M)["extract"] = cases[op["id"].(string)].extract })
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			if r := p.get(t, "/"+name); c.want == "" {
				wantError(t, r, 502, "EXTRACTION_FAILED")
			} else {
				wantBody(t, r, c.want)
			}
		})
	}
}

// §7.3: a process left in the group after a normal end is stopped as well.
func TestCLI11_LeftoverAfterSuccessIsStopped(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := cliOp("run", "/run", d.exe, A{}, d.env(M{"leftover": true, "stdout": `{"ok":true}`}), nil)
	op["timeout"] = "60s"
	p := start(t, config(op), options{})
	r := p.get(t, "/run")
	wantBody(t, r, `{"ok":true}`)
	if r.took > 10*time.Second {
		t.Errorf("answered after %v, although stdout was closed at once", r.took)
	}
	if len(d.events(t, "grandchild")) != 1 {
		t.Fatal("the leftover process was not started")
	}
	wantGroupGone(t, d.only(t).Pgid, time.Second)
}

// §12: the error answers of every operation.
func TestAPI02_PublishedErrorAnswers(t *testing.T) {
	t.Parallel()
	codes := map[string][]string{
		"400": {"INVALID_INPUT"}, "401": {"UNAUTHORIZED"}, "403": {"FORBIDDEN"}, "500": {"INTERNAL_ERROR"},
		"502": {"UPSTREAM_UNREACHABLE", "UPSTREAM_ERROR", "EXECUTION_FAILED", "OUTPUT_LIMIT_EXCEEDED", "EXTRACTION_FAILED", "INVALID_OUTPUT"},
		"503": {"OVERLOADED"}, "504": {"EXECUTION_TIMEOUT"},
	}
	for name, auth := range map[string]any{"none": "none", "bearer": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}} {
		t.Run(name, func(t *testing.T) {
			cfg, _, _ := contractConfig(t)
			ops := append(cfg["operations"].(A), httpOp("no_input", "/no_input", deadBase, "/x", nil))
			cfg["operations"] = ops
			setPath(cfg, "server.auth", auth)
			code, out, errOut := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, cfg)))
			if code != 0 {
				t.Fatalf("exit code = %d\n%s", code, errOut)
			}
			doc := jsonDoc(t, []byte(out))
			want := []string{"200", "400", "403", "500", "502", "503", "504"}
			if name == "bearer" {
				want = append(want, "401")
			}
			slices.Sort(want)
			for _, o := range ops {
				path := o.(M)["route"].(M)["path"].(string)
				answers := doc["paths"].(M)[path].(M)["get"].(M)["responses"].(M)
				if got := names(answers); !slices.Equal(got, want) {
					t.Errorf("%s: statuses %v, want %v", path, got, want)
				}
				for status, a := range answers {
					answer := a.(M)
					if ref, ok := answer["$ref"].(string); ok {
						answer = resolve(t, doc, strings.TrimPrefix(ref, "#"))
					}
					text := fmt.Sprint(answer["description"])
					for s, list := range codes {
						for _, c := range list {
							if strings.Contains(text, c) != (s == status) {
								t.Errorf("%s %s: description %q, but %s belongs to %s", path, status, text, c, s)
							}
						}
					}
				}
			}
		})
	}
}

// §9: headers of 401 and 405.
func TestRES10_ErrorHeaders(t *testing.T) {
	t.Parallel()
	token := unique("tok-")
	p, _ := guarded(t, token)
	auth := []string{"Authorization", "Bearer " + token}
	for _, target := range []string{"/items/a1", "/none", "/openapi.json"} {
		if got := p.get(t, target).header.Values("WWW-Authenticate"); !slices.Equal(got, []string{"Bearer"}) {
			t.Errorf("%s: WWW-Authenticate = %q, want Bearer", target, got)
		}
	}
	for _, target := range []string{"/items/a1", "/run/a1", "/openapi.json"} {
		for _, method := range []string{"POST", "HEAD", "OPTIONS"} {
			r := p.do(t, request{method: method, target: target, headers: auth})
			if got := r.header.Values("Allow"); r.status != 405 || !slices.Equal(got, []string{"GET"}) {
				t.Errorf("%s %s = %d, Allow = %q, want 405 and GET", method, target, r.status, got)
			}
		}
	}
}

// §10.3: a managed secret in the generated document prevents the start.
func TestSEC03_SecretInDocumentIsRefused(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const in, out = "operations.0.input.properties.id", "operations.0.output.properties.a"
	base := func() M {
		c := config(cliOp("run_item", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(nil), idInput()))
		setPath(c, "operations.0.cli.env.K", M{"secret_env": "KEY"})
		setPath(c, in+".description", "plain")
		setPath(c, "operations.0.output", object(M{"a": M{"type": "string", "description": "plain", "enum": A{"x"}}}))
		return c
	}
	for kind, secret := range map[string]string{"plain": unique("sec-"), "escaped_in_json": unique(`s"<&>\`), "padded": unique("pad-") + "\n"} {
		core := strings.TrimSpace(secret)
		env := map[string]string{"KEY": secret}
		start(t, base(), options{env: env})
		for path, v := range map[string]any{
			"operations.0.description": "Uses " + core + " internally",
			in + ".description":        core,
			out + ".description":       core,
			out + ".enum":              A{"x", core},
		} {
			t.Run(kind+"_"+path, func(t *testing.T) {
				c := base()
				setPath(c, path, v)
				text, port := prepare(t, c)
				msg := refused(t, text, port, env)
				if strings.TrimSpace(msg) == "" {
					t.Error("no error message")
				}
				mustNotContain(t, "error output", msg, core, strings.Trim(mustJSON(core), `"`))
				// The structure alone is fine, because the secret is unknown.
				if code, _, _ := runCLI(t, nil, "validate", "-c", writeConfig(t, text)); code != 0 {
					t.Errorf("validate without the secret: exit code = %d, want 0", code)
				}
			})
		}
	}
}

// §13: such an error cannot name a place, so it names the cause: the OpenAPI
// document contains a secret. §15: --check-env knows the secrets as well, and
// a mistake in the configuration exits with 1.
func TestSEC03_LeakErrorNamesItsCause(t *testing.T) {
	t.Parallel()
	key := unique("key-")
	env := map[string]string{"KEY": key}
	base := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.http.credentials", M{"bearer": M{"secret_env": "KEY"}})
		return c
	}
	wantCause := func(t *testing.T, out string) {
		t.Helper()
		if low := strings.ToLower(out); !strings.Contains(low, "openapi") || !strings.Contains(low, "secret") && !strings.Contains(out, "秘密") {
			t.Errorf("the error does not say that the OpenAPI document contains a secret: %s", out)
		}
		mustNotContain(t, "error output", out, key)
	}
	good, port := prepare(t, base())
	startText(t, good, port, options{env: env})
	if code, _, errOut := runCLI(t, env, "validate", "-c", writeConfig(t, good), "--check-env"); code != 0 {
		t.Fatalf("validate --check-env without a leak: exit code = %d, want 0\n%s", code, errOut)
	}
	c := base()
	setPath(c, "operations.0.description", "Uses "+key)
	text, port := prepare(t, c)
	t.Run("serve", func(t *testing.T) { wantCause(t, refused(t, text, port, env)) })
	t.Run("check_env", func(t *testing.T) {
		code, out, errOut := runCLI(t, env, "validate", "-c", writeConfig(t, text), "--check-env")
		if code != 1 {
			t.Errorf("exit code = %d, want 1", code)
		}
		wantCause(t, out+errOut)
	})
}

// §10.3: a secret for a header must be sendable as it is. A CLI may need any.
func TestCFG13_HeaderSecretsAreSendable(t *testing.T) {
	t.Parallel()
	values := map[string]string{
		"inner_newline": "abcdefghij\nklm", "inner_control": "abcdefghij\x01klm", "delete": "abcdefghij\x7fklm", "inner_cr": "abcdefghij\rklm",
		"trailing_newline": "abcdefghijklm\n", "trailing_space": "abcdefghijklm ", "leading_space": " abcdefghijklm", "leading_tab": "\tabcdefghijklm",
	}
	for name, cred := range map[string]M{
		"bearer": {"bearer": M{"secret_env": "KEY"}}, "header": {"header": M{"name": "X-API-Key", "secret_env": "KEY"}},
	} {
		cfg := func() M { c := baseHTTP(); setPath(c, "operations.0.http.credentials", cred); return c }
		start(t, cfg(), options{env: map[string]string{"KEY": unique("key ")}}) // an inner space is fine
		for kind, v := range values {
			t.Run(name+"_"+kind, func(t *testing.T) {
				text, port := prepare(t, cfg())
				out := refused(t, text, port, map[string]string{"KEY": v})
				if !strings.Contains(out, "KEY") && !strings.Contains(out, "secret_env") {
					t.Errorf("error does not name the variable: %s", out)
				}
				mustNotContain(t, "error output", out, "abcdefghij")
			})
		}
	}
	for kind, v := range values {
		t.Run("cli_"+kind, func(t *testing.T) {
			d := newDummy(t, "tool")
			env := d.env(M{"stdout": "{}"})
			env["K"] = M{"secret_env": "KEY"}
			p := start(t, config(cliOp("run", "/run", d.exe, A{}, env, nil)), options{env: map[string]string{"KEY": v}})
			wantOK(t, p.get(t, "/run"))
			if got := d.only(t).Env; !slices.Contains(got, "K="+v) {
				t.Errorf("the child did not receive the secret unchanged: %q", got)
			}
		})
	}
}

// §14: problems below a request are logged with fixed words. Running out of
// file descriptors is one that can be caused from outside.
func TestSEC07_ConnectionProblemsHaveFixedWords(t *testing.T) {
	t.Parallel()
	cfg := baseHTTP()
	setPath(cfg, "operations.0.http.base_url", newUpstream(t, nil).URL)
	p := start(t, cfg, options{wrap: []string{"/bin/sh", "-c", `ulimit -n 24; exec "$@"`, "sh"}})
	p.startup(t) // naya listens slightly before it logs that it does
	before := len(p.logLines(t))
	var conns []net.Conn
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()
	for range 40 {
		c, err := net.DialTimeout("tcp", p.addr, 2*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
	}
	waitFor(t, 5*time.Second, "the problem is logged", func() bool { return len(p.logLines(t)) > before })
	words := map[string]bool{}
	for _, m := range p.logLines(t)[before:] {
		delete(m, "time")
		words[mustJSON(m)] = true
	}
	if len(words) != 1 {
		t.Errorf("the records differ: %v", words)
	}
	for w := range words {
		mustNotContain(t, "log record", strings.ToLower(w), "accept", "too many", "open files", fmt.Sprint(p.port), "retrying")
	}
	for _, c := range conns {
		c.Close()
	}
	waitFor(t, 10*time.Second, "naya serves again", func() bool {
		r, err := p.send(request{target: "/items/a1"})
		return err == nil && r.status == 200
	})
}

// startup returns the log record that naya writes when it listens.
func (p *proc) startup(t *testing.T) M {
	t.Helper()
	var found M
	waitFor(t, 3*time.Second, "the startup record", func() bool {
		for _, m := range p.logLines(t) {
			if _, ok := m["ambient_operations"]; ok {
				found = m
				return true
			}
		}
		return false
	})
	return found
}

// §7.3: the log says which executable each CLI operation uses, and nothing
// about how it is called.
func TestSEC07_StartupLogShowsCommands(t *testing.T) {
	t.Parallel()
	first, second := newDummy(t, "naya-first-tool"), newDummy(t, "naya-second-tool")
	env := func(d *dummy) M {
		e := d.env(nil)
		e["FIXED_VAR"] = M{"value": "fixed-env-value"}
		e["COPIED_VAR"] = M{"from_env": "SOURCE_VAR"}
		return e
	}
	secret := unique("key-")
	a := cliOp("cli_by_name", "/a/{id}", "naya-first-tool", A{"visible-argument", "--id={{id}}", M{"literal": "literal-argument"}}, env(first), idInput())
	a["cli"].(M)["credentials"] = "ambient"
	b := cliOp("cli_by_path", "/b", second.exe, A{"other-argument"}, env(second), nil)
	b["cli"].(M)["env"].(M)["KEY_VAR"] = M{"secret_env": "KEY"}
	p := start(t, config(a, httpOp("web", "/web", deadBase, "/x", nil), b),
		options{env: map[string]string{"PATH": first.dir + ":/usr/bin", "KEY": secret, "SOURCE_VAR": "copied-env-value"}})

	// The key is not specified; the association of ID and path is.
	record := p.startup(t)
	want := mustJSON(M{"cli_by_name": first.exe, "cli_by_path": second.exe})
	if !slices.ContainsFunc(names(record), func(k string) bool { return mustJSON(record[k]) == want }) {
		t.Errorf("startup record %s lacks %s", mustJSON(record), want)
	}
	mustNotContain(t, "startup log", p.stderr.String(), "visible-argument", "--id", "literal-argument", "other-argument",
		"fixed-env-value", "copied-env-value", secret, first.log, second.log)
}

// §7.3 with §10.3: even a path does not bring a managed secret into the log.
func TestSEC07_SecretInCommandPathIsNotLogged(t *testing.T) {
	t.Parallel()
	secret := unique("dir-")
	d := newDummy(t, "tool")
	dir := filepath.Join(d.dir, "x"+secret)
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "tool")
	if err := os.Link(dummyBin, exe); err != nil {
		t.Fatal(err)
	}
	env := d.env(M{"stdout": "{}"})
	env["K"] = M{"secret_env": "KEY"}
	p := start(t, config(cliOp("run", "/run", exe, A{}, env, nil)), options{debug: true, env: map[string]string{"KEY": secret}})
	// The operation is still listed, with something in place of the path.
	record := p.startup(t)
	if !slices.ContainsFunc(names(record), func(k string) bool {
		commands, _ := record[k].(M)
		shown, _ := commands["run"].(string)
		return shown != "" && shown != "tool" && !filepath.IsAbs(shown)
	}) {
		t.Errorf("startup record %s does not show that the path is withheld", mustJSON(record))
	}
	wantOK(t, p.get(t, "/run"))
	mustNotContain(t, "log", p.stderr.String()+p.stdout.String(), secret)
}

// §3.2, §7.2, §7.3: valid settings that are easy to refuse by mistake.
func TestCFG_ValidVariants(t *testing.T) {
	t.Parallel()
	t.Run("empty_host_with_bearer", func(t *testing.T) {
		token := unique("tok-")
		c := baseHTTP()
		setPath(c, "operations.0.http.base_url", newUpstream(t, nil).URL)
		setPath(c, "server", M{"listen": ":PORT", "auth": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}})
		p := start(t, c, options{env: map[string]string{"NAYA_TOKEN": token}})
		wantOK(t, p.do(t, request{target: "/items/a1", host: "any.example", headers: []string{"Authorization", "Bearer " + token}}))
	})
	t.Run("port_zero_is_logged", func(t *testing.T) {
		c := baseHTTP()
		setPath(c, "server.listen", "127.0.0.1:0")
		p := launch(t, toYAML(t, c), 0, options{})
		var ports []int
		waitFor(t, 10*time.Second, "naya listens", func() bool { ports = p.listenPorts(); return len(ports) == 1 })
		waitFor(t, 3*time.Second, "the real address is logged", func() bool {
			return strings.Contains(p.stderr.String(), fmt.Sprintf("127.0.0.1:%d", ports[0]))
		})
	})
	t.Run("http_path", func(t *testing.T) {
		u := newUpstream(t, nil)
		op := httpOp("get", "/get/{id}", u.URL, "/v1/{{id}}/", idInput())
		op["http"].(M)["query"] = M{"a b&c=d": "x"} // names are not restricted (§3.4)
		p := start(t, config(op, httpOp("encoded", "/encoded", u.URL, "/a%20b/c%2Fd", nil)), options{})
		wantOK(t, p.get(t, "/get/a1"))
		if got := u.last(t).uri; got != "/v1/a1/?a+b%26c%3Dd=x" && got != "/v1/a1/?a%20b%26c%3Dd=x" {
			t.Errorf("upstream URI = %s", got)
		}
		wantOK(t, p.get(t, "/encoded"))
		if got := u.last(t).uri; got != "/a%20b/c%2Fd" {
			t.Errorf("upstream URI = %s, want the path as written", got)
		}
	})
	for _, cred := range []string{"ambient", "explicit"} {
		t.Run("override_PATH_and_USER_"+cred, func(t *testing.T) {
			d := newDummy(t, "tool")
			env := d.env(M{"stdout": "{}"})
			env["PATH"], env["USER"] = M{"value": "/own/path"}, M{"value": "own-user"}
			op := cliOp("run", "/run", d.exe, A{}, env, nil)
			op["cli"].(M)["credentials"] = cred
			p := start(t, config(op), options{})
			wantOK(t, p.get(t, "/run"))
			got := d.only(t).Env
			for name, want := range map[string]string{"PATH": "/own/path", "USER": "own-user"} {
				var values []string
				for _, e := range got {
					if v, ok := strings.CutPrefix(e, name+"="); ok {
						values = append(values, v)
					}
				}
				if !slices.Equal(values, []string{want}) {
					t.Errorf("%s = %q, want %q once", name, values, want)
				}
			}
		})
	}
}

// §11: a caller that does not read keeps its slot, and only until it leaves.
func TestOPS01_UnreadAnswerKeepsItsSlot(t *testing.T) {
	t.Parallel()
	big := httpOp("big", "/big", newUpstream(t, body(strings.Repeat("a", 15<<20))).URL, "/x", nil)
	big["timeout"] = "60s"
	big["response"] = M{"format": "text", "extract": ".", "max_bytes": 16 << 20}
	big["output"] = M{"type": "string"}
	cfg := config(big, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil))
	setPath(cfg, "server.max_concurrency", 1)
	p := start(t, cfg, options{})
	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	if _, err := io.WriteString(conn, request{method: "GET", target: "/big", host: p.addr}.wire()); err != nil {
		t.Fatal(err)
	}
	// The first bytes prove that processing is over and writing has begun.
	conn.SetReadDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.ReadFull(conn, make([]byte, 12)); err != nil {
		t.Fatal(err)
	}
	for range 50 {
		wantError(t, p.get(t, "/other"), 503, "OVERLOADED")
	}
	conn.Close()
	waitFor(t, 5*time.Second, "the slot is free", func() bool { return p.get(t, "/other").status == 200 })
}
