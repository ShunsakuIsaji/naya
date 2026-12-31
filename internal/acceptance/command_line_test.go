package acceptance

import (
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"
)

// SPEC §15: 0 for success, 1 for the configuration and the environment, 2 for
// wrong use.
func TestCFG17_ExitCodes(t *testing.T) {
	t.Parallel()
	good := writeConfig(t, toYAML(t, baseHTTP()))
	broken := baseHTTP()
	delPath(broken, "server.auth")
	bad := writeConfig(t, toYAML(t, broken))
	notYAML := writeConfig(t, "a: [1")
	empty := writeConfig(t, "")
	missing, dir := good+".missing", t.TempDir()

	type use struct {
		want int
		args []string
	}
	uses := []use{
		{0, []string{"validate", "-c", good}}, {0, []string{"validate", "-c", good, "--check-env"}}, {0, []string{"openapi", "-c", good}},
		{2, nil}, {2, []string{"unknown"}}, {2, []string{"Validate", "-c", good}}, {2, []string{"-c", good}},
		// Options that belong to another subcommand.
		{2, []string{"validate", "-c", good, "--debug"}}, {2, []string{"openapi", "-c", good, "--debug"}},
		{2, []string{"openapi", "-c", good, "--check-env"}}, {2, []string{"serve", "-c", good, "--check-env"}},
	}
	for _, sub := range []string{"validate", "openapi", "serve"} {
		for _, path := range []string{bad, notYAML, empty, missing, dir} {
			uses = append(uses, use{1, []string{sub, "-c", path}})
		}
		uses = append(uses, use{2, []string{sub}}, use{2, []string{sub, "-c"}}, use{2, []string{sub, good}},
			use{2, []string{sub, "-c", good, "extra"}}, use{2, []string{sub, "-c", good, "--unknown"}})
	}
	for _, path := range []string{bad, missing} {
		uses = append(uses, use{1, []string{"validate", "-c", path, "--check-env"}}, use{1, []string{"serve", "-c", path, "--debug"}})
	}
	for _, u := range uses {
		name := strings.NewReplacer(good, "GOOD", bad, "BAD", notYAML, "NOT_YAML", empty, "EMPTY", dir, "DIR").Replace(strings.Join(u.args, " "))
		t.Run("naya "+name, func(t *testing.T) {
			code, out, errOut := runCLI(t, nil, u.args...)
			if code != u.want {
				t.Errorf("exit code = %d, want %d\n%s", code, u.want, errOut)
			}
			if u.want != 0 && errOut == "" {
				t.Error("nothing on stderr says what is wrong")
			}
			if u.want != 0 && len(u.args) > 0 && u.args[0] == "openapi" && out != "" {
				t.Errorf("a failed naya openapi wrote to stdout: %s", clip(out))
			}
		})
	}
}

// listenAddresses is like listenPorts, with the addresses of /proc/net/tcp.
func (p *proc) listenAddresses(t *testing.T) []string {
	t.Helper()
	var out []string
	ports := p.listenPorts()
	for _, table := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, _ := os.ReadFile(table)
		for _, line := range strings.Split(string(b), "\n") {
			f := strings.Fields(line)
			if len(f) < 10 || f[3] != "0A" {
				continue
			}
			i := strings.LastIndexByte(f[1], ':')
			port, _ := strconv.ParseInt(f[1][i+1:], 16, 32)
			if slices.Contains(ports, int(port)) {
				out = append(out, fmt.Sprintf("%s:%d", f[1][:i], port))
			}
		}
	}
	return out
}

// SPEC §3.2: the default of `listen` is 127.0.0.1:8080. The port is fixed, so
// it may be in use by somebody else. Then naya must have failed because of
// exactly this address; any other default would have started.
func TestCFG_DefaultListenAddress(t *testing.T) {
	t.Parallel()
	const address = "127.0.0.1:8080"
	c := baseHTTP()
	if _, ok := c["server"].(M)["listen"]; ok {
		t.Fatal("the configuration sets listen")
	}
	text := toYAML(t, c)
	for range 10 {
		p := launch(t, text, 8080, options{})
		waitFor(t, 15*time.Second, "naya listens or exits", func() bool { return !p.running() || len(p.listenPorts()) > 0 })
		if p.running() {
			// 127.0.0.1 in the byte order of the kernel table.
			if got := p.listenAddresses(t); !slices.Equal(got, []string{"0100007F:8080"}) {
				t.Errorf("naya listens on %v, want only %s", got, address)
			}
			if got := p.startup(t)["address"]; got != address {
				t.Errorf("the startup record says %v, want %s", got, address)
			}
			return
		}
		if log := p.stderr.String(); !strings.Contains(log, addrInUse) || !strings.Contains(log, address) {
			t.Fatalf("naya did not try to listen on %s: %s", address, log)
		}
		l, err := net.Listen("tcp", address)
		if errors.Is(err, syscall.EADDRINUSE) {
			t.Logf("%s is in use, and naya says so", address)
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		l.Close() // free again, so there is a clearer answer to get
	}
	t.Fatalf("%s was free each time, but naya could not use it", address)
}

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
// that ask for a password open /dev/tty regardless of their stdin.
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
