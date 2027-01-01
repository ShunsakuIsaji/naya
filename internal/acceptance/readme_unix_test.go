//go:build unix

package acceptance

import (
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// This file is the counterpart of readme_windows_test.go.

// readmeShell is the name in the markers of the commands for this system.
const readmeShell = "sh"

// readerCommand passes the commands to the shell as they are. It ends at the
// first one that fails.
func readerCommand(_ *testing.T, commands string, _ bool) []string {
	return []string{"bash", "--noprofile", "--norc", "-e", "-c", commands}
}

// setReaderTerminal puts the shell and naya into one process group, the one
// that Ctrl+C reaches in a terminal.
func setReaderTerminal(cmd *exec.Cmd) { cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true} }

func pressCtrlC(t *testing.T, shell *proc) {
	t.Helper()
	if err := syscall.Kill(-shell.cmd.Process.Pid, syscall.SIGINT); err != nil {
		t.Fatalf("Ctrl+C: %v", err)
	}
}

func checkReaderExit(t *testing.T, shell *proc) {
	t.Helper()
	if code := shell.cmd.ProcessState.ExitCode(); code != 0 {
		t.Errorf("serve ended with %v, want exit code 0", shell.cmd.ProcessState)
	}
}

// readerResults reads what several calls of curl have printed.
func readerResults(t *testing.T, out string) []any {
	t.Helper()
	var all []any
	d := json.NewDecoder(strings.NewReader(out))
	d.UseNumber()
	for {
		var v any
		if err := d.Decode(&v); errors.Is(err, io.EOF) {
			return all
		} else if err != nil {
			t.Fatalf("the output is not JSON: %v\n%s", err, out)
		}
		all = append(all, v)
	}
}

// runningCopies lists the live processes of an executable.
func runningCopies(exe string) []int {
	var out []int
	links, _ := filepath.Glob("/proc/[0-9]*/exe")
	for _, link := range links {
		if got, err := os.Readlink(link); err == nil && got == exe {
			pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(link)))
			out = append(out, pid)
		}
	}
	return out
}
