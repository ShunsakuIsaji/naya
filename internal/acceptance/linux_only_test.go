//go:build linux

package acceptance

import (
	"fmt"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// The tests in this file have no meaning on Windows. Each comment says why.

// terminal opens a new pseudo terminal.
func terminal(t *testing.T) (master, slave *os.File) {
	t.Helper()
	master, err := os.OpenFile("/dev/ptmx", os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { master.Close() })
	control := func(request uintptr, v *int32) {
		if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, master.Fd(), request, uintptr(unsafe.Pointer(v))); e != 0 {
			t.Fatal(e)
		}
	}
	var n, unlock int32
	control(syscall.TIOCSPTLCK, &unlock)
	control(syscall.TIOCGPTN, &n)
	slave, err = os.OpenFile(fmt.Sprintf("/dev/pts/%d", n), os.O_RDWR|syscall.O_NOCTTY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { slave.Close() })
	return master, slave
}

// SPEC §7.3: a CLI has no TTY, even if naya itself was started from one. Tools
// that ask for a password open /dev/tty regardless of their stdin. On
// Windows, a hidden console of its own takes the place of this rule (SPEC
// §7.4); TestCLI09_ConsoleIsNotShared covers it.
func TestCLI09_NoTerminal(t *testing.T) {
	t.Parallel()
	_, slave := terminal(t)
	script := `if (: < /dev/tty) 2>/dev/null; then dev=true; else dev=false; fi
if [ -t 0 ] || [ -t 1 ] || [ -t 2 ]; then std=true; else std=false; fi
read -r stat < /proc/$$/stat
set -- ${stat##*) }
printf '{"dev":%s,"std":%s,"tty":%s}' $dev $std $5`
	op := cliOp("run", "/run", "/bin/sh", A{"-c", script}, nil, nil)
	p := start(t, config(op), options{tty: slave})
	// naya itself does have one, or the test would prove nothing.
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", p.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	if f := strings.Fields(string(b[strings.LastIndexByte(string(b), ')')+1:])); f[4] == "0" {
		t.Fatal("naya has no controlling terminal")
	}
	wantBody(t, p.get(t, "/run"), `{"dev":false,"std":false,"tty":0}`)
}

// SPEC §11: a descendant that has left the group may live on, but naya stops
// waiting for its stdout within a second. newDummy ends what is left. On
// Windows, a process cannot leave its job the way setsid leaves a group.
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
		if len(groupMembers(d, child[0].Pid)) != 1 {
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

// §14: problems below a request are logged with fixed words. Running out of
// file descriptors is one that can be caused from outside. Windows has no
// limit on handles that a test could lower for one process.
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

// SPEC §9: exit_code is there only if there is one. On Windows a process always
// ends with an exit code, also when another one ends it.
func TestCLI10_SignalHasNoExitCode(t *testing.T) {
	t.Parallel()
	scripts := map[string]string{"sigkill": "echo '{}'; kill -9 $$", "sigterm": "kill -15 $$", "sigsegv": "kill -11 $$"}
	var ops []M
	for id, script := range scripts {
		ops = append(ops, cliOp(id, "/"+id, "/bin/sh", A{"-c", script}, nil, nil))
	}
	p := start(t, config(ops...), options{})
	for id := range scripts {
		t.Run(id, func(t *testing.T) {
			e := wantError(t, p.get(t, "/"+id), 502, "EXECUTION_FAILED")
			if v, ok := e.Details["exit_code"]; ok {
				t.Errorf("exit_code = %v, although there is none", v)
			}
		})
	}
}
