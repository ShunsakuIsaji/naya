package acceptance

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// canceled counts the log records that say that the caller left operation id.
func (p *proc) canceled(t *testing.T, id string) int {
	t.Helper()
	n := 0
	for _, m := range p.logLines(t) {
		if line := mustJSON(m); strings.Contains(line, `"`+id+`"`) && strings.Contains(line, `"CANCELED"`) {
			n++
		}
	}
	return n
}

// sendAndStay sends a request for target and more data behind it, either in
// the same write or once running reports that the operation runs. It returns
// when the data is sent and the operation runs.
func (p *proc) sendAndStay(t *testing.T, target, header, data string, together bool, running func() bool) net.Conn {
	t.Helper()
	c, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	first := "GET " + target + " HTTP/1.1\r\nHost: " + p.addr + "\r\n" + header + "\r\n"
	if together {
		first, data = first+data, ""
	}
	// If naya does not read everything, the rest stays with the caller, who
	// leaves regardless.
	write := func(s string) {
		c.SetWriteDeadline(time.Now().Add(3 * time.Second))
		if n, err := io.WriteString(c, s); err != nil {
			t.Logf("sent %d of %d bytes: %v", n, len(s), err)
		}
	}
	write(first)
	waitFor(t, 10*time.Second, "the operation is running", running)
	if data != "" {
		write(data)
	}
	return c
}

func moreData(host string) map[string]string {
	return map[string]string{
		"crlf":         "\r\n",
		"next_request": "GET /other HTTP/1.1\r\nHost: " + host + "\r\n\r\n",
		"20000_bytes":  strings.Repeat("x", 20000),
		"5_megabytes":  strings.Repeat("x", 5<<20),
	}
}

// SPEC §11 and §14: what the caller sent before leaving does not hide that it
// has left.
func TestCLI12_DisconnectAfterMoreData(t *testing.T) {
	t.Parallel()
	check := func(name, header, kind string, together bool) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			op := cliOp("run", "/run", d.exe, A{}, d.env(M{"grandchild": true, "hang": true}), nil)
			op["timeout"] = "60s"
			cfg := config(op, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil))
			setPath(cfg, "server.max_concurrency", 1)
			p := start(t, cfg, options{})
			c := p.sendAndStay(t, "/run", header, moreData(p.addr)[kind], together,
				func() bool { return len(d.events(t, "grandchild")) == 1 })
			pgid := d.only(t).Pgid
			if len(groupMembers(pgid)) < 2 {
				t.Fatal("process group is not running before the disconnect")
			}
			c.Close()
			wantGroupGone(t, pgid, time.Second)
			waitFor(t, time.Second, "the slot is free", func() bool { return p.get(t, "/other").status == 200 })
			waitFor(t, 3*time.Second, "CANCELED in the log", func() bool { return p.canceled(t, "run") == 1 })
		})
	}
	for kind := range moreData("") {
		check(kind+"_with_the_request", "", kind, true)
		check(kind+"_while_running", "", kind, false)
	}
	check("crlf_while_running_connection_close", "Connection: close\r\n", "crlf", false)
}

func TestHTP_DisconnectAfterMoreData(t *testing.T) {
	t.Parallel()
	var u *upstream
	var left atomic.Int32
	u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/other" {
			io.WriteString(w, "{}")
			return
		}
		select {
		case <-r.Context().Done():
			left.Add(1)
		case <-u.done:
		}
	})
	slow := httpOp("slow", "/slow", u.URL, "/slow", nil)
	slow["timeout"] = "60s"
	cfg := config(slow, httpOp("other", "/other", u.URL, "/other", nil))
	setPath(cfg, "server.max_concurrency", 1)
	p := start(t, cfg, options{})
	c := p.sendAndStay(t, "/slow", "", moreData(p.addr)["next_request"], false, func() bool { return u.count() == 1 })
	if left.Load() != 0 {
		t.Fatal("the upstream request ended before the disconnect")
	}
	c.Close()
	waitFor(t, time.Second, "the upstream request is given up", func() bool { return left.Load() == 1 })
	waitFor(t, time.Second, "the slot is free", func() bool { return p.get(t, "/other").status == 200 })
	waitFor(t, 3*time.Second, "CANCELED in the log", func() bool { return p.canceled(t, "slow") == 1 })
}

// Watching for a disconnect must not eat the next request of a connection.
func TestOPS_KeepAliveServesRequestsInTurn(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond) // some processing, not synchronization
		io.WriteString(w, `{"from":"http"}`)
	})
	p := start(t, config(
		cliOp("run", "/run", d.exe, A{}, d.env(M{"stdout": `{"from":"cli"}`}), nil),
		httpOp("get", "/get", u.URL, "/x", nil),
	), options{})
	for _, order := range [][]string{{"/run", "/run"}, {"/get", "/get"}, {"/run", "/get", "/openapi.json", "/none", "/run"}} {
		t.Run(strings.ReplaceAll(strings.Join(order, ""), "/", "_"), func(t *testing.T) {
			c, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.SetDeadline(time.Now().Add(20 * time.Second))
			br := bufio.NewReader(c)
			for i, target := range order {
				if _, err := fmt.Fprintf(c, "GET %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, p.addr); err != nil {
					t.Fatalf("request %d: %v", i+1, err)
				}
				res, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Fatalf("answer %d: %v", i+1, err)
				}
				b, err := io.ReadAll(res.Body)
				if err != nil {
					t.Fatalf("answer %d: %v", i+1, err)
				}
				r := &response{status: res.StatusCode, header: res.Header, body: b}
				switch target {
				case "/run":
					wantBody(t, r, `{"from":"cli"}`)
				case "/get":
					wantBody(t, r, `{"from":"http"}`)
				case "/none":
					wantError(t, r, 404, "OPERATION_NOT_FOUND")
				default:
					wantOK(t, r)
				}
			}
		})
	}
	if n := p.canceled(t, "run") + p.canceled(t, "get"); n != 0 {
		t.Errorf("%d answered requests were logged as CANCELED", n)
	}
}

type encoded struct {
	encodings []string // one header line each
	body      string
	code      string // empty for success
}

func checkEncodings(t *testing.T, answers map[string]encoded) {
	t.Helper()
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		a := answers[strings.TrimPrefix(r.URL.Path, "/")]
		for _, e := range a.encodings {
			w.Header().Add("Content-Encoding", e)
		}
		io.WriteString(w, a.body)
	})
	p := start(t, config(bothFormats(u.URL, names(answers))...), options{})
	for name, a := range answers {
		for format, want := range gotDoc {
			t.Run(format+"_"+name, func(t *testing.T) {
				if r := p.get(t, "/"+format+"/"+name); a.code == "" {
					wantBody(t, r, want)
				} else {
					wantError(t, r, 502, a.code)
				}
			})
		}
	}
}

// SPEC §7.2: damaged gzip is EXTRACTION_FAILED, gzip that ends early is not
// told apart from a cut connection.
func TestHTP09_DamagedAndCutGzip(t *testing.T) {
	t.Parallel()
	const doc = `{"v":1}` // 7 bytes, fewer than a gzip header has
	whole, gzip := gz(doc), []string{"gzip"}
	checkEncodings(t, map[string]encoded{
		"whole":            {gzip, whole, ""},
		"not_gzip_7_bytes": {gzip, doc, "EXTRACTION_FAILED"},
		"not_gzip_1_byte":  {gzip, "1", "EXTRACTION_FAILED"},
		"extra_1_byte":     {gzip, whole + "x", "EXTRACTION_FAILED"},
		"extra_2_bytes":    {gzip, whole + "xx", "EXTRACTION_FAILED"},
		"extra_20_bytes":   {gzip, whole + strings.Repeat("x", 20), "EXTRACTION_FAILED"},
		"cut_in_header":    {gzip, whole[:5], "UPSTREAM_UNREACHABLE"},
		"cut_in_data":      {gzip, whole[:len(whole)/2], "UPSTREAM_UNREACHABLE"},
		"cut_in_trailer":   {gzip, whole[:len(whole)-2], "UPSTREAM_UNREACHABLE"},
	})
}

// SPEC §7.2: every encoding counts, however the header is split.
func TestHTP09_SeveralContentEncodings(t *testing.T) {
	t.Parallel()
	const doc = `{"v":1}`
	const failed = "EXTRACTION_FAILED"
	whole := gz(doc)
	checkEncodings(t, map[string]encoded{
		"one_identity":        {[]string{"identity"}, doc, ""},
		"one_gzip":            {[]string{"gzip"}, whole, ""},
		"lines_identity_br":   {[]string{"identity", "br"}, doc, failed},
		"lines_br_identity":   {[]string{"br", "identity"}, doc, failed},
		"lines_empty_br":      {[]string{"", "br"}, doc, failed},
		"lines_gzip_br":       {[]string{"gzip", "br"}, whole, failed},
		"lines_br_gzip":       {[]string{"br", "gzip"}, whole, failed},
		"lines_gzip_br_plain": {[]string{"gzip", "br"}, doc, failed},
		"list_identity_br":    {[]string{"identity, br"}, doc, failed},
		"list_identity_br_ns": {[]string{"identity,br"}, doc, failed},
		"list_gzip_br":        {[]string{"gzip, br"}, whole, failed},
		"list_br_gzip":        {[]string{"br, gzip"}, whole, failed},
		"list_gzip_br_plain":  {[]string{"gzip, br"}, doc, failed},
	})
}

// SPEC §7.2 and §11: a Range header of the operation changes nothing about
// how the answer is decoded and measured.
func TestHTP09_GzipWithRangeHeader(t *testing.T) {
	t.Parallel()
	const limit = 10_000
	doc := func(size int) string { return `{"v":"` + strings.Repeat("a", size-8) + `"}` }
	sizes := map[string]int{"small": 100, "exact": limit, "one_more": limit + 1, "far_more": 100 * limit}
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		z := gz(doc(sizes[strings.TrimPrefix(r.URL.Path, "/")]))
		if len(z) >= limit {
			t.Errorf("compressed size %d is not below the limit", len(z))
		}
		w.Header().Set("Content-Encoding", "gzip")
		io.WriteString(w, z)
	})
	for _, name := range []string{"Range", "range"} {
		t.Run(name, func(t *testing.T) {
			ops := bothFormats(u.URL, names(sizes))
			for _, op := range ops {
				op["http"].(M)["headers"] = M{name: "bytes=0-"}
				extract := "{n: (.v | length)}"
				if op["response"].(M)["format"] == "text" {
					extract = "{n: (length - 8)}"
				}
				op["response"].(M)["extract"], op["response"].(M)["max_bytes"] = extract, limit
			}
			p := start(t, config(ops...), options{})
			for _, format := range []string{"json", "text"} {
				for size, n := range sizes {
					t.Run(format+"_"+size, func(t *testing.T) {
						r := p.get(t, "/"+format+"/"+size)
						if n > limit {
							wantError(t, r, 502, "OUTPUT_LIMIT_EXCEEDED")
						} else {
							wantBody(t, r, fmt.Sprintf(`{"n":%d}`, n-8))
						}
						if got := u.last(t).header.Values("Range"); len(got) != 1 || got[0] != "bytes=0-" {
							t.Errorf("Range = %q, want bytes=0-", got)
						}
					})
				}
			}
		})
	}
}

// SPEC §10.3 and §14: harmless stderr can turn into the text of a secret when
// a log record is encoded as JSON.
func TestSEC05_DebugStderrThatEncodesToSecret(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]struct{ secret, stderr string }{
		"newline":         {`abcdefgh\nijk`, "abcdefgh\nijk"},
		"tab":             {`abcdefgh\tijk`, "abcdefgh\tijk"},
		"quote":           {`abcdefgh\"ijk`, `abcdefgh"ijk`},
		"backslash":       {`abcdefgh\\ijk`, `abcdefgh\ijk`},
		"control":         {`abcdefgh\u0001ijk`, "abcdefgh\x01ijk"},
		"html":            {`abcdefgh\u003cijk`, "abcdefgh<ijk"},
		"padded":          {`abcdefgh\nijk` + "\n", "abcdefgh\nijk"},
		"ends_in_newline": {`abcdefghijk\n`, "abcdefghijk\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			plain := unique("diagnostic-")
			d := newDummy(t, "tool")
			op := func(id string, b, more M) M {
				b["exit"] = 1
				env := d.env(b)
				for k, v := range more {
					env[k] = v
				}
				return cliOp(id, "/"+id, d.exe, A{}, env, nil)
			}
			p := start(t, config(
				op("leak", M{"stderr": "before ", "stderr_env": "TEXT"}, M{"TEXT": M{"from_env": "TEXT"}, "K": M{"secret_env": "KEY"}}),
				op("clean", M{"stderr": plain}, nil),
			), options{debug: true, env: map[string]string{"KEY": c.secret, "TEXT": c.stderr}})
			for _, id := range []string{"leak", "clean"} {
				e := wantError(t, p.get(t, "/"+id), 502, "EXECUTION_FAILED")
				p.logFor(t, e.RequestID)
			}
			waitFor(t, 3*time.Second, "--debug records harmless stderr", func() bool { return strings.Contains(p.stderr.String(), plain) })
			p.logLines(t) // still JSON Lines
			mustNotContain(t, "log as written", p.stderr.String(), strings.TrimSpace(c.secret))
		})
	}
}

// silentTLS accepts connections, reads what arrives, and never answers.
type silentTLS struct {
	url            string
	accepted, open atomic.Int32
}

func newSilentTLS(t *testing.T) *silentTLS {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	t.Cleanup(func() { close(done); l.Close() })
	s := &silentTLS{url: "https://" + l.Addr().String()}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			s.open.Add(1)
			s.accepted.Add(1)
			go func() {
				io.Copy(io.Discard, c) // until naya closes its side
				s.open.Add(-1)
				c.Close()
			}()
			go func() { <-done; c.Close() }()
		}
	}()
	return s
}

func (p *proc) fds(t *testing.T) int {
	t.Helper()
	list, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", p.cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

// SPEC §11: when the deadline passes or the caller leaves during a TLS
// handshake, the connection ends with the request.
func TestHTP10_StalledHandshakeLeavesNoConnection(t *testing.T) {
	t.Parallel()
	const rounds, parallel = 3, 4
	// "Promptly" has no number in SPEC. This is far below the usual handshake
	// timeouts and leaves room for a busy machine.
	const promptly = 3 * time.Second
	setup := func(t *testing.T, timeout string) (*proc, *silentTLS, int) {
		s := newSilentTLS(t)
		op := httpOp("stall", "/stall", s.url, "/x", nil)
		op["timeout"] = timeout
		p := start(t, config(op, httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil)), options{})
		p.startup(t)
		// One ordinary call first, for whatever is opened once and kept.
		wantOK(t, p.get(t, "/other"))
		base := p.fds(t)
		waitFor(t, promptly, "a steady number of files", func() bool {
			last := base
			time.Sleep(50 * time.Millisecond)
			base = p.fds(t)
			return base == last
		})
		return p, s, base
	}
	settled := func(t *testing.T, p *proc, s *silentTLS, base, round int) {
		t.Helper()
		if n := int(s.accepted.Load()); n != round*parallel {
			t.Errorf("round %d: upstream accepted %d connections in total, want %d", round, n, round*parallel)
		}
		deadline := time.Now().Add(promptly)
		for s.open.Load() != 0 || p.fds(t) > base {
			if time.Now().After(deadline) {
				t.Fatalf("round %d: after %v, %d upstream connections are open and naya has %d files, want 0 and %d",
					round, promptly, s.open.Load(), p.fds(t), base)
			}
			time.Sleep(5 * time.Millisecond)
		}
	}
	t.Run("deadline", func(t *testing.T) {
		t.Parallel()
		p, s, base := setup(t, "1s")
		for round := 1; round <= rounds; round++ {
			var calls []*pending
			for range parallel {
				calls = append(calls, p.async(request{target: "/stall"}))
			}
			for _, q := range calls {
				r := q.wait(t)
				wantError(t, r, 504, "EXECUTION_TIMEOUT")
				if r.took < time.Second || r.took > 2*time.Second {
					t.Errorf("answered after %v, want between 1s and 2s", r.took)
				}
			}
			settled(t, p, s, base, round)
		}
	})
	t.Run("disconnect", func(t *testing.T) {
		t.Parallel()
		p, s, base := setup(t, "60s")
		for round := 1; round <= rounds; round++ {
			var conns []net.Conn
			for i := range parallel {
				want := int32((round-1)*parallel + i + 1)
				conns = append(conns, p.sendAndStay(t, "/stall", "", "", false, func() bool { return s.accepted.Load() == want }))
			}
			if n := s.open.Load(); n != parallel {
				t.Fatalf("%d upstream connections are open before the disconnect, want %d", n, parallel)
			}
			for _, c := range conns {
				c.Close()
			}
			settled(t, p, s, base, round)
			waitFor(t, 3*time.Second, "CANCELED in the log", func() bool { return p.canceled(t, "stall") == round*parallel })
		}
		wantOK(t, p.get(t, "/other"))
	})
}
