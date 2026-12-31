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

type safeBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *safeBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}
func (s *safeBuffer) String() string { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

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
      command: /bin/echo
      args: ["{}", "{{v}}"]
      credentials: explicit
    response: {format: text, extract: "{}"}
    output: OUTPUT
`, listen, upstream)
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

// TestSEC06_RES10_PanicBecomesInternalError injects a panic through exported
// fields only: Response.Extract accepts any *gojq.Code, so a custom jq function
// panics while the request holds the execution slot. The panic value carries a
// secret, the credential of the server and data received from the executor.
func TestSEC06_RES10_PanicBecomesInternalError(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"v":"external-marker"}`)
	}))
	defer up.Close()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()

	c := panicConfig(t, addr, up.URL)
	var armed atomic.Bool
	var fired atomic.Int32
	query, err := gojq.Parse("boom")
	if err != nil {
		t.Fatal(err)
	}
	code, err := gojq.Compile(query, gojq.WithFunction("boom", 0, 0, func(v any, _ []any) any {
		if armed.Load() {
			fired.Add(1)
			panic(fmt.Sprintf("panic-marker %s %s %v", testToken, testUpstream, v))
		}
		return map[string]any{"ok": true}
	}))
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range c.Operations {
		o.Response.Extract = code
	}

	for _, debug := range []bool{false, true} {
		t.Run(fmt.Sprintf("debug_%v", debug), func(t *testing.T) {
			var log safeBuffer
			s, err := server.New(c, slog.New(slog.NewJSONHandler(&log, nil)), debug)
			if err != nil {
				t.Fatal(err)
			}
			ctx, stop := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- s.Run(ctx) }()
			defer func() { stop(); <-done }()
			client := &http.Client{Timeout: 10 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
			get := func(path string) (*http.Response, string) {
				t.Helper()
				req, _ := http.NewRequest("GET", "http://"+addr+path, nil)
				req.Header.Set("Authorization", "Bearer "+testToken)
				res, err := client.Do(req)
				if err != nil {
					t.Fatal(err)
				}
				defer res.Body.Close()
				b, err := io.ReadAll(res.Body)
				if err != nil {
					t.Fatal(err)
				}
				return res, string(b)
			}
			deadline := time.Now().Add(5 * time.Second)
			for {
				conn, err := net.Dial("tcp", addr)
				if err == nil {
					conn.Close()
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("server did not listen")
				}
				time.Sleep(2 * time.Millisecond)
			}

			banned := []string{testToken, testUpstream, "panic-marker", "external-marker", "input-marker"}
			for _, path := range []string{"/http/input-marker", "/cli/input-marker"} {
				// Repeated panics would exhaust the single slot if it leaked.
				for range 3 {
					before := fired.Load()
					armed.Store(true)
					res, body := get(path)
					armed.Store(false)
					if fired.Load() != before+1 {
						t.Fatalf("%s: the panic was not triggered: %d %s", path, res.StatusCode, body)
					}
					var e struct {
						Error struct {
							Code, Message string
							RequestID     string `json:"request_id"`
						}
					}
					if err := json.Unmarshal([]byte(body), &e); err != nil {
						t.Fatalf("%s: %v: %s", path, err, body)
					}
					if res.StatusCode != 500 || e.Error.Code != "INTERNAL_ERROR" || e.Error.Message == "" {
						t.Errorf("%s = %d %s, want 500 INTERNAL_ERROR", path, res.StatusCode, body)
					}
					id := res.Header.Get("X-Request-Id")
					if id == "" || id != e.Error.RequestID {
						t.Errorf("X-Request-Id = %q, request_id = %q", id, e.Error.RequestID)
					}
					for _, b := range banned {
						if strings.Contains(body+fmt.Sprint(res.Header), b) {
							t.Errorf("response contains %q: %s", b, body)
						}
					}
					if res, body := get(path); res.StatusCode != 200 || strings.TrimSpace(body) != `{"ok":true}` {
						t.Errorf("request after a panic = %d %s, want 200", res.StatusCode, body)
					}
				}
			}
			text := log.String()
			for _, b := range banned {
				if strings.Contains(text, b) {
					t.Errorf("log contains %q:\n%s", b, text)
				}
			}
			if !strings.Contains(text, "INTERNAL_ERROR") {
				t.Errorf("log does not record INTERNAL_ERROR:\n%s", text)
			}
		})
	}
}
