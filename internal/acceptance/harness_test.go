// Package acceptance drives the built naya binary over HTTP and the CLI.
// Expected values come from SPEC.md and ACCEPTANCE.md only.
package acceptance

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"
)

type (
	M = map[string]any
	A = []any
)

var (
	nayaBin  string
	dummyBin string
)

func TestMain(m *testing.M) { os.Exit(runMain(m)) }

func runMain(m *testing.M) int {
	if err := prepareSystem(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	dir, err := os.MkdirTemp("", "naya-acceptance-")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer os.RemoveAll(dir)
	nayaBin = filepath.Join(dir, "naya"+exeSuffix)
	dummyBin = filepath.Join(dir, "dummy"+exeSuffix)

	args := []string{"build", "-o", nayaBin}
	if os.Getenv("NAYA_TEST_RACE") == "1" {
		args = append(args, "-race")
	}
	for _, b := range []struct {
		dir  string
		args []string
	}{
		{"../..", append(args, "./cmd/naya")},
		{".", []string{"build", "-ldflags=-s -w", "-o", dummyBin, "./testdata/dummy"}},
	} {
		cmd := exec.Command("go", b.args...)
		cmd.Dir = b.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "go %s: %v\n%s", strings.Join(b.args, " "), err, out)
			return 1
		}
	}
	return m.Run()
}

// ---- small helpers ----

func waitFor(t *testing.T, d time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("not satisfied within %v: %s", d, what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// unique returns a value that cannot occur by accident in any output.
func unique(prefix string) string {
	b := make([]byte, 12)
	rand.Read(b)
	return prefix + hex.EncodeToString(b)
}

// freePort returns a port chosen by the kernel. Another process may still take
// it before naya binds it; startText then moves to another port.
func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", ":0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

// pct percent-encodes everything except ASCII letters and digits.
func pct(s string) string {
	var b strings.Builder
	for i := range len(s) {
		c := s[i]
		if c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func decodeJSON(t *testing.T, b []byte) any {
	t.Helper()
	d := json.NewDecoder(bytes.NewReader(b))
	d.UseNumber()
	var v any
	if err := d.Decode(&v); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, b)
	}
	if _, err := d.Token(); err != io.EOF {
		t.Fatalf("trailing data after JSON:\n%s", b)
	}
	return v
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return string(b)
}

func mustNotContain(t *testing.T, where, text string, banned ...string) {
	t.Helper()
	for _, s := range banned {
		if strings.Contains(text, s) {
			t.Errorf("%s contains %q:\n%s", where, s, clip(text))
		}
	}
}

func clip(s string) string {
	if len(s) > 4000 {
		return s[:4000] + "...(clipped)"
	}
	return s
}

// ---- configuration ----

func config(ops ...M) M {
	list := A{}
	for _, o := range ops {
		list = append(list, o)
	}
	return M{"version": "1", "server": M{"auth": "none"}, "operations": list}
}

// input builds an input schema in which every property is required.
func input(props M) M {
	s := M{"type": "object", "additionalProperties": false, "properties": props}
	if len(props) > 0 {
		req := []string{}
		for k := range props {
			req = append(req, k)
		}
		slices.Sort(req)
		s["required"] = req
	}
	return s
}

func object(props M) M {
	s := input(props)
	return s
}

func anyObject() M { return M{"type": "object", "additionalProperties": true, "properties": M{}} }

func str(pattern string) M { return M{"type": "string", "maxLength": 64, "pattern": pattern} }

func baseOp(id, route string, in M) M {
	return M{
		"id": id, "description": "Operation " + id,
		"route":     M{"method": "GET", "path": route},
		"read_only": true, "timeout": "10s", "input": input(in),
		"response": M{"format": "json", "extract": "."},
		"output":   anyObject(),
	}
}

func httpOp(id, route, base, path string, in M) M {
	op := baseOp(id, route, in)
	op["http"] = M{"method": "GET", "base_url": base, "path": path, "credentials": "none"}
	if strings.HasPrefix(base, "http://") {
		op["http"].(M)["allow_insecure_http"] = true
	}
	return op
}

func cliOp(id, route, command string, args A, env M, in M) M {
	op := baseOp(id, route, in)
	op["cli"] = M{"command": command, "args": args, "credentials": "explicit"}
	if env != nil {
		op["cli"].(M)["env"] = env
	}
	return op
}

// setPath sets a dotted path such as "operations.0.http.method"; del removes it.
func setPath(c M, path string, v any) { editPath(c, path, v, false) }
func delPath(c M, path string)        { editPath(c, path, nil, true) }

func editPath(c any, path string, v any, del bool) {
	keys := strings.Split(path, ".")
	for i, k := range keys {
		last := i == len(keys)-1
		switch n := c.(type) {
		case M:
			if !last {
				c = n[k]
				continue
			}
			if del {
				if _, ok := n[k]; !ok {
					panic("no such key: " + path)
				}
				delete(n, k)
			} else {
				n[k] = v
			}
		case A:
			idx, err := strconv.Atoi(k)
			if err != nil {
				panic(err)
			}
			if last {
				n[idx] = v
			} else {
				c = n[idx]
			}
		default:
			panic("bad path: " + path)
		}
	}
}

func toYAML(t *testing.T, cfg M) string {
	t.Helper()
	b, err := yaml.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func writeConfig(t *testing.T, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "naya.yaml")
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

// ---- running naya ----

type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

type options struct {
	env   map[string]string // added to a minimal environment
	debug bool
	// stderr replaces the captured log if set.
	stderr *os.File
	// dir is the working directory of naya if set.
	dir string
	// wrap is put before the command line of naya and must exec it.
	wrap []string
	// tty becomes stdin and the controlling terminal if set (Linux only).
	tty *os.File
	// ownConsole gives naya a console of its own instead of the one of the
	// tests (Windows only).
	ownConsole bool
}

// unset removes a variable from the minimal environment.
const unset = "\x00unset"

func environ(t *testing.T, env map[string]string) []string {
	merged := baseEnviron(t)
	for k, v := range env {
		merged[k] = v
	}
	var out []string
	for k, v := range merged {
		if v != unset {
			out = append(out, k+"="+v)
		}
	}
	return out
}

// runCLI runs a naya subcommand to completion.
func runCLI(t *testing.T, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	return runCLIIn(t, "", env, args...)
}

// runCLIIn is runCLI in another working directory.
func runCLIIn(t *testing.T, dir string, env map[string]string, args ...string) (code int, stdout, stderr string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, nayaBin, args...)
	// A naya built with -race sleeps for a second before it exits with 0. That
	// gives other goroutines time to race, which only matters for a server:
	// launch keeps the default. A race is still reported and still exits with 66.
	cmd.Env, cmd.Dir = append(environ(t, env), "GORACE=atexit_sleep_ms=0"), dir
	var o, e bytes.Buffer
	cmd.Stdout, cmd.Stderr = &o, &e
	err := cmd.Run()
	// A test that only expects a failure would take the exit code 66 for one.
	if strings.Contains(e.String(), "DATA RACE") {
		t.Errorf("naya %v reported a data race:\n%s", args, clip(e.String()))
	}
	if ctx.Err() != nil {
		t.Fatalf("naya %v did not finish", args)
	}
	var ee *exec.ExitError
	if err != nil && !errors.As(err, &ee) {
		t.Fatal(err)
	}
	return cmd.ProcessState.ExitCode(), o.String(), e.String()
}

type proc struct {
	cmd    *exec.Cmd
	port   int
	addr   string
	stderr *lockedBuffer
	stdout *lockedBuffer
	exited chan struct{}
}

func launch(t *testing.T, cfgText string, port int, o options) *proc {
	t.Helper()
	args := []string{"serve", "-c", writeConfig(t, cfgText)}
	if o.debug {
		args = append(args, "--debug")
	}
	line := append(append(slices.Clone(o.wrap), nayaBin), args...)
	p := &proc{
		cmd: exec.Command(line[0], line[1:]...), port: port,
		addr:   fmt.Sprintf("127.0.0.1:%d", port),
		stderr: &lockedBuffer{}, stdout: &lockedBuffer{}, exited: make(chan struct{}),
	}
	p.cmd.Env, p.cmd.Dir = environ(t, o.env), o.dir
	setProcessAttributes(p.cmd, o)
	p.cmd.Stdout, p.cmd.Stderr = p.stdout, p.stderr
	if o.stderr != nil {
		p.cmd.Stderr = o.stderr
	}
	// An open, silent stdin: a child that inherits it would block (CLI-09).
	var stdin io.Closer = io.NopCloser(nil)
	if o.tty != nil {
		p.cmd.Stdin = o.tty
	} else {
		var err error
		if stdin, err = p.cmd.StdinPipe(); err != nil {
			t.Fatal(err)
		}
	}
	if err := p.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { p.cmd.Wait(); close(p.exited) }()
	t.Cleanup(func() {
		end := "stopped by the test"
		if !p.running() {
			end = p.cmd.ProcessState.String()
		}
		p.cmd.Process.Kill()
		stdin.Close()
		select {
		case <-p.exited:
		case <-time.After(5 * time.Second):
			t.Error("naya could not be stopped")
		}
		log := p.stderr.String()
		if strings.Contains(log, "DATA RACE") || strings.Contains(log, "panic") {
			t.Errorf("naya reported a data race or panic:\n%s", clip(log))
		} else if t.Failed() {
			t.Logf("naya (pid %d, %s) stderr:\n%s", p.cmd.Process.Pid, end, clip(log))
		}
	})
	return p
}

func (p *proc) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

func (p *proc) connectable() bool {
	c, err := net.DialTimeout("tcp", p.addr, time.Second)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

// listenPorts returns the ports on which this very process listens.
func (p *proc) listenPorts() []int {
	var out []int
	for _, a := range p.listeners() {
		if n := int(a.Port()); !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// accepts reports whether new connections reach this process.
func (p *proc) accepts() bool { return slices.Contains(p.listenPorts(), p.port) && p.connectable() }

func prepare(t *testing.T, cfg M) (string, int) {
	t.Helper()
	port := freePort(t)
	if s, ok := cfg["server"].(M); ok {
		listen, _ := s["listen"].(string)
		if listen == "" {
			listen = "127.0.0.1:PORT"
		}
		s["listen"] = strings.ReplaceAll(listen, "PORT", strconv.Itoa(port))
	}
	return toYAML(t, cfg), port
}

func start(t *testing.T, cfg M, o options) *proc {
	t.Helper()
	text, port := prepare(t, cfg)
	return startText(t, text, port, o)
}

func startText(t *testing.T, text string, port int, o options) *proc {
	t.Helper()
	for attempt := 1; ; attempt++ {
		p := launch(t, text, port, o)
		deadline := time.Now().Add(15 * time.Second)
		for p.running() {
			if p.accepts() {
				return p
			}
			if time.Now().After(deadline) {
				t.Fatalf("naya did not listen on port %d in time:\n%s", port, p.stderr)
			}
			time.Sleep(3 * time.Millisecond)
		}
		// Only a lost race for the port justifies another attempt. A redirected
		// stderr hides the reason.
		if attempt == 5 || o.stderr == nil && !portTaken(p.stderr.String()) {
			t.Fatalf("naya did not start (exit %d):\n%s\nconfig:\n%s", p.cmd.ProcessState.ExitCode(), p.stderr, clip(text))
		}
		next := freePort(t)
		text = strings.ReplaceAll(text, fmt.Sprintf(":%d", port), fmt.Sprintf(":%d", next))
		port = next
	}
}

// refused asserts "does not start": exit code 1 without ever listening, on the
// configured port or any other.
func refused(t *testing.T, text string, port int, env map[string]string) string {
	t.Helper()
	return refusedIn(t, "", text, port, env)
}

// refusedIn is refused in another working directory.
func refusedIn(t *testing.T, dir, text string, port int, env map[string]string) string {
	t.Helper()
	p := launch(t, text, port, options{env: env, dir: dir})
	deadline := time.Now().Add(10 * time.Second)
	for p.running() {
		if ports := p.listenPorts(); len(ports) > 0 {
			t.Fatalf("naya listens on %v although the configuration is invalid:\n%s", ports, clip(text))
		}
		if time.Now().After(deadline) {
			t.Fatal("naya neither exited nor listened")
		}
		time.Sleep(time.Millisecond)
	}
	if code := p.cmd.ProcessState.ExitCode(); code != 1 {
		t.Errorf("exit code = %d, want 1\n%s", code, p.stderr)
	}
	out := p.stderr.String() + p.stdout.String()
	if portTaken(out) {
		t.Errorf("naya accepted the invalid configuration and tried to listen:\n%s", out)
	}
	return out
}

// ---- raw HTTP client ----

type request struct {
	method  string // default GET
	target  string // sent verbatim
	host    string // default naya's address
	headers []string
	body    string
	chunked bool
	timeout time.Duration
}

type response struct {
	status int
	header http.Header
	body   []byte
	took   time.Duration
}

func (p *proc) send(r request) (*response, error) {
	if r.method == "" {
		r.method = "GET"
	}
	if r.host == "" {
		r.host = p.addr
	} else if r.host == "EMPTY" {
		r.host = ""
	}
	if r.timeout == 0 {
		r.timeout = 20 * time.Second
	}
	begin := time.Now()
	c, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	c.SetDeadline(begin.Add(r.timeout))
	if _, err := io.WriteString(c, r.wire()); err != nil {
		return nil, err
	}
	res, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: r.method})
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return nil, err
	}
	return &response{res.StatusCode, res.Header, b, time.Since(begin)}, nil
}

func (r request) wire() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n", r.method, r.target, r.host)
	for i := 0; i+1 < len(r.headers); i += 2 {
		fmt.Fprintf(&b, "%s: %s\r\n", r.headers[i], r.headers[i+1])
	}
	switch {
	case r.chunked:
		fmt.Fprintf(&b, "Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(r.body), r.body)
	case r.body != "":
		fmt.Fprintf(&b, "Content-Length: %d\r\n\r\n%s", len(r.body), r.body)
	default:
		b.WriteString("\r\n")
	}
	return b.String()
}

func (p *proc) do(t *testing.T, r request) *response {
	t.Helper()
	res, err := p.send(r)
	if err != nil {
		t.Fatalf("%s %s: %v", r.method, r.target, err)
	}
	return res
}

func (p *proc) get(t *testing.T, target string, headers ...string) *response {
	t.Helper()
	return p.do(t, request{target: target, headers: headers})
}

type pending struct {
	res *response
	err error
	ch  chan struct{}
}

func (p *proc) async(r request) *pending {
	q := &pending{ch: make(chan struct{})}
	go func() { defer close(q.ch); q.res, q.err = p.send(r) }()
	return q
}

func (q *pending) wait(t *testing.T) *response {
	t.Helper()
	<-q.ch
	if q.err != nil {
		t.Fatalf("pending request failed: %v", q.err)
	}
	return q.res
}

func (r *response) all() string {
	var b bytes.Buffer
	r.header.Write(&b)
	return b.String() + "\n" + string(r.body)
}

func wantOK(t *testing.T, r *response) any {
	t.Helper()
	if r.status != 200 {
		t.Fatalf("status = %d, want 200: %s", r.status, clip(string(r.body)))
	}
	return decodeJSON(t, r.body)
}

func wantBody(t *testing.T, r *response, want string) {
	t.Helper()
	got := mustJSON(wantOK(t, r))
	if w := mustJSON(decodeJSON(t, []byte(want))); got != w {
		t.Errorf("body = %s, want %s", clip(got), w)
	}
}

type apiError struct {
	Code      string `json:"code"`
	Message   string `json:"message"`
	RequestID string `json:"request_id"`
	Details   M      `json:"details"`
}

// wantError checks the whole error envelope of SPEC §9.
func wantError(t *testing.T, r *response, status int, code string) apiError {
	t.Helper()
	if r.status != status {
		t.Errorf("status = %d, want %d (%s): %s", r.status, status, code, clip(string(r.body)))
	}
	var env struct{ Error *apiError }
	d := json.NewDecoder(bytes.NewReader(r.body))
	d.UseNumber()
	d.DisallowUnknownFields()
	if err := d.Decode(&env); err != nil || env.Error == nil {
		t.Fatalf("want error envelope with %s, got (%v): %s", code, err, clip(string(r.body)))
	}
	e := *env.Error
	if e.Code != code {
		t.Errorf("code = %q, want %q: %s", e.Code, code, r.body)
	}
	if e.Message == "" {
		t.Error("message is empty")
	}
	if id := r.header.Get("X-Request-Id"); id == "" || id != e.RequestID {
		t.Errorf("X-Request-Id = %q, request_id = %q", id, e.RequestID)
	}
	checkDetails(t, e, r.body)
	return e
}

// checkDetails allows exactly what the table of SPEC §9 lists for each code.
func checkDetails(t *testing.T, e apiError, body []byte) {
	t.Helper()
	var required, optional []string
	switch e.Code {
	case "INVALID_INPUT":
		required, optional = []string{"rule"}, []string{"field"}
	case "UPSTREAM_ERROR":
		required = []string{"upstream_status"}
	case "EXECUTION_FAILED":
		optional = []string{"exit_code"} // "if any"; the tests of CLI-10 tell when
	}
	for _, k := range required {
		if _, ok := e.Details[k]; !ok {
			t.Errorf("details of %s lack %s: %s", e.Code, k, body)
		}
	}
	for k, v := range e.Details {
		if !slices.Contains(required, k) && !slices.Contains(optional, k) {
			t.Errorf("details of %s have the extra item %s: %s", e.Code, k, body)
			continue
		}
		s, isText := v.(string)
		n, isNumber := v.(json.Number)
		if k == "rule" || k == "field" {
			if !isText || s == "" {
				t.Errorf("details.%s = %v, want a non-empty string", k, v)
			}
		} else if i, err := n.Int64(); !isNumber || err != nil || i < 1 {
			t.Errorf("details.%s = %v, want a positive integer", k, v)
		}
	}
}

func wantDetail(t *testing.T, e apiError, key, want string) {
	t.Helper()
	if got := fmt.Sprint(e.Details[key]); got != want {
		t.Errorf("details.%s = %s, want %s", key, got, want)
	}
}

// ---- logs ----

func (p *proc) logLines(t *testing.T) []M {
	t.Helper()
	var out []M
	text := p.stderr.String()
	for i, line := range strings.SplitAfter(text, "\n") {
		if !strings.HasSuffix(line, "\n") {
			break // still being written
		}
		var m M
		d := json.NewDecoder(strings.NewReader(line))
		d.UseNumber()
		if err := d.Decode(&m); err != nil || d.More() {
			t.Fatalf("log line %d is not one JSON object (%v): %q", i+1, err, line)
		}
		out = append(out, m)
	}
	return out
}

// logFor waits for log records of one request.
func (p *proc) logFor(t *testing.T, id string) []M {
	t.Helper()
	if id == "" {
		t.Fatal("no request ID to look up")
	}
	var found []M
	waitFor(t, 3*time.Second, "log record with request_id "+id, func() bool {
		found = nil
		for _, m := range p.logLines(t) {
			if m["request_id"] == id {
				found = append(found, m)
			}
		}
		return len(found) > 0
	})
	return found
}

// ---- upstream ----

type received struct {
	method, uri, host string
	header            http.Header
	body              string
}

type upstream struct {
	*httptest.Server
	mu   sync.Mutex
	reqs []received
	done chan struct{} // closed when the test ends
}

func newUpstream(t *testing.T, h http.HandlerFunc) *upstream { return makeUpstream(t, h, false) }

func makeUpstream(t *testing.T, h http.HandlerFunc, tls bool) *upstream {
	t.Helper()
	u := &upstream{done: make(chan struct{})}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.reqs = append(u.reqs, received{r.Method, r.RequestURI, r.Host, r.Header.Clone(), string(b)})
		u.mu.Unlock()
		if h == nil {
			io.WriteString(w, `{"ok":true}`)
			return
		}
		h(w, r)
	})
	u.Server = httptest.NewUnstartedServer(handler)
	u.Config.ErrorLog = nil
	if tls {
		u.StartTLS()
	} else {
		u.Start()
	}
	t.Cleanup(func() { close(u.done); u.CloseClientConnections(); u.Close() })
	return u
}

func (u *upstream) seen() []received {
	u.mu.Lock()
	defer u.mu.Unlock()
	return slices.Clone(u.reqs)
}

func (u *upstream) count() int { return len(u.seen()) }

func (u *upstream) last(t *testing.T) received {
	t.Helper()
	s := u.seen()
	if len(s) == 0 {
		t.Fatal("upstream received nothing")
	}
	return s[len(s)-1]
}

func body(s string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, s) }
}

// ---- dummy executable ----

type dummy struct {
	dir, exe, log string
}

// newDummy puts the dummy executable into a fresh directory. The name has no
// extension; d.exe has the one of the system.
func newDummy(t *testing.T, name string) *dummy {
	t.Helper()
	dir := t.TempDir()
	d := &dummy{dir: dir, exe: filepath.Join(dir, name+exeSuffix), log: filepath.Join(dir, "invocations.jsonl")}
	placeDummy(t, d.exe)
	t.Cleanup(func() {
		if t.Failed() {
			b, _ := os.ReadFile(d.log)
			t.Logf("records of %s:\n%s", d.exe, clip(string(b)))
		}
		d.killLeftovers(t) // what a failing test left behind; only processes of this dummy
	})
	return d
}

// env returns the `env` entry that carries the behavior; b may be nil.
func (d *dummy) env(b M) M { return M{"DUMMY": M{"value": d.behavior(b)}} }

func (d *dummy) behavior(b M) string {
	m := M{"log": d.log}
	for k, v := range b {
		m[k] = v
	}
	text := mustJSON(m)
	if len(text) < 30_000 {
		return text
	}
	// A variable has at most 32767 characters on Windows.
	file := d.path(fmt.Sprintf("behavior-%x.json", sha256.Sum256([]byte(text))))
	if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
		panic(err)
	}
	return "@" + file
}

func (d *dummy) path(name string) string { return filepath.Join(d.dir, name) }

type event struct {
	Event string
	Pid   int
	Ppid  int
	Pgid  int
	Argv  []string
	Env   []string
	Exe   string
	Cwd   string
	Bytes int
	OK    bool
	// Only on Windows: the processes in the same job and on the same console,
	// whether the console has a visible window, and the executable that started
	// this process.
	Job      []int
	JobError string `json:"job_error"`
	Console  []int
	Window   bool
	Parent   string
}

func (d *dummy) events(t *testing.T, kind string) []event {
	t.Helper()
	b, err := os.ReadFile(d.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []event
	for _, line := range strings.SplitAfter(string(b), "\n") {
		if !strings.HasSuffix(line, "\n") {
			continue
		}
		var e event
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("dummy log: %v: %s", err, line)
		}
		if kind == "" || e.Event == kind {
			out = append(out, e)
		}
	}
	return out
}

func (d *dummy) starts(t *testing.T) []event { t.Helper(); return d.events(t, "start") }

func (d *dummy) only(t *testing.T) event {
	t.Helper()
	s := d.starts(t)
	if len(s) != 1 {
		t.Fatalf("dummy was started %d times, want 1", len(s))
	}
	return s[0]
}

func (d *dummy) lastArgs(t *testing.T) []string {
	t.Helper()
	s := d.starts(t)
	if len(s) == 0 {
		t.Fatal("dummy was not started")
	}
	return s[len(s)-1].Argv[1:]
}

func (d *dummy) pids(t *testing.T) []int {
	var out []int
	for _, e := range d.events(t, "") {
		if e.Pid != 0 {
			out = append(out, e.Pid)
		}
	}
	return out
}

func (d *dummy) waitStarts(t *testing.T, n int) {
	t.Helper()
	waitFor(t, startLimit, fmt.Sprintf("%d dummy starts", n), func() bool { return len(d.starts(t)) >= n })
}

// wantGroupGone waits for the end of every process that the run of d with the
// given process group has started.
func wantGroupGone(t *testing.T, d *dummy, pgid int, within time.Duration) {
	t.Helper()
	deadline := time.Now().Add(within)
	for {
		left := groupMembers(d, pgid)
		if len(left) == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("processes %v of %s (group %d) still run after %v", left, d.exe, pgid, within)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// pathList joins directories for the PATH variable.
func pathList(dirs ...string) string { return strings.Join(dirs, string(os.PathListSeparator)) }

// spellings returns paths as they are and as JSON writes them.
func spellings(paths ...string) []string {
	out := slices.Clone(paths)
	for _, p := range paths {
		if s := strings.Trim(mustJSON(p), `"`); s != p {
			out = append(out, s)
		}
	}
	return out
}

// ---- refusal table ----

type badCase struct {
	name   string
	base   func() M
	break_ func(M)
	op     int      // index of the offending operation, -1 for the server section
	words  []string // each must appear in the error; "a|b" means either
	envErr bool     // needs the environment: plain `validate` still passes
}

// runBad verifies that the base starts, that the broken variant does not, and
// that the error points at the offending place.
func runBad(t *testing.T, env map[string]string, cases []badCase) {
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			start(t, c.base(), options{env: env})

			bad := c.base()
			c.break_(bad)
			text, port := prepare(t, bad)
			out := refused(t, text, port, env)
			wantLocated(t, bad, out, c.op, c.words)

			code, _, stderr := runCLI(t, env, "validate", "-c", writeConfig(t, text))
			if want := map[bool]int{true: 0, false: 1}[c.envErr]; code != want {
				t.Errorf("validate: exit code = %d, want %d\n%s", code, want, stderr)
			}
			if c.envErr {
				if code, _, _ := runCLI(t, env, "validate", "-c", writeConfig(t, text), "--check-env"); code != 1 {
					t.Errorf("validate --check-env: exit code = %d, want 1", code)
				}
			}
		})
	}
}

var lineNumber = regexp.MustCompile(`(?i)\bline\D{0,3}\d+|\.yaml:\d+`)

// wantLocated accepts any notation: the operation by index, ID or line number.
func wantLocated(t *testing.T, cfg M, out string, op int, words []string) {
	t.Helper()
	if strings.TrimSpace(out) == "" {
		t.Error("no error message")
		return
	}
	if op >= 0 {
		id, _ := cfg["operations"].(A)[op].(M)["id"].(string)
		found := lineNumber.MatchString(out) || id != "" && strings.Contains(out, id)
		for _, f := range []string{"operations[%d]", "operations.%d", "operations/%d"} {
			found = found || strings.Contains(out, fmt.Sprintf(f, op))
		}
		if !found {
			t.Errorf("error does not identify operation %d (%s): %s", op, id, clip(out))
		}
	}
	for _, w := range words {
		if !slices.ContainsFunc(strings.Split(w, "|"), func(s string) bool { return strings.Contains(out, s) }) {
			t.Errorf("error does not mention %q: %s", w, clip(out))
		}
	}
}

func deadBaseWith(port int) string { return fmt.Sprintf("http://127.0.0.1:%d", port) }

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
}
