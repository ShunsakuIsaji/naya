package execute

import (
	"context"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"
	"unsafe"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

const (
	maxStderr = 64 << 10
	// closeGrace is how long to wait for EOF or reaping after SIGKILL.
	closeGrace = 200 * time.Millisecond
)

func runCLI(ctx context.Context, c *config.CLI, max int, values map[string]string, res *Result) ([]byte, *Error) {
	argv := []string{c.Path}
	for _, a := range c.Args {
		argv = append(argv, a.Expand(values))
	}
	outR, outW, err := os.Pipe()
	if err != nil {
		return nil, fail(ExecutionFailed)
	}
	defer outR.Close()
	errR, errW, err := os.Pipe()
	if err != nil {
		outW.Close()
		return nil, fail(ExecutionFailed)
	}
	defer errR.Close()

	cmd := &exec.Cmd{
		Path:   c.Path,
		Args:   argv,
		Env:    c.Environ,
		Dir:    "/",
		Stdout: outW,
		Stderr: errW,
		// A new session is also a new process group, and unlike Setpgid it
		// detaches the process from the terminal naya was started on.
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
	}
	err = cmd.Start()
	outW.Close()
	errW.Close()
	if err != nil {
		return nil, fail(ExecutionFailed)
	}
	pid := cmd.Process.Pid

	stdout, stderr := capture(outR, max), capture(errR, maxStderr)
	exited := make(chan struct{})
	go func() {
		waitExit(pid)
		close(exited)
	}()

	select {
	case <-exited:
		// Descendants may still be writing, so the output is complete only at
		// EOF. The deadline in ctx bounds the wait.
		select {
		case <-stdout.done:
		case <-stdout.over:
		case <-ctx.Done():
		}
	case <-stdout.over:
	case <-ctx.Done():
	}
	finished, complete, over := closed(exited), closed(stdout.done), closed(stdout.over)

	// The leader has not been reaped yet, so its PID, which is also the group
	// ID, cannot belong to anyone else.
	syscall.Kill(-pid, syscall.SIGKILL)
	reaped := make(chan struct{})
	go func() {
		cmd.Wait()
		close(reaped)
	}()
	for _, s := range []*stream{stdout, stderr} {
		// A descendant that left the group may still hold the pipe.
		wait(s.done, closeGrace)
		s.r.Close()
		<-s.done
	}
	wait(reaped, closeGrace)

	var failure *Error
	switch {
	case over:
		failure = fail(OutputLimitExceeded)
	case !finished || !closed(reaped):
		failure = fail(ExecutionFailed)
	default:
		if code := cmd.ProcessState.ExitCode(); code >= 0 {
			res.ExitCode = &code
		}
		if !cmd.ProcessState.Success() {
			failure = fail(ExecutionFailed)
			if res.ExitCode != nil {
				failure.Details = map[string]any{"exit_code": *res.ExitCode}
			}
		} else if !complete {
			failure = fail(ExecutionFailed)
		}
	}
	if failure != nil {
		res.Stderr = stderr.data
	}
	return stdout.data, failure
}

// stream reads a pipe in the background. It keeps the first bytes and
// discards the rest so that the writer never blocks.
type stream struct {
	r    *os.File
	data []byte        // readable once done is closed
	over chan struct{} // closed when there is more than the limit
	done chan struct{} // closed at EOF or when r is closed
}

func capture(r *os.File, limit int) *stream {
	s := &stream{r: r, over: make(chan struct{}), done: make(chan struct{})}
	go func() {
		defer close(s.done)
		s.data, _ = io.ReadAll(io.LimitReader(r, int64(limit)))
		if n, _ := io.CopyN(io.Discard, r, 1); n == 1 {
			close(s.over)
			io.Copy(io.Discard, r)
		}
	}()
	return s
}

func closed(c <-chan struct{}) bool {
	select {
	case <-c:
		return true
	default:
		return false
	}
}

func wait(c <-chan struct{}, d time.Duration) {
	select {
	case <-c:
	case <-time.After(d):
	}
}

// waitExit blocks until the process has exited, without reaping it.
func waitExit(pid int) {
	const pPID = 1
	var info [16]uint64 // siginfo_t is at most 128 bytes
	for {
		_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if e != syscall.EINTR {
			return
		}
	}
}
