//go:build unix

package execute

import (
	"os"
	"os/exec"
	"syscall"
	"unsafe"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

// child is a running command and the process group that it leads.
type child struct{ cmd *exec.Cmd }

func start(c *config.CLI, args []string, stdout, stderr *os.File) (*child, error) {
	cmd := &exec.Cmd{
		Path:   c.Path,
		Args:   append([]string{c.Path}, args...),
		Env:    c.Environ,
		Dir:    "/",
		Stdout: stdout,
		Stderr: stderr,
		// A new session is also a new process group, and unlike Setpgid it
		// detaches the process from the terminal naya was started on.
		SysProcAttr: &syscall.SysProcAttr{Setsid: true},
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	return &child{cmd}, nil
}

// waitExit blocks until the leader has exited, without reaping it.
func (p *child) waitExit() {
	const pPID = 1
	var info [16]uint64 // siginfo_t is at most 128 bytes
	for {
		_, _, e := syscall.Syscall6(syscall.SYS_WAITID, pPID, uintptr(p.cmd.Process.Pid),
			uintptr(unsafe.Pointer(&info)), syscall.WEXITED|syscall.WNOWAIT, 0, 0)
		if e != syscall.EINTR {
			return
		}
	}
}

// kill ends the whole group. The leader must not have been reaped yet, so that
// its PID, which is also the group ID, cannot belong to anyone else.
func (p *child) kill() { syscall.Kill(-p.cmd.Process.Pid, syscall.SIGKILL) }

// reap waits for the leader and releases it.
func (p *child) reap() { p.cmd.Wait() }

// exitCode is valid after reap. It is -1 if a signal ended the leader.
func (p *child) exitCode() int { return p.cmd.ProcessState.ExitCode() }
