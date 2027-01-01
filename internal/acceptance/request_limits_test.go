package acceptance

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// SPEC §11: a request must have sent its headers within 5 seconds.
const headerLimit = 5 * time.Second

// Room for scheduling on a busy machine, as in "timeout + 1 second".
const headerMargin = time.Second

func dial(t *testing.T, p *proc) (net.Conn, *bufio.Reader) {
	t.Helper()
	c, err := net.DialTimeout("tcp", p.addr, 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	return c, bufio.NewReader(c)
}

// exchange sends one request on a connection that stays open.
func exchange(t *testing.T, p *proc, c net.Conn, br *bufio.Reader, target string) *response {
	t.Helper()
	if _, err := io.WriteString(c, "GET "+target+" HTTP/1.1\r\nHost: "+p.addr+"\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	return readAnswer(t, c, br)
}

func readAnswer(t *testing.T, c net.Conn, br *bufio.Reader) *response {
	t.Helper()
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	defer c.SetReadDeadline(time.Time{})
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	b, err := io.ReadAll(res.Body)
	if err != nil {
		t.Fatal(err)
	}
	return &response{status: res.StatusCode, header: res.Header, body: b}
}

// wantCut reads until naya closes the connection, which must happen by the
// limit counted from begin. An answer before that must not be a success.
func wantCut(t *testing.T, c net.Conn, br *bufio.Reader, begin time.Time) {
	t.Helper()
	c.SetReadDeadline(begin.Add(headerLimit + headerMargin))
	b, err := io.ReadAll(br)
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		t.Fatalf("the connection is still open %v after the first byte", time.Since(begin).Round(time.Millisecond))
	}
	if strings.HasPrefix(string(b), "HTTP/1.1 2") {
		t.Errorf("an unfinished request was answered: %q", clip(string(b)))
	}
}

// trickle writes data one byte at a time until the connection breaks.
func trickle(c net.Conn, data string, every time.Duration) {
	tick := time.NewTicker(every)
	defer tick.Stop()
	for i := range len(data) {
		<-tick.C
		if _, err := c.Write([]byte{data[i]}); err != nil {
			return
		}
	}
}

func headerWorld(t *testing.T) *proc {
	t.Helper()
	return start(t, config(httpOp("get", "/get", newUpstream(t, nil).URL, "/x", nil)), options{})
}

// Every case waits for the same 5 seconds, so all connections begin first and
// are looked at afterwards. A connection that ends too late is still noticed,
// because wantCut counts from the first byte of each.
func TestOPS_HeadersMustArriveInTime(t *testing.T) {
	t.Parallel()
	p := headerWorld(t)
	type attempt struct {
		name  string
		c     net.Conn
		br    *bufio.Reader
		begin time.Time
	}
	var attempts []attempt
	host := "Host: " + p.addr + "\r\n"
	// Slow data keeps coming long after the limit.
	const slow = "slow "
	for name, part := range map[string]string{
		"one_byte": "G", "two_bytes": "GE", "three_bytes": "GET", "request_line": "GET /get HTTP/1.1\r\n",
		"inside_a_header":    "GET /get HTTP/1.1\r\n" + host + "X-A: ",
		"without_blank_line": "GET /get HTTP/1.1\r\n" + host,
		"trickling":          slow + "G",
	} {
		for _, use := range []string{"first", "second"} {
			c, br := dial(t, p)
			if use == "second" {
				wantOK(t, exchange(t, p, c, br, "/get"))
			}
			part, trickles := strings.CutPrefix(part, slow)
			begin := time.Now()
			if _, err := io.WriteString(c, part); err != nil {
				t.Fatal(err)
			}
			if trickles {
				go trickle(c, "ET /get HTTP/1.1\r\n"+host+"X-A: "+strings.Repeat("a", 1000), 400*time.Millisecond)
			}
			attempts = append(attempts, attempt{use + "_request_" + name, c, br, begin})
		}
	}
	// The next request may begin while the first one is still answered.
	c, br := dial(t, p)
	if _, err := io.WriteString(c, "GET /get HTTP/1.1\r\n"+host+"\r\nGE"); err != nil {
		t.Fatal(err)
	}
	wantOK(t, readAnswer(t, c, br))
	attempts = append(attempts, attempt{"second_request_begins_early", c, br, time.Now()})

	for _, a := range attempts {
		t.Run(a.name, func(t *testing.T) { wantCut(t, a.c, a.br, a.begin) })
	}
}

// The opposite side: what is slow but in time is served, on both the first and
// the second request of a connection.
func TestOPS_SlowHeadersInTimeAreServed(t *testing.T) {
	t.Parallel()
	p := headerWorld(t)
	text := "GET /get HTTP/1.1\r\nHost: " + p.addr + "\r\n\r\n"
	every := 3500 * time.Millisecond / time.Duration(len(text))
	fresh, freshReader := dial(t, p)
	used, usedReader := dial(t, p)
	wantOK(t, exchange(t, p, used, usedReader, "/get"))
	go trickle(fresh, text, every)
	trickle(used, text, every)
	wantBody(t, readAnswer(t, used, usedReader), `{"ok":true}`)
	wantBody(t, readAnswer(t, fresh, freshReader), `{"ok":true}`)
}

// The limit is about reading headers. A connection kept alive after an answer
// is left alone for longer while no next request has begun, and the time of
// that request counts from its first byte.
func TestOPS_IdleConnectionOutlivesHeaderLimit(t *testing.T) {
	t.Parallel()
	p := headerWorld(t)
	c, br := dial(t, p)
	wantOK(t, exchange(t, p, c, br, "/get"))
	quiet := time.Now()
	var begin time.Time
	t.Run("used", func(t *testing.T) {
		// Nothing may arrive during this time, neither data nor the end.
		c.SetReadDeadline(quiet.Add(headerLimit + headerMargin))
		if _, err := br.Peek(1); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("the idle connection did not stay quiet: %v", err)
		}
		wantBody(t, exchange(t, p, c, br, "/get"), `{"ok":true}`)
		begin = time.Now()
		if _, err := io.WriteString(c, "GE"); err != nil {
			t.Fatal(err)
		}
	})
	if !begin.IsZero() {
		t.Run("used_then_stops", func(t *testing.T) { wantCut(t, c, br, begin) })
	}
}

// SPEC §11: URL and headers together have about 32 KiB. "About" is read as:
// 24 KiB is fine, 48 KiB is not, wherever the bytes are.
func TestOPS_RequestSizeLimit(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := httpOp("get", "/get", u.URL, "/x", M{"q": M{"type": "string", "maxLength": 1 << 20}})
	op["http"].(M)["query"] = M{"n": "fixed"}
	d := newDummy(t, "tool")
	cli := cliOp("run", "/run", d.exe, A{"--q={{q}}"}, d.env(M{"stdout": `{"ok":true}`}), M{"q": M{"type": "string", "pattern": "^a*$", "maxLength": 1 << 20}})
	op["http"].(M)["query"].(M)["q"] = "{{q}}"
	p := start(t, config(op, cli), options{})
	many := func(n int) []string {
		var h []string
		for ; n > 0; n -= 1 << 10 {
			h = append(h, "X-Pad", strings.Repeat("h", 1<<10-9))
		}
		return h
	}
	for name, c := range map[string]struct {
		url     int
		headers []string
		ok      bool
	}{
		"url_24K":              {24 << 10, nil, true},
		"header_24K":           {0, []string{"X-Pad", strings.Repeat("h", 24<<10)}, true},
		"many_headers_24K":     {0, many(24 << 10), true},
		"url_12K_header_12K":   {12 << 10, []string{"X-Pad", strings.Repeat("h", 12<<10)}, true},
		"url_48K":              {48 << 10, nil, false},
		"header_48K":           {0, []string{"X-Pad", strings.Repeat("h", 48<<10)}, false},
		"many_headers_48K":     {0, many(48 << 10), false},
		"url_24K_header_24K":   {24 << 10, []string{"X-Pad", strings.Repeat("h", 24<<10)}, false},
		"header_1M":            {0, []string{"X-Pad", strings.Repeat("h", 1<<20)}, false},
		"header_24K_and_a_24K": {0, []string{"X-Pad", strings.Repeat("h", 24<<10), "X-Pad", strings.Repeat("h", 24<<10)}, false},
	} {
		t.Run(name, func(t *testing.T) {
			for _, target := range []string{"/get", "/run"} {
				before := u.count() + len(d.starts(t))
				r, err := p.send(request{target: target + "?q=" + strings.Repeat("a", c.url), headers: c.headers})
				ran := u.count() + len(d.starts(t)) - before
				switch {
				case c.ok && err != nil:
					t.Errorf("%s: %v", target, err)
				case c.ok:
					wantBody(t, r, `{"ok":true}`)
				case ran != 0 || err == nil && r.status < 400:
					// How it is refused is outside of the error model (§9).
					t.Errorf("%s: accepted (%v, executor ran %d times)", target, r, ran)
				}
			}
		})
	}
	wantOK(t, p.get(t, "/get?q=a"))
}
