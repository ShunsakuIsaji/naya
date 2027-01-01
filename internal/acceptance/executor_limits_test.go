package acceptance

import (
	"compress/gzip"
	"io"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func freed(t *testing.T, p *proc, within time.Duration) {
	t.Helper()
	waitFor(t, within, "the slot is free", func() bool { return p.get(t, "/other").status == 200 })
}

// SPEC §11: the group gets SIGKILL, so ignoring every other signal is no use.
// TestSEC07_ShutdownIsLoggedAsJSON does the same for the end of naya.
func TestCLI11_StubbornProcessesAreKilled(t *testing.T) {
	t.Parallel()
	world := func(t *testing.T, timeout string, b M) (*proc, *dummy) {
		d := newDummy(t, "tool")
		b["stubborn"], b["grandchild"] = true, true
		op := cliOp("run", "/run", d.exe, A{}, d.env(b), nil)
		op["timeout"], op["response"].(M)["max_bytes"] = timeout, 1000
		cfg := config(op, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil))
		setPath(cfg, "server.max_concurrency", 1)
		return start(t, cfg, options{}), d
	}
	t.Run("deadline", func(t *testing.T) {
		t.Parallel()
		p, d := world(t, "1s", M{"hang": true})
		r := p.get(t, "/run")
		wantError(t, r, 504, "EXECUTION_TIMEOUT")
		if r.took > 2*time.Second {
			t.Errorf("answered after %v, want at most 2s", r.took)
		}
		wantGroupGone(t, d.only(t).Pgid, time.Second)
	})
	t.Run("output_limit", func(t *testing.T) {
		t.Parallel()
		p, d := world(t, "60s", M{"stdout_bytes": 5000, "linger": true})
		r := p.get(t, "/run")
		wantError(t, r, 502, "OUTPUT_LIMIT_EXCEEDED")
		if r.took > 5*time.Second {
			t.Errorf("answered after %v; the process was not stopped", r.took)
		}
		wantGroupGone(t, d.only(t).Pgid, time.Second)
	})
	t.Run("disconnect", func(t *testing.T) {
		t.Parallel()
		p, d := world(t, "60s", M{"hang": true})
		c := p.sendAndStay(t, "/run", "", "", true, func() bool { return len(d.events(t, "grandchild")) == 1 })
		c.Close()
		wantGroupGone(t, d.only(t).Pgid, time.Second)
	})
}

// SPEC §11: a descendant that has left the group may live on, but naya stops
// waiting for its stdout within a second. newDummy ends what is left.
func TestCLI11_EscapedDescendantDoesNotHoldTheRequest(t *testing.T) {
	t.Parallel()
	world := func(t *testing.T, timeout string, b M) (*proc, *dummy) {
		d := newDummy(t, "tool")
		b["escaped"] = true
		op := cliOp("run", "/run", d.exe, A{}, d.env(b), nil)
		op["timeout"], op["response"].(M)["max_bytes"] = timeout, 1000
		cfg := config(op, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil))
		setPath(cfg, "server.max_concurrency", 1)
		return start(t, cfg, options{}), d
	}
	escaped := func(t *testing.T, d *dummy) {
		t.Helper()
		child := d.events(t, "grandchild")
		if len(child) != 1 {
			t.Fatal("the descendant was not started")
		}
		// It leads a group of its own, unlike the ones that CLI-11 covers.
		if len(groupMembers(child[0].Pid)) != 1 {
			t.Fatal("the descendant did not leave the group, or is gone")
		}
	}
	for name, b := range map[string]M{"parent_hangs": {"hang": true}, "parent_exits": {"stdout": "{}"}, "parent_fails": {"exit": 1}} {
		t.Run("deadline_"+name, func(t *testing.T) {
			t.Parallel()
			p, d := world(t, "1s", b)
			r := p.get(t, "/run")
			wantError(t, r, 504, "EXECUTION_TIMEOUT")
			if r.took > 2*time.Second {
				t.Errorf("answered after %v, want at most 2s", r.took)
			}
			escaped(t, d)
			freed(t, p, time.Second)
		})
	}
	t.Run("output_limit", func(t *testing.T) {
		t.Parallel()
		p, d := world(t, "60s", M{"stdout_bytes": 5000, "linger": true})
		r := p.get(t, "/run")
		wantError(t, r, 502, "OUTPUT_LIMIT_EXCEEDED")
		if r.took > 2*time.Second {
			t.Errorf("answered after %v, although the limit was reached at once", r.took)
		}
		escaped(t, d)
		freed(t, p, time.Second)
	})
	t.Run("disconnect", func(t *testing.T) {
		t.Parallel()
		p, d := world(t, "60s", M{"hang": true})
		c := p.sendAndStay(t, "/run", "", "", true, func() bool { return len(d.events(t, "grandchild")) == 1 })
		escaped(t, d)
		c.Close()
		freed(t, p, time.Second)
		waitFor(t, 3*time.Second, "CANCELED in the log", func() bool { return p.canceled(t, "run") == 1 })
	})
}

// SPEC §7.3: the output is complete at the end of stdout, not of the process.
func TestCLI11_OutputEndsWithStdout(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(id string, b M) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(b), nil)
		o["timeout"] = "60s"
		return o
	}
	late := func(id string) string { return d.path(id + ".go") }
	p := start(t, config(
		op("child_writes_later", M{"stdout": `{"a":`, "late_stdout": `1}`, "late_file": late("child_writes_later")}),
		op("fails_after_closing", M{"stdout": `{"a":1}`, "close_stdout": true, "late_file": late("fails_after_closing"), "exit": 5}),
		op("ends_after_closing", M{"stdout": `{"a":1}`, "close_stdout": true, "late_file": late("ends_after_closing")}),
	), options{})
	for id, event := range map[string]string{"child_writes_later": "finish", "fails_after_closing": "closed", "ends_after_closing": "closed"} {
		t.Run(id, func(t *testing.T) {
			n := len(d.events(t, event))
			q := p.async(request{target: "/" + id, timeout: 30 * time.Second})
			waitFor(t, 5*time.Second, "the first process is done with stdout", func() bool { return len(d.events(t, event)) > n })
			select {
			case <-q.ch:
				t.Error("answered before the outcome was known")
			case <-time.After(200 * time.Millisecond): // a wrong answer would come at once
			}
			touch(t, late(id))
			if r := q.wait(t); id == "fails_after_closing" {
				wantDetail(t, wantError(t, r, 502, "EXECUTION_FAILED"), "exit_code", "5")
			} else {
				wantBody(t, r, `{"a":1}`)
			}
		})
	}
}

// SPEC §7.3: what is left in the group is stopped after a normal end "as
// well", so also after a failure.
func TestCLI11_LeftoverAfterFailureIsStopped(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(cliOp("run", "/run", d.exe, A{}, d.env(M{"leftover": true, "stubborn": true, "exit": 1}), nil)), options{})
	wantError(t, p.get(t, "/run"), 502, "EXECUTION_FAILED")
	if len(d.events(t, "grandchild")) != 1 {
		t.Fatal("the leftover process was not started")
	}
	wantGroupGone(t, d.only(t).Pgid, time.Second)
}

// SPEC §9: exit_code is there only if there is one. A process that did not
// start or that a signal ended has none.
func TestCLI10_FailureWithoutExitCode(t *testing.T) {
	t.Parallel()
	gone, broken := newDummy(t, "gone"), newDummy(t, "broken")
	text := broken.path("text")
	if err := os.WriteFile(text, []byte("not a program"), 0o700); err != nil {
		t.Fatal(err)
	}
	sh := func(id, script string) M { return cliOp(id, "/"+id, "/bin/sh", A{"-c", script}, nil, nil) }
	p := start(t, config(
		cliOp("gone", "/gone", gone.exe, A{}, gone.env(nil), nil), cliOp("not_a_program", "/not_a_program", text, A{}, nil, nil),
		sh("sigkill", "echo '{}'; kill -9 $$"), sh("sigterm", "kill -15 $$"), sh("sigsegv", "kill -11 $$"),
		sh("exit_137", "exit 137"), sh("exit_255", "exit 255"),
	), options{})
	if err := os.Remove(gone.exe); err != nil {
		t.Fatal(err)
	}
	for id, code := range map[string]string{
		"gone": "", "not_a_program": "", "sigkill": "", "sigterm": "", "sigsegv": "", "exit_137": "137", "exit_255": "255",
	} {
		t.Run(id, func(t *testing.T) {
			e := wantError(t, p.get(t, "/"+id), 502, "EXECUTION_FAILED")
			if v, ok := e.Details["exit_code"]; code == "" && ok {
				t.Errorf("exit_code = %v, although there is none", v)
			} else if code != "" {
				wantDetail(t, e, "exit_code", code)
			}
		})
	}
}

// SPEC §8 and §11: without max_bytes, exactly 1 MiB is fine and one more byte
// is not.
func TestCLI13_HTP09_DefaultOutputLimit(t *testing.T) {
	t.Parallel()
	const limit = 1 << 20
	d := newDummy(t, "tool")
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		n := map[string]int{"/exact": limit, "/more": limit + 1}[r.URL.Path]
		io.WriteString(w, strings.Repeat("x", n))
	})
	var ops []M
	for id, n := range map[string]int{"exact": limit, "more": limit + 1} {
		cli := cliOp("cli_"+id, "/cli/"+id, d.exe, A{}, d.env(M{"stdout_bytes": n}), nil)
		web := httpOp("http_"+id, "/http/"+id, u.URL, "/"+id, nil)
		for _, op := range []M{cli, web} {
			op["response"] = M{"format": "text", "extract": "{n: length}"}
			ops = append(ops, op)
		}
	}
	p := start(t, config(ops...), options{})
	for _, kind := range []string{"cli", "http"} {
		wantBody(t, p.get(t, "/"+kind+"/exact"), `{"n":1048576}`)
		wantError(t, p.get(t, "/"+kind+"/more"), 502, "OUTPUT_LIMIT_EXCEEDED")
	}
}

// SPEC §11: naya stops an answer that exceeds max_bytes instead of waiting for
// an end that may never come.
func TestHTP09_EndlessAnswerIsStopped(t *testing.T) {
	t.Parallel()
	const limit = 10_000
	var ended atomic.Int32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		defer ended.Add(1)
		var out io.Writer = w
		flush := w.(http.Flusher).Flush
		chunk := strings.Repeat(" ", 1000)
		switch {
		case strings.HasSuffix(r.URL.Path, "gzip"):
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			out, flush = z, func() { z.Flush(); w.(http.Flusher).Flush() }
		case strings.HasSuffix(r.URL.Path, "declared"):
			w.Header().Set("Content-Length", "1000000000")
		}
		// "stalls" sends just enough to exceed the limit and then keeps silent.
		for sent := 0; r.Context().Err() == nil; sent += len(chunk) {
			if strings.HasPrefix(r.URL.Path, "/stalls") && sent > limit {
				<-r.Context().Done()
				return
			}
			if _, err := io.WriteString(out, chunk); err != nil {
				return
			}
			flush()
			time.Sleep(time.Millisecond) // so that a naya that does not stop cannot fill the memory
		}
	})
	var ops []M
	paths := []string{"flows_plain", "flows_gzip", "flows_declared", "stalls_plain", "stalls_gzip", "stalls_declared"}
	for _, op := range bothFormats(u.URL, paths) {
		op["timeout"], op["response"].(M)["max_bytes"] = "60s", limit
		ops = append(ops, op)
	}
	p := start(t, config(ops...), options{})
	n := int32(0)
	for _, path := range paths {
		for _, format := range []string{"json", "text"} {
			t.Run(path+"_"+format, func(t *testing.T) {
				r, err := p.send(request{target: "/" + format + "/" + path, timeout: 10 * time.Second})
				if err != nil {
					t.Fatalf("no answer while the upstream keeps the connection open: %v", err)
				}
				wantError(t, r, 502, "OUTPUT_LIMIT_EXCEEDED")
				n++
				waitFor(t, 3*time.Second, "naya closes the upstream connection", func() bool { return ended.Load() == n })
			})
		}
	}
}
