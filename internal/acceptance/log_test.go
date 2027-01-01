package acceptance

import (
	"encoding/json"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// wholeLog parses everything that an ended naya wrote. Unlike logLines it
// accepts no unfinished last line.
func (p *proc) wholeLog(t *testing.T) []M {
	t.Helper()
	select {
	case <-p.exited:
	default:
		t.Fatal("naya is still running")
	}
	text := p.stderr.String()
	if text == "" {
		t.Error("nothing was logged")
	} else if !strings.HasSuffix(text, "\n") {
		t.Errorf("the log ends in the middle of a line: %q", clip(text))
	}
	if out := p.stdout.String(); out != "" {
		t.Errorf("naya serve wrote to stdout, but logs belong to stderr: %q", clip(out))
	}
	return p.logLines(t)
}

// SEC-07, SPEC §14: the lines of a shutdown are JSON as well.
func TestSEC07_ShutdownIsLoggedAsJSON(t *testing.T) {
	t.Parallel()
	for name, sig := range map[string]syscall.Signal{"SIGTERM": syscall.SIGTERM, "SIGINT": syscall.SIGINT} {
		t.Run(name+"_idle", func(t *testing.T) {
			t.Parallel()
			p := start(t, baseHTTP(), options{})
			p.startup(t)
			wantError(t, p.get(t, "/none"), 404, "OPERATION_NOT_FOUND")
			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			waitExit(t, p, 5*time.Second)
			p.wholeLog(t)
		})
	}
	t.Run("SIGTERM_stops_requests", func(t *testing.T) {
		t.Parallel()
		d := newDummy(t, "tool")
		op := cliOp("run", "/run", d.exe, A{}, d.env(M{"hang": true, "stubborn": true, "grandchild": true}), nil)
		op["timeout"] = "60s"
		p := start(t, config(op), options{debug: true})
		q := p.async(request{target: "/run", timeout: 30 * time.Second})
		waitFor(t, 5*time.Second, "the grandchild is running", func() bool { return len(d.events(t, "grandchild")) == 1 })
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(t, p, 15*time.Second)
		wantGroupGone(t, d.only(t).Pgid, time.Second) // although it ignores SIGTERM (§11)
		e := wantError(t, q.wait(t), 500, "INTERNAL_ERROR")
		n := 0
		for _, m := range p.wholeLog(t) {
			if m["request_id"] == e.RequestID && strings.Contains(mustJSON(m), `"INTERNAL_ERROR"`) {
				n++
			}
		}
		if n != 1 {
			t.Errorf("%d records of the stopped request, want 1", n)
		}
	})
}

// SEC-07, SPEC §14: so are the lines of a `naya serve` that does not start.
func TestSEC07_StartupFailureIsLoggedAsJSON(t *testing.T) {
	t.Parallel()
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { taken.Close() })
	secret := unique("key-")
	withKey := func(c M) M {
		setPath(c, "operations.0.http.credentials", M{"bearer": M{"secret_env": "KEY"}})
		return c
	}
	changed := func(f func(M)) string { c := baseHTTP(); f(c); return toYAML(t, c) }
	d := newDummy(t, "tool")
	command := baseCLI(d)()
	setPath(command, "operations.0.cli.command", d.path("missing"))
	several := baseHTTP()
	delPath(several, "server.auth")
	delPath(several, "operations.0.timeout")
	setPath(several, "operations.0.description", "\n\"quoted\"\n{{")
	published := withKey(baseHTTP())
	setPath(published, "operations.0.description", "Uses "+secret)

	for name, c := range map[string]struct {
		text string
		env  map[string]string
	}{
		"empty_file":         {"", nil},
		"not_yaml":           {"a: [1\n\"b", nil},
		"not_a_map":          {"- a\n- b\n", nil},
		"unknown_field":      {changed(set("extra\nfield", 1)), nil},
		"missing_field":      {changed(del("server.auth")), nil},
		"several_errors":     {toYAML(t, several), nil},
		"missing_secret":     {toYAML(t, withKey(baseHTTP())), nil},
		"secret_in_document": {toYAML(t, published), map[string]string{"KEY": secret}},
		"missing_command":    {toYAML(t, command), nil},
		"port_in_use":        {changed(set("server.listen", taken.Addr().String())), nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := launch(t, c.text, 0, options{env: c.env})
			waitExit(t, p, 10*time.Second)
			if code := p.cmd.ProcessState.ExitCode(); code != 1 {
				t.Errorf("exit code = %d, want 1", code)
			}
			p.wholeLog(t)
		})
	}
	t.Run("no_such_file", func(t *testing.T) {
		t.Parallel()
		code, out, errOut := runCLI(t, nil, "serve", "-c", d.path("none.yaml"))
		if code != 1 || out != "" {
			t.Errorf("exit code = %d, stdout = %q; want 1 and nothing", code, out)
		}
		p := &proc{stderr: &lockedBuffer{}, stdout: &lockedBuffer{}, exited: make(chan struct{})}
		close(p.exited)
		io.WriteString(p.stderr, errOut)
		p.wholeLog(t)
	})
}

// numbers returns the items of a record that hold a number.
func numbers(m M) map[string]float64 {
	out := map[string]float64{}
	for k, v := range m {
		if n, ok := v.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				out[k] = f
			}
		}
	}
	return out
}

// SPEC §14: what each request record contains. The names of the items are not
// specified, so an item is found by the values it has over several requests.
func TestSEC07_RequestRecordItems(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/created":
			w.WriteHeader(203)
			io.WriteString(w, `{"a":"`+strings.Repeat("x", 4000)+`"}`)
		case "/teapot":
			w.WriteHeader(418)
		case "/slow":
			time.Sleep(700 * time.Millisecond) // the measured duration
			io.WriteString(w, `{}`)
		}
	})
	text := func(n int) string { return `{"a":"` + strings.Repeat("x", n-8) + `"}` }
	web := func(id string) M { return httpOp(id, "/"+id, u.URL, "/"+id, nil) }
	cli := func(id string, b M) M { return cliOp(id, "/"+id, d.exe, A{}, d.env(b), nil) }
	p := start(t, config(
		web("created"), web("teapot"), web("slow"),
		cli("small", M{"stdout": text(1234)}), cli("large", M{"stdout": text(54321)}),
		cli("exit3", M{"exit": 3}), cli("exit7", M{"exit": 7}), cli("garbage", M{"stdout": "x"}),
	), options{})

	records, took, length := map[string]M{}, map[string]time.Duration{}, map[string]int{}
	ids := []string{"created", "teapot", "slow", "small", "large", "exit3", "exit7", "garbage"}
	for _, id := range ids {
		r := p.get(t, "/"+id)
		found := p.logFor(t, r.header.Get("X-Request-Id"))
		if len(found) != 1 {
			t.Fatalf("%s: %d records, want 1", id, len(found))
		}
		records[id], took[id], length[id] = found[0], r.took, len(r.body)
	}
	keys := names(records["small"])
	for _, id := range ids {
		for k := range records[id] {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	// some reports whether one item satisfies ok in all the given records.
	some := func(what string, ids []string, ok func(id string, v any) bool) {
		t.Helper()
		for _, k := range keys {
			if !slices.ContainsFunc(ids, func(id string) bool { v, has := records[id][k]; return !has || !ok(id, v) }) {
				return
			}
		}
		t.Errorf("no item of the records holds the %s: %s", what, mustJSON(records))
	}
	equals := func(want map[string]string) func(string, any) bool {
		return func(id string, v any) bool { return mustJSON(v) == want[id] }
	}

	operation := map[string]string{}
	for _, id := range ids {
		operation[id] = mustJSON(id)
	}
	some("operation ID", ids, equals(operation))
	some("error code", []string{"teapot", "exit3", "exit7", "garbage"}, equals(map[string]string{
		"teapot": `"UPSTREAM_ERROR"`, "exit3": `"EXECUTION_FAILED"`, "exit7": `"EXECUTION_FAILED"`, "garbage": `"EXTRACTION_FAILED"`,
	}))
	some("exit code", []string{"small", "exit3", "exit7"}, equals(map[string]string{"small": "0", "exit3": "3", "exit7": "7"}))
	some("upstream status", []string{"created", "teapot", "slow"}, equals(map[string]string{"created": "203", "teapot": "418", "slow": "200"}))

	// "Output" may be what the executor produced or what the caller got.
	bytesOf := map[string]int{"small": 1234, "large": 54321, "created": 4008}
	outputs := names(bytesOf)
	size := func(of map[string]int) bool {
		return slices.ContainsFunc(keys, func(k string) bool {
			return !slices.ContainsFunc(outputs, func(id string) bool { return numbers(records[id])[k] != float64(of[id]) })
		})
	}
	if !size(bytesOf) && !size(length) {
		t.Errorf("no item of the records holds the number of output bytes: %s", mustJSON(records))
	}

	// Success is told by an item of its own: one value for every success and
	// another one for every failure, whatever the reason.
	good, bad := []string{"created", "slow", "small", "large"}, []string{"teapot", "exit3", "garbage"}
	if !slices.ContainsFunc(keys, func(k string) bool {
		if k == "level" || k == "severity" {
			return false
		}
		same := func(ids []string) bool {
			return !slices.ContainsFunc(ids, func(id string) bool {
				v, ok := records[id][k]
				return !ok || mustJSON(v) != mustJSON(records[ids[0]][k])
			})
		}
		return same(good) && same(bad) && mustJSON(records[good[0]][k]) != mustJSON(records[bad[0]][k])
	}) {
		t.Errorf("no item of the records tells success from failure: %s", mustJSON(records))
	}

	// The unit of the duration is not specified either.
	if !slices.ContainsFunc(keys, func(k string) bool {
		return slices.ContainsFunc([]time.Duration{time.Second, time.Millisecond, time.Microsecond, time.Nanosecond}, func(unit time.Duration) bool {
			return !slices.ContainsFunc(ids, func(id string) bool {
				var v time.Duration
				if text, ok := records[id][k].(string); ok {
					v, _ = time.ParseDuration(text)
				} else {
					v = time.Duration(numbers(records[id])[k] * float64(unit))
				}
				return v < 0 || v > took[id] || id == "slow" && v < 690*time.Millisecond
			})
		})
	}) {
		t.Errorf("no item of the records holds the duration (measured %v): %s", took, mustJSON(records))
	}
}

// SPEC §14: a request for the document is a request as well.
func TestSEC07_DocumentRequestsAreLogged(t *testing.T) {
	t.Parallel()
	p := start(t, baseHTTP(), options{})
	seen := map[string]bool{}
	for range 3 {
		r := p.get(t, "/openapi.json")
		wantOK(t, r)
		id := r.header.Get("X-Request-Id")
		if n := len(p.logFor(t, id)); n != 1 || seen[id] {
			t.Errorf("%d records for request ID %q (seen before: %v), want 1 of a new one", n, id, seen[id])
		}
		seen[id] = true
	}
}

// SPEC §14: --debug adds the stderr of CLIs that failed, and nothing else.
func TestSEC05_DebugAddsOnlyFailedStderr(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/fail") {
			w.WriteHeader(500)
		}
		io.WriteString(w, `{"v":"UPSTREAMMARK"}`)
	})
	cli := func(id string, b M) M {
		b["stderr"] = "STDERR-" + id
		return cliOp(id, "/"+id+"/{id}", d.exe, A{"argmark", "--id={{id}}"}, d.env(b), idInput())
	}
	web := func(id string) M { return httpOp(id, "/"+id+"/{id}", u.URL, "/"+id+"/{{id}}", idInput()) }
	contract := web("contract")
	contract["output"] = M{"type": "string"}
	p := start(t, config(
		cli("good", M{"stdout": `{"v":"STDOUTMARK"}`}), cli("exit", M{"stdout": `{"v":"STDOUTMARK"}`, "exit": 2}),
		web("ok"), web("fail"), contract,
	), options{debug: true})
	for id, code := range map[string]string{"good": "", "exit": "EXECUTION_FAILED", "ok": "", "fail": "UPSTREAM_ERROR", "contract": "INVALID_OUTPUT"} {
		r := p.get(t, "/"+id+"/inputmark")
		if code == "" {
			wantOK(t, r)
		} else {
			wantError(t, r, 502, code)
		}
		p.logFor(t, r.header.Get("X-Request-Id"))
	}
	waitFor(t, 3*time.Second, "the stderr of the failure is logged", func() bool { return strings.Contains(p.stderr.String(), "STDERR-exit") })
	if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	waitExit(t, p, 5*time.Second)
	p.wholeLog(t)
	mustNotContain(t, "log", p.stderr.String(), "STDERR-good", "STDOUTMARK", "UPSTREAMMARK", "argmark", "inputmark")
}

// SPEC §11 and §14: 64 KiB of stderr are kept from the start, the rest is
// thrown away.
func TestCLI14_OnlyTheHeadOfStderrIsKept(t *testing.T) {
	t.Parallel()
	const kept = 64 << 10
	d := newDummy(t, "tool")
	op := func(id string, filler int) M {
		return cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stderr_bytes": filler, "stderr": "MARK-" + id, "exit": 1}), nil)
	}
	p := start(t, config(op("short", 100), op("beyond", kept), op("far_beyond", 5*kept)), options{debug: true})
	for _, id := range []string{"beyond", "far_beyond", "short"} {
		before := len(p.stderr.String())
		e := wantError(t, p.get(t, "/"+id), 502, "EXECUTION_FAILED")
		waitFor(t, 3*time.Second, "the head of stderr is logged", func() bool { return strings.Contains(p.stderr.String()[before:], "xxxxx") })
		p.logFor(t, e.RequestID)
		if n := strings.Count(p.stderr.String()[before:], "x"); n > kept+100 {
			t.Errorf("%s: %d bytes of stderr are logged, want at most %d", id, n, kept)
		}
	}
	mustNotContain(t, "log", p.stderr.String(), "MARK-beyond", "MARK-far_beyond")
	waitFor(t, 3*time.Second, "all of a short stderr is logged", func() bool { return strings.Contains(p.stderr.String(), "MARK-short") })
}

// SPEC §14: a CLI that ran out of time has failed as well, and what --debug
// records is the head of its stderr, not the tail.
func TestSEC05_DebugShowsHeadOfTimedOutStderr(t *testing.T) {
	t.Parallel()
	const kept = 64 << 10 // SPEC §11
	d := newDummy(t, "tool")
	key := unique("key-")
	op := func(id string, b M) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(b), nil)
		o["timeout"] = "2s"
		return o
	}
	long := func(id string, n int) string { return "HEAD-" + id + strings.Repeat("y", n) + "TAIL-" + id }
	leak := op("leak", M{"stderr": "HEAD-leak ", "stderr_env": "K", "linger": true})
	setPath(leak, "cli.env.K", M{"secret_env": "KEY"})
	p := start(t, config(
		op("late", M{"stderr": "HEAD-late", "linger": true}), op("late_long", M{"stderr": long("late_long", kept), "linger": true}),
		op("exit", M{"stderr": long("exit", 20_000), "exit": 1}), op("exit_long", M{"stderr": long("exit_long", kept), "exit": 1}),
		leak,
	), options{debug: true, env: map[string]string{"KEY": key}})
	calls := map[string]*pending{}
	for _, id := range []string{"late", "late_long", "exit", "exit_long", "leak"} {
		calls[id] = p.async(request{target: "/" + id})
	}
	for id, q := range calls {
		if id == "exit" || id == "exit_long" {
			wantError(t, q.wait(t), 502, "EXECUTION_FAILED")
		} else {
			wantError(t, q.wait(t), 504, "EXECUTION_TIMEOUT")
		}
		p.logFor(t, q.res.header.Get("X-Request-Id"))
	}
	for _, id := range []string{"late", "late_long", "exit", "exit_long"} {
		waitFor(t, 3*time.Second, "the head of the stderr of "+id+" is logged", func() bool {
			return strings.Contains(p.stderr.String(), "HEAD-"+id+`"`) || strings.Contains(p.stderr.String(), "HEAD-"+id+"yyy")
		})
	}
	mustNotContain(t, "log", p.stderr.String(), "TAIL-late_long", "TAIL-exit_long", "HEAD-leak", key)
}
