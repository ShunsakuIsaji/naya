package acceptance

import (
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"
)

// scripted serves bodies by path name and exposes GET /<name> for each.
func scripted(t *testing.T, bodies map[string]string, tune func(M)) *proc {
	t.Helper()
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, bodies[strings.TrimPrefix(r.URL.Path, "/")])
	})
	var ops []M
	for name := range bodies {
		op := httpOp(name, "/"+name, u.URL, "/"+name, nil)
		tune(op)
		ops = append(ops, op)
	}
	return start(t, config(ops...), options{})
}

func TestRES01_OnlyExtractedFields(t *testing.T) {
	t.Parallel()
	p := scripted(t, map[string]string{"get": `{"data":{"id":"a","status":"up","internal":"HIDDEN1"},"debug":"HIDDEN2"}`}, func(op M) {
		op["response"] = M{"format": "json", "extract": ".data | {id, status}"}
		op["output"] = object(M{"id": M{"type": "string"}, "status": M{"type": "string"}})
	})
	r := p.get(t, "/get")
	wantBody(t, r, `{"id":"a","status":"up"}`)
	mustNotContain(t, "response", r.all(), "HIDDEN", "internal", "debug")
}

func TestRES02_ExtractionFailures(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{
		"invalid": `{"v":`, "not_json": `hello`, "two_documents": `[{}] [{}]`, "trailing_garbage": `[{}] x`,
		"no_result": `[]`, "two_results": `[{},{}]`, "runtime_error": `5`, "empty_body": ``, "good": `[{"v":1}]`,
	}
	extract := func(op M) { op["response"].(M)["extract"] = ".[]" }
	p := scripted(t, bodies, extract)

	d := newDummy(t, "tool")
	var ops []M
	for name, b := range bodies {
		op := cliOp(name, "/"+name, d.exe, A{}, d.env(M{"stdout": b}), nil)
		extract(op)
		ops = append(ops, op)
	}
	c := start(t, config(ops...), options{})
	for name := range bodies {
		for kind, p := range map[string]*proc{"http": p, "cli": c} {
			t.Run(kind+"_"+name, func(t *testing.T) {
				if name == "good" {
					wantBody(t, p.get(t, "/good"), `{"v":1}`)
					return
				}
				wantError(t, p.get(t, "/"+name), 502, "EXTRACTION_FAILED")
			})
		}
	}
	t.Run("explicit_error", func(t *testing.T) {
		p := scripted(t, map[string]string{"get": `{}`}, func(op M) { op["response"].(M)["extract"] = `error("x")` })
		wantError(t, p.get(t, "/get"), 502, "EXTRACTION_FAILED")
	})
}

func TestRES03_OutputContractViolations(t *testing.T) {
	t.Parallel()
	p := scripted(t, map[string]string{
		"missing":       `{"name":"PARTIAL"}`,
		"wrong_type":    `{"name":"PARTIAL","n":"1"}`,
		"not_integer":   `{"name":"PARTIAL","n":1.5}`,
		"extra":         `{"name":"PARTIAL","n":1,"more":"PARTIAL"}`,
		"null_value":    `{"name":null,"n":1}`,
		"too_long":      `{"name":"PARTIALPARTIAL","n":1}`,
		"out_of_range":  `{"name":"PARTIAL","n":11}`,
		"nested":        `{"name":"PARTIAL","n":1,"list":["a",1]}`,
		"list_too_long": `{"name":"PARTIAL","n":1,"list":["a","b","c"]}`,
		"other_root":    `["PARTIAL"]`,
		"null_root":     `null`,
		"good":          `{"name":"PARTIAL","n":1,"list":["a"]}`,
	}, func(op M) {
		s := object(M{
			"name": M{"type": "string", "maxLength": 10},
			"n":    M{"type": "integer", "maximum": 10},
			"list": M{"type": "array", "maxItems": 2, "items": M{"type": "string"}},
		})
		s["required"] = A{"name", "n"}
		op["output"] = s
	})
	wantBody(t, p.get(t, "/good"), `{"name":"PARTIAL","n":1,"list":["a"]}`)
	for _, name := range []string{"missing", "wrong_type", "not_integer", "extra", "null_value", "too_long", "out_of_range", "nested", "list_too_long", "other_root", "null_root"} {
		t.Run(name, func(t *testing.T) {
			r := p.get(t, "/"+name)
			wantError(t, r, 502, "INVALID_OUTPUT")
			mustNotContain(t, "response", r.all(), "PARTIAL")
		})
	}
}

// deviceLogs runs SPEC §3.1 unmodified except for the port, with a dummy `aws`.
func deviceLogs(t *testing.T, stdout string) (*response, *dummy) {
	t.Helper()
	aws := newDummy(t, "aws")
	if err := os.WriteFile(aws.exe+".json", []byte(aws.behavior(M{"stdout": stdout})), 0o600); err != nil {
		t.Fatal(err)
	}
	port := freePort(t)
	text := strings.Replace(specExample(t), "127.0.0.1:8080", addrOf(port), 1)
	p := startText(t, text, port, options{env: map[string]string{"PATH": aws.dir, "DEVICE_API_TOKEN": unique("tok-")}})
	return p.get(t, "/devices/dev-1/logs"), aws
}

func TestRES04_EmptyListIsSuccess(t *testing.T) {
	t.Parallel()
	r, aws := deviceLogs(t, `{"KeyCount":0,"IsTruncated":false}`)
	wantBody(t, r, `{"items":[],"truncated":false}`)
	wantArgs(t, aws, "--profile", "naya-readonly", "s3api", "list-objects-v2", "--no-paginate",
		"--bucket", "example-device-logs", "--prefix", "devices/dev-1/", "--output", "json")
	t.Run("non_empty", func(t *testing.T) {
		r, _ := deviceLogs(t, `{"KeyCount":1,"IsTruncated":true,"Contents":[{"Key":"k","LastModified":"t","Size":1}]}`)
		wantBody(t, r, `{"items":[{"Key":"k","LastModified":"t"}],"truncated":true}`)
	})
}

func TestRES05_FailuresAreNotEmptyLists(t *testing.T) {
	t.Parallel()
	for _, out := range []string{`{}`, `null`, `{"Error":{"Code":"AccessDenied"}}`} {
		t.Run(out, func(t *testing.T) {
			t.Parallel()
			r, aws := deviceLogs(t, out)
			// .Contents is null in all three, and jq cannot iterate over null.
			wantError(t, r, 502, "EXTRACTION_FAILED")
			aws.only(t)
		})
	}
}

func TestRES06_EmptyStdout(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(id string, allow bool, b M) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(b), nil)
		o["response"] = M{"format": "json", "extract": "{found: (. != null)}"}
		if allow {
			o["response"].(M)["on_empty_stdout"] = nil // YAML `on_empty_stdout: null`, as written in SPEC §8.1
		}
		return o
	}
	p := start(t, config(
		op("default", false, nil), op("allowed", true, nil),
		op("allowed_with_data", true, M{"stdout": `{"a":1}`}), op("allowed_but_failed", true, M{"exit": 1}),
	), options{})
	wantError(t, p.get(t, "/default"), 502, "EXTRACTION_FAILED")
	wantBody(t, p.get(t, "/allowed"), `{"found":false}`)
	wantBody(t, p.get(t, "/allowed_with_data"), `{"found":true}`)
	wantDetail(t, wantError(t, p.get(t, "/allowed_but_failed"), 502, "EXECUTION_FAILED"), "exit_code", "1")

	t.Run("cli_only", func(t *testing.T) {
		runBad(t, nil, []badCase{{name: "http", base: baseHTTP, break_: set("operations.0.response.on_empty_stdout", nil), words: []string{"on_empty_stdout"}}})
	})
}

func TestRES07_IntegersKeepPrecision(t *testing.T) {
	t.Parallel()
	p := scripted(t, map[string]string{
		"safe_plus_two": `{"n":9007199254740993}`,
		"negative":      `{"n":-9007199254740993}`,
		"int64_max":     `{"n":9223372036854775807}`,
		"beyond_int64":  `{"n":123456789012345678901234567890}`,
	}, func(op M) {
		op["response"].(M)["extract"] = "{n: .n}"
		op["output"] = object(M{"n": integer()})
	})
	for name, want := range map[string]string{
		"safe_plus_two": "9007199254740993", "negative": "-9007199254740993",
		"int64_max": "9223372036854775807", "beyond_int64": "123456789012345678901234567890",
	} {
		t.Run(name, func(t *testing.T) { wantBody(t, p.get(t, "/"+name), `{"n":`+want+`}`) })
	}
}

func TestRES08_TextFormat(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	raw := map[string]string{
		"text": "line 1\nline 2 é\n", "json_like": `{"a":1}`, "invalid": "ok \xff\xfe", "truncated_rune": "ok \xe3\x81",
	}
	var ops []M
	for id, s := range raw {
		op := cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stdout_b64": base64.StdEncoding.EncodeToString([]byte(s))}), nil)
		op["response"] = M{"format": "text", "extract": "{t: ., type: type}"}
		ops = append(ops, op)
	}
	c := start(t, config(ops...), options{})
	h := scripted(t, raw, func(op M) { op["response"] = M{"format": "text", "extract": "{t: ., type: type}"} })
	for kind, p := range map[string]*proc{"cli": c, "http": h} {
		t.Run(kind, func(t *testing.T) {
			for _, id := range []string{"text", "json_like"} {
				wantBody(t, p.get(t, "/"+id), mustJSON(M{"t": raw[id], "type": "string"}))
			}
			for _, id := range []string{"invalid", "truncated_rune"} {
				wantError(t, p.get(t, "/"+id), 502, "EXTRACTION_FAILED")
			}
		})
	}
}

// The input is checked even if the result would not contain the bad text.
func TestRES08_InvalidUTF8IsRejectedBeforeExtraction(t *testing.T) {
	t.Parallel()
	raw := map[string]string{"valid": "abc", "invalid": "ab\xff", "surrogate": "a\xed\xa0\x80", "overlong": "a\xc0\xaf"}
	response := func() M { return M{"format": "text", "extract": "{n: length}"} }
	d := newDummy(t, "tool")
	var ops []M
	for id, s := range raw {
		op := cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stdout_b64": base64.StdEncoding.EncodeToString([]byte(s))}), nil)
		op["response"] = response()
		ops = append(ops, op)
	}
	for kind, p := range map[string]*proc{
		"cli": start(t, config(ops...), options{}), "http": scripted(t, raw, func(op M) { op["response"] = response() }),
	} {
		t.Run(kind, func(t *testing.T) {
			wantBody(t, p.get(t, "/valid"), `{"n":3}`)
			for _, id := range []string{"invalid", "surrogate", "overlong"} {
				wantError(t, p.get(t, "/"+id), 502, "EXTRACTION_FAILED")
			}
		})
	}
}

func TestRES09_EndlessExtraction(t *testing.T) {
	t.Parallel()
	for name, expr := range map[string]string{
		"recursion": "def f: f; f", "until": "until(false; .)", "no_output": "repeat(.) | empty", "last": "last(repeat(1))",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := scripted(t, map[string]string{"get": `{}`}, func(op M) {
				op["timeout"] = "1s"
				op["response"].(M)["extract"] = expr
			})
			r := p.get(t, "/get")
			wantError(t, r, 504, "EXECUTION_TIMEOUT")
			if r.took > 2*time.Second {
				t.Errorf("answered after %v, want at most 2s", r.took)
			}
		})
	}
}

// ---- every error code, shared by RES-10, SEC-01 and SEC-07 ----

type scenario struct {
	name, op, code string // op is empty when no operation was selected
	status         int
	detail, value  string
	run            func(t *testing.T) *response
}

type errorWorld struct {
	p         *proc
	d         *dummy
	auth      []string
	secrets   []string
	scenarios []scenario // everything except INTERNAL_ERROR (SEC-06), plus success
}

func newErrorWorld(t *testing.T, debug bool) *errorWorld {
	t.Helper()
	token, bearer, key, cliKey := unique("srv-"), unique("up-"), unique("hdr-"), unique("cli-")
	w := &errorWorld{d: newDummy(t, "tool"), auth: []string{"Authorization", "Bearer " + token}, secrets: []string{token, bearer, key, cliKey}}

	// Every upstream answer reflects the received credentials somewhere.
	u := newUpstream(t, func(rw http.ResponseWriter, r *http.Request) {
		got := r.Header.Get("Authorization") + " " + r.Header.Get("X-API-Key")
		rw.Header().Set("X-Reflected", got)
		switch r.URL.Path {
		case "/ok":
			io.WriteString(rw, mustJSON(M{"v": "fine", "unused": got}))
		case "/fail":
			rw.WriteHeader(404)
			io.WriteString(rw, mustJSON(M{"error": got}))
		case "/badjson":
			io.WriteString(rw, "<"+got)
		case "/badout":
			io.WriteString(rw, mustJSON(M{"v": A{got}}))
		}
	})
	extract := func(op M) M {
		op["response"].(M)["extract"] = "{v: .v}"
		op["output"] = object(M{"v": M{"type": "string"}})
		return op
	}
	viaHTTP := func(id, base string, cred M) M {
		op := httpOp(id, "/"+id, base, "/"+id, nil)
		op["http"].(M)["credentials"] = cred
		return extract(op)
	}
	b := M{"bearer": M{"secret_env": "UP_BEARER"}}
	h := M{"header": M{"name": "X-API-Key", "secret_env": "UP_KEY"}}
	viaCLI := func(id string, behavior M) M {
		behavior["stderr_env"] = "KEY"
		env := w.d.env(behavior)
		env["KEY"] = M{"secret_env": "CLI_KEY"}
		return extract(cliOp(id, "/"+id, w.d.exe, A{}, env, nil))
	}
	gate := w.d.path("gate")
	hang := viaCLI("hang", M{"hang": true})
	hang["timeout"] = "500ms"
	big := viaCLI("big", M{"stdout_bytes": 100_000})
	big["response"].(M)["max_bytes"] = 1000
	item := viaHTTP("ok", u.URL, b)
	item["id"], item["route"] = "item", M{"method": "GET", "path": "/item/{id}"}
	item["input"] = input(idInput())
	item["http"].(M)["path"] = "/{{id}}"

	cfg := config(
		viaHTTP("ok", u.URL, b), item, viaHTTP("fail", u.URL, h), viaHTTP("badjson", u.URL, b), viaHTTP("badout", u.URL, h),
		viaHTTP("unreachable", deadBaseWith(deadPort(t)), b),
		viaCLI("cli_ok", M{"stdout": `{"v":"fine"}`}), viaCLI("cli_fail", M{"stdout": `{"v":"x"}`, "exit": 3}),
		viaCLI("cli_badjson", M{"stdout_env": "KEY", "stdout": "x"}), viaCLI("cli_reflect", M{"stdout_env": "KEY"}),
		hang, big, viaCLI("gate", M{"wait_file": gate, "stdout": `{"v":"fine"}`}))
	setPath(cfg, "server", M{"auth": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}, "max_concurrency": 1})
	w.p = start(t, cfg, options{debug: debug, env: map[string]string{"NAYA_TOKEN": token, "UP_BEARER": bearer, "UP_KEY": key, "CLI_KEY": cliKey}})

	get := func(target string, extra ...string) func(*testing.T) *response {
		return func(t *testing.T) *response { t.Helper(); return w.p.get(t, target, append(extra, w.auth...)...) }
	}
	w.scenarios = []scenario{
		{name: "success_http", op: "ok", status: 200, run: get("/ok")},
		{name: "success_cli", op: "cli_ok", status: 200, run: get("/cli_ok")},
		{name: "invalid_input", op: "item", code: "INVALID_INPUT", status: 400, run: get("/item/BAD")},
		{name: "unauthorized", code: "UNAUTHORIZED", status: 401, run: func(t *testing.T) *response {
			return w.p.get(t, "/ok", "Authorization", "Bearer "+unique("bad-"))
		}},
		{name: "forbidden", code: "FORBIDDEN", status: 403, run: get("/ok", "Origin", "https://evil.example")},
		{name: "not_found", code: "OPERATION_NOT_FOUND", status: 404, run: get("/no/such")},
		{name: "not_found_with_secret_in_url", code: "OPERATION_NOT_FOUND", status: 404, run: get("/no/such/" + token + "?q=" + bearer)},
		{name: "method", code: "METHOD_NOT_ALLOWED", status: 405, run: func(t *testing.T) *response {
			return w.p.do(t, request{method: "POST", target: "/ok", headers: w.auth})
		}},
		{name: "unreachable", op: "unreachable", code: "UPSTREAM_UNREACHABLE", status: 502, run: get("/unreachable")},
		{name: "upstream_error", op: "fail", code: "UPSTREAM_ERROR", status: 502, detail: "upstream_status", value: "404", run: get("/fail")},
		{name: "execution_failed", op: "cli_fail", code: "EXECUTION_FAILED", status: 502, detail: "exit_code", value: "3", run: get("/cli_fail")},
		{name: "output_limit", op: "big", code: "OUTPUT_LIMIT_EXCEEDED", status: 502, run: get("/big")},
		{name: "extraction_http", op: "badjson", code: "EXTRACTION_FAILED", status: 502, run: get("/badjson")},
		{name: "extraction_cli", op: "cli_badjson", code: "EXTRACTION_FAILED", status: 502, run: get("/cli_badjson")},
		{name: "invalid_output", op: "badout", code: "INVALID_OUTPUT", status: 502, run: get("/badout")},
		{name: "reflected_secret", op: "cli_reflect", code: "INVALID_OUTPUT", status: 502, run: get("/cli_reflect")},
		{name: "timeout", op: "hang", code: "EXECUTION_TIMEOUT", status: 504, run: get("/hang")},
		{name: "overloaded", op: "ok", code: "OVERLOADED", status: 503, run: func(t *testing.T) *response {
			n := len(w.d.starts(t))
			q := w.p.async(request{target: "/gate", headers: w.auth})
			w.d.waitStarts(t, n+1)
			r := w.p.get(t, "/ok", w.auth...)
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			wantOK(t, q.wait(t))
			return r
		}},
	}
	return w
}

func (s scenario) check(t *testing.T, r *response) {
	t.Helper()
	if s.status == 200 {
		wantBody(t, r, `{"v":"fine"}`)
		return
	}
	e := wantError(t, r, s.status, s.code)
	if s.detail != "" {
		wantDetail(t, e, s.detail, s.value)
	}
}

func TestRES10_ErrorTable(t *testing.T) {
	t.Parallel()
	w := newErrorWorld(t, false)
	messages := map[string]string{}
	for _, s := range w.scenarios {
		t.Run(s.name, func(t *testing.T) {
			r := s.run(t)
			s.check(t, r)
			if s.status == 200 {
				return
			}
			// `message` is a fixed text: the same code always has the same one.
			m := wantError(t, r, s.status, s.code).Message
			if prev, ok := messages[s.code]; ok && prev != m {
				t.Errorf("message of %s varies: %q and %q", s.code, prev, m)
			}
			messages[s.code] = m
		})
	}
}

// SPEC §9: `message` is a fixed text. What differs between two failures of the
// same code is in `details`, if anywhere.
func TestRES10_MessageDependsOnlyOnCode(t *testing.T) {
	t.Parallel()
	same := func(t *testing.T, code string, errs map[string]apiError) {
		t.Helper()
		byMessage := map[string][]string{}
		for name, e := range errs {
			byMessage[e.Message] = append(byMessage[e.Message], name)
		}
		if len(byMessage) != 1 {
			t.Errorf("message of %s varies: %s", code, mustJSON(byMessage))
		}
	}
	t.Run("INVALID_INPUT", func(t *testing.T) {
		t.Parallel()
		w := newInputWorld(t)
		d := newDummy(t, "tool")
		p := start(t, config(
			echoOp(d, "head", A{"{{v}}"}, M{"v": str("^.*$")}),
			echoOp(d, "constant", A{"v={{v}}"}, M{"v": M{"type": "string", "pattern": "^.*$", "maxLength": 9, "const": "x"}}),
			echoOp(d, "short", A{"v={{v}}"}, M{"v": M{"type": "string", "pattern": "^.*$", "minLength": 3, "maxLength": 9}}),
		), options{})
		const item = "/h/a1?"
		errs := map[string]apiError{}
		for rule, r := range map[string]*response{
			"pattern":              w.p.get(t, "/h/A-1?"+goodQuery),
			"maxLength":            w.p.get(t, item+"text="+strings.Repeat("a", 500)+"&mode=fast&n=7&flag=true"),
			"enum":                 w.p.get(t, item+"text=ab&mode=none&n=7&flag=true"),
			"minimum":              w.p.get(t, item+"text=ab&mode=fast&n=-987654321&flag=true"),
			"maximum":              w.p.get(t, item+"text=ab&mode=fast&n=987654321&flag=true"),
			"type":                 w.p.get(t, item+"text=ab&mode=fast&n=x&flag=true"),
			"required":             w.p.get(t, item+"text=ab&mode=fast&n=7"),
			"duplicate":            w.p.get(t, item+goodQuery+"&text=ab"),
			"encoding":             w.p.get(t, item+"text=%zz&mode=fast&n=7&flag=true"),
			"additionalProperties": w.p.get(t, item+goodQuery+"&other=1"),
			"body":                 w.p.do(t, request{target: item + goodQuery, body: "x"}),
			"not":                  p.get(t, "/head?v=-x"),
			"const":                p.get(t, "/constant?v=y"),
			"minLength":            p.get(t, "/short?v=ab"),
		} {
			e := wantError(t, r, 400, "INVALID_INPUT")
			wantDetail(t, e, "rule", rule)
			errs[rule] = e
		}
		same(t, "INVALID_INPUT", errs)
	})
	t.Run("UPSTREAM_ERROR", func(t *testing.T) {
		t.Parallel()
		u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			code, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
			w.WriteHeader(code)
		})
		p := start(t, config(httpOp("status", "/status/{c}", u.URL, "/{{c}}", M{"c": integer()})), options{})
		errs := map[string]apiError{}
		for _, code := range []string{"302", "400", "401", "404", "429", "500", "503", "599"} {
			errs[code] = wantError(t, p.get(t, "/status/"+code), 502, "UPSTREAM_ERROR")
			wantDetail(t, errs[code], "upstream_status", code)
		}
		same(t, "UPSTREAM_ERROR", errs)
	})
	t.Run("EXECUTION_FAILED", func(t *testing.T) {
		t.Parallel()
		d, gone := newDummy(t, "tool"), newDummy(t, "gone")
		ops := []M{cliOp("gone", "/gone", gone.exe, A{}, gone.env(nil), nil)}
		exits := []string{"1", "2", "7", "127", "255"}
		for _, n := range exits {
			code, _ := strconv.Atoi(n)
			ops = append(ops, cliOp("exit"+n, "/exit"+n, d.exe, A{}, d.env(M{"exit": code}), nil))
		}
		p := start(t, config(ops...), options{})
		if err := os.Remove(gone.exe); err != nil {
			t.Fatal(err)
		}
		errs := map[string]apiError{"not started": wantError(t, p.get(t, "/gone"), 502, "EXECUTION_FAILED")}
		for _, n := range exits {
			errs[n] = wantError(t, p.get(t, "/exit"+n), 502, "EXECUTION_FAILED")
			wantDetail(t, errs[n], "exit_code", n)
		}
		same(t, "EXECUTION_FAILED", errs)
	})
	t.Run("EXTRACTION_FAILED", func(t *testing.T) {
		t.Parallel()
		bodies := map[string]string{"empty": "", "syntax": "{", "no_result": "{}", "two_results": "[1,2]", "thrown": `"x"`}
		p := scripted(t, bodies, func(op M) {
			op["response"].(M)["extract"] = `if type == "string" then error(.) else .[] end`
		})
		errs := map[string]apiError{}
		for name := range bodies {
			errs[name] = wantError(t, p.get(t, "/"+name), 502, "EXTRACTION_FAILED")
		}
		same(t, "EXTRACTION_FAILED", errs)
	})
}

// SPEC §8: on_empty_stdout is about an empty stdout. White space is not empty:
// it is no JSON document, and as text it is a string.
func TestRES06_BlankStdoutIsNotEmpty(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	blanks := map[string]string{"space": " ", "newline": "\n", "crlf": "\r\n", "mixed": " \t\r\n \n"}
	op := func(id, format, out string) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stdout": out}), nil)
		o["response"] = M{"format": format, "extract": "{got: .}", "on_empty_stdout": nil}
		return o
	}
	ops := []M{op("nothing", "json", "")}
	for name, out := range blanks {
		ops = append(ops, op("json_"+name, "json", out), op("text_"+name, "text", out))
	}
	p := start(t, config(ops...), options{})
	wantBody(t, p.get(t, "/nothing"), `{"got":null}`)
	for name, out := range blanks {
		t.Run(name, func(t *testing.T) {
			wantError(t, p.get(t, "/json_"+name), 502, "EXTRACTION_FAILED")
			wantBody(t, p.get(t, "/text_"+name), mustJSON(M{"got": out}))
		})
	}
}
