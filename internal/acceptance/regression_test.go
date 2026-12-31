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
