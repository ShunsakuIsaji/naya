package acceptance

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"
)

// SPEC §9: what cannot be parsed as HTTP, too large headers and an unknown
// Expect are refused with 4xx or 5xx and start no executor. Format, log and the
// order relative to authentication are left open there, so they are not checked.
func TestINP04_UnparsableRequestStartsNoExecutor(t *testing.T) {
	t.Parallel()
	// The input accepts "%", so that only the parsing can refuse these paths.
	in := func() M { return M{"id": M{"type": "string", "maxLength": 64, "pattern": "^[a-z0-9%]*$"}} }
	const host = "Host: ADDRESS\r\n" // replaced below; any other host is refused for that
	get := func(headers string) func(string) string {
		return func(path string) string { return "GET " + path + "a1 HTTP/1.1\r\n" + host + headers + "\r\n" }
	}
	path := func(id string) func(string) string {
		return func(path string) string { return "GET " + path + id + " HTTP/1.1\r\n" + host + "\r\n" }
	}
	line := func(before, after string) func(string) string {
		return func(path string) string { return before + path + "a1" + after + "\r\n" + host + "\r\n" }
	}
	for name, wire := range map[string]func(path string) string{
		"path_not_hex":           path("%zz"),
		"path_not_hex_inside":    path("a%zz1"),
		"path_second_not_hex":    path("%4z"),
		"path_ends_in_percent":   path("a1%"),
		"path_only_percent":      path("%"),
		"path_one_digit":         path("%4"),
		"path_not_hex_and_query": path("%zz?x=1"),
		"expect_unknown":         get("Expect: foo\r\n"),
		// Every line and every member of the list counts, not only the first.
		"expect_empty_then_unknown":         get("Expect:\r\nExpect: foo\r\n"),
		"expect_continue_then_unknown":      get("Expect: 100-continue\r\nExpect: foo\r\n"),
		"expect_unknown_then_continue":      get("Expect: foo\r\nExpect: 100-continue\r\n"),
		"expect_list_ending_in_unknown":     get("Expect: 100-continue, foo\r\n"),
		"expect_list_starting_with_unknown": get("Expect: foo, 100-continue\r\n"),
		"line_without_version":              line("GET ", ""),
		"line_unknown_protocol":             line("GET ", " FOO/1.1"),
		"line_with_extra_word":              line("GET ", " extra HTTP/1.1"),
		"line_without_method":               line("", " HTTP/1.1"),
		"header_without_colon":              get("broken\r\n"),
		"header_48K":                        get("X-Pad: " + strings.Repeat("h", 48<<10) + "\r\n"),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, u := newDummy(t, "tool"), newUpstream(t, nil)
			p := start(t, config(
				cliOp("run", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"stdout": `{"ok":true}`}), in()),
				httpOp("get", "/get/{id}", u.URL, "/x/{{id}}", in()),
			), options{})
			for _, path := range []string{"/run/", "/get/"} {
				c, br := dial(t, p)
				if _, err := io.WriteString(c, strings.Replace(wire(path), "ADDRESS", p.addr, 1)); err != nil {
					t.Fatal(err)
				}
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				res, err := http.ReadResponse(br, nil)
				if err != nil {
					t.Errorf("%s: no answer: %v", path, err)
				} else if res.StatusCode < 400 || res.StatusCode > 599 {
					t.Errorf("%s: status = %d, want 4xx or 5xx", path, res.StatusCode)
				}
				c.Close()
			}
			if runs, calls := len(d.starts(t)), u.count(); runs != 0 || calls != 0 {
				t.Errorf("the command was started %d times and the upstream called %d times, want 0", runs, calls)
			}
			// Correct requests still work, and are the only ones that ran.
			wantBody(t, p.get(t, "/run/a1"), `{"ok":true}`)
			wantBody(t, p.get(t, "/get/a1"), `{"ok":true}`)
			if runs, calls := len(d.starts(t)), u.count(); runs != 1 || calls != 1 {
				t.Errorf("the command was started %d times and the upstream called %d times, want 1", runs, calls)
			}
		})
	}
	for name, header := range map[string]string{
		"expect_100_continue_is_served":             "Expect: 100-continue\r\n",
		"expect_100_continue_capitalized_is_served": "Expect: 100-Continue\r\n",
		"expect_100_continue_upper_case_is_served":  "EXPECT: 100-CONTINUE\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d, u := newDummy(t, "tool"), newUpstream(t, nil)
			p := start(t, config(
				cliOp("run", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"stdout": `{"ok":true}`}), in()),
				httpOp("get", "/get/{id}", u.URL, "/x/{{id}}", in()),
			), options{})
			for _, path := range []string{"/run/", "/get/"} {
				c, br := dial(t, p)
				if _, err := io.WriteString(c, strings.Replace(get(header)(path), "ADDRESS", p.addr, 1)); err != nil {
					t.Fatal(err)
				}
				r := readAnswer(t, c, br)
				if r.status == 100 { // an interim answer is allowed by HTTP
					r = readAnswer(t, c, br)
				}
				wantBody(t, r, `{"ok":true}`)
			}
			if runs, calls := len(d.starts(t)), u.count(); runs != 1 || calls != 1 {
				t.Errorf("the command was started %d times and the upstream called %d times, want 1", runs, calls)
			}
		})
	}
}

// sendWhileRunning sends data behind a running request and waits until naya has
// taken more than want bytes of it from the kernel. What naya reads is its own
// matter, so it is no failure if it takes less; the wait only makes sure that a
// naya that does read has noticed the data before the operation goes on.
func sendWhileRunning(t *testing.T, p *proc, c net.Conn, data string, want int) {
	t.Helper()
	c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	n, err := io.WriteString(c, data)
	if err != nil {
		t.Logf("sent %d of %d bytes: %v", n, len(data), err)
	}
	if n <= want {
		t.Fatalf("only %d bytes were sent, want more than %d", n, want)
	}
	client := c.LocalAddr().(*net.TCPAddr).Port
	taken := 0
	for end := time.Now().Add(5 * time.Second); taken <= want && time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		table := tcpTable(t)
		there, here := table[[2]int{p.port, client}], table[[2]int{client, p.port}]
		if there[0] != 0 && here[0] != 0 { // a single read may miss an entry
			taken = n - there[2] - here[1]
		}
	}
	t.Logf("naya took %d of %d bytes while the operation runs", taken, n)
}

// SPEC §11: more than 32 KiB behind a running request are thrown away, and the
// connection ends after the answer.
func TestOPS_MuchDataBehindRunningRequestIsDiscarded(t *testing.T) {
	t.Parallel()
	const size = 300_000 // an answer that a hasty close would cut
	d, u := newDummy(t, "tool"), newUpstream(t, nil)
	gate := d.path("gate")
	op := cliOp("run", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"wait_file": gate, "stdout_bytes": size}), idInput())
	op["timeout"] = "60s"
	op["response"] = M{"format": "text", "extract": ".", "max_bytes": 1 << 20}
	op["output"] = M{"type": "string"}
	p := start(t, config(op, httpOp("get", "/get/{id}", u.URL, "/{{id}}", idInput())), options{})

	c := p.sendAndStay(t, "/run/first", "", "", false, func() bool { return len(d.starts(t)) == 1 })
	host := " HTTP/1.1\r\nHost: " + p.addr + "\r\n\r\n"
	pair := "GET /run/later" + host + "GET /get/later" + host
	sendWhileRunning(t, p, c, strings.Repeat(pair, 1+(1<<20)/len(pair)), 64<<10)
	touch(t, gate)

	br := bufio.NewReader(c)
	r := readAnswer(t, c, br)
	if s, _ := wantOK(t, r).(string); s != strings.Repeat("x", size) {
		t.Errorf("the answer has %d characters, want %d times x", len(s), size)
	}
	c.SetReadDeadline(time.Now().Add(10 * time.Second))
	rest, err := io.ReadAll(io.LimitReader(br, 1<<20))
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Error("the connection is still open after the answer")
	} else if err != nil && !errors.Is(err, syscall.ECONNRESET) {
		t.Error(err)
	}
	if len(rest) != 0 {
		t.Errorf("%d bytes follow the answer, want none: %q", len(rest), clip(string(rest)))
	}
	c.Close()

	// A new connection works, and nothing but these two requests ran.
	wantOK(t, p.get(t, "/run/fresh"))
	var ran []string
	for _, e := range d.starts(t) {
		ran = append(ran, e.Argv[1])
	}
	if got := strings.Join(ran, " "); got != "--id=first --id=fresh" {
		t.Errorf("the command ran %d times (%s), want first and fresh", len(ran), clip(got))
	}
	if n := u.count(); n != 0 {
		t.Errorf("the upstream was called %d times by discarded requests", n)
	}
}

// The opposite side: a small request behind a running one waits for its turn.
func TestOPS_RequestBehindRunningRequestIsServedNext(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	gate := d.path("gate")
	op := cliOp("run", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"wait_file": gate, "echo": true}), idInput())
	op["timeout"] = "60s"
	p := start(t, config(op), options{})
	c := p.sendAndStay(t, "/run/first", "", "", false, func() bool { return len(d.starts(t)) == 1 })
	next := "GET /run/second HTTP/1.1\r\nHost: " + p.addr + "\r\n\r\n"
	sendWhileRunning(t, p, c, next, 0)
	if n := len(d.starts(t)); n != 1 {
		t.Errorf("the command was started %d times before the first answer, want 1", n)
	}
	touch(t, gate)
	br := bufio.NewReader(c)
	wantBody(t, readAnswer(t, c, br), `{"args":["--id=first"]}`)
	wantBody(t, readAnswer(t, c, br), `{"args":["--id=second"]}`)
	if n := len(d.starts(t)); n != 2 {
		t.Errorf("the command was started %d times, want 2", n)
	}
}

// arriveWhileRunning sends the same number of bytes on every connection and
// returns once the kernel has delivered them all to naya. It also gives naya
// time to read them; a naya that leaves them in the kernel is not at fault.
func arriveWhileRunning(t *testing.T, p *proc, conns []net.Conn, data []string) {
	t.Helper()
	for i, c := range conns {
		c.SetWriteDeadline(time.Now().Add(5 * time.Second))
		if _, err := io.WriteString(c, data[i]); err != nil {
			t.Fatal(err)
		}
	}
	begin := time.Now()
	for ; ; time.Sleep(5 * time.Millisecond) {
		table := tcpTable(t)
		arrived, taken := 0, 0
		for _, c := range conns {
			client := c.LocalAddr().(*net.TCPAddr).Port
			there, here := table[[2]int{p.port, client}], table[[2]int{client, p.port}]
			if there[0] != 0 && here[0] != 0 && here[1] == 0 {
				arrived++
				if there[2] == 0 {
					taken++
				}
			}
		}
		if taken == len(conns) {
			return
		}
		if time.Since(begin) > 3*time.Second {
			if arrived < len(conns) {
				t.Fatalf("the data arrived on %d of %d connections", arrived, len(conns))
			}
			t.Logf("naya has read all data on %d of %d connections only", taken, len(conns))
			return
		}
	}
}

// SPEC §11: the limit for data behind a running request is exactly 32 KiB,
// however the data is split. Whether naya counts right may depend on which of
// its parts reads the first byte, so many connections do the same at once. A
// long input to check gives the parts time to get in each other's way.
func TestOPS_LimitOfDataBehindRunningRequest(t *testing.T) {
	t.Parallel()
	const (
		limit = 32 << 10
		conns = 24
		later = 4 // requests behind the running one, about 8 KiB each
	)
	for _, tc := range []struct {
		name  string
		size  int
		split bool
	}{
		{"32768_at_once", limit, false},
		{"32768_after_one_byte", limit, true},
		{"32769_at_once", limit + 1, false},
		{"32769_after_one_byte", limit + 1, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gate := make(chan struct{})
			var u *upstream
			u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "n0") {
					select {
					case <-gate:
					case <-u.done:
					}
				}
				io.WriteString(w, `{"path":"`+r.URL.Path+`"}`)
			})
			in := idInput()
			in["q"] = M{"type": "string", "maxLength": 30000, "pattern": "^[a-z0-9]+$"}
			op := httpOp("get", "/get/{id}", u.URL, "/{{id}}", in)
			setPath(op, "http.query", M{"q": "{{q}}"})
			op["timeout"] = "60s"
			cfg := config(op)
			setPath(cfg, "server.max_concurrency", 2*conns)
			p := start(t, cfg, options{})

			id := func(conn, n int) string { return fmt.Sprintf("c%dn%d", conn, n) }
			var cs []net.Conn
			var brs []*bufio.Reader
			var heads, tails []string
			for i := range conns {
				c, br := dial(t, p)
				cs, brs = append(cs, c), append(brs, br)
				data := ""
				for n := 1; n <= later; n++ {
					size := tc.size*n/later - len(data)
					start := "GET /get/" + id(i, n) + "?q=1 HTTP/1.1\r\nHost: " + p.addr + "\r\n"
					if n == later {
						start += "Connection: close\r\n" // ends the connection even if all are served
					}
					start += "X-Pad: "
					data += start + strings.Repeat("h", size-len(start)-4) + "\r\n\r\n"
				}
				if len(data) != tc.size {
					t.Fatalf("the test prepared %d bytes, want %d", len(data), tc.size)
				}
				if tc.split {
					heads = append(heads, data[:1])
					data = data[1:]
				}
				tails = append(tails, data)
			}
			for i, c := range cs {
				if _, err := io.WriteString(c, "GET /get/"+id(i, 0)+"?q="+strings.Repeat("q", 24000)+" HTTP/1.1\r\nHost: "+p.addr+"\r\n\r\n"); err != nil {
					t.Fatal(err)
				}
			}
			waitFor(t, 10*time.Second, "all operations are running", func() bool { return u.count() == conns })
			if tc.split {
				arriveWhileRunning(t, p, cs, heads)
			}
			arriveWhileRunning(t, p, cs, tails)
			if n := u.count(); n != conns {
				t.Errorf("the upstream was called %d times before the first answers, want %d", n, conns)
			}
			close(gate)

			want := conns
			if tc.size <= limit {
				want += conns * later
			}
			wrong := 0
			for i, c := range cs {
				wantBody(t, readAnswer(t, c, brs[i]), `{"path":"/`+id(i, 0)+`"}`)
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				if tc.size <= limit {
					for n := 1; n <= later; n++ {
						res, err := http.ReadResponse(brs[i], nil)
						if err != nil {
							t.Errorf("connection %d: no answer to request %d of %d behind the running one: %v", i, n, later, err)
							wrong++
							break
						}
						b, _ := io.ReadAll(res.Body)
						if res.StatusCode != 200 || !strings.Contains(string(b), `"/`+id(i, n)+`"`) {
							t.Errorf("connection %d: answer %d = %d %s", i, n, res.StatusCode, clip(string(b)))
						}
					}
					continue
				}
				rest, err := io.ReadAll(io.LimitReader(brs[i], 1<<20))
				if errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("connection %d is still open after the answer", i)
				} else if err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Error(err)
				}
				if len(rest) != 0 {
					wrong++
				}
			}
			if wrong != 0 {
				t.Errorf("%d of %d connections treated %d bytes wrongly", wrong, conns, tc.size)
			}
			if n := u.count(); n != want {
				t.Errorf("the upstream was called %d times, want %d", n, want)
			}
		})
	}
}

// SPEC §11: what is left of the data behind one operation counts towards the
// 32 KiB for the next one. The HTTP library may take some KiB that do not
// count, so both sizes stay far from the limit: 28 + 28 KiB exceed it even if
// 20 KiB are not counted, while neither part does alone; 14 + 14 KiB never do.
func TestOPS_DataLeftFromPreviousOperationCounts(t *testing.T) {
	t.Parallel()
	const (
		conns   = 8
		each    = 700     // size of a request behind a running one
		bigBody = 300_000 // an answer that a hasty close would cut
	)
	for _, tc := range []struct {
		name   string
		size   int // sent behind each of the two operations
		served bool
	}{
		{"28K_and_28K_are_discarded", 28 << 10, false},
		{"14K_and_14K_are_served", 14 << 10, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			gates := map[string]chan struct{}{"first": make(chan struct{}), "second": make(chan struct{})}
			answer := func(id string) string {
				if _, kind, _ := strings.Cut(id, "-"); gates[kind] != nil {
					return id + strings.Repeat("x", bigBody) + id
				}
				return id
			}
			var u *upstream
			u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
				id := strings.TrimPrefix(r.URL.Path, "/")
				if _, kind, _ := strings.Cut(id, "-"); gates[kind] != nil {
					select {
					case <-gates[kind]:
					case <-u.done:
					}
				}
				io.WriteString(w, answer(id))
			})
			op := httpOp("get", "/get/{id}", u.URL, "/{{id}}", M{"id": str("^[a-z0-9-]+$")})
			op["timeout"] = "60s"
			op["response"] = M{"format": "text", "extract": ".", "max_bytes": 1 << 20}
			op["output"] = M{"type": "string"}
			cfg := config(op)
			setPath(cfg, "server.max_concurrency", 2*conns)
			p := start(t, cfg, options{})

			// wire returns a request; size 0 means without padding.
			wire := func(id string, size int) string {
				s := "GET /get/" + id + " HTTP/1.1\r\nHost: " + p.addr + "\r\n"
				if size > 0 {
					s += "X-Pad: "
					s += strings.Repeat("h", size-len(s)-4) + "\r\n"
				}
				return s + "\r\n"
			}
			var cs []net.Conn
			var brs []*bufio.Reader
			behindFirst, behindSecond := make([]string, conns), make([]string, conns)
			later := make([][]string, conns) // the IDs of the requests behind the second
			for i := range conns {
				c, br := dial(t, p)
				cs, brs = append(cs, c), append(brs, br)
				fill := func(data string) string {
					for len(data)+each <= tc.size {
						id := fmt.Sprintf("c%d-n%d", i, len(later[i]))
						later[i] = append(later[i], id)
						data += wire(id, each)
					}
					return data
				}
				behindFirst[i] = fill(wire(fmt.Sprintf("c%d-second", i), 0))
				behindSecond[i] = fill("")
				if _, err := io.WriteString(c, wire(fmt.Sprintf("c%d-first", i), 0)); err != nil {
					t.Fatal(err)
				}
			}
			check := func(i int, id string) {
				t.Helper()
				want := answer(id)
				if s, _ := wantOK(t, readAnswer(t, cs[i], brs[i])).(string); s != want {
					t.Errorf("the answer to %s has %d characters (%s), want %d", id, len(s), clip(s), len(want))
				}
			}
			waitFor(t, 10*time.Second, "the first operations are running", func() bool { return u.count() == conns })
			arriveWhileRunning(t, p, cs, behindFirst)
			close(gates["first"])
			for i := range cs {
				check(i, fmt.Sprintf("c%d-first", i))
			}
			waitFor(t, 10*time.Second, "the second operations are running", func() bool { return u.count() >= 2*conns })
			arriveWhileRunning(t, p, cs, behindSecond)
			if n := u.count(); n != 2*conns {
				t.Errorf("the upstream was called %d times before the second answers, want %d", n, 2*conns)
			}
			close(gates["second"])

			want, end := 2*conns, time.Now().Add(10*time.Second)
			for i, c := range cs {
				check(i, fmt.Sprintf("c%d-second", i))
				if tc.served {
					for _, id := range later[i] {
						check(i, id)
					}
					id := fmt.Sprintf("c%d-last", i) // the connection goes on
					if _, err := io.WriteString(c, wire(id, 0)); err != nil {
						t.Fatal(err)
					}
					check(i, id)
					want += len(later[i]) + 1
					continue
				}
				c.SetReadDeadline(end)
				rest, err := io.ReadAll(io.LimitReader(brs[i], 1<<20))
				if errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("connection %d is still open after the second answer", i)
				} else if err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Error(err)
				}
				if len(rest) != 0 {
					t.Errorf("connection %d: %d bytes follow the second answer, want none: %q", i, len(rest), clip(string(rest)))
				}
			}
			if n := u.count(); n != want {
				t.Errorf("the upstream was called %d times, want %d", n, want)
			}
		})
	}
}

// SPEC §9: an unknown Expect is refused with 4xx or 5xx and starts no executor.
// The rest is a decision of the user that SPEC.md does not state: naya closes
// the connection promptly after that answer (about a second; the test allows
// three), even if the announced body never comes, and such a connection does
// not hold up the shutdown.
func TestINP04_RefusedExpectWithoutBodyEndsConnection(t *testing.T) {
	t.Parallel()
	const conns = 4
	for name, expect := range map[string]string{"unknown": "foo", "continue_and_unknown": "100-continue, foo"} {
		for kind, length := range map[string]string{"length": "Content-Length: 1000", "chunked": "Transfer-Encoding: chunked"} {
			// refuse returns the connections right after their answers.
			refuse := func(t *testing.T) (*proc, *dummy, []net.Conn, []*bufio.Reader) {
				t.Helper()
				d := newDummy(t, "tool")
				p := start(t, config(cliOp("run", "/run", d.exe, A{}, d.env(M{"stdout": `{"ok":true}`}), nil)), options{})
				var cs []net.Conn
				var brs []*bufio.Reader
				for range conns {
					c, br := dial(t, p)
					cs, brs = append(cs, c), append(brs, br)
				}
				for _, c := range cs {
					if _, err := io.WriteString(c, "GET /run HTTP/1.1\r\nHost: "+p.addr+"\r\nExpect: "+expect+"\r\n"+length+"\r\n\r\n"); err != nil {
						t.Fatal(err)
					}
				}
				for i, c := range cs {
					if r := readAnswer(t, c, brs[i]); r.status < 400 || r.status > 599 {
						t.Errorf("status = %d, want 4xx or 5xx", r.status)
					}
				}
				return p, d, cs, brs
			}
			noRun := func(t *testing.T, d *dummy) {
				t.Helper()
				if n := len(d.starts(t)); n != 0 {
					t.Errorf("the command was started %d times, want 0", n)
				}
			}
			t.Run(name+"_"+kind+"_closes", func(t *testing.T) {
				t.Parallel()
				p, d, cs, brs := refuse(t)
				end := time.Now().Add(3 * time.Second)
				for i, c := range cs {
					c.SetReadDeadline(end)
					rest, err := io.ReadAll(brs[i])
					if errors.Is(err, os.ErrDeadlineExceeded) {
						t.Errorf("connection %d is still open 3 seconds after the answer", i)
					} else if err != nil && !errors.Is(err, syscall.ECONNRESET) {
						t.Error(err)
					}
					if len(rest) != 0 {
						t.Errorf("connection %d: %q follows the answer, want nothing", i, clip(string(rest)))
					}
				}
				// The caller keeps its side open; naya must let go of its own.
				held := func() (n int) {
					table := tcpTable(t)
					for _, c := range cs {
						if (unreadConn{server: p.port, client: c.LocalAddr().(*net.TCPAddr).Port}).held(table) {
							n++
						}
					}
					return n
				}
				for held() > 0 && time.Now().Before(end) {
					time.Sleep(5 * time.Millisecond)
				}
				if n := held(); n != 0 {
					t.Errorf("naya still holds %d of %d connections 3 seconds after the answers", n, conns)
				}
				noRun(t, d)
				wantBody(t, p.get(t, "/run"), `{"ok":true}`)
			})
			t.Run(name+"_"+kind+"_does_not_delay_shutdown", func(t *testing.T) {
				t.Parallel()
				p, d, _, _ := refuse(t)
				begin := time.Now()
				if err := p.cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
				select {
				case <-p.exited:
					if code := p.cmd.ProcessState.ExitCode(); code != 0 {
						t.Errorf("exit code = %d, want 0", code)
					}
				case <-time.After(5 * time.Second): // half of the grace period
					t.Errorf("naya still runs %v after SIGTERM", time.Since(begin).Round(time.Millisecond))
				}
				noRun(t, d)
			})
		}
	}
}

// SPEC §9 and §14: a caller that closes only its sending side can still read.
// The interrupted operation must not look like a success to it, and CANCELED
// is for the log only.
func TestOPS_HalfCloseIsNotAnsweredWithSuccess(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{"cli", "http"} {
		for name, more := range map[string]string{"": "", "_after_more_data": "\r\n"} {
			t.Run(kind+name, func(t *testing.T) {
				t.Parallel()
				d := newDummy(t, "tool")
				var u *upstream
				u = newUpstream(t, func(_ http.ResponseWriter, r *http.Request) {
					select {
					case <-r.Context().Done():
					case <-u.done:
					}
				})
				op, running := cliOp("op", "/op", d.exe, A{}, d.env(M{"hang": true}), nil), func() bool { return len(d.starts(t)) == 1 }
				if kind == "http" {
					op, running = httpOp("op", "/op", u.URL, "/x", nil), func() bool { return u.count() == 1 }
				}
				op["timeout"] = "60s"
				p := start(t, config(op), options{})
				c := p.sendAndStay(t, "/op", "", more, false, running)
				if n := p.canceled(t, "op"); n != 0 {
					t.Fatal("the operation was canceled before the caller closed its side")
				}
				if err := c.(*net.TCPConn).CloseWrite(); err != nil {
					t.Fatal(err)
				}
				waitFor(t, 5*time.Second, "CANCELED in the log", func() bool { return p.canceled(t, "op") == 1 })
				c.SetReadDeadline(time.Now().Add(10 * time.Second))
				b, err := io.ReadAll(c)
				if err != nil && !errors.Is(err, syscall.ECONNRESET) {
					t.Errorf("the connection did not end: %v", err)
				}
				if strings.HasPrefix(string(b), "HTTP/1.1 2") {
					t.Errorf("an interrupted operation was answered with success: %q", clip(string(b)))
				}
				mustNotContain(t, "the answer", string(b), "CANCELED")
			})
		}
	}
}
