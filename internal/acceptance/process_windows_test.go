package acceptance

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// programs are the kinds of `command` that naya starts in different ways. Each
// runs the dummy, directly or from a script.
func programs(t *testing.T, d *dummy) map[string]string {
	return map[string]string{
		"exe": d.exe, "cmd": newScript(t, d, "run.cmd", forwardBatch), "bat": newScript(t, d, "run.bat", forwardBatch), "ps1": newScript(t, d, "run.ps1", forwardPS),
	}
}

var programKinds = []string{"exe", "cmd", "bat", "ps1"}

// wantAllGone waits for the end of every dummy and of the interpreter that
// started the first one.
func wantAllGone(t *testing.T, p *proc, d *dummy, within time.Duration) {
	t.Helper()
	wantGroupGone(t, d, 0, within)
	s := d.starts(t)[0]
	if s.Ppid == p.cmd.Process.Pid {
		return
	}
	waitFor(t, within, fmt.Sprintf("the interpreter %s (pid %d) has ended", s.Parent, s.Ppid), func() bool { return !isRunning(s.Ppid, s.Parent) })
}

// wantOwnConsole checks that a process shares no console with naya and shows no
// window (SPEC §7.4).
func wantOwnConsole(t *testing.T, p *proc, s event) {
	t.Helper()
	if slices.Contains(s.Console, p.cmd.Process.Pid) || slices.Contains(s.Console, os.Getpid()) {
		t.Errorf("pid %d shares a console with %v, among them naya (%d) or the tests (%d)", s.Pid, s.Console, p.cmd.Process.Pid, os.Getpid())
	}
	if s.Window {
		t.Errorf("pid %d has a visible console window", s.Pid)
	}
}

// family starts three generations that hold stdout and never end.
func family() M { return M{"grandchild": true, "depth": 2, "hang": true} }

// waitFamily waits until all generations run.
func waitFamily(t *testing.T, d *dummy) {
	t.Helper()
	waitFor(t, startLimit, "three generations run", func() bool {
		return len(d.events(t, "grandchild")) == 2 && len(processesOf(d.exe)) == 3
	})
}

func TestWIN01_DescendantsEndWithTheTimeout(t *testing.T) {
	t.Parallel()
	for _, kind := range programKinds {
		for name, b := range map[string]M{"parent_hangs": family(), "parent_exits": {"grandchild": true, "depth": 2, "stdout": `{"ok":true}`}} {
			if kind == "ps1" && name == "parent_exits" {
				continue // how long PowerShell waits for descendants is its own matter
			}
			t.Run(kind+"_"+name, func(t *testing.T) {
				t.Parallel()
				d := newDummy(t, "tool")
				op := cliOp("run", "/run", programs(t, d)[kind], A{}, d.scriptEnv(b), nil)
				timeout := 2 * cliTimeout
				if kind == "ps1" {
					timeout = 20 * time.Second // PowerShell itself starts slowly
				}
				op["timeout"] = timeout.String()
				p := start(t, config(op), options{debug: true})
				r := p.do(t, request{target: "/run", timeout: timeout + 10*time.Second})
				wantError(t, r, 504, "EXECUTION_TIMEOUT")
				if r.took > timeout+time.Second {
					t.Errorf("answered after %v, want at most %v", r.took, timeout+time.Second)
				}
				if got := d.events(t, "grandchild"); len(got) != 2 {
					t.Fatalf("%d descendants were started, want 2: %+v", len(got), got)
				}
				wantOwnGroup(t, p, d.only(t))
				for _, e := range d.events(t, "grandchild") {
					waitFor(t, time.Second, fmt.Sprintf("descendant %d has ended", e.Pid), func() bool { return !isRunning(e.Pid, d.exe) })
				}
				wantAllGone(t, p, d, time.Second)
			})
		}
	}
}

// SPEC §7.4: the other reasons to stop the job, and what is left after success.
func TestWIN01_DescendantsEndWithTheRun(t *testing.T) {
	t.Parallel()
	for _, kind := range programKinds {
		t.Run(kind+"_disconnect", func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(family()), nil)), options{debug: true})
			c, _ := dial(t, p)
			if _, err := c.Write([]byte(request{method: "GET", target: "/run", host: p.addr}.wire())); err != nil {
				t.Fatal(err)
			}
			waitFamily(t, d)
			c.Close()
			wantAllGone(t, p, d, time.Second)
		})
		if kind == "ps1" {
			continue // PowerShell passes output on in lines, and when it likes
		}
		t.Run(kind+"_output_limit", func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			op := scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(M{"grandchild": true, "depth": 2, "stdout_bytes": 200_000, "linger": true}), nil)
			op["response"].(M)["max_bytes"] = 1000
			p := start(t, config(op), options{debug: true})
			wantError(t, slowGet(t, p, "/run"), 502, "OUTPUT_LIMIT_EXCEEDED")
			wantAllGone(t, p, d, time.Second)
		})
	}
	for _, kind := range []string{"exe", "cmd"} {
		t.Run(kind+"_success", func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(M{"leftover": true, "stdout": `{"ok":true}`}), nil)), options{debug: true})
			wantBody(t, slowGet(t, p, "/run"), `{"ok":true}`)
			if len(d.events(t, "grandchild")) != 1 {
				t.Fatal("the leftover process was not started")
			}
			wantAllGone(t, p, d, time.Second)
		})
	}
}

func TestWIN02_DescendantsEndWithNaya(t *testing.T) {
	t.Parallel()
	for _, kind := range programKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(family()), nil)), options{debug: true})
			p.async(request{target: "/run", timeout: 60 * time.Second}) // it gets no answer
			waitFamily(t, d)
			if err := p.cmd.Process.Kill(); err != nil { // TerminateProcess
				t.Fatal(err)
			}
			waitExit(t, p, 5*time.Second)
			if code := p.cmd.ProcessState.ExitCode(); code != 1 {
				t.Errorf("exit code = %d; naya ended before it was killed", code)
			}
			wantAllGone(t, p, d, 5*time.Second)
		})
	}
}

// finishing runs an operation that ends only after naya was told to stop.
func finishing(t *testing.T, kind string, o options, stop func(*testing.T, *proc)) {
	t.Helper()
	d := newDummy(t, "tool")
	gate := d.path("gate")
	p := start(t, config(scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(M{"wait_file": gate, "stdout": `{"ok":true}`}), nil)), o)
	q := p.async(request{target: "/run", timeout: 60 * time.Second})
	waitFor(t, startLimit, "the operation runs", func() bool { return len(d.starts(t)) == 1 })
	stop(t, p)
	waitFor(t, 3*time.Second, "new connections are refused", func() bool { return !p.accepts() })
	if !p.running() || len(processesOf(d.exe)) != 1 {
		t.Fatalf("the running request was not given a grace period (naya runs: %v, processes: %v)", p.running(), processesOf(d.exe))
	}
	touch(t, gate)
	wantBody(t, q.wait(t), `{"ok":true}`)
	waitExit(t, p, 8*time.Second)
	wantExitZero(t, p)
	wantAllGone(t, p, d, time.Second)
}

func TestWIN03_CtrlBreakCompletesRunningRequests(t *testing.T) {
	t.Parallel()
	for _, kind := range programKinds {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			finishing(t, kind, options{debug: true}, func(t *testing.T, p *proc) {
				if err := p.stop(); err != nil {
					t.Fatal(err)
				}
			})
		})
	}
}

// SPEC §7.4: Ctrl+C does the same. It goes to everything on a console, so naya
// gets a console of its own here, and a helper without one sends it there.
func TestWIN03_CtrlC(t *testing.T) {
	t.Parallel()
	send := func(t *testing.T, p *proc) {
		t.Helper()
		cmd := exec.Command(dummyBin, "send-ctrl-c", strconv.Itoa(p.cmd.Process.Pid))
		const detachedProcess = 0x8
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess}
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("sending Ctrl+C: %v: %s", err, out)
		}
	}
	t.Run("idle", func(t *testing.T) {
		t.Parallel()
		p := start(t, baseHTTP(), options{ownConsole: true, debug: true})
		p.startup(t)
		wantError(t, p.get(t, "/none"), 404, "OPERATION_NOT_FOUND")
		send(t, p)
		waitExit(t, p, 5*time.Second)
		wantExitZero(t, p)
		p.wholeLog(t)
	})
	for _, kind := range []string{"exe", "cmd"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			finishing(t, kind, options{ownConsole: true, debug: true}, send)
		})
	}
}

// SPEC §7.4: the grace period ends for descendants of scripts, too.
// TestOPS02_GracefulShutdown has the same for an .exe file.
func TestWIN03_GracePeriodEnds(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cmd", "ps1"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(scriptOp("run", programs(t, d)[kind], A{}, d.scriptEnv(family()), nil)), options{debug: true})
			q := p.async(request{target: "/run", timeout: 70 * time.Second})
			waitFamily(t, d)
			begin := time.Now()
			if err := p.stop(); err != nil {
				t.Fatal(err)
			}
			waitExit(t, p, 15*time.Second)
			wantExitZero(t, p)
			if took := time.Since(begin); took < 9*time.Second {
				t.Errorf("exited after %v, want a grace period of 10s", took)
			}
			wantError(t, q.wait(t), 500, "INTERNAL_ERROR")
			wantAllGone(t, p, d, time.Second)
		})
	}
}

// The counterpart of TestCLI09_NoTerminal.
func TestCLI09_ConsoleIsNotShared(t *testing.T) {
	t.Parallel()
	for name, o := range map[string]options{"console_of_the_tests": {}, "own_console": {ownConsole: true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(cliOp("run", "/run", d.exe, A{}, d.env(M{"stdout": "{}"}), nil)), o)
			wantOK(t, p.get(t, "/run"))
			wantOwnConsole(t, p, d.only(t))
			wantOwnGroup(t, p, d.only(t))
		})
	}
}

// Exit codes have 32 bits on Windows.
func TestCLI10_LargeExitCodes(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	var ops []M
	codes := []string{"256", "259", "1000", "2147483647"} // 259 is STILL_ACTIVE
	for _, code := range codes {
		n, _ := strconv.Atoi(code)
		ops = append(ops, cliOp("exit_"+code, "/exit_"+code, d.exe, A{}, d.env(M{"stdout": "{}", "exit": n}), nil))
	}
	p := start(t, config(ops...), options{debug: true})
	for _, code := range codes {
		t.Run(code, func(t *testing.T) {
			r := p.get(t, "/exit_"+code)
			wantDetail(t, wantError(t, r, 502, "EXECUTION_FAILED"), "exit_code", code)
			if log := mustJSON(p.logFor(t, r.header.Get("X-Request-Id"))); !strings.Contains(log, ":"+code) {
				t.Errorf("the log record lacks the exit code %s: %s", code, log)
			}
		})
	}
}
