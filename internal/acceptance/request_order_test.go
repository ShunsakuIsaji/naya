package acceptance

import (
	"strings"
	"syscall"
	"testing"
	"time"
)

// SPEC §5: fixed segments are compared before decoding, so an encoded letter
// does not match, although the value of a variable may be encoded.
func TestINP02_PathsAreMatchedUndecoded(t *testing.T) {
	t.Parallel()
	p, runs := guarded(t, "")
	for _, target := range []string{
		"/item%73/a1", "/%69tems/a1", "/items%2Fa1", "/%72un/a1", "/openapi%2Ejson", "/openapi%2ejson", "/%6Fpenapi.json", "/items%2F..%2Fopenapi.json",
	} {
		wantError(t, p.get(t, target), 404, "OPERATION_NOT_FOUND")
		wantError(t, p.do(t, request{method: "POST", target: target}), 404, "OPERATION_NOT_FOUND")
	}
	if runs() != 0 {
		t.Errorf("executors ran %d times, want 0", runs())
	}
	wantOK(t, p.get(t, "/items/%61%31"))
}

// SPEC §6: the first failing step decides. Each request here fails at two
// steps or more, and all of them also find every slot in use (step 5).
func TestOPS01_FirstFailingStepIsReported(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	gate := d.path("gate")
	busy := cliOp("busy", "/busy", d.exe, A{}, d.env(M{"wait_file": gate, "stdout": "{}"}), nil)
	busy["timeout"] = "60s"
	item := cliOp("item", "/items/{id}", d.exe, A{"--id={{id}}"}, d.env(nil), idInput())
	cfg := config(busy, item)
	token := unique("tok-")
	setPath(cfg, "server", M{"auth": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}, "max_concurrency": 1})
	p := start(t, cfg, options{env: map[string]string{"NAYA_TOKEN": token}})
	auth := []string{"Authorization", "Bearer " + token}
	q := p.async(request{target: "/busy", headers: auth})
	d.waitStarts(t, 1)

	for _, c := range []struct {
		name   string
		r      request
		status int
		code   string
	}{
		{"source_before_everything", request{method: "POST", target: "/none?%zz", body: "x", headers: []string{"Origin", "null"}}, 403, "FORBIDDEN"},
		{"token_before_operation", request{method: "POST", target: "/none?%zz", body: "x"}, 401, "UNAUTHORIZED"},
		{"token_before_method", request{method: "POST", target: "/items/a1"}, 401, "UNAUTHORIZED"},
		{"token_before_input", request{target: "/items/BAD?x=1"}, 401, "UNAUTHORIZED"},
		{"path_before_method", request{method: "POST", target: "/none", headers: auth}, 404, "OPERATION_NOT_FOUND"},
		{"path_before_input", request{target: "/none?%zz", body: "x", headers: auth}, 404, "OPERATION_NOT_FOUND"},
		{"method_before_input", request{method: "POST", target: "/items/BAD?x=1&x=1", body: "x", headers: auth}, 405, "METHOD_NOT_ALLOWED"},
		{"method_before_input_of_the_document", request{method: "PUT", target: "/openapi.json?x=1", body: "x", headers: auth}, 405, "METHOD_NOT_ALLOWED"},
		{"input_before_slot", request{target: "/items/BAD", headers: auth}, 400, "INVALID_INPUT"},
		{"body_before_slot", request{target: "/items/a1", body: "x", headers: auth}, 400, "INVALID_INPUT"},
		{"slot", request{target: "/items/a1", headers: auth}, 503, "OVERLOADED"},
	} {
		t.Run(c.name, func(t *testing.T) { wantError(t, p.do(t, c.r), c.status, c.code) })
	}
	if n := len(d.starts(t)); n != 1 {
		t.Errorf("executors ran %d times, want only the one that is busy", n)
	}
	touch(t, gate)
	wantOK(t, q.wait(t))
}

// SPEC §10.3: a secret does not appear in an answer, even where it is not
// inside of a single text.
func TestSEC02_SecretOutsideOfTexts(t *testing.T) {
	t.Parallel()
	const number = "918273645546372819"
	p := scriptedWith(t, map[string]string{
		"number":     `{"n":` + number + `}`,
		"in_number":  `{"n":[1` + number + `5]}`,
		"other":      `{"n":918273645546372810}`,
		"number_key": `{"n":{"` + number + `":1}}`,
	}, M{"bearer": M{"secret_env": "KEY"}}, map[string]string{"KEY": number})
	for _, id := range []string{"number", "in_number", "number_key"} {
		r := p.get(t, "/"+id)
		wantError(t, r, 502, "INVALID_OUTPUT")
		mustNotContain(t, "response", r.all(), number)
	}
	wantBody(t, p.get(t, "/other"), `{"n":918273645546372810}`)
	mustNotContain(t, "log", p.stderr.String(), number)
}

func scriptedWith(t *testing.T, bodies map[string]string, credentials M, env map[string]string) *proc {
	t.Helper()
	var ops []M
	for name, b := range bodies {
		op := httpOp(name, "/"+name, newUpstream(t, body(b)).URL, "/x", nil)
		op["http"].(M)["credentials"] = credentials
		ops = append(ops, op)
	}
	return start(t, config(ops...), options{env: env})
}

// SPEC §11: connections without a running request do not prevent the end.
func TestOPS02_IdleConnectionsDoNotDelayTheEnd(t *testing.T) {
	t.Parallel()
	p := start(t, baseHTTP(), options{})
	dial(t, p)
	used, br := dial(t, p)
	wantOK(t, exchange(t, p, used, br, "/openapi.json"))
	begun, _ := dial(t, p)
	if _, err := begun.Write([]byte("GET /open")); err != nil {
		t.Fatal(err)
	}
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 3*time.Second, "new connections are refused", func() bool { return !p.accepts() })
	waitExit(t, p, 11*time.Second) // the grace period and a second
	p.wholeLog(t)
}

// SPEC §12: the input is published with its description and every keyword.
// TestAPI03_SchemaAndServerAgree covers the keywords other than const.
func TestAPI02_InputIsDescribed(t *testing.T) {
	t.Parallel()
	c := baseHTTP()
	setPath(c, "operations.0.input.properties.id", M{"type": "string", "const": "a1", "pattern": "^a[0-9]$", "maxLength": 9, "description": "Meaning of the item"})
	p := start(t, c, options{})
	b := p.get(t, "/openapi.json").body
	ps := params(t, jsonDoc(t, b), "/items/{id}")
	if len(ps) != 1 || ps[0].schema.Validate("a1") != nil || ps[0].schema.Validate("a2") == nil {
		t.Errorf("the published parameters %+v do not have the constant", ps)
	}
	if !strings.Contains(string(b), "Meaning of the item") {
		t.Errorf("the description of the item is missing: %s", clip(string(b)))
	}
}
