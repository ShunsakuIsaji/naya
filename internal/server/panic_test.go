package server_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/itchyny/gojq"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/server"
)

const (
	testToken    = "server-token-0123456789"
	testUpstream = "upstream-secret-0123456789"
)

// logBuffer collects the log and reports the address that Run listens on.
type logBuffer struct {
	mu     sync.Mutex
	b      bytes.Buffer
	keep   bool
	listen chan string
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.listen != nil {
		var m struct{ Msg, Address string }
		if json.Unmarshal(p, &m) == nil && m.Msg == "listening" {
			l.listen <- m.Address
			l.listen = nil
		}
	}
	if l.keep {
		l.b.Write(p)
	}
	return len(p), nil
}

func (l *logBuffer) String() string { l.mu.Lock(); defer l.mu.Unlock(); return l.b.String() }

// runServer runs a server until the test ends. With port 0 in the
// configuration, no other process can take the port in between.
func runServer(tb testing.TB, c *config.Config, debug, keepLog bool) (*server.Server, string, *logBuffer) {
	tb.Helper()
	listen := make(chan string, 1)
	log := &logBuffer{keep: keepLog, listen: listen}
	s, err := server.New(c, slog.New(slog.NewJSONHandler(log, nil)), debug)
	if err != nil {
		tb.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	tb.Cleanup(func() { stop(); <-done })
	select {
	case addr := <-listen:
		return s, addr, log
	case <-time.After(10 * time.Second):
		tb.Fatal("the server did not start")
	}
	return nil, "", nil
}

// panicRecords returns the log records of a request that point into the code.
// Their form is not specified, only that locations are there.
func panicRecords(log *logBuffer, id string) []string {
	var out []string
	for _, line := range strings.Split(log.String(), "\n") {
		if strings.Contains(line, id) && codeLocation.MatchString(line) {
			out = append(out, line)
		}
	}
	return out
}

// A file or function of naya with a line number.
var codeLocation = regexp.MustCompile(`naya/internal/[^"]*:\d+`)

// onePanicRecord checks that a panic was logged exactly once.
func onePanicRecord(t *testing.T, log *logBuffer, id string) {
	t.Helper()
	eventually(t, "the panic is logged with a code location", func() bool { return len(panicRecords(log, id)) > 0 })
	if r := panicRecords(log, id); len(r) != 1 {
		t.Errorf("%d log records with a code location, want 1:\n%s", len(r), log)
	}
}

type errorBody struct {
	Error struct {
		Code, Message string
		RequestID     string `json:"request_id"`
	}
}

// client sends authenticated requests on fresh connections.
func client(t *testing.T, addr string) func(path string) (int, string, errorBody) {
	c := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	return func(path string) (int, string, errorBody) {
		t.Helper()
		req, err := http.NewRequest("GET", "http://"+addr+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+testToken)
		res, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		var e errorBody
		if res.StatusCode != 200 {
			if err := json.Unmarshal(b, &e); err != nil {
				t.Fatalf("%v: %s", err, b)
			}
			if id := res.Header.Get("X-Request-Id"); id == "" || id != e.Error.RequestID {
				t.Errorf("X-Request-Id = %q, request_id = %q", id, e.Error.RequestID)
			}
		}
		return res.StatusCode, string(b) + fmt.Sprint(res.Header), e
	}
}

// boom compiles the extraction "boom", which calls f in the place where naya
// runs the extraction.
func boom(t *testing.T, f func(v any) any) *gojq.Code {
	t.Helper()
	query, err := gojq.Parse("boom")
	if err != nil {
		t.Fatal(err)
	}
	code, err := gojq.Compile(query, gojq.WithFunction("boom", 0, 0, func(v any, _ []any) any { return f(v) }))
	if err != nil {
		t.Fatal(err)
	}
	return code
}

var banned = []string{testToken, testUpstream, "panic-marker", "external-marker", "input-marker"}

func noLeak(t *testing.T, where, text string) {
	t.Helper()
	for _, b := range banned {
		if strings.Contains(text, b) {
			t.Errorf("%s contains %q:\n%s", where, b, text)
		}
	}
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !cond(); time.Sleep(2 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not reached in time: %s", what)
		}
	}
}

// TestMain lets the test executable stand in for /bin/echo, see echoCommand.
func TestMain(m *testing.M) {
	if runtime.GOOS == "windows" && os.Getenv("NAYA_TEST_ECHO") != "" {
		fmt.Println(strings.Join(os.Args[1:], " "))
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// echoCommand returns a program that prints its arguments. On Windows, echo is
// a command of the shell only.
func echoCommand(t *testing.T) string {
	t.Helper()
	if runtime.GOOS != "windows" {
		return "/bin/echo"
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return exe
}

// panicConfig has one HTTP operation and one CLI operation behind bearer auth,
// with a single execution slot.
func panicConfig(t *testing.T, listen, upstream string) *config.Config {
	t.Helper()
	text := fmt.Sprintf(`
version: "1"
server:
  listen: %q
  auth: {bearer: {secret_env: NAYA_TOKEN}}
  max_concurrency: 1
operations:
  - id: via_http
    description: d
    route: {method: GET, path: "/http/{v}"}
    read_only: true
    timeout: 5s
    input: INPUT
    http:
      method: GET
      base_url: %q
      path: "/x/{{v}}"
      allow_insecure_http: true
      credentials: {bearer: {secret_env: UP_TOKEN}}
    response: {format: json, extract: "."}
    output: OUTPUT
  - id: via_cli
    description: d
    route: {method: GET, path: "/cli/{v}"}
    read_only: true
    timeout: 5s
    input: INPUT
    cli:
      command: %q
      args: ["{}", "{{v}}"]
      credentials: explicit
      env: {NAYA_TEST_ECHO: {value: "1"}}
    response: {format: text, extract: "{}"}
    output: OUTPUT
`, listen, upstream, echoCommand(t))
	text = strings.NewReplacer(
		"INPUT", `{type: object, required: [v], additionalProperties: false, properties: {v: {type: string, maxLength: 64, pattern: "^[a-z0-9-]+$"}}}`,
		"OUTPUT", `{type: object, additionalProperties: true, properties: {}}`).Replace(text)
	c, err := config.Parse("naya.yaml", []byte(text))
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"NAYA_TOKEN": testToken, "UP_TOKEN": testUpstream}
	if err := c.ResolveEnv(func(k string) (string, bool) { v, ok := env[k]; return v, ok }); err != nil {
		t.Fatal(err)
	}
	return c
}

func externalServer(t *testing.T) (url string, count *atomic.Int32) {
	count = new(atomic.Int32)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		count.Add(1)
		io.WriteString(w, `{"v":"external-marker"}`)
	}))
	t.Cleanup(up.Close)
	return up.URL, count
}

func panicText(v any) string {
	return fmt.Sprintf("panic-marker %s %s %v", testToken, testUpstream, v)
}

// TestSEC06_RES10_PanicBecomesInternalError injects a panic through exported
// fields only: Response.Extract accepts any *gojq.Code, so a custom jq function
// panics while the request holds the execution slot. The panic value carries a
// secret, the credential of the server and data received from the executor.
func TestSEC06_RES10_PanicBecomesInternalError(t *testing.T) {
	url, _ := externalServer(t)
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%v", debug), func(t *testing.T) {
			c := panicConfig(t, "127.0.0.1:0", url)
			var armed atomic.Bool
			var fired atomic.Int32
			for _, o := range c.Operations {
				o.Response.Extract = boom(t, func(v any) any {
					if armed.Load() {
						fired.Add(1)
						panic(panicText(v))
					}
					return map[string]any{"ok": true}
				})
			}
			_, addr, log := runServer(t, c, debug, true)
			get := client(t, addr)
			for _, path := range []string{"/http/input-marker", "/cli/input-marker"} {
				// Repeated panics would exhaust the single slot if it leaked.
				for range 3 {
					before := fired.Load()
					armed.Store(true)
					status, text, e := get(path)
					armed.Store(false)
					if fired.Load() != before+1 {
						t.Fatalf("%s: the panic was not triggered: %d %s", path, status, text)
					}
					if status != 500 || e.Error.Code != "INTERNAL_ERROR" || e.Error.Message == "" {
						t.Errorf("%s = %d %s, want 500 INTERNAL_ERROR", path, status, text)
					}
					noLeak(t, "response", text)
					onePanicRecord(t, log, e.Error.RequestID)
					if status, text, _ := get(path); status != 200 || !strings.Contains(text, `{"ok":true}`) {
						t.Errorf("request after a panic = %d %s, want 200", status, text)
					}
				}
			}
			noLeak(t, "log", log.String())
			if !strings.Contains(log.String(), "INTERNAL_ERROR") {
				t.Errorf("log does not record INTERNAL_ERROR:\n%s", log)
			}
		})
	}
}

// TestSEC06_PanicAfterDeadline lets the extraction panic when its request has
// already been answered. Nobody waits for it any more, but it must neither end
// the process nor go unnoticed.
func TestSEC06_PanicAfterDeadline(t *testing.T) {
	url, _ := externalServer(t)
	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%v", debug), func(t *testing.T) {
			c := panicConfig(t, "127.0.0.1:0", url)
			release := make(chan struct{})
			o := c.Operations[0]
			o.Timeout = 200 * time.Millisecond
			o.Response.Extract = boom(t, func(v any) any { <-release; panic(panicText(v)) })
			_, addr, log := runServer(t, c, debug, true)
			get := client(t, addr)

			status, text, e := get("/http/input-marker")
			if status != 504 || e.Error.Code != "EXECUTION_TIMEOUT" {
				t.Errorf("status %d %s, want 504 EXECUTION_TIMEOUT", status, text)
			}
			noLeak(t, "response", text)
			if r := panicRecords(log, e.Error.RequestID); len(r) != 0 {
				t.Fatalf("a panic is logged before it happened: %q", r)
			}
			close(release)
			onePanicRecord(t, log, e.Error.RequestID)
			// A free slot means that the late work is entirely over.
			eventually(t, "the slot is free", func() bool { status, _, _ := get("/cli/a"); return status == 200 })
			onePanicRecord(t, log, e.Error.RequestID)
			noLeak(t, "log", log.String())
		})
	}
}

// TestOPS01_LateExtractionKeepsItsSlot: work that outlives the deadline still
// uses resources, so its slot is neither released early nor lost.
func TestOPS01_LateExtractionKeepsItsSlot(t *testing.T) {
	url, executions := externalServer(t)
	c := panicConfig(t, "127.0.0.1:0", url)
	var blocked atomic.Bool
	release := make(chan struct{})
	o := c.Operations[0]
	o.Timeout = 200 * time.Millisecond
	o.Response.Extract = boom(t, func(any) any {
		if blocked.Load() {
			<-release
		}
		return map[string]any{"ok": true}
	})
	_, addr, _ := runServer(t, c, false, false)
	get := client(t, addr)
	for round := range 3 { // a lost slot would show in the next round
		blocked.Store(true)
		if status, text, _ := get("/http/a"); status != 504 {
			t.Fatalf("round %d: status %d %s, want 504", round, status, text)
		}
		before := executions.Load()
		for range 5 {
			for _, path := range []string{"/http/a", "/cli/a"} {
				if status, text, e := get(path); status != 503 || e.Error.Code != "OVERLOADED" {
					t.Fatalf("round %d: %s during late work = %d %s, want 503 OVERLOADED", round, path, status, text)
				}
			}
		}
		if n := executions.Load() - before; n != 0 {
			t.Errorf("refused requests reached the upstream %d times", n)
		}
		blocked.Store(false)
		release <- struct{}{}
		eventually(t, "the slot is free after the late work", func() bool { status, _, _ := get("/cli/a"); return status == 200 })
		for _, path := range []string{"/cli/a", "/cli/a"} {
			if status, text, _ := get(path); status != 200 {
				t.Errorf("round %d: %s afterwards = %d %s, want 200", round, path, status, text)
			}
		}
	}
}

func hostStatus(h http.Handler, host, path string) int {
	r := httptest.NewRequest("GET", path, nil)
	r.Host = host
	r.Header.Set("Authorization", "Bearer "+testToken)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w.Code
}

// TestACC04_HostCheckWithoutRun uses the handler right after New.
func TestACC04_HostCheckWithoutRun(t *testing.T) {
	url, executions := externalServer(t)
	s, err := server.New(panicConfig(t, "127.0.0.1:8080", url), slog.New(slog.NewJSONHandler(io.Discard, nil)), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/http/a", "/openapi.json"} {
		for _, host := range []string{"evil.example", "evil.example:8080", "127.0.0.1", "127.0.0.1:8081", "localhost:80", ""} {
			if got := hostStatus(s, host, path); got != 403 {
				t.Errorf("Host %q: %s = %d, want 403", host, path, got)
			}
		}
	}
	if executions.Load() != 0 {
		t.Errorf("the upstream received %d requests, want 0", executions.Load())
	}
	for _, path := range []string{"/http/a", "/openapi.json"} {
		for _, host := range []string{"127.0.0.1:8080", "localhost:8080", "[::1]:8080"} {
			if got := hostStatus(s, host, path); got != 200 {
				t.Errorf("Host %q: %s = %d, want 200", host, path, got)
			}
		}
	}
}

// TestACC04_HostCheckWithPortZero: the port that counts is the real one.
func TestACC04_HostCheckWithPortZero(t *testing.T) {
	url, _ := externalServer(t)
	s, addr, _ := runServer(t, panicConfig(t, "127.0.0.1:0", url), false, false)
	_, port, err := net.SplitHostPort(addr)
	if err != nil || port == "0" {
		t.Fatalf("listening address %q: %v", addr, err)
	}
	if status, text, _ := client(t, addr)("/http/a"); status != 200 {
		t.Errorf("request to %s = %d %s, want 200", addr, status, text)
	}
	other := "1"
	for host, want := range map[string]int{
		"127.0.0.1:" + port: 200, "localhost:" + port: 200, "[::1]:" + port: 200,
		"127.0.0.1:" + other: 403, "localhost:" + other: 403, "127.0.0.1:0": 403, "127.0.0.1": 403, "evil.example:" + port: 403,
	} {
		if got := hostStatus(s, host, "/http/a"); got != want {
			t.Errorf("Host %q = %d, want %d", host, got, want)
		}
	}
}

// panickingContext panics with a secret when naya derives its deadline.
type panickingContext struct {
	context.Context
	fired *int
	value string
}

func (c panickingContext) Deadline() (time.Time, bool) {
	*c.fired++
	panic(c.value)
}

// TestSEC06_RES10_PanicInRequestHandling covers the goroutine that handles the
// request, before and while it holds the execution slot. An escaping panic
// fails the test because ServeHTTP is called directly.
func TestSEC06_RES10_PanicInRequestHandling(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, `{"ok":true}`) }))
	defer up.Close()
	const target = "/http/input-marker"
	panicValue := "panic-marker " + testToken + " " + testUpstream
	for _, c := range []struct {
		name string
		arm  func(o *config.Operation) (disarm func())
		ctx  bool
	}{
		{name: "validation", arm: func(o *config.Operation) func() { v := o.Input; o.Input = nil; return func() { o.Input = v } }},
		{name: "execution", arm: func(o *config.Operation) func() { v := o.HTTP; o.HTTP = nil; return func() { o.HTTP = v } }},
		{name: "deadline", arm: func(*config.Operation) func() { return func() {} }, ctx: true},
	} {
		for _, debug := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s_debug_%v", c.name, debug), func(t *testing.T) {
				cfg := panicConfig(t, fuzzListen, up.URL)
				log := &logBuffer{keep: true}
				s, err := server.New(cfg, slog.New(slog.NewJSONHandler(log, nil)), debug)
				if err != nil {
					t.Fatal(err)
				}
				fired := 0
				get := func(target string, bad bool) *httptest.ResponseRecorder {
					r := httptest.NewRequest("GET", target, nil)
					r.Host = fuzzListen
					r.Header.Set("Authorization", "Bearer "+testToken)
					if bad && c.ctx {
						r = r.WithContext(panickingContext{r.Context(), &fired, panicValue})
					}
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					return w
				}
				for i := range 3 {
					disarm := c.arm(cfg.Operations[0])
					w := get(target, true)
					disarm()
					if c.ctx && fired != i+1 {
						t.Fatalf("the panic fired %d times, want %d", fired, i+1)
					}
					var e struct {
						Error struct {
							Code, Message string
							RequestID     string `json:"request_id"`
						}
					}
					if err := json.Unmarshal(w.Body.Bytes(), &e); err != nil {
						t.Fatalf("%v: %s", err, w.Body)
					}
					if w.Code != 500 || e.Error.Code != "INTERNAL_ERROR" || e.Error.Message == "" || e.Error.RequestID == "" ||
						e.Error.RequestID != w.Header().Get("X-Request-Id") {
						t.Errorf("status %d, headers %v, body %s; want 500 INTERNAL_ERROR", w.Code, w.Header(), w.Body)
					}
					for _, b := range []string{testToken, testUpstream, "panic-marker", "input-marker", "nil pointer"} {
						if strings.Contains(w.Body.String()+fmt.Sprint(w.Header()), b) {
							t.Errorf("response contains %q: %s", b, w.Body)
						}
						if strings.Contains(log.String(), b) {
							t.Errorf("log contains %q:\n%s", b, log.String())
						}
					}
					onePanicRecord(t, log, e.Error.RequestID)
					if !strings.Contains(log.String(), e.Error.RequestID) || !strings.Contains(log.String(), "INTERNAL_ERROR") {
						t.Errorf("log does not record the failure:\n%s", log.String())
					}
					// The only slot must be free again for both operations.
					for _, next := range []string{target, "/cli/a"} {
						if w := get(next, false); w.Code != 200 {
							t.Errorf("%s after a panic = %d %s, want 200", next, w.Code, w.Body)
						}
					}
				}
			})
		}
	}
}

// TestACC04_HostWithoutPortOnPort80 needs no socket: the handler already checks
// the Host after New. Clients leave out the default port (SPEC §10.2).
func TestACC04_HostWithoutPortOnPort80(t *testing.T) {
	url, _ := externalServer(t)
	s, err := server.New(panicConfig(t, "127.0.0.1:80", url), slog.New(slog.NewJSONHandler(io.Discard, nil)), false)
	if err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string]int{
		"127.0.0.1": 200, "localhost": 200, "[::1]": 200, "127.0.0.1:80": 200, "localhost:80": 200, "[::1]:80": 200,
		"127.0.0.1:8080": 403, "evil.example": 403, "evil.example:80": 403, "": 403,
	} {
		if got := hostStatus(s, host, "/http/a"); got != want {
			t.Errorf("Host %q = %d, want %d", host, got, want)
		}
	}
}
