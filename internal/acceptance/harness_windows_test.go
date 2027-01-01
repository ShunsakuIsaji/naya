package acceptance

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// This file is the counterpart of harness_unix_test.go.

const (
	exeSuffix = ".exe"
	// Starting a process takes far longer than on Linux, above all the first
	// time that an executable runs.
	cliTimeout = 4 * time.Second
	startLimit = 40 * time.Second
	// The clock can advance in steps of up to 15.6 ms, at both ends of a
	// measurement.
	clockTick = 32 * time.Millisecond

	tcpListen      = 2
	tcpEstablished = 5
	tcpCloseWait   = 8
	tcpTimeWait    = 11

	queryLimitedInformation = 0x1000
)

var (
	kernel32 = syscall.NewLazyDLL("kernel32.dll")
	iphlpapi = syscall.NewLazyDLL("iphlpapi.dll")
	winsock  = syscall.NewLazyDLL("ws2_32.dll")

	generateConsoleCtrlEvent = kernel32.NewProc("GenerateConsoleCtrlEvent")
	setConsoleCtrlHandler    = kernel32.NewProc("SetConsoleCtrlHandler")
	getConsoleCP             = kernel32.NewProc("GetConsoleCP")
	allocConsole             = kernel32.NewProc("AllocConsole")
	queryImageName           = kernel32.NewProc("QueryFullProcessImageNameW")
	getExtendedTCPTable      = iphlpapi.NewProc("GetExtendedTcpTable")
	ioctlSocket              = winsock.NewProc("ioctlsocket")

	errAddrInUse error = syscall.Errno(10048) // WSAEADDRINUSE; syscall.EADDRINUSE is not what Winsock reports
)

// prepareSystem changes this test process only.
func prepareSystem() error {
	// A short name such as RUNNER~1 in the temporary directory would make paths
	// differ from those that the system reports for processes.
	dir, err := syscall.UTF16PtrFromString(os.TempDir())
	if err != nil {
		return err
	}
	buf := make([]uint16, 1<<15)
	if n, err := syscall.GetLongPathName(dir, &buf[0], uint32(len(buf))); err != nil || n == 0 {
		return fmt.Errorf("long name of %s: %v", os.TempDir(), err)
	}
	long := strings.TrimRight(syscall.UTF16ToString(buf), `\`)
	for _, k := range []string{"TEMP", "TMP"} {
		if err := os.Setenv(k, long); err != nil {
			return err
		}
	}
	// Ctrl+Break reaches a process through a console that it shares with the sender.
	if cp, _, _ := getConsoleCP.Call(); cp == 0 {
		if r, _, err := allocConsole.Call(); r == 0 {
			return fmt.Errorf("AllocConsole: %v", err)
		}
	}
	// Children inherit whether Ctrl+C is ignored, and a CI runner may ignore it.
	if r, _, err := setConsoleCtrlHandler.Call(0, 0); r == 0 {
		return fmt.Errorf("SetConsoleCtrlHandler: %v", err)
	}
	return nil
}

// portTaken reports whether naya failed because of the port.
func portTaken(log string) bool {
	return strings.Contains(log, "Only one usage of each socket address") || strings.Contains(log, "forbidden by its access permissions")
}

// isReset reports whether a connection ended with a reset.
func isReset(err error) bool {
	return errors.Is(err, syscall.WSAECONNRESET) || errors.Is(err, syscall.WSAECONNABORTED)
}

// offline keeps the system from fetching anything while it checks certificates:
// with SSL_CERT_FILE, Go does not ask Windows, which may look for updates of its
// root certificates. Nothing is trusted then.
func offline(t *testing.T) map[string]string {
	return map[string]string{"SSL_CERT_FILE": filepath.Join(t.TempDir(), "none.pem")}
}

func systemRoot() string { return os.Getenv("SystemRoot") }

func systemDir(elem ...string) string {
	return filepath.Join(append([]string{systemRoot(), "System32"}, elem...)...)
}

// commonVariables is the first row of the table in SPEC §7.4.
var commonVariables = []string{"SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "TEMP", "TMP", "ProgramData", "ProgramFiles", "ProgramFiles(x86)"}

// userVariables are the further ones of `ambient`.
var userVariables = []string{"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "USERNAME", "PATH"}

// noCurrentDirectory is always 1 for a child (SPEC §7.4). With it, cmd.exe does
// not look for programs in the working directory.
const noCurrentDirectory = "NoDefaultCurrentDirectoryInExePath"

func baseEnviron(t *testing.T) map[string]string {
	drive, home := filepath.VolumeName(systemRoot()), t.TempDir()
	env := map[string]string{
		"SystemRoot": systemRoot(), "SystemDrive": drive, "windir": systemRoot(), "ComSpec": systemDir("cmd.exe"),
		"PATHEXT": ".COM;.EXE;.BAT;.CMD", "TEMP": os.TempDir(), "TMP": os.TempDir(), "ProgramData": drive + `\ProgramData`,
		"ProgramFiles": drive + `\Program Files`, "ProgramFiles(x86)": drive + `\Program Files (x86)`,
		"PATH": pathList(systemDir(), systemRoot()), "HOME": home, "USERPROFILE": home, "USERNAME": "tester",
	}
	return env
}

// sameText compares names of variables and paths.
func sameText(a, b string) bool { return strings.EqualFold(a, b) }

func setProcessAttributes(cmd *exec.Cmd, o options) {
	// A group of its own keeps Ctrl+Break away from the tests.
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: syscall.CREATE_NEW_PROCESS_GROUP}
	if o.ownConsole {
		const createNewConsole = 0x10
		cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: createNewConsole, HideWindow: true}
	}
}

// stopSignals holds the way to ask naya to end that works on a shared console.
// TestWIN03_CtrlC covers the other one.
var stopSignals = map[string]func(*proc) error{"CTRL_BREAK": (*proc).stop}

// stop sends Ctrl+Break to the process group of naya.
func (p *proc) stop() error {
	if r, _, err := generateConsoleCtrlEvent.Call(syscall.CTRL_BREAK_EVENT, uintptr(p.cmd.Process.Pid)); r == 0 {
		return fmt.Errorf("GenerateConsoleCtrlEvent: %w", err)
	}
	return nil
}

// placeDummy copies the executable. All links of a file share one image, so a
// process of another test could keep a link from being deleted.
func placeDummy(t *testing.T, path string) {
	t.Helper()
	from, err := os.Open(dummyBin)
	if err != nil {
		t.Fatal(err)
	}
	defer from.Close()
	to, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o700)
	if err != nil {
		t.Fatal(err)
	}
	_, err = io.Copy(to, from)
	if err := errors.Join(err, to.Close()); err != nil {
		t.Fatal(err)
	}
}

// openProcess opens a live process and returns its executable.
func openProcess(pid int, access uint32) (h syscall.Handle, exe string, ok bool) {
	h, err := syscall.OpenProcess(access|queryLimitedInformation|syscall.SYNCHRONIZE, false, uint32(pid))
	if err != nil {
		return 0, "", false
	}
	buf := make([]uint16, 1<<15)
	n := uint32(len(buf))
	r, _, _ := queryImageName.Call(uintptr(h), 0, uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&n)))
	if wait, _ := syscall.WaitForSingleObject(h, 0); r == 0 || wait != syscall.WAIT_TIMEOUT {
		syscall.CloseHandle(h)
		return 0, "", false
	}
	return h, syscall.UTF16ToString(buf[:n]), true
}

// isRunning reports whether pid is a live process of this executable. Windows
// soon uses a process ID again, so the ID alone says little.
func isRunning(pid int, exe string) bool {
	h, got, ok := openProcess(pid, 0)
	if !ok {
		return false
	}
	syscall.CloseHandle(h)
	return sameText(got, exe)
}

// processesOf lists the live processes of an executable.
func processesOf(exe string) []int {
	snapshot, err := syscall.CreateToolhelp32Snapshot(syscall.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		panic(fmt.Sprintf("list of processes: %v", err))
	}
	defer syscall.CloseHandle(snapshot)
	var out []int
	e := syscall.ProcessEntry32{}
	e.Size = uint32(unsafe.Sizeof(e))
	for err = syscall.Process32First(snapshot, &e); err == nil; err = syscall.Process32Next(snapshot, &e) {
		if sameText(syscall.UTF16ToString(e.ExeFile[:]), filepath.Base(exe)) && isRunning(int(e.ProcessID), exe) {
			out = append(out, int(e.ProcessID))
		}
	}
	return out
}

// groupMembers lists the live processes that a run of d has started. There are
// no process groups, and a job cannot be opened from outside. But every dummy
// has an executable of its own, so these are all of its processes.
func groupMembers(d *dummy, _ int) []int { return processesOf(d.exe) }

func (d *dummy) killLeftovers(t *testing.T) {
	// naya's processes end with it, but the files can be deleted only when they
	// are really gone.
	deadline := time.Now().Add(5 * time.Second)
	for left := processesOf(d.exe); len(left) > 0; left = processesOf(d.exe) {
		for _, pid := range left {
			if h, exe, ok := openProcess(pid, syscall.PROCESS_TERMINATE); ok {
				if sameText(exe, d.exe) {
					syscall.TerminateProcess(h, 1)
					syscall.WaitForSingleObject(h, 1000)
				}
				syscall.CloseHandle(h)
			}
		}
		if time.Now().After(deadline) {
			t.Errorf("processes %v of %s could not be stopped", left, d.exe)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// wantOwnGroup checks that a process was in a job of its own (SPEC §7.4) before
// it did anything.
func wantOwnGroup(t *testing.T, p *proc, s event) {
	t.Helper()
	if !slices.Contains(s.Job, s.Pid) || slices.Contains(s.Job, p.cmd.Process.Pid) || slices.Contains(s.Job, os.Getpid()) {
		t.Errorf("pid %d started in a job with the processes %v (%s), want a job without naya (%d) and the tests (%d)",
			s.Pid, s.Job, s.JobError, p.cmd.Process.Pid, os.Getpid())
	}
}

// wantRootDirectory checks the working directory of a CLI (SPEC §7.4).
func wantRootDirectory(t *testing.T, s event) {
	t.Helper()
	if want := filepath.VolumeName(systemRoot()) + `\`; !sameText(s.Cwd, want) {
		t.Errorf("working directory = %q, want %s", s.Cwd, want)
	}
}

type tcpRow struct {
	local, remote netip.AddrPort
	state, pid    uint32
}

// tcpConnections is a snapshot of the kernel.
type tcpConnections []tcpRow

// readTCPTable panics if it fails, because this is a mistake of the tests.
func readTCPTable() tcpConnections {
	const ownerPIDAll, insufficientBuffer = 5, 122
	var out tcpConnections
	for _, family := range []uintptr{syscall.AF_INET, syscall.AF_INET6} {
		size := uint32(64 << 10)
		var buf []byte
		for try := 0; ; try++ {
			buf = make([]byte, size+16<<10)
			size = uint32(len(buf))
			r, _, _ := getExtendedTCPTable.Call(uintptr(unsafe.Pointer(&buf[0])), uintptr(unsafe.Pointer(&size)), 0, family, ownerPIDAll, 0)
			if r == 0 {
				break
			}
			if r != insufficientBuffer || try == 10 {
				panic(fmt.Sprintf("GetExtendedTcpTable: %v", syscall.Errno(r)))
			}
		}
		number := func(b []byte) uint32 { return binary.LittleEndian.Uint32(b) }
		end := func(addr, port []byte) netip.AddrPort { // the port is in network order
			a, _ := netip.AddrFromSlice(addr)
			return netip.AddrPortFrom(a, binary.BigEndian.Uint16(port))
		}
		rows := buf[4:]
		for range number(buf) {
			if family == syscall.AF_INET { // MIB_TCPROW_OWNER_PID
				out = append(out, tcpRow{end(rows[4:8], rows[8:]), end(rows[12:16], rows[16:]), number(rows), number(rows[20:])})
				rows = rows[24:]
			} else { // MIB_TCP6ROW_OWNER_PID
				out = append(out, tcpRow{end(rows[:16], rows[20:]), end(rows[24:40], rows[44:]), number(rows[48:]), number(rows[52:])})
				rows = rows[56:]
			}
		}
	}
	return out
}

func tcpTable(*testing.T) tcpConnections { return readTCPTable() }

// listeners returns the addresses on which this very process listens.
func (p *proc) listeners() []netip.AddrPort {
	var out []netip.AddrPort
	for _, r := range readTCPTable() {
		if r.state == tcpListen && int(r.pid) == p.cmd.Process.Pid {
			out = append(out, r.local)
		}
	}
	return out
}

// openFiles counts the connections that naya holds. The number of its handles
// would say nothing, because the Go runtime opens several for each thread.
func (p *proc) openFiles(*testing.T) int {
	n := 0
	for _, r := range readTCPTable() {
		if int(r.pid) == p.cmd.Process.Pid && r.state != tcpListen && r.state != tcpTimeWait {
			n++
		}
	}
	return n
}

func (c tcpConnections) state(server, client int) uint32 {
	for _, r := range c {
		if int(r.local.Port()) == server && int(r.remote.Port()) == client {
			return r.state
		}
	}
	return 0
}

// held reports whether the server still has its side of a connection open. One
// that it has closed may stay in the kernel, in a later state.
func (c tcpConnections) held(server, client int) bool {
	s := c.state(server, client)
	return s == tcpEstablished || s == tcpCloseWait
}

// describe is for messages about a connection. The states are those of
// MIB_TCP_STATE.
func (c tcpConnections) describe(server, client int) string {
	return fmt.Sprintf("state %d, client %d", c.state(server, client), c.state(client, server))
}

// established reports whether the server's side is connected.
func (c tcpConnections) established(server, client int) bool {
	return c.state(server, client) == tcpEstablished
}

// waiting returns how many bytes the server has written that the client has not
// read. Windows shows only those that have reached the client.
func (c tcpConnections) waiting(_ int, client net.Conn) int {
	const fionread = 0x4004667f
	var n uint32
	control(client, func(s syscall.Handle) error {
		if r, _, err := ioctlSocket.Call(uintptr(s), fionread, uintptr(unsafe.Pointer(&n))); r != 0 {
			return fmt.Errorf("FIONREAD: %w", err)
		}
		return nil
	})
	return int(n)
}

// control runs f on the socket of a connection of the tests and panics if that
// fails, because it is a mistake of the tests.
func control(c net.Conn, f func(syscall.Handle) error) {
	raw, err := c.(*net.TCPConn).SyscallConn()
	if err == nil {
		var failure error
		err = errors.Join(raw.Control(func(fd uintptr) { failure = f(syscall.Handle(fd)) }), failure)
	}
	if err != nil {
		panic(err)
	}
}

// tcpInfo is TCP_INFO_v0 of mstcpip.h.
type tcpInfo struct {
	State             uint32
	Mss               uint32
	ConnectionTimeMs  uint64
	TimestampsEnabled bool
	RttUs             uint32
	MinRttUs          uint32
	BytesInFlight     uint32
	Cwnd              uint32
	SndWnd            uint32
	RcvWnd            uint32
	RcvBuf            uint32
	BytesOut          uint64
	BytesIn           uint64
	BytesReordered    uint32
	BytesRetrans      uint32
	FastRetrans       uint32
	DupAcksIn         uint32
	TimeoutEpisodes   uint32
	SynRetrans        uint8
}

func infoOf(c net.Conn) tcpInfo {
	const sioTCPInfo = syscall.IOC_INOUT | syscall.IOC_VENDOR | 39
	var version, n uint32
	var info tcpInfo
	control(c, func(s syscall.Handle) error {
		err := syscall.WSAIoctl(s, sioTCPInfo, (*byte)(unsafe.Pointer(&version)), uint32(unsafe.Sizeof(version)),
			(*byte)(unsafe.Pointer(&info)), uint32(unsafe.Sizeof(info)), &n, nil, 0)
		return os.NewSyscallError("SIO_TCP_INFO", err)
	})
	return info
}

// delivery follows data that a test sends to naya after newDelivery.
type delivery struct {
	conns  []net.Conn
	before []uint64    // bytes sent earlier
	since  []time.Time // when everything had arrived
}

func newDelivery(_ *testing.T, _ *proc, conns ...net.Conn) *delivery {
	d := &delivery{conns: conns, since: make([]time.Time, len(conns))}
	for _, c := range conns {
		d.before = append(d.before, infoOf(c).BytesOut)
	}
	return d
}

func (d *delivery) refresh() {}

// readingTime is given to naya for reading what has arrived. Windows shows
// nobody but naya itself how much of it is still unread.
const readingTime = time.Second

func (d *delivery) state(i, sent int) (known, arrived bool, taken int) {
	info := infoOf(d.conns[i])
	if info.BytesInFlight != 0 || info.BytesOut < d.before[i]+uint64(sent) {
		d.since[i] = time.Time{}
		return true, false, 0
	}
	if d.since[i].IsZero() {
		d.since[i] = time.Now()
	}
	if time.Since(d.since[i]) >= readingTime {
		taken = sent
	}
	return true, true, taken
}

func boundSocket(t *testing.T, option int) (s syscall.Handle, port int) {
	t.Helper()
	var data syscall.WSAData
	if err := syscall.WSAStartup(0x202, &data); err != nil {
		t.Fatal(err)
	}
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, syscall.IPPROTO_TCP)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Closesocket(s) })
	if option != 0 {
		if err := syscall.SetsockoptInt(s, syscall.SOL_SOCKET, option, 1); err != nil {
			t.Fatalf("socket option %#x: %v", option, err)
		}
	}
	if err := syscall.Bind(s, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(s)
	if err != nil {
		t.Fatal(err)
	}
	return s, sa.(*syscall.SockaddrInet4).Port
}

// deadPort returns a port that refuses connections until the test ends: it is
// bound, so nobody else can use it, but nothing listens.
func deadPort(t *testing.T) int {
	t.Helper()
	_, port := boundSocket(t, 0)
	return port
}

// silentPort returns a port that never answers. A full queue would not do, as
// Windows then refuses. But with SO_CONDITIONAL_ACCEPT the system leaves the
// answer to the program, and this one gives none.
func silentPort(t *testing.T) int {
	t.Helper()
	const conditionalAccept, maximum = 0x3002, 0x7fffffff
	s, port := boundSocket(t, conditionalAccept)
	if err := syscall.Listen(s, maximum); err != nil {
		t.Fatal(err)
	}
	return port
}

func setReceiveBuffer(fd uintptr, size int) error {
	return syscall.SetsockoptInt(syscall.Handle(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
}

// expectedEnviron returns what `credentials` gives to a child (SPEC §7.4) if
// naya has the variables env. SystemRoot is always among them: os/exec adds it
// to the environment of naya as well (addCriticalEnv), so "not set" cannot occur.
func expectedEnviron(t *testing.T, credentials string, env map[string]string, got []string) map[string]string {
	t.Helper()
	all := baseEnviron(t)
	for k, v := range env {
		all[k] = v
	}
	want := map[string]string{noCurrentDirectory: "1"} // whatever naya itself has
	pass := func(names []string) {
		for _, k := range names {
			if v, ok := all[k]; ok && v != unset {
				want[k] = v
			}
		}
	}
	pass(commonVariables)
	if credentials == "ambient" {
		pass(userVariables)
		return want
	}
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		want[k] = missingPath(t, got, k)
	}
	want["PATH"] = pathList(systemDir(), systemRoot())
	if v := envValues(got, "PATH"); len(v) == 1 && sameText(v[0], want["PATH"]) {
		want["PATH"] = v[0] // in any letter case
	}
	return want
}

// ambientVariables are those that `ambient` passes on, with values to tell
// them apart. USER is none of them on Windows.
func ambientVariables(t *testing.T) map[string]string {
	home := t.TempDir()
	return map[string]string{
		"ProgramData": `C:\data of naya`, "ProgramFiles": `C:\files of naya`, "ProgramFiles(x86)": `C:\old files of naya`,
		"HOME": home, "USERPROFILE": home + `\profile`, "HOMEDRIVE": "N:", "HOMEPATH": `\home`, "APPDATA": home + `\roaming`,
		"LOCALAPPDATA": home + `\local`, "USERNAME": "someone", "PATH": pathList(systemDir(), `C:\opt\none`),
		"USER": "nobody", "USERDOMAIN": "domain", "PUBLIC": `C:\public`, "PSModulePath": `C:\modules`,
		strings.ToUpper(noCurrentDirectory): "0",
	}
}

// inheritedVariables are all that `credentials` can pass on and that can be
// missing.
var inheritedVariables = slices.Concat(commonVariables[1:], userVariables)
