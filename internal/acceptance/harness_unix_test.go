//go:build unix

package acceptance

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// This file and harness_windows_test.go hold what depends on the system. Much
// of this one reads /proc, so the tests themselves need Linux.

const (
	exeSuffix = ""
	// cliTimeout is the `timeout` of operations whose process must get somewhere
	// before the time is up.
	cliTimeout = time.Second
	// startLimit is for waiting until a process that naya starts has begun.
	startLimit = 5 * time.Second
	// clockTick is how much a measured duration may be too short.
	clockTick = 0
)

var errAddrInUse error = syscall.EADDRINUSE

func prepareSystem() error { return nil }

// portTaken reports whether naya failed because of the port.
func portTaken(log string) bool { return strings.Contains(log, "address already in use") }

// isReset reports whether a connection ended with a reset.
func isReset(err error) bool { return errors.Is(err, syscall.ECONNRESET) }

// offline keeps the system from fetching anything while it checks certificates.
func offline(*testing.T) map[string]string { return nil }

func baseEnviron(t *testing.T) map[string]string {
	return map[string]string{"PATH": "/usr/bin:/bin", "HOME": t.TempDir(), "USER": "tester"}
}

// sameText compares environment variables and paths.
func sameText(a, b string) bool { return a == b }

func setProcessAttributes(cmd *exec.Cmd, o options) {
	if o.tty != nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
	}
}

// stopSignals holds every way to ask naya to end.
var stopSignals = map[string]func(*proc) error{
	"SIGTERM": func(p *proc) error { return p.cmd.Process.Signal(syscall.SIGTERM) },
	"SIGINT":  func(p *proc) error { return p.cmd.Process.Signal(syscall.SIGINT) },
}

// stop asks naya to end as a service manager does.
func (p *proc) stop() error { return stopSignals["SIGTERM"](p) }

func placeDummy(t *testing.T, path string) {
	t.Helper()
	if err := os.Link(dummyBin, path); err != nil {
		t.Fatal(err)
	}
}

func (d *dummy) killLeftovers(t *testing.T) {
	for _, pid := range d.pids(t) {
		if exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", pid)); err == nil && exe == d.exe {
			syscall.Kill(pid, syscall.SIGKILL)
		}
	}
}

// groupMembers lists live (non-zombie) processes of a process group.
func groupMembers(_ *dummy, pgid int) []int {
	stats, _ := filepath.Glob("/proc/[0-9]*/stat")
	var out []int
	for _, f := range stats {
		b, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		s := string(b)
		fields := strings.Fields(s[strings.LastIndexByte(s, ')')+1:])
		if len(fields) < 3 || fields[0] == "Z" || fields[0] == "X" || fields[2] != strconv.Itoa(pgid) {
			continue
		}
		pid, _ := strconv.Atoi(filepath.Base(filepath.Dir(f)))
		out = append(out, pid)
	}
	return out
}

// wantOwnGroup checks that a process was started in a group of its own.
func wantOwnGroup(t *testing.T, p *proc, s event) {
	t.Helper()
	if s.Pgid == p.cmd.Process.Pid || s.Pgid != s.Pid {
		t.Errorf("pid %d runs in group %d, want a dedicated group", s.Pid, s.Pgid)
	}
}

// wantRootDirectory checks the working directory of a CLI (SPEC §7.3).
func wantRootDirectory(t *testing.T, s event) {
	t.Helper()
	if s.Cwd != "/" {
		t.Errorf("working directory = %q, want /", s.Cwd)
	}
}

// listeners returns the addresses on which this very process listens. Asking
// the kernel, not the port, keeps other processes out of the answer.
func (p *proc) listeners() []netip.AddrPort {
	sockets := map[string]bool{}
	fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", p.cmd.Process.Pid))
	for _, fd := range fds {
		link, _ := os.Readlink(fd)
		if inode, ok := strings.CutPrefix(link, "socket:["); ok {
			sockets[strings.TrimSuffix(inode, "]")] = true
		}
	}
	if len(sockets) == 0 {
		return nil
	}
	var out []netip.AddrPort
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, _ := os.ReadFile(table)
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" || !sockets[f[9]] {
				continue
			}
			host, port, _ := strings.Cut(f[1], ":")
			n, _ := strconv.ParseUint(port, 16, 16)
			out = append(out, netip.AddrPortFrom(kernelAddr(host), uint16(n)))
		}
	}
	return out
}

// kernelAddr reads an address of /proc/net/tcp, which consists of 32-bit words
// in the byte order of the machine, here little endian.
func kernelAddr(text string) netip.Addr {
	var b []byte
	for ; len(text) >= 8; text = text[8:] {
		n, _ := strconv.ParseUint(text[:8], 16, 32)
		b = append(b, byte(n), byte(n>>8), byte(n>>16), byte(n>>24))
	}
	a, _ := netip.AddrFromSlice(b)
	return a
}

// openFiles counts what naya holds open.
func (p *proc) openFiles(t *testing.T) int {
	t.Helper()
	list, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", p.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func boundSocket(t *testing.T) (fd, port int) {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	syscall.CloseOnExec(fd)
	t.Cleanup(func() { syscall.Close(fd) })
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(fd)
	if err != nil {
		t.Fatal(err)
	}
	return fd, sa.(*syscall.SockaddrInet4).Port
}

// deadPort returns a port that refuses connections until the test ends: it is
// bound, so nobody else can use it, but nothing listens.
func deadPort(t *testing.T) int {
	t.Helper()
	_, port := boundSocket(t)
	return port
}

// silentPort returns a port that stops answering once its queue is full,
// because the kernel drops further attempts.
func silentPort(t *testing.T) int {
	t.Helper()
	fd, port := boundSocket(t)
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	return port
}

func setReceiveBuffer(fd uintptr, size int) error {
	return syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, size)
}

// tcpConnections is a snapshot of the kernel: {local port, remote port} to
// {inode, tx_queue, rx_queue, state}.
type tcpConnections map[[2]int][4]int

func tcpTable(t *testing.T) tcpConnections {
	t.Helper()
	b, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		t.Fatal(err)
	}
	hex := func(s string) int {
		n, _ := strconv.ParseInt(s[strings.IndexByte(s, ':')+1:], 16, 64)
		return int(n)
	}
	table := tcpConnections{}
	for _, line := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		inode, _ := strconv.Atoi(f[9])
		tx, _, _ := strings.Cut(f[4], ":")
		table[[2]int{hex(f[1]), hex(f[2])}] = [4]int{inode, hex(":" + tx), hex(f[4]), hex(":" + f[3])}
	}
	return table
}

// held reports whether the server still has its side of a connection open. A
// connection that it has closed may stay in the kernel, without an inode.
func (c tcpConnections) held(server, client int) bool { return c[[2]int{server, client}][0] != 0 }

// describe is for messages about a connection.
func (c tcpConnections) describe(server, client int) string {
	return fmt.Sprintf("{inode, tx, rx, state} = %v, client %v", c[[2]int{server, client}], c[[2]int{client, server}])
}

// established reports whether the server's side is connected.
func (c tcpConnections) established(server, client int) bool {
	return c[[2]int{server, client}][3] == 1
}

// waiting returns how many bytes the server has written that the client has not
// read: those in its send buffer and those in the client's receive buffer.
func (c tcpConnections) waiting(server int, client net.Conn) int {
	port := client.LocalAddr().(*net.TCPAddr).Port
	return c[[2]int{server, port}][1] + c[[2]int{port, server}][2]
}

// delivery follows data that a test sends to naya after newDelivery.
type delivery struct {
	t     *testing.T
	port  int
	conns []net.Conn
	table tcpConnections
}

func newDelivery(t *testing.T, p *proc, conns ...net.Conn) *delivery {
	return &delivery{t: t, port: p.port, conns: conns}
}

func (d *delivery) refresh() { d.table = tcpTable(d.t) }

// state tells for connection i, on which sent bytes were written, whether all
// of them have reached naya's side and how many naya has read. known is false
// if the snapshot misses the connection.
func (d *delivery) state(i, sent int) (known, arrived bool, taken int) {
	client := d.conns[i].LocalAddr().(*net.TCPAddr).Port
	there, here := d.table[[2]int{d.port, client}], d.table[[2]int{client, d.port}]
	if there[0] == 0 || here[0] == 0 {
		return false, false, 0
	}
	return true, here[1] == 0, sent - there[2] - here[1]
}

// expectedEnviron returns what `credentials` gives to a child (SPEC §7.3) if
// naya has the variables env.
func expectedEnviron(t *testing.T, credentials string, env map[string]string, got []string) map[string]string {
	t.Helper()
	want := map[string]string{}
	if credentials == "explicit" {
		want["PATH"] = "/usr/bin:/bin"
		want["HOME"] = missingPath(t, got, "HOME")
		return want
	}
	for _, k := range []string{"HOME", "USER", "PATH"} {
		if v, ok := env[k]; ok && v != unset {
			want[k] = v
		}
	}
	return want
}

// ambientVariables are those that `ambient` passes on, with values to tell
// them apart.
func ambientVariables(t *testing.T) map[string]string {
	return map[string]string{"HOME": t.TempDir(), "USER": "someone", "PATH": "/usr/bin:/bin:/opt/none"}
}

// inheritedVariables are all that `credentials` can pass on.
var inheritedVariables = []string{"HOME", "USER", "PATH"}
