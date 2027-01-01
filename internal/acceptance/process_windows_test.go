package acceptance

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"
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

// wantOwnConsole checks that a process has a console that it shares only with
// processes of the same job, so not with naya, and that shows no window (SPEC
// §7.4).
func wantOwnConsole(t *testing.T, p *proc, s event) {
	t.Helper()
	if !slices.Contains(s.Console, s.Pid) {
		t.Errorf("pid %d has no console: the processes on it are %v", s.Pid, s.Console)
	}
	for _, pid := range s.Console {
		if !slices.Contains(s.Job, pid) {
			t.Errorf("pid %d shares its console with pid %d, which is not in its job: console %v, job %v", s.Pid, pid, s.Console, s.Job)
		}
	}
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

var (
	createPseudoConsole   = kernel32.NewProc("CreatePseudoConsole")
	closePseudoConsole    = kernel32.NewProc("ClosePseudoConsole")
	initAttributeList     = kernel32.NewProc("InitializeProcThreadAttributeList")
	updateAttribute       = kernel32.NewProc("UpdateProcThreadAttribute")
	deleteAttributeList   = kernel32.NewProc("DeleteProcThreadAttributeList")
	errInsufficientBuffer = syscall.Errno(122)
)

// startupInfoEx is STARTUPINFOEXW.
type startupInfoEx struct {
	syscall.StartupInfo
	attributes unsafe.Pointer
}

// newPseudoConsole returns a console without a window and a function that closes
// it. That function may block until every process on the console has ended, and
// only its first call has an effect.
func newPseudoConsole(t *testing.T) (console uintptr, closeIt func()) {
	t.Helper()
	inRead, inWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	outRead, outWrite, err := os.Pipe()
	if err != nil {
		inRead.Close()
		inWrite.Close()
		t.Fatal(err)
	}
	const size = 25<<16 | 80 // COORD: 80 columns, 25 rows
	r, _, _ := createPseudoConsole.Call(size, inRead.Fd(), outWrite.Fd(), 0, uintptr(unsafe.Pointer(&console)))
	// The console has duplicates of its ends.
	inRead.Close()
	outWrite.Close()
	if uint32(r) != 0 {
		inWrite.Close()
		outRead.Close()
		t.Fatalf("CreatePseudoConsole: HRESULT %#x", uint32(r))
	}
	// Closing can wait until the output is read, so it is read all the time.
	drained := make(chan struct{})
	go func() {
		defer close(drained)
		io.Copy(io.Discard, outRead)
	}()
	closeIt = sync.OnceFunc(func() { closePseudoConsole.Call(console) })
	t.Cleanup(func() {
		done := make(chan struct{})
		go func() {
			defer close(done)
			closeIt() // waits for a call that is still running
			<-drained
			inWrite.Close()
			outRead.Close()
		}()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Error("the pseudo console could not be closed")
		}
	})
	return console, closeIt
}

// createOnConsole starts a process on a pseudo console, with files as its
// standard handles. os/exec cannot pass the console on.
func createOnConsole(console uintptr, exe string, args, env []string, files [3]*os.File) (*os.Process, error) {
	var size uintptr
	if r, _, err := initAttributeList.Call(0, 2, 0, uintptr(unsafe.Pointer(&size))); r != 0 || err != errInsufficientBuffer {
		return nil, fmt.Errorf("size of the attribute list: %v", err)
	}
	list := make([]uintptr, (size+unsafe.Sizeof(size)-1)/unsafe.Sizeof(size)) // aligned for pointers
	if r, _, err := initAttributeList.Call(uintptr(unsafe.Pointer(&list[0])), 2, 0, uintptr(unsafe.Pointer(&size))); r == 0 {
		return nil, fmt.Errorf("InitializeProcThreadAttributeList: %w", err)
	}
	// The list refers to this array until it is deleted.
	handles := make([]syscall.Handle, len(files))
	defer func() {
		deleteAttributeList.Call(uintptr(unsafe.Pointer(&list[0])))
		runtime.KeepAlive(handles)
	}()
	for i, f := range files {
		handles[i] = syscall.Handle(f.Fd())
		if err := syscall.SetHandleInformation(handles[i], syscall.HANDLE_FLAG_INHERIT, syscall.HANDLE_FLAG_INHERIT); err != nil {
			return nil, fmt.Errorf("SetHandleInformation: %w", err)
		}
	}
	const attributeHandleList, attributePseudoConsole = 0x00020002, 0x00020016
	if r, _, err := updateAttribute.Call(uintptr(unsafe.Pointer(&list[0])), 0, attributeHandleList,
		uintptr(unsafe.Pointer(&handles[0])), uintptr(len(handles))*unsafe.Sizeof(handles[0]), 0, 0); r == 0 {
		return nil, fmt.Errorf("attribute for the handles: %w", err)
	}
	// Here the value is the console handle itself, not a pointer to it.
	if r, _, err := updateAttribute.Call(uintptr(unsafe.Pointer(&list[0])), 0, attributePseudoConsole,
		console, unsafe.Sizeof(console), 0, 0); r == 0 {
		return nil, fmt.Errorf("attribute for the console: %w", err)
	}

	line := syscall.EscapeArg(exe)
	for _, a := range args {
		line += " " + syscall.EscapeArg(a)
	}
	exePtr, err := syscall.UTF16PtrFromString(exe)
	if err != nil {
		return nil, err
	}
	linePtr, err := syscall.UTF16PtrFromString(line)
	if err != nil {
		return nil, err
	}
	var block []uint16
	for _, v := range env {
		u, err := syscall.UTF16FromString(v) // with the final zero
		if err != nil {
			return nil, err
		}
		block = append(block, u...)
	}
	block = append(block, 0)

	si := new(startupInfoEx)
	si.Cb = uint32(unsafe.Sizeof(*si))
	// Without this flag the standard handles would be those of the console.
	si.Flags = syscall.STARTF_USESTDHANDLES
	si.StdInput, si.StdOutput, si.StdErr = handles[0], handles[1], handles[2]
	si.attributes = unsafe.Pointer(&list[0])
	const extendedStartupInfoPresent = 0x00080000
	var pi syscall.ProcessInformation
	if err := syscall.CreateProcess(exePtr, linePtr, nil, nil, true, syscall.CREATE_UNICODE_ENVIRONMENT|extendedStartupInfoPresent,
		&block[0], nil, &si.StartupInfo, &pi); err != nil {
		return nil, fmt.Errorf("CreateProcess: %w", err)
	}
	syscall.CloseHandle(pi.Thread)
	// The ID belongs to this process for as long as this handle is open.
	defer syscall.CloseHandle(pi.Process)
	process, err := os.FindProcess(int(pi.ProcessId))
	if err != nil {
		syscall.TerminateProcess(pi.Process, 1)
	}
	return process, err
}

// launchOnConsole is launch on a pseudo console. The log goes through a pipe.
func launchOnConsole(t *testing.T, console uintptr, cfgText string, port int) *proc {
	t.Helper()
	p := &proc{
		port: port, addr: fmt.Sprintf("127.0.0.1:%d", port),
		stderr: &lockedBuffer{}, stdout: &lockedBuffer{}, exited: make(chan struct{}),
	}
	args := []string{"serve", "-c", writeConfig(t, cfgText), "--debug"}
	env := environ(t, nil)
	var ours, theirs [3]*os.File
	closeAll := func(files [3]*os.File) {
		for _, f := range files {
			if f != nil {
				f.Close()
			}
		}
	}
	for i := range ours {
		r, w, err := os.Pipe()
		if err != nil {
			closeAll(ours)
			closeAll(theirs)
			t.Fatal(err)
		}
		if i == 0 {
			theirs[i], ours[i] = r, w
		} else {
			ours[i], theirs[i] = r, w
		}
	}
	process, err := createOnConsole(console, nayaBin, args, env, theirs)
	closeAll(theirs) // naya has the only ones now, so they end with it
	if err != nil {
		closeAll(ours)
		t.Fatal(err)
	}
	p.cmd = &exec.Cmd{Path: nayaBin, Args: append([]string{nayaBin}, args...), Process: process}
	var output sync.WaitGroup
	output.Go(func() { io.Copy(p.stdout, ours[1]) })
	output.Go(func() { io.Copy(p.stderr, ours[2]) })
	go func() {
		p.cmd.ProcessState, _ = process.Wait()
		output.Wait()
		closeAll(ours)
		close(p.exited)
	}()
	t.Cleanup(func() {
		process.Kill()
		select {
		case <-p.exited:
		case <-time.After(5 * time.Second):
			t.Error("naya could not be stopped")
		}
		log := p.stderr.String()
		if strings.Contains(log, "DATA RACE") || strings.Contains(log, "panic") {
			t.Errorf("naya reported a data race or panic:\n%s", clip(log))
		} else if t.Failed() {
			t.Logf("naya (pid %d) stderr:\n%s", process.Pid, clip(log))
		}
	})
	return p
}

// SPEC §7.4: closing the console starts the same procedure as Ctrl+C. The
// system may cut the grace period short, so nothing runs here.
func TestWIN03_ConsoleIsClosed(t *testing.T) {
	t.Parallel()
	var p *proc
	var closeConsole func()
	for attempt := 1; ; attempt++ {
		text, port := prepare(t, baseHTTP())
		var console uintptr
		console, closeConsole = newPseudoConsole(t)
		p = launchOnConsole(t, console, text, port)
		waitFor(t, 15*time.Second, "naya listens or exits", func() bool { return !p.running() || p.accepts() })
		if p.running() {
			break
		}
		if attempt == 5 || !portTaken(p.stderr.String()) {
			t.Fatalf("naya did not start (%v):\n%s", p.cmd.ProcessState, p.stderr)
		}
	}
	p.startup(t)
	// An answered request shows that serve has finished starting.
	wantError(t, p.get(t, "/none"), 404, "OPERATION_NOT_FOUND")
	// The record of that request may come late, so it does not count.
	own := func(log []M) (n int) {
		for _, m := range log {
			if _, ok := m["request_id"]; !ok {
				n++
			}
		}
		return n
	}
	before := own(p.logLines(t))

	go closeConsole() // older systems return only after naya has ended
	waitExit(t, p, 10*time.Second)
	if p.accepts() {
		t.Error("new connections are still accepted")
	}
	// Ending by the system leaves no record. The wording is not specified.
	if log := p.wholeLog(t); own(log) <= before {
		t.Errorf("nothing was logged after the console was closed, so the shutdown did not start: %v", log)
	}
	// The system gives a process 5 s after this event, and then ends it with
	// STATUS_CONTROL_C_EXIT, as it does at once without a handler. With nothing
	// to wait for, naya needs a small part of that, so 0 (SPEC §15) is expected
	// here. With a running request it could not be: its 10 s are longer.
	wantExitZero(t, p)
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
