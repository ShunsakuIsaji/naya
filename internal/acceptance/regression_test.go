package acceptance

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// ones returns a JSON array of ones that is exactly size or size-1 bytes long.
func ones(size int) string { return "[" + strings.Repeat("1,", (size-3)/2) + "1]" }

// SPEC §11: the deadline covers everything up to the finished response,
// including extraction and output validation.
func TestRES09_DeadlineCoversHeavyProcessing(t *testing.T) {
	t.Parallel()
	enum := A{}
	for i := range 99 {
		enum = append(enum, i+2)
	}
	enum = append(enum, 1)
	for _, c := range []struct {
		name, extract string
		size          int
		output        M
		check         func(t *testing.T, r *response, sent string)
	}{
		{"validation", ".", 1 << 20, M{"type": "array", "items": M{"type": "integer", "enum": enum}},
			func(t *testing.T, r *response, sent string) {
				if got := strings.Join(strings.Fields(string(r.body)), ""); got != sent {
					t.Errorf("the array changed: %d bytes, want %d", len(got), len(sent))
				}
			}},
		{"builtin", "sort | length", 16 << 20, integer(),
			func(t *testing.T, r *response, sent string) {
				wantBody(t, r, fmt.Sprint(strings.Count(sent, "1")))
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			sent := ones(c.size)
			op := httpOp("get", "/get", newUpstream(t, body(sent)).URL, "/x", nil)
			op["timeout"] = "1s"
			op["response"] = M{"format": "json", "extract": c.extract, "max_bytes": c.size}
			op["output"] = c.output
			p := start(t, config(op), options{})
			r := p.get(t, "/get")
			if r.took > 2*time.Second {
				t.Errorf("answered after %v, want at most 2s", r.took)
			}
			if r.status == 200 {
				c.check(t, r, sent)
			} else {
				wantError(t, r, 504, "EXECUTION_TIMEOUT")
			}
		})
	}
}

// established reports whether naya's side of a connection is still open. The
// client cannot tell without reading, which would defeat the test.
func established(t *testing.T, serverPort, clientPort int) bool {
	t.Helper()
	b, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		f := strings.Fields(line)
		if len(f) > 3 && strings.HasSuffix(f[1], fmt.Sprintf(":%04X", serverPort)) &&
			strings.HasSuffix(f[2], fmt.Sprintf(":%04X", clientPort)) && f[3] == "01" {
			return true
		}
	}
	return false
}

func TestOPS_ClientThatDoesNotReadIsDisconnected(t *testing.T) {
	t.Parallel()
	const size = 15 << 20
	u := newUpstream(t, body(strings.Repeat("a", size)))
	op := httpOp("get", "/get", u.URL, "/x", nil)
	op["timeout"] = "60s"
	op["response"] = M{"format": "text", "extract": ".", "max_bytes": 16 << 20}
	op["output"] = M{"type": "string"}
	p := start(t, config(op, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil)), options{})

	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.(*net.TCPConn).SetReadBuffer(4096)
	if _, err := io.WriteString(conn, request{method: "GET", target: "/get", host: p.addr}.wire()); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the operation has run", func() bool { return u.count() == 1 })
	clientPort := conn.LocalAddr().(*net.TCPAddr).Port
	if !established(t, p.port, clientPort) {
		t.Fatal("the connection is not visible before the check")
	}
	waitFor(t, 16*time.Second, "the stalled connection is closed", func() bool { return !established(t, p.port, clientPort) })
	conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	if n, _ := io.Copy(io.Discard, conn); n >= size {
		t.Errorf("read %d bytes: the response was complete, so nothing stalled", n)
	}
	wantOK(t, p.get(t, "/other"))
}

func TestRES06_EmptyHTTPTextIsNotData(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/s204":
			w.WriteHeader(204)
		case "/s200":
			w.WriteHeader(200)
		default:
			io.WriteString(w, "x")
		}
	})
	var ops []M
	for _, id := range []string{"s200", "s204", "data"} {
		op := httpOp(id, "/"+id, u.URL, "/"+id, nil)
		op["response"] = M{"format": "text", "extract": "{t: .}"}
		ops = append(ops, op)
	}
	p := start(t, config(ops...), options{})
	for _, id := range []string{"s200", "s204"} {
		t.Run(id, func(t *testing.T) { wantError(t, p.get(t, "/"+id), 502, "EXTRACTION_FAILED") })
	}
	wantBody(t, p.get(t, "/data"), `{"t":"x"}`)
}

func TestCFG08_PlaceholdersOutsideExecutors(t *testing.T) {
	t.Parallel()
	const in, out = "operations.0.input.properties.id", "operations.0.output"
	base := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.response.extract", `{a: "id"}`)
		setPath(c, in+".description", "plain")
		setPath(c, out, object(M{"a": M{"type": "string", "enum": A{"id"}}}))
		return c
	}
	runBad(t, nil, []badCase{
		{name: "extract", base: base, break_: set("operations.0.response.extract", `{a: "{{id}}"}`), words: []string{"extract"}},
		{name: "description", base: base, break_: set("operations.0.description", "Get {{id}}"), words: []string{"description"}},
		{name: "input_schema_description", base: base, break_: set(in+".description", "The {{id}}"), words: []string{"description|input"}},
		{name: "output_schema_enum", base: base, break_: set(out+".properties.a.enum", A{"id", "{{id}}"}), words: []string{"enum|output"}},
	})
}

func TestCFG_UnsatisfiableConstraints(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const v, o = "operations.0.input.properties.v", "operations.0.output.properties."
	cli := func(s M) func() M {
		return func() M { return config(echoOp(d, "run", A{"{{v}}"}, M{"v": s})) }
	}
	clone := func(s M) M {
		c := M{}
		for k, x := range s {
			c[k] = x
		}
		return c
	}
	text := M{"type": "string", "pattern": "^.+$", "minLength": 3, "maxLength": 3}
	fixed := M{"type": "string", "pattern": "^.+$", "maxLength": 9, "const": "x"}
	output := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.output", object(M{
			"s": M{"type": "string", "minLength": 3, "maxLength": 3}, "n": M{"type": "integer", "minimum": 3, "maximum": 3},
			"l": M{"type": "array", "items": integer(), "minItems": 3, "maxItems": 3},
		}))
		return c
	}
	runBad(t, nil, []badCase{
		{name: "input_length", base: func() M { return cli(clone(text))() }, break_: set(v+".minLength", 4), words: []string{"minLength|maxLength"}},
		{name: "input_range", base: func() M { return cli(M{"type": "integer", "minimum": 3, "maximum": 3})() }, break_: set(v+".minimum", 4), words: []string{"minimum|maximum"}},
		{name: "const_at_argument_head", base: func() M { return cli(clone(fixed))() }, break_: set(v+".const", "-x"), words: []string{"const"}},
		{name: "output_length", base: output, break_: set(o+"s.minLength", 4), words: []string{"minLength|maxLength"}},
		{name: "output_range", base: output, break_: set(o+"n.minimum", 4), words: []string{"minimum|maximum"}},
		{name: "output_items", base: output, break_: set(o+"l.minItems", 4), words: []string{"minItems|maxItems"}},
	})
}

func TestSEC02_SecretWithTrailingNewline(t *testing.T) {
	t.Parallel()
	for name, end := range map[string]string{"lf": "\n", "crlf": "\r\n"} {
		t.Run(name, func(t *testing.T) {
			secret := unique("key-")
			d := newDummy(t, "tool")
			op := func(id, out string) M {
				env := d.env(M{"stdout": mustJSON(M{"v": out})})
				env["K"] = M{"secret_env": "KEY"}
				return cliOp(id, "/"+id, d.exe, A{}, env, nil)
			}
			p := start(t, config(op("leak", "is "+secret+" ok"), op("clean", "fine")), options{env: map[string]string{"KEY": secret + end}})
			r := p.get(t, "/leak")
			wantError(t, r, 502, "INVALID_OUTPUT")
			mustNotContain(t, "response", r.all(), secret)
			wantBody(t, p.get(t, "/clean"), `{"v":"fine"}`)
			mustNotContain(t, "log", p.stderr.String(), secret)
		})
	}
}

func TestCFG13_BlankSecretIsRefused(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	child := baseCLI(d)()
	setPath(child, "operations.0.cli.env.K", M{"secret_env": "KEY"})
	server := baseHTTP()
	setPath(server, "server.auth", M{"bearer": M{"secret_env": "KEY"}})
	for place, cfg := range map[string]M{"cli_env": child, "server_auth": server} {
		start(t, cfg, options{env: map[string]string{"KEY": unique("key-")}})
		for name, blank := range map[string]string{
			"spaces": strings.Repeat(" ", 20), "newlines": strings.Repeat("\n", 20), "mixed": strings.Repeat(" \t\r\n", 5),
		} {
			t.Run(place+"_"+name, func(t *testing.T) {
				port := freePort(t)
				setPath(cfg, "server.listen", addrOf(port))
				out := refused(t, toYAML(t, cfg), port, map[string]string{"KEY": blank})
				if !strings.Contains(out, "KEY") && !strings.Contains(out, "secret_env") {
					t.Errorf("error does not name the variable: %s", out)
				}
			})
		}
	}
}

func TestOPS_ServesAfterLogReaderIsGone(t *testing.T) {
	t.Parallel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	d := newDummy(t, "tool")
	u := newUpstream(t, nil)
	p := start(t, config(
		httpOp("get", "/get", u.URL, "/x", nil),
		cliOp("fail", "/fail", d.exe, A{}, d.env(M{"stderr": "x", "exit": 1}), nil),
	), options{stderr: w, debug: true})
	w.Close()
	wantOK(t, p.get(t, "/get"))
	r.Close() // from now on, every log write fails with EPIPE
	for range 5 {
		wantOK(t, p.get(t, "/get"))
		wantError(t, p.get(t, "/fail"), 502, "EXECUTION_FAILED")
	}
	if !p.running() {
		t.Error("naya exited")
	}
}

// A client that waits for each answer uses one slot at a time, so it must never
// be refused. The failure is a race, hence the number of requests.
func TestOPS01_SlotIsFreeOnceTheAnswerArrives(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	u := newUpstream(t, nil)
	cfg := config(httpOp("get", "/get", u.URL, "/x", nil), cliOp("run", "/run", d.exe, A{}, d.env(M{"stdout": "{}"}), nil))
	setPath(cfg, "server.max_concurrency", 1)
	p := start(t, cfg, options{})
	for target, n := range map[string]int{"/get": 1000, "/run": 200} {
		refused := 0
		for range n {
			if r := p.get(t, target); r.status == 503 {
				refused++
			} else {
				wantOK(t, r)
			}
		}
		if refused > 0 {
			t.Errorf("%s: %d of %d sequential requests were OVERLOADED, want 0", target, refused, n)
		}
	}
}

// SPEC §7.1 read strictly: "{{" outside {literal: ...} is refused in any shape
// and at any place.
func TestCFG08_AnyDoubleBraceIsRefused(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const web, child, in, out = "operations.0.", "operations.1.", "operations.0.input.properties.id", "operations.0.output"
	base := func() M {
		h := httpOp("get_item", "/items/{id}", deadBase, "/v1/{{id}}", idInput())
		h["http"].(M)["headers"] = M{"X-Fixed": "fixed"}
		h["http"].(M)["query"] = M{"q": "{{id}}"}
		h["response"].(M)["extract"] = `{a: "id"}`
		h["output"] = object(M{"a": M{"type": "string", "description": "d", "enum": A{"id"}}, "c": M{"type": "string", "const": "x"}, "p": M{"type": "string", "pattern": "^x$"}})
		env := d.env(nil)
		env["EXTRA"] = M{"value": "fixed"}
		c := cliOp("run_item", "/run/{id}", d.exe, A{"--id={{id}}", M{"literal": "{{ .Names }}"}, "fixed"}, env, idInput())
		return config(h, c)
	}
	var cases []badCase
	for form, text := range map[string]string{"spaced": "{{ .Names }}", "unclosed": "{{", "dotted": "{{.id}}", "defined": "{{id}}"} {
		add := func(name string, op int, break_ func(M)) {
			cases = append(cases, badCase{name: name + "_" + form, base: base, op: op, break_: break_})
		}
		add("description", 0, set(web+"description", "Get "+text))
		add("extract_string", 0, set(web+"response.extract", `{a: "`+text+`"}`))
		add("input_description", 0, set(in+".description", text))
		add("output_description", 0, set(out+".properties.a.description", text))
		add("output_enum", 0, set(out+".properties.a.enum", A{"id", text}))
		add("output_const", 0, set(out+".properties.c.const", text))
		add("output_pattern", 0, set(out+".properties.p.pattern", "^["+text+"]$"))
		add("output_property_name", 0, set(out+".properties."+strings.ReplaceAll(text, ".", "_"), M{"type": "string"}))
		add("header_value", 0, set(web+"http.headers.X-Fixed", text))
		add("header_name", 0, set(web+"http.headers.X-"+strings.ReplaceAll(text, ".", "_"), "x"))
		add("base_url", 0, set(web+"http.base_url", "http://"+text))
		add("query_name", 0, set(web+"http.query."+strings.ReplaceAll(text, ".", "_"), "x"))
		add("route", 0, set(web+"route.path", "/items/{id}/"+text))
		add("env_value", 1, set(child+"cli.env.EXTRA.value", text))
		add("env_from", 1, set(child+"cli.env.EXTRA", M{"from_env": text}))
		add("env_name", 1, set(child+"cli.env.A"+strings.ReplaceAll(text, ".", "_"), M{"value": "x"}))
		if form != "defined" { // {{id}} is right in these places
			add("args", 1, set(child+"cli.args.2", text))
			add("query_value", 0, set(web+"http.query.q", "{{id}}"+text))
			add("http_path", 0, set(web+"http.path", "/v1/{{id}}/"+text))
		}
	}
	runBad(t, nil, cases)
}

func TestCFG13_SurroundingBlanksDoNotCount(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	child := func() M {
		c := baseCLI(d)()
		setPath(c, "operations.0.cli.env.K", M{"secret_env": "KEY"})
		return c
	}
	bearer := func() M {
		c := baseHTTP()
		setPath(c, "operations.0.http.credentials", M{"bearer": M{"secret_env": "KEY"}})
		return c
	}
	server := func() M {
		c := baseHTTP()
		setPath(c, "server.auth", M{"bearer": M{"secret_env": "KEY"}})
		return c
	}
	for _, c := range []struct {
		name string
		cfg  func() M
		min  int
	}{{"cli_env", child, 8}, {"http_bearer", bearer, 8}, {"server_auth", server, 16}} {
		core := unique("Qx")[:c.min-1] // one byte short of the minimum
		start(t, c.cfg(), options{env: map[string]string{"KEY": core + "z"}})
		for name, v := range map[string]string{
			"trailing_newlines": core + "\n\n\n", "leading_spaces": "   " + core, "both": " \t" + core + "\r\n",
		} {
			t.Run(c.name+"_"+name, func(t *testing.T) {
				text, port := prepare(t, c.cfg())
				out := refused(t, text, port, map[string]string{"KEY": v})
				if !strings.Contains(out, "KEY") && !strings.Contains(out, "secret_env") {
					t.Errorf("error does not name the variable: %s", out)
				}
				mustNotContain(t, "error output", out, core)
			})
		}
	}
}

// In absolute form (RFC 9112 §3.2.2) the authority of the target replaces the
// Host header, so it must pass the same check.
func TestACC04_INP_AbsoluteFormTargets(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	p := start(t, config(httpOp("get_item", "/items/{id}", u.URL, "/v1/{{id}}", idInput())), options{})
	port := p.addr[strings.LastIndexByte(p.addr, ':'):]
	self := "http://" + p.addr
	for _, target := range []string{
		"http://evil.example/items/a1", "http://evil.example" + port + "/items/a1", "http://127.0.0.1/items/a1", "http://127.0.0.1:1/items/a1",
		"http://" + p.addr + "@evil.example/items/a1", "http://evil.example/openapi.json", "http://127.0.0.1.evil.example" + port + "/items/a1",
	} {
		t.Run(target, func(t *testing.T) { wantError(t, p.get(t, target), 403, "FORBIDDEN") })
	}
	for target, status := range map[string]int{
		"/items/A1": 400, "/items/a%2Fb": 400, "/items/..": 400, "/items/a1?x=1": 400, "/items/a1?%zz": 400,
		"//items/a1": 404, "/x/../items/a1": 404, "/items/a1/": 404, "/none": 404,
	} {
		t.Run("self"+target, func(t *testing.T) {
			wantError(t, p.get(t, self+target), status, map[int]string{400: "INVALID_INPUT", 404: "OPERATION_NOT_FOUND"}[status])
		})
	}
	if u.count() != 0 {
		t.Fatalf("upstream received %d requests, want 0", u.count())
	}
	wantOK(t, p.get(t, self+"/items/a1"))
	if got := u.last(t); u.count() != 1 || got.uri != "/v1/a1" || "http://"+got.host != u.URL {
		t.Errorf("upstream received %d requests, last %s at %s", u.count(), got.uri, got.host)
	}
}
