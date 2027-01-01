package execute

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

const (
	// procThreadAttributeJobList is PROC_THREAD_ATTRIBUTE_JOB_LIST, which
	// x/sys does not define.
	procThreadAttributeJobList = 0x0002000D
	// maxBatchLine is the longest line that cmd.exe handles, in UTF-16 units.
	maxBatchLine = 8191
)

// child is a running command and the job that holds it and its descendants.
type child struct {
	job    windows.Handle
	leader windows.Handle // closed by waitExit
	done   chan struct{}  // closed at the end of waitExit
	code   uint32         // readable once done is closed
}

// start does what os/exec cannot: the process is created inside the job, so
// that there is no moment at which it could escape or outlive naya.
func start(c *config.CLI, args []string, stdout, stderr *os.File) (_ *child, err error) {
	app, line, err := commandLine(c, args)
	if err != nil {
		return nil, err
	}
	appPtr, err := windows.UTF16PtrFromString(app)
	if err != nil {
		return nil, err
	}
	linePtr, err := windows.UTF16PtrFromString(line)
	if err != nil {
		return nil, err
	}
	env, err := envBlock(c.Environ)
	if err != nil {
		return nil, err
	}
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	dir, err := windows.UTF16PtrFromString(filepath.VolumeName(root) + `\`)
	if err != nil {
		return nil, err
	}
	stdin, err := openNull()
	if err != nil {
		return nil, err
	}
	defer windows.CloseHandle(stdin)

	job, err := newJob()
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			windows.CloseHandle(job)
		}
	}()

	attrs, err := windows.NewProcThreadAttributeList(2)
	if err != nil {
		return nil, err
	}
	defer attrs.Delete()
	jobs := []windows.Handle{job}
	if err = attrs.Update(procThreadAttributeJobList, unsafe.Pointer(&jobs[0]), unsafe.Sizeof(job)); err != nil {
		return nil, err
	}
	// Without this list the process would also inherit the pipes of commands
	// that are started at the same time, and hold them open.
	std := []windows.Handle{stdin, windows.Handle(stdout.Fd()), windows.Handle(stderr.Fd())}
	if err = attrs.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&std[0]), uintptr(len(std))*unsafe.Sizeof(std[0])); err != nil {
		return nil, err
	}

	si := &windows.StartupInfoEx{ProcThreadAttributeList: attrs.List()}
	si.Cb = uint32(unsafe.Sizeof(*si))
	si.Flags = windows.STARTF_USESTDHANDLES | windows.STARTF_USESHOWWINDOW
	si.ShowWindow = windows.SW_HIDE
	si.StdInput, si.StdOutput, si.StdErr = std[0], std[1], std[2]
	// CREATE_NO_WINDOW gives the process an invisible console of its own.
	// Without any console, each console program it starts would open a window.
	const flags = windows.CREATE_NO_WINDOW | windows.CREATE_UNICODE_ENVIRONMENT | windows.EXTENDED_STARTUPINFO_PRESENT
	var pi windows.ProcessInformation
	if err = windows.CreateProcess(appPtr, linePtr, nil, nil, true, flags, &env[0], dir, &si.StartupInfo, &pi); err != nil {
		return nil, err
	}
	windows.CloseHandle(pi.Thread)
	return &child{job: job, leader: pi.Process, done: make(chan struct{})}, nil
}

// newJob creates a job that ends its processes when its last handle is closed.
// Only naya has one, as it is not inheritable, so this also happens when naya
// itself is killed.
func newJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(job, windows.JobObjectExtendedLimitInformation, uintptr(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info))); err != nil {
		windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

// openNull returns an inheritable handle whose reader gets EOF at once.
func openNull() (windows.Handle, error) {
	name, err := windows.UTF16PtrFromString("NUL")
	if err != nil {
		return 0, err
	}
	sa := &windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(*sa))
	return windows.CreateFile(name, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, sa, windows.OPEN_EXISTING, 0, 0)
}

// commandLine returns the program to start and its command line (SPEC §7.4).
func commandLine(c *config.CLI, args []string) (app, line string, err error) {
	if c.Script == config.NoScript {
		return c.Path, windows.ComposeCommandLine(append([]string{c.Path}, args...)), nil
	}
	// Not from the environment, which could name another interpreter.
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return "", "", err
	}
	if c.Script == config.PowerShell {
		app = filepath.Join(system, "WindowsPowerShell", "v1.0", "powershell.exe")
		// Text keeps errors and progress from being written as CLIXML.
		argv := []string{app, "-NoLogo", "-NoProfile", "-NonInteractive", "-OutputFormat", "Text", "-File", c.Path}
		return app, windows.ComposeCommandLine(append(argv, args...)), nil
	}
	app = filepath.Join(system, "cmd.exe")
	// cmd.exe has its own quoting rules. With /s it removes the first and the
	// last quotation mark after /c and keeps the rest. Arguments need no
	// escaping: the configuration and the effective schema exclude quotation
	// marks, a \ at the end, and everything that is special between quotation
	// marks. /e:on enables "%~1" whatever the registry says.
	var b strings.Builder
	b.WriteString(`"` + app + `" /d /e:on /v:off /s /c ""` + c.Path + `"`)
	for _, a := range args {
		b.WriteString(` "` + a + `"`)
	}
	b.WriteString(`"`)
	if len(utf16.Encode([]rune(b.String()))) > maxBatchLine {
		// cmd.exe must not get the chance to run a part of it.
		return "", "", errors.New("command line too long")
	}
	return app, b.String(), nil
}

// envBlock encodes NAME=value strings for CreateProcess, sorted by name.
func envBlock(environ []string) ([]uint16, error) {
	name := func(kv string) string {
		k, _, _ := strings.Cut(kv, "=")
		return strings.ToUpper(k)
	}
	environ = slices.Clone(environ)
	slices.SortFunc(environ, func(a, b string) int { return strings.Compare(name(a), name(b)) })
	var block []uint16
	for _, kv := range environ {
		u, err := windows.UTF16FromString(kv) // ends with NUL
		if err != nil {
			return nil, err
		}
		block = append(block, u...)
	}
	if block == nil {
		block = []uint16{0} // an empty block also ends with two
	}
	return append(block, 0), nil
}

// waitExit blocks until the leader has exited.
func (p *child) waitExit() {
	defer close(p.done)
	defer windows.CloseHandle(p.leader)
	p.code = 1 // unless known better, not a success
	if _, err := windows.WaitForSingleObject(p.leader, windows.INFINITE); err != nil {
		return
	}
	var code uint32
	if windows.GetExitCodeProcess(p.leader, &code) == nil {
		p.code = code
	}
}

// kill ends every process in the job.
func (p *child) kill() {
	windows.TerminateJobObject(p.job, 1)
	windows.CloseHandle(p.job)
}

// reap waits until waitExit has released the leader.
func (p *child) reap() { <-p.done }

// exitCode is valid after reap. Windows has unsigned 32-bit exit codes.
func (p *child) exitCode() int { return int(p.code) }
