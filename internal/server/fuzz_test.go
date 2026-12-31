package server_test

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/itchyny/gojq"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/schema"
	"github.com/ShunsakuIsaji/naya/internal/server"
)

const fuzzListen = "127.0.0.1:8080"

// recorder is an upstream that remembers the requests it received.
type recorder struct {
	*httptest.Server
	mu   sync.Mutex
	uris []string
	host string
}

func newRecorder(tb testing.TB) *recorder {
	r := &recorder{}
	r.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		r.mu.Lock()
		r.uris = append(r.uris, q.RequestURI)
		r.host = q.Host
		r.mu.Unlock()
		io.WriteString(w, `{"ok":true}`)
	}))
	tb.Cleanup(r.Close)
	return r
}

func (r *recorder) take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	u := r.uris
	r.uris = nil
	return u
}

// listening signals the log record that Run writes once it accepts requests.
type listening struct {
	once  sync.Once
	ready chan struct{}
}

func (l *listening) Write(p []byte) (int, error) {
	if strings.Contains(string(p), "listening") {
		l.once.Do(func() { close(l.ready) })
	}
	return len(p), nil
}

// inputServer returns a running server and its address. It has to run because
// the Host check of SPEC §10.2 needs the port that is really in use.
func inputServer(tb testing.TB) (*server.Server, *recorder, string) {
	up := newRecorder(tb)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	c, err := config.Parse("naya.yaml", []byte(fmt.Sprintf(`
version: "1"
server: {auth: none, listen: %q}
operations:
  - id: get
    description: d
    route: {method: GET, path: "/r/{id}/end"}
    read_only: true
    timeout: 5s
    input:
      type: object
      required: [id, q, n, flag]
      additionalProperties: false
      properties:
        id: {type: string, maxLength: 8, pattern: "^.*$"}
        q: {type: string, minLength: 1, maxLength: 12}
        n: {type: integer, minimum: -100, maximum: 9007199254740993}
        flag: {type: boolean}
    http:
      method: GET
      base_url: %q
      path: "/base/{{id}}/fixed/{{n}}"
      query: {q: "{{q}}", mixed: "a={{q}}&{{flag}}", limit: "10"}
      allow_insecure_http: true
      credentials: none
    response: {format: json, extract: "."}
    output: {type: object, additionalProperties: true, properties: {}}
`, addr, up.URL)))
	if err != nil {
		tb.Fatal(err)
	}
	if err := c.ResolveEnv(func(string) (string, bool) { return "", false }); err != nil {
		tb.Fatal(err)
	}
	log := &listening{ready: make(chan struct{})}
	s, err := server.New(c, slog.New(slog.NewJSONHandler(log, nil)), false)
	if err != nil {
		tb.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Run(ctx) }()
	tb.Cleanup(func() { stop(); <-done })
	select {
	case <-log.ready:
	case <-time.After(10 * time.Second):
		tb.Fatal("the server did not start")
	}
	return s, up, addr
}

// The oracle below restates SPEC §4 and §5 without using naya's code.

var decimal = regexp.MustCompile(`^(0|-?[1-9][0-9]*)$`)

func hasControl(s string) bool {
	return strings.ContainsFunc(s, func(r rune) bool { return r < 0x20 || r >= 0x7f && r <= 0x9f })
}

func validInput(id, q, n, flag string) bool {
	for _, s := range []string{id, q, n, flag} {
		if !utf8.ValidString(s) || hasControl(s) {
			return false
		}
	}
	i, err := strconv.ParseInt(n, 10, 64)
	return id != "" && id != "." && id != ".." && !strings.Contains(id, "/") && utf8.RuneCountInString(id) <= 8 &&
		q != "" && utf8.RuneCountInString(q) <= 12 &&
		decimal.MatchString(n) && err == nil && i >= -100 && i <= 9007199254740993 &&
		(flag == "true" || flag == "false")
}

// parseQuery is a strict reading of SPEC §5: no duplicates, no bad escapes.
func parseQuery(query, plus string) (map[string]string, error) {
	out := map[string]string{}
	for _, pair := range strings.Split(query, "&") {
		if pair == "" {
			continue
		}
		k, v, _ := strings.Cut(strings.ReplaceAll(pair, "+", url.PathEscape(plus)), "=")
		k, err1 := url.PathUnescape(k)
		v, err2 := url.PathUnescape(v)
		if _, dup := out[k]; dup || err1 != nil || err2 != nil || !utf8.ValidString(k) {
			return nil, fmt.Errorf("bad pair %q", pair)
		}
		out[k] = v
	}
	return out, nil
}

// upstreamDiff checks INV-003 on what the upstream received.
func upstreamDiff(uri, id, q, n, flag string) string {
	path, query, _ := strings.Cut(uri, "?")
	segs := strings.Split(path, "/")
	if len(segs) != 5 || segs[0] != "" || segs[1] != "base" || segs[3] != "fixed" {
		return fmt.Sprintf("path structure changed: %q", uri)
	}
	if got, err := url.PathUnescape(segs[2]); err != nil || got != id || segs[4] != n {
		return fmt.Sprintf("path values changed: %q, want id %q and n %q", uri, id, n)
	}
	got, err := url.ParseQuery(query)
	want := url.Values{"q": {q}, "mixed": {"a=" + q + "&" + flag}, "limit": {"10"}}
	if err != nil || got.Encode() != want.Encode() {
		return fmt.Sprintf("query changed: %q, want %v", uri, want)
	}
	return ""
}

func escapeAll(s string) string {
	var b strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&b, "%%%02X", s[i])
	}
	return b.String()
}

// serve parses a raw request target exactly as the HTTP server would. ok is
// false if the target is not even an HTTP request.
func serve(s http.Handler, addr, target string) (*httptest.ResponseRecorder, bool) {
	if target == "" || strings.ContainsAny(target, " \r\n") {
		return nil, false
	}
	r, err := http.ReadRequest(bufio.NewReader(strings.NewReader("GET " + target + " HTTP/1.1\r\nHost: " + addr + "\r\n\r\n")))
	if err != nil {
		return nil, false
	}
	r.RemoteAddr = "127.0.0.1:1"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w, true
}

// FuzzInputValues checks INV-002 and INV-003 for arbitrary decoded values.
func FuzzInputValues(f *testing.F) {
	for _, s := range [][4]string{
		{"a", "b", "1", "true"}, {".", "b", "1", "true"}, {"..", "b", "0", "false"}, {"a/b", "x", "1", "true"}, {"", "x", "1", "true"},
		{"a%2Fb", "%41", "-100", "false"}, {"...", "a b&c=d", "-101", "true"}, {"a?b#c", "q&limit=9", "9007199254740993", "true"},
		{"a", "x", "9007199254740994", "true"}, {"a", "x", "010", "true"}, {"a", "x", "1e3", "true"}, {"a", "x", "-0", "true"},
		{"a", "x", "9223372036854775808", "true"}, {"a", "x", "1", "TRUE"}, {"a", "x", "1", "1"}, {"{{q}}", "{{id}}", "1", "true"},
		{"a\x00", "x", "1", "true"}, {"a", "x\n", "1", "true"}, {"a", "x\u0085", "1", "true"}, {"a\x7f", "x", "1", "true"},
		{"\xff", "x", "1", "true"}, {"a", "\xc3", "1", "true"}, {"ああああああああ", "ああああああああああああ", "1", "true"},
		{"123456789", "x", "1", "true"}, {"a", "1234567890123", "1", "true"}, {"a+b;c", "a+b;c", "7", "false"}, {"\u2028", "\ufeff", "7", "false"},
	} {
		f.Add(s[0], s[1], s[2], s[3])
	}
	s, up, addr := inputServer(f)
	f.Fuzz(func(t *testing.T, id, q, n, flag string) {
		up.take()
		target := "/r/" + escapeAll(id) + "/end?q=" + escapeAll(q) + "&n=" + escapeAll(n) + "&flag=" + escapeAll(flag)
		w, ok := serve(s, addr, target)
		if !ok {
			t.Skip()
		}
		got := up.take()
		if !validInput(id, q, n, flag) {
			// An empty segment may count as a value or as no match.
			if w.Code != 400 && !(id == "" && w.Code == 404) || len(got) != 0 {
				t.Fatalf("invalid input: status %d, upstream saw %q", w.Code, got)
			}
			return
		}
		if w.Code != 200 || len(got) != 1 {
			t.Fatalf("valid input: status %d (%s), upstream saw %q", w.Code, w.Body, got)
		}
		if diff := upstreamDiff(got[0], id, q, n, flag); diff != "" {
			t.Fatal(diff)
		}
		if "http://"+up.host != up.URL {
			t.Fatalf("destination changed to %q", up.host)
		}
	})
}

var absoluteForm = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9+.-]*://([^/?#]*)(.*)$`)

// splitTarget separates the authority of an absolute-form target (RFC 9112
// §3.2.2), without user information, from the rest.
func splitTarget(target string) (authority, origin string) {
	m := absoluteForm.FindStringSubmatch(target)
	if m == nil {
		return "", target
	}
	return m[1][strings.LastIndexByte(m[1], '@')+1:], m[2]
}

// FuzzRawTarget sends arbitrary request targets. Whatever reaches the upstream
// must come from a request that a strict independent reading accepts.
func FuzzRawTarget(f *testing.F) {
	const good = "q=b&n=1&flag=true"
	for _, s := range []string{
		"/r/a/end?" + good, "/r/a/end", "/r/a/end?" + good + "&n=1", "/r/a/end?" + good + "&%6e=1", "/r/a/end?" + good + "&x=1",
		"/r/a/end?q=%zz&n=1&flag=true", "/r/a/end?q=%&n=1&flag=true", "/r/a/end?q=%ff&n=1&flag=true", "/r/a/end?" + good + "&%ff=1",
		"/r/a%2Fb/end?" + good, "/r/%2e%2e/end?" + good, "/r/../end?" + good, "/r//end?" + good, "//r/a/end?" + good, "/r/a/end/?" + good,
		"/r/%2541/end?" + good, "/r/a/end?q=a;b&n=1&flag=true", "/r/a/end?&" + good + "&", "/r/a/end?q=a=b&n=1&flag=true", "/r/a/end?q&n=1&flag=true",
		"/r/a/end?q=a+b&n=1&flag=true", "/r/a/%65nd?" + good, "/openapi.json", "/openapi.json?x=1", "/", "/r/a/end?" + good + "#frag", "/r/a/end?q=b?&n=1&flag=true",
		// Absolute form: the authority takes the place of the Host header.
		"http://" + fuzzListen + "/r/a/end?" + good, "HTTP://" + fuzzListen + "/r/a/end?" + good + "&x=1", "http://localhost:8080/r/a%2Fb/end?" + good,
		"http://evil.example/r/a/end?" + good, "http://evil.example:8080/r/a/end?" + good, "http://127.0.0.1/r/a/end?" + good, "http://[::1]:8080/r/a/end?" + good,
		"http://" + fuzzListen + "@evil.example/r/a/end?" + good, "http://" + fuzzListen, "http://" + fuzzListen + "//r/a/end?" + good, "http:/r/a/end?" + good,
		"http:r/a/end?" + good, "*", "r/a/end?" + good, "https://" + fuzzListen + "/openapi.json", "http://evil.example/openapi.json",
	} {
		f.Add(s)
	}
	s, up, addr := inputServer(f)
	port := addr[strings.LastIndexByte(addr, ':')+1:]
	f.Fuzz(func(t *testing.T, target string) {
		up.take()
		target = strings.ReplaceAll(target, "8080", port) // the corpus needs a fixed port
		w, ok := serve(s, addr, target)
		if !ok {
			t.Skip()
		}
		got := up.take()
		authority, origin := splitTarget(target)
		if authority != "" && w.Code == 200 && !slices.Contains([]string{addr, "localhost:" + port, "[::1]:" + port}, strings.ToLower(authority)) {
			t.Fatalf("authority %q was served: %s", authority, w.Body)
		}
		if w.Code >= 300 && w.Code < 400 || w.Code >= 500 {
			t.Fatalf("status %d: %s", w.Code, w.Body)
		}
		if len(got) == 0 {
			if w.Code == 200 && !strings.Contains(w.Body.String(), `"openapi"`) {
				t.Fatalf("success without an execution: %s", w.Body)
			}
			return
		}
		if len(got) != 1 || w.Code != 200 {
			t.Fatalf("status %d, upstream saw %q", w.Code, got)
		}
		path, query, _ := strings.Cut(origin, "?")
		segs := strings.Split(path, "/")
		if len(segs) != 4 {
			t.Fatalf("path with %d segments was executed: upstream saw %q", len(segs), got)
		}
		for i, want := range map[int]string{1: "r", 3: "end"} {
			if v, err := url.PathUnescape(segs[i]); err != nil || v != want {
				t.Fatalf("segment %d does not match the route", i)
			}
		}
		id, err := url.PathUnescape(segs[2])
		// SPEC does not say whether "+" means a space, so both are allowed.
		var last string
		for _, plus := range []string{" ", "+"} {
			values, qerr := parseQuery(query, plus)
			if err != nil || qerr != nil || len(values) != 3 {
				t.Fatalf("malformed target was executed (%v, %v, %v)", err, qerr, values)
			}
			q, n, flag := values["q"], values["n"], values["flag"]
			if !validInput(id, q, n, flag) {
				last = fmt.Sprintf("invalid input was executed: %q %q %q %q", id, q, n, flag)
				continue
			}
			if last = upstreamDiff(got[0], id, q, n, flag); last == "" {
				return
			}
		}
		t.Fatal(last)
	})
}

// usableValue guesses a value that the schema is likely to accept, so that
// requests get past validation and reach the expansion.
func usableValue(s *schema.Schema) string {
	candidates := []any{"a", "b", "ab", "0", "A", "", json.Number("1"), json.Number("0"), json.Number("100"), true, false}
	for _, v := range append(append([]any{}, s.Enum...), append(candidates, s.Const)...) {
		if v != nil && s.Validate(v) == nil {
			return fmt.Sprint(v)
		}
	}
	return "a"
}

func fillRoute(o *config.Operation, values map[string]string) string {
	inPath := map[string]bool{}
	var b strings.Builder
	for _, seg := range o.Route {
		b.WriteString("/")
		if seg.Var == "" {
			b.WriteString(seg.Literal)
			continue
		}
		inPath[seg.Var] = true
		b.WriteString(escapeAll(values[seg.Var]))
	}
	sep := "?"
	for _, p := range o.Input.Properties {
		if !inPath[p.Name] {
			b.WriteString(sep + p.Name + "=" + escapeAll(values[p.Name]))
			sep = "&"
		}
	}
	return b.String()
}

// FuzzConfigAndRequest checks that no configuration and request cause a panic.
// A mutated configuration must never run a real command or contact a real host:
// commands are only expanded, and HTTP operations go to a local server.
func FuzzConfigAndRequest(f *testing.F) {
	example, err := os.ReadFile("../../SPEC.md")
	if err != nil {
		f.Fatal(err)
	}
	_, text, _ := strings.Cut(string(example), "```yaml\n")
	text, _, _ = strings.Cut(text, "\n```")
	f.Add([]byte(text), "/devices/a")
	f.Add([]byte(text), "/devices/a/logs?x=1")
	f.Add([]byte(strings.ReplaceAll(text, "type: string", "type: [string, \"null\"]")), "/openapi.json")
	const small = `version: "1"
server: {auth: none}
operations:
  - {id: a, description: d, route: {method: GET, path: "/a/{x}"}, read_only: true, timeout: 1s,
     input: {type: object, required: [x], additionalProperties: false, properties: {x: {type: string, enum: [a, b]}}},
     http: {method: GET, base_url: "https://h", path: "/{{x}}", credentials: none},
     response: {format: json, extract: "."},
     output: {type: array, items: {type: [integer, "null"], minimum: 1e3, enum: [1, null, 2.0]}}}
`
	f.Add([]byte(small), "/a/b")
	f.Add([]byte(strings.Replace(small, "enum: [a, b]", `maxLength: 3, pattern: "^(a|b)$"`, 1)), "/a/%62?y=1")
	valid := []string{text, small,
		strings.Replace(small, `path: "/{{x}}"`, `path: "/p/{{x}}/q", query: {k: "a{{x}}b{{x}}", h: "{{x}}{{x}}", f: "1"}, headers: {X-A: b}`, 1),
		strings.Replace(small, `http: {method: GET, base_url: "https://h", path: "/{{x}}", credentials: none}`,
			`cli: {command: "true", args: ["--a={{x}}{{x}}", {literal: "{{x}}"}, "{{x}}", "{{x}}-{{x}}"], credentials: ambient, env: {A: {value: b}}}`, 1),
	}
	for _, s := range []string{"", "null", "[]", "a", "version: \"1\"", "a: &a [*a]", "operations: [null]", "server: 1", "\x00", "? {a: b}\n: c", "<<: {a: 1}", "--- \n---\n",
		"version: \"1\"\nserver: {auth: {bearer: null}}\noperations: [{http: null, cli: {args: [null, {literal: null}], env: {A: null}}, input: null, output: {items: null, enum: null}}]"} {
		f.Add([]byte(s), "/")
	}
	for i, seed := range valid {
		if _, err := config.Parse("naya.yaml", []byte(seed)); err != nil {
			f.Fatalf("seed %d is refused: %v", i, err)
		}
		f.Add([]byte(seed), "/a/a?x=1")
	}
	up := newRecorder(f)
	query, err := gojq.Parse(".")
	if err != nil {
		f.Fatal(err)
	}
	identity, err := gojq.Compile(query)
	if err != nil {
		f.Fatal(err)
	}
	lookup := func(k string) (string, bool) {
		if k == "PATH" {
			return "/usr/bin:/bin", true
		}
		return "value-of-variable-" + k, true
	}
	f.Fuzz(func(t *testing.T, data []byte, target string) {
		if len(data) > 64<<10 {
			t.Skip()
		}
		c, err := config.Parse("naya.yaml", data)
		if err != nil {
			_ = err.Error()
			return
		}
		if _, err := server.OpenAPI(c); err != nil {
			t.Fatalf("valid configuration has no OpenAPI document: %v", err)
		}
		c.AmbientOperations()
		c.ResolveEnv(lookup) // an unresolvable command is not a panic
		c.Listen, c.Loopback, c.Token = fuzzListen, true, nil
		var filled []string
		for _, o := range c.Operations {
			// Expansion is total, whatever the values are.
			raw, usable := map[string]string{}, map[string]string{}
			for _, p := range o.Input.Properties {
				raw[p.Name] = target
				usable[p.Name] = usableValue(p.Schema)
			}
			for _, values := range []map[string]string{raw, usable, {}} {
				if o.CLI != nil {
					for _, a := range o.CLI.Args {
						a.Expand(values)
					}
				}
				if o.HTTP != nil {
					for _, q := range o.HTTP.Query {
						q.Value.Expand(values)
					}
				}
			}
			filled = append(filled, fillRoute(o, usable))
			if o.HTTP != nil {
				o.HTTP.BaseURL = up.URL // path, query and headers stay as configured
			} else {
				o.CLI, o.HTTP = nil, &config.HTTP{BaseURL: up.URL, Path: []config.Segment{{Literal: "x"}}}
			}
			o.Response.Extract = identity
			o.Timeout = 5 * time.Second
		}
		s, err := server.New(c, slog.New(slog.NewJSONHandler(io.Discard, nil)), false)
		if err != nil {
			return
		}
		targets := append(filled, target, "/openapi.json")
		for _, o := range c.Operations {
			targets = append(targets, o.RoutePath())
		}
		for _, target := range targets {
			// naya answers a panic with 500, so that status is a failure here.
			if w, ok := serve(s, fuzzListen, target); ok && w.Code == 500 {
				t.Fatalf("%q: internal error: %s", target, w.Body)
			}
		}
	})
}
