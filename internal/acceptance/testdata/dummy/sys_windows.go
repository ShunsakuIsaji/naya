package main

import (
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"unsafe"
)

var (
	kernel32                  = syscall.NewLazyDLL("kernel32.dll")
	user32                    = syscall.NewLazyDLL("user32.dll")
	queryInformationJobObject = kernel32.NewProc("QueryInformationJobObject")
	getConsoleProcessList     = kernel32.NewProc("GetConsoleProcessList")
	getConsoleWindow          = kernel32.NewProc("GetConsoleWindow")
	isWindowVisible           = user32.NewProc("IsWindowVisible")
	queryImageName            = kernel32.NewProc("QueryFullProcessImageNameW")
	freeConsole               = kernel32.NewProc("FreeConsole")
	attachConsole             = kernel32.NewProc("AttachConsole")
	setConsoleCtrlHandler     = kernel32.NewProc("SetConsoleCtrlHandler")
	generateConsoleCtrlEvent  = kernel32.NewProc("GenerateConsoleCtrlEvent")
)

// environ returns the whole environment block. The Go runtime adds nothing to
// the block of its own process.
func environ() []string { return os.Environ() }

// describe records what the process finds before it does anything of its own.
func describe(start map[string]any) {
	start["pgid"] = os.Getpid() // there are no process groups; the tests go by the executable

	// The list of the job that directly contains this process.
	var list struct {
		assigned, listed uint32
		pids             [256]uintptr
	}
	const jobObjectBasicProcessIDList = 3
	if r, _, err := queryInformationJobObject.Call(0, jobObjectBasicProcessIDList,
		uintptr(unsafe.Pointer(&list)), unsafe.Sizeof(list), 0); r == 0 {
		start["job_error"] = err.Error()
	} else {
		start["job"] = list.pids[:min(int(list.listed), len(list.pids))]
	}

	var console [256]uint32
	n, _, _ := getConsoleProcessList.Call(uintptr(unsafe.Pointer(&console[0])), uintptr(len(console)))
	start["console"] = console[:min(int(n), len(console))]
	if w, _, _ := getConsoleWindow.Call(); w != 0 {
		visible, _, _ := isWindowVisible.Call(w)
		start["window"] = visible != 0
	}
	start["parent"] = image(os.Getppid())
}

func image(pid int) string {
	const queryLimitedInformation = 0x1000
	h, err := syscall.OpenProcess(queryLimitedInformation, false, uint32(pid))
	if err != nil {
		return "unknown: " + err.Error()
	}
	defer syscall.CloseHandle(h)
	buf := make([]uint16, 1<<15)
	n := uint32(len(buf))
	if r, _, err := queryImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n))); r == 0 {
		return "unknown: " + err.Error()
	}
	return syscall.UTF16ToString(buf[:n])
}

func escape(*exec.Cmd) {
	fmt.Fprintln(os.Stderr, "dummy: escaped is not available on Windows")
	os.Exit(97)
}

// systemRole sends Ctrl+C to everything on the console of another process. A
// process can be attached to one console only, so the test cannot do this.
func systemRole() bool {
	if len(os.Args) != 3 || os.Args[1] != "send-ctrl-c" {
		return false
	}
	pid, err := strconv.Atoi(os.Args[2])
	check(err)
	call := func(p *syscall.LazyProc, args ...uintptr) {
		if r, _, err := p.Call(args...); r == 0 {
			check(fmt.Errorf("%s: %w", p.Name, err))
		}
	}
	freeConsole.Call() // fails if there is none, which is fine
	call(attachConsole, uintptr(pid))
	call(setConsoleCtrlHandler, 0, 1) // this process ignores what it sends
	call(generateConsoleCtrlEvent, syscall.CTRL_C_EVENT, 0)
	return true
}
