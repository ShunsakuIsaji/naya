package acceptance

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

// SEC-06 (panic while handling a request) cannot be triggered from outside and
// is therefore not covered in this package.

func TestSEC01_SecretsNeverAppear(t *testing.T) {
	t.Parallel()
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%v", debug), func(t *testing.T) {
			w := newErrorWorld(t, debug)
			for _, s := range w.scenarios {
				t.Run(s.name, func(t *testing.T) {
					r := s.run(t)
					s.check(t, r)
					mustNotContain(t, "response", r.all(), w.secrets...)
					w.p.logFor(t, r.header.Get("X-Request-Id"))
				})
			}
			doc := w.p.get(t, "/openapi.json", w.auth...)
			wantOK(t, doc)
			mustNotContain(t, "OpenAPI", doc.all(), w.secrets...)
			mustNotContain(t, "log", w.p.stderr.String()+w.p.stdout.String(), w.secrets...)
		})
	}
}

func TestSEC02_ReflectedSecretIsRejected(t *testing.T) {
	t.Parallel()
	// Characters that JSON escapes must not hide a match.
	token, key, special := unique("srv-"), unique("key-"), `s<&>"\`+unique("")
	doc := map[string]any{
		"exact":         M{"v": key},
		"embedded":      M{"v": "prefix " + key + " suffix"},
		"nested":        M{"v": A{M{"deep": A{key}}}},
		"object_key":    M{"v": M{key: 1}},
		"escaped_chars": M{"v": special},
		"server_token":  M{"v": token}, // another managed secret
	}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if name := strings.TrimPrefix(r.URL.Path, "/"); doc[name] != nil {
			io.WriteString(w, mustJSON(doc[name]))
			return
		}
		io.WriteString(w, mustJSON(M{"v": "clean", "unused": key}))
	})
	d := newDummy(t, "tool")
	var ops []M
	for _, name := range []string{"exact", "embedded", "nested", "object_key", "escaped_chars", "server_token", "not_extracted"} {
		op := httpOp(name, "/"+name, u.URL, "/"+name, nil)
		op["http"].(M)["credentials"] = M{"header": M{"name": "X-API-Key", "secret_env": "KEY"}}
		op["response"].(M)["extract"] = "{v: .v}"
		ops = append(ops, op)
	}
	cli := func(id, secretEnv string) M {
		env := d.env(M{"stdout_env": "K"})
		env["K"] = M{"secret_env": secretEnv}
		return cliOp(id, "/"+id, d.exe, A{}, env, nil)
	}
	cfg := config(append(ops, cli("cli_plain", "KEY"), cli("cli_special", "SPECIAL"))...)
	setPath(cfg, "server.auth", M{"bearer": M{"secret_env": "NAYA_TOKEN"}})
	p := start(t, cfg, options{env: map[string]string{"NAYA_TOKEN": token, "KEY": key, "SPECIAL": special}})
	auth := []string{"Authorization", "Bearer " + token}
	for _, name := range []string{"exact", "embedded", "nested", "object_key", "escaped_chars", "server_token", "cli_plain", "cli_special"} {
		t.Run(name, func(t *testing.T) {
			r := p.get(t, "/"+name, auth...)
			wantError(t, r, 502, "INVALID_OUTPUT")
			mustNotContain(t, "response", r.all(), token, key, special, strings.Trim(mustJSON(special), `"`))
		})
	}
	wantBody(t, p.get(t, "/not_extracted", auth...), `{"v":"clean"}`)
}

func TestSEC03_OpenAPIHidesExecutors(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "very-distinct-tool")
	u := newUpstream(t, nil)
	secret, token := unique("key-"), unique("tok-")
	h := httpOp("get_item", "/items/{id}", u.URL, "/hidden-upstream-path/{{id}}", idInput())
	h["http"].(M)["credentials"] = M{"header": M{"name": "X-Hidden-Header", "secret_env": "HIDDEN_KEY_VAR"}}
	h["http"].(M)["headers"] = M{"X-Hidden-Fixed": "hidden-header-value"}
	env := d.env(M{"echo": true})
	env["HIDDEN_CHILD_VAR"] = M{"secret_env": "HIDDEN_KEY_VAR"}
	env["HIDDEN_COPY_VAR"] = M{"from_env": "HIDDEN_SOURCE_VAR"}
	env["HIDDEN_FIXED_VAR"] = M{"value": "hidden-env-value"}
	cfg := config(h, cliOp("run_item", "/run/{id}", d.exe, A{"hidden-argument", "--id={{id}}"}, env, idInput()))
	setPath(cfg, "server.auth", M{"bearer": M{"secret_env": "HIDDEN_TOKEN_VAR"}})
	vars := map[string]string{"HIDDEN_KEY_VAR": secret, "HIDDEN_TOKEN_VAR": token, "HIDDEN_SOURCE_VAR": "hidden-source-value"}
	banned := []string{
		secret, token, "HIDDEN_", "hidden-", "X-Hidden", "very-distinct-tool", u.URL, strings.TrimPrefix(u.URL, "http://"),
		"DUMMY", "secret_env", "base_url",
	}
	banned = append(banned, spellings(d.dir)...)
	p := start(t, cfg, options{env: vars})
	r := p.get(t, "/openapi.json", "Authorization", "Bearer "+token)
	wantOK(t, r)
	mustNotContain(t, "/openapi.json", r.all(), banned...)

	code, out, _ := runCLI(t, vars, "openapi", "-c", writeConfig(t, toYAML(t, cfg)))
	if code != 0 {
		t.Fatalf("naya openapi: exit code = %d", code)
	}
	mustNotContain(t, "naya openapi", out, banned...)
}

func TestSEC04_ValuesStayOutOfErrorsAndLogs(t *testing.T) {
	t.Parallel()
	const inMark, outMark = "inputmarker7", "OUTPUTMARKER7"
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Up", outMark)
		switch r.URL.Path {
		case "/error/" + inMark:
			w.WriteHeader(500)
			io.WriteString(w, outMark)
		case "/syntax/" + inMark:
			io.WriteString(w, `{"v":`+outMark)
		default:
			io.WriteString(w, `{"v":"`+outMark+`","o":{"`+outMark+`":1}}`)
		}
	})
	d := newDummy(t, "tool")
	h := func(id, base, extract string) M {
		op := httpOp(id, "/"+id+"/{id}", base, "/"+id+"/{{id}}", idInput())
		op["response"].(M)["extract"] = extract
		op["output"] = object(M{"v": integer()})
		return op
	}
	cli := func(id string, b M) M {
		return cliOp(id, "/"+id+"/{id}", d.exe, A{"--id={{id}}"}, d.env(b), idInput())
	}
	p := start(t, config(
		h("connect", deadBaseWith(deadPort(t)), "."), h("error", u.URL, "."), h("syntax", u.URL, "."),
		h("runtime", u.URL, ".v + 1"), h("thrown", u.URL, "error(.v)"), h("contract", u.URL, "{v: .v}"), h("contract_key", u.URL, ".o"),
		cli("exit", M{"stderr": outMark, "stdout": outMark, "exit": 4}), cli("garbage", M{"stdout": outMark}),
	), options{})
	check := func(t *testing.T, r *response, status int, code string) {
		t.Helper()
		e := wantError(t, r, status, code)
		mustNotContain(t, "response", r.all(), inMark, outMark)
		mustNotContain(t, "log", mustJSON(p.logFor(t, e.RequestID)), inMark, outMark)
	}
	for id, code := range map[string]string{
		"connect": "UPSTREAM_UNREACHABLE", "error": "UPSTREAM_ERROR", "syntax": "EXTRACTION_FAILED", "runtime": "EXTRACTION_FAILED",
		"thrown": "EXTRACTION_FAILED", "contract": "INVALID_OUTPUT", "contract_key": "INVALID_OUTPUT",
		"exit": "EXECUTION_FAILED", "garbage": "EXTRACTION_FAILED",
	} {
		t.Run(id, func(t *testing.T) { check(t, p.get(t, "/"+id+"/"+inMark), 502, code) })
	}
	t.Run("invalid_input", func(t *testing.T) {
		check(t, p.get(t, "/error/"+inMark+"-X"), 400, "INVALID_INPUT")
	})
	mustNotContain(t, "whole log", p.stderr.String(), inMark, outMark)
}

func TestSEC05_DebugStderr(t *testing.T) {
	t.Parallel()
	secret, plain := unique("key-"), unique("diagnostic-")
	d := newDummy(t, "tool")
	op := func(id string, b M) M {
		b["exit"] = 1
		env := d.env(b)
		env["K"] = M{"secret_env": "KEY"}
		return cliOp(id, "/"+id, d.exe, A{}, env, nil)
	}
	// The marker comes first, so recording any part of the text reveals it.
	const mark = "context-of-leak "
	leak := func(id string, offset int) M {
		return op(id, M{"stderr": mark + strings.Repeat("y", offset-len(mark)), "stderr_env": "K"})
	}
	leaky := []string{"at_start", "across_4096", "ends_at_4096", "starts_at_4096", "after_4096", "far_after"}
	cfg := func() M {
		return config(op("clean", M{"stderr": plain}), leak("at_start", len(mark)), leak("across_4096", 4096-len(secret)/2),
			leak("ends_at_4096", 4096-len(secret)), leak("starts_at_4096", 4096), leak("after_4096", 5000), leak("far_after", 60_000))
	}
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%v", debug), func(t *testing.T) {
			p := start(t, cfg(), options{debug: debug, env: map[string]string{"KEY": secret}})
			for _, id := range append(leaky, "clean") {
				r := p.get(t, "/"+id)
				e := wantError(t, r, 502, "EXECUTION_FAILED")
				mustNotContain(t, "response", r.all(), secret, plain)
				p.logFor(t, e.RequestID)
			}
			if debug {
				waitFor(t, 3*time.Second, "--debug records harmless stderr", func() bool { return strings.Contains(p.stderr.String(), plain) })
			} else {
				mustNotContain(t, "log without --debug", p.stderr.String(), plain)
			}
			mustNotContain(t, "log", p.stderr.String(), secret, "context-of-leak", "yyyyyyyy")
		})
	}
}

func TestSEC07_LogsAreCorrelatedJSON(t *testing.T) {
	t.Parallel()
	w := newErrorWorld(t, false)
	seen := map[string]bool{}
	for _, s := range w.scenarios {
		t.Run(s.name, func(t *testing.T) {
			r := s.run(t)
			s.check(t, r)
			id := r.header.Get("X-Request-Id")
			if seen[id] {
				t.Errorf("request ID %q was reused", id)
			}
			seen[id] = true
			records := w.p.logFor(t, id)
			if len(records) != 1 {
				t.Errorf("%d log records for one request, want 1", len(records))
			}
			// Field names other than request_id are not specified; look for values.
			line := mustJSON(records[0])
			for _, want := range []string{s.op, s.code} {
				if want != "" && !strings.Contains(line, `"`+want+`"`) {
					t.Errorf("log record lacks %q: %s", want, line)
				}
			}
			if s.value != "" && !strings.Contains(line, ":"+s.value) {
				t.Errorf("log record lacks %s %s: %s", s.detail, s.value, line)
			}
		})
	}
	t.Run("client_supplied_id_is_ignored", func(t *testing.T) {
		r := w.p.get(t, "/ok", append([]string{"X-Request-Id", "chosen-by-client"}, w.auth...)...)
		if id := r.header.Get("X-Request-Id"); id == "" || id == "chosen-by-client" {
			t.Errorf("X-Request-Id = %q, want one generated by naya", id)
		}
	})
	w.p.logLines(t) // every line, including startup, parses
}
