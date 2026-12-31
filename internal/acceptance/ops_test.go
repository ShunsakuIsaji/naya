package acceptance

import (
	"net/http"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestOPS01_OverloadIsImmediate(t *testing.T) {
	t.Parallel()
	for name, limit := range map[string]int{"configured_2": 2, "default_8": 8} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			release := make(chan struct{})
			u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-release:
				case <-r.Context().Done():
				}
				w.Write([]byte(`{"ok":true}`))
			})
			gate := d.path("gate")
			cli := cliOp("run", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"wait_file": gate, "stdout": `{"ok":true}`}), idInput())
			web := httpOp("get", "/get/{id}", u.URL, "/{{id}}", idInput())
			cli["timeout"], web["timeout"] = "30s", "30s"
			cfg := config(cli, web)
			if limit != 8 {
				setPath(cfg, "server.max_concurrency", limit)
			}
			p := start(t, cfg, options{})

			// Both executors share one limit.
			var running []*pending
			for i := range limit {
				running = append(running, p.async(request{target: []string{"/run/a", "/get/a"}[i%2]}))
			}
			runs := func() int { return u.count() + len(d.starts(t)) }
			waitFor(t, 10*time.Second, "all slots are in use", func() bool { return runs() == limit })
			for _, target := range []string{"/run/b", "/get/b"} {
				r := p.get(t, target)
				wantError(t, r, 503, "OVERLOADED")
				if r.took > time.Second {
					t.Errorf("%s: OVERLOADED took %v", target, r.took)
				}
			}
			// Validation comes before the slot (SPEC §6).
			wantError(t, p.get(t, "/run/INVALID"), 400, "INVALID_INPUT")
			if n := runs(); n != limit {
				t.Errorf("executors ran %d times, want %d", n, limit)
			}
			close(release)
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			for _, q := range running {
				wantBody(t, q.wait(t), `{"ok":true}`)
			}
			wantOK(t, p.get(t, "/run/c"))
		})
	}
}

func waitExit(t *testing.T, p *proc, within time.Duration) {
	t.Helper()
	select {
	case <-p.exited:
	case <-time.After(within):
		t.Fatalf("naya did not exit within %v", within)
	}
}

func TestOPS02_GracefulShutdown(t *testing.T) {
	t.Parallel()
	for name, sig := range map[string]syscall.Signal{"SIGTERM": syscall.SIGTERM, "SIGINT": syscall.SIGINT} {
		t.Run(name+"_completes_running_request", func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			gate := d.path("gate")
			op := cliOp("run", "/run", d.exe, A{}, d.env(M{"wait_file": gate, "stdout": `{"ok":true}`}), nil)
			op["timeout"] = "30s"
			p := start(t, config(op), options{})
			q := p.async(request{target: "/run"})
			d.waitStarts(t, 1)
			if err := p.cmd.Process.Signal(sig); err != nil {
				t.Fatal(err)
			}
			waitFor(t, 3*time.Second, "new connections are refused", func() bool { return !p.accepts() })
			if !p.running() || len(groupMembers(d.only(t).Pgid)) == 0 {
				t.Fatal("the running request was not given a grace period")
			}
			if err := os.WriteFile(gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			wantBody(t, q.wait(t), `{"ok":true}`)
			waitExit(t, p, 5*time.Second)
			wantGroupGone(t, d.only(t).Pgid, time.Second)
		})
	}
	t.Run("stops_what_exceeds_the_grace_period", func(t *testing.T) {
		t.Parallel()
		d := newDummy(t, "tool")
		op := cliOp("run", "/run", d.exe, A{}, d.env(M{"grandchild": true, "hang": true}), nil)
		op["timeout"] = "60s"
		var u *upstream
		u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-r.Context().Done():
			case <-u.done:
			}
		})
		web := httpOp("get", "/get", u.URL, "/x", nil)
		web["timeout"] = "60s"
		p := start(t, config(op, web), options{})
		stopped := []*pending{
			p.async(request{target: "/run", timeout: 30 * time.Second}), p.async(request{target: "/get", timeout: 30 * time.Second}),
		}
		waitFor(t, 5*time.Second, "the upstream was called", func() bool { return u.count() == 1 })
		waitFor(t, 5*time.Second, "grandchild is running", func() bool { return len(d.events(t, "grandchild")) == 1 })
		begin := time.Now()
		if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		waitExit(t, p, 15*time.Second)
		if took := time.Since(begin); took < 9*time.Second {
			t.Errorf("exited after %v, want a grace period of 10s", took)
		}
		for _, q := range stopped {
			wantError(t, q.wait(t), 500, "INTERNAL_ERROR")
		}
		wantGroupGone(t, d.only(t).Pgid, time.Second)
	})
}
