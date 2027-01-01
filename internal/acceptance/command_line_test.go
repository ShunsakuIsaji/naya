package acceptance

import (
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"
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
			if got := p.listeners(); !slices.Equal(got, []netip.AddrPort{netip.MustParseAddrPort(address)}) {
				t.Errorf("naya listens on %v, want only %s", got, address)
			}
			if got := p.startup(t)["address"]; got != address {
				t.Errorf("the startup record says %v, want %s", got, address)
			}
			return
		}
		if log := p.stderr.String(); !portTaken(log) || !strings.Contains(log, address) {
			t.Fatalf("naya did not try to listen on %s: %s", address, log)
		}
		l, err := net.Listen("tcp", address)
		if errors.Is(err, errAddrInUse) {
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
