package acceptance

import (
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// smallBufferDialer asks for the smallest receive buffer before it connects, so
// that the kernel uses it from the start.
var smallBufferDialer = net.Dialer{Timeout: 5 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
	var err error
	if e := c.Control(func(fd uintptr) { err = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_RCVBUF, 4096) }); e != nil {
		return e
	}
	return err
}}

// tcpTable maps {local port, remote port} to {inode, tx_queue, rx_queue}.
func tcpTable(t *testing.T) map[[2]int][3]int {
	t.Helper()
	b, err := os.ReadFile("/proc/net/tcp")
	if err != nil {
		t.Fatal(err)
	}
	hex := func(s string) int {
		n, _ := strconv.ParseInt(s[strings.IndexByte(s, ':')+1:], 16, 64)
		return int(n)
	}
	table := map[[2]int][3]int{}
	for _, line := range strings.Split(string(b), "\n")[1:] {
		f := strings.Fields(line)
		if len(f) < 10 {
			continue
		}
		inode, _ := strconv.Atoi(f[9])
		tx, _, _ := strings.Cut(f[4], ":")
		table[[2]int{hex(f[1]), hex(f[2])}] = [3]int{inode, hex(":" + tx), hex(f[4])}
	}
	return table
}

// unreadConn is a connection whose client never reads.
type unreadConn struct {
	server, client int // ports
	first          int // size of the first response, 0 if it cannot fit
}

func dialUnread(t *testing.T, p *proc) (net.Conn, unreadConn) {
	t.Helper()
	conn, err := smallBufferDialer.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { conn.Close() })
	return conn, unreadConn{server: p.port, client: conn.LocalAddr().(*net.TCPAddr).Port}
}

// held reports whether naya still has its side of the connection open. A
// connection that naya has closed may stay in the kernel, without an inode.
func (c unreadConn) held(table map[[2]int][3]int) bool {
	return table[[2]int{c.server, c.client}][0] != 0
}

// written returns how many bytes naya has written: those in its send buffer and
// those in the client's receive buffer.
func (c unreadConn) written(table map[[2]int][3]int) int {
	return table[[2]int{c.server, c.client}][1] + table[[2]int{c.client, c.server}][2]
}

func bigTextOp(upstream string) M {
	op := httpOp("big", "/big/{n}", upstream, "/{{n}}", M{"n": M{"type": "integer", "minimum": 1, "maximum": 16 << 20}})
	op["timeout"] = "60s"
	op["response"] = M{"format": "text", "extract": ".", "max_bytes": 16 << 20}
	op["output"] = M{"type": "string"}
	return op
}

// sizedUpstream answers /N with N bytes.
func sizedUpstream(t *testing.T) *upstream {
	return newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		n, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/"))
		io.WriteString(w, strings.Repeat("a", n))
	})
}

// bigRequest leaves the connection open for another request, unlike
// request.wire.
func bigRequest(p *proc, n int) string {
	return fmt.Sprintf("GET /big/%d HTTP/1.1\r\nHost: %s\r\n\r\n", n, p.addr)
}

// settled waits until naya has written something and then nothing more for a
// while, and returns how much. A wrong guess on a slow machine only costs
// another attempt.
func (c unreadConn) settled(t *testing.T) int {
	t.Helper()
	last, since := 0, time.Now()
	waitFor(t, 20*time.Second, "naya has stopped writing", func() bool {
		if n := c.written(tcpTable(t)); n != last || n == 0 {
			last, since = n, time.Now()
		}
		return time.Since(since) > 300*time.Millisecond
	})
	return last
}

// SPEC §11 allows 10 seconds to write a response; the rest is for a busy machine.
const unreadLimit = 16 * time.Second

// wantReleased asserts that naya closes every connection in time.
func wantReleased(t *testing.T, conns []unreadConn) {
	t.Helper()
	// A single read of the table may miss an entry while others change.
	clear, held := 0, 0
	for deadline := time.Now().Add(unreadLimit); clear < 3; time.Sleep(20 * time.Millisecond) {
		table := tcpTable(t)
		held = 0
		for _, c := range conns {
			if c.held(table) {
				held++
			}
		}
		if clear++; held > 0 {
			clear = 0
			if time.Now().After(deadline) {
				t.Fatalf("naya still holds %d of %d connections of clients that do not read after %v, want 0", held, len(conns), unreadLimit)
			}
		}
	}
}

// SPEC §11: the time limit for writing also covers the answer to something that
// is not HTTP. Writing it blocks only if the response before it has filled the
// send buffer to within the size of that answer, so the test measures how much
// fits. Where this does not succeed, the connections must be closed all the
// same, and the log of the test tells that the case was not reached.
func TestOPS_UnreadAnswerToMalformedRequestIsDisconnected(t *testing.T) {
	t.Parallel()
	const malformed = "BAD\r\n\r\n"
	cfg := config(bigTextOp(sizedUpstream(t).URL))
	setPath(cfg, "server.max_concurrency", 64)
	p := start(t, cfg, options{})
	var conns []unreadConn
	open := func(n int) unreadConn {
		conn, c := dialUnread(t, p)
		if _, err := io.WriteString(conn, bigRequest(p, n)+malformed); err != nil {
			t.Fatal(err)
		}
		conns = append(conns, c)
		return c
	}

	// A client that reads shows the sizes of both answers. The size has as many
	// digits as those below, so the headers are equally long.
	const sample = 2_000_000
	conn, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(20 * time.Second))
	if _, err := io.WriteString(conn, bigRequest(p, sample)+malformed); err != nil {
		t.Fatal(err)
	}
	both, err := io.ReadAll(conn)
	if err != nil {
		t.Fatal(err)
	}
	first := bytes.LastIndex(both, []byte("HTTP/1.1 "))
	if first <= sample || !bytes.HasPrefix(both, []byte("HTTP/1.1 200 ")) {
		t.Fatalf("no answer to the malformed request after the response: %s", clip(string(both)))
	}
	overhead, answer := first-sample, len(both)-first

	stalled := 0
	for attempt := 1; attempt <= 3 && stalled == 0; attempt++ {
		capacity := open(15 << 20).settled(t)
		sizes := map[unreadConn]int{}
		for i := range 6 { // leave room for a part of the answer only
			if n := capacity - overhead - answer*i/6; n > 0 && n <= 16<<20 {
				sizes[open(n)] = n + overhead
			}
		}
		var fit []unreadConn // the first response is complete
		for c, size := range sizes {
			if c.settled(t) >= size {
				fit = append(fit, c)
			}
		}
		// Without a stall, naya closes the connection soon after the answer.
		for end := time.Now().Add(2 * time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
			table := tcpTable(t)
			if stalled = 0; len(fit) == 0 {
				break
			}
			for _, c := range fit {
				if c.held(table) {
					stalled++
				}
			}
			if stalled == 0 {
				break
			}
		}
		t.Logf("attempt %d: %d bytes fit; the answer to the malformed request stalled on %d of %d connections", attempt, capacity, stalled, len(sizes))
	}
	if stalled == 0 {
		t.Log("NOT REACHED: no answer to a malformed request stalled on this machine")
	}
	wantReleased(t, conns)
	wantOK(t, p.get(t, "/big/1"))
}

// SPEC §11: a client that sends a lot of further data while its operation runs
// and then does not read is disconnected too, and its slot becomes free.
func TestOPS01_UnreadAnswerAfterMuchMoreDataFreesItsSlot(t *testing.T) {
	t.Parallel()
	gate := make(chan struct{})
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-gate:
			io.WriteString(w, strings.Repeat("a", 15<<20))
		case <-r.Context().Done():
		}
	})
	cfg := config(bigTextOp(u.URL), httpOp("other", "/other", newUpstream(t, nil).URL, "/x", nil))
	setPath(cfg, "server.max_concurrency", 1)
	p := start(t, cfg, options{})
	conn, c := dialUnread(t, p)
	if _, err := io.WriteString(conn, bigRequest(p, 1)); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 10*time.Second, "the operation runs", func() bool { return u.count() == 1 })

	// Far more than 32 KiB, and more than the kernel alone takes. SPEC does not
	// say that naya reads all of it, so a blocked write is no failure.
	conn.SetWriteDeadline(time.Now().Add(5 * time.Second))
	more := strings.Repeat(bigRequest(p, 1), 1+(4<<20)/len(bigRequest(p, 1)))
	n, err := io.WriteString(conn, more)
	t.Logf("sent %d of %d bytes of further data: %v", n, len(more), err)
	if n <= 32<<10 {
		t.Fatalf("only %d bytes of further data were sent: %v", n, err)
	}
	wantError(t, p.get(t, "/other"), 503, "OVERLOADED")

	close(gate)
	waitFor(t, 20*time.Second, "naya writes the response", func() bool { return c.written(tcpTable(t)) > 0 })
	if !c.held(tcpTable(t)) {
		t.Fatal("the connection is not visible before the check")
	}
	wantReleased(t, []unreadConn{c})
	waitFor(t, 2*time.Second, "the slot is free", func() bool { return p.get(t, "/other").status == 200 })
	if n := u.count(); n != 1 {
		t.Errorf("the operation ran %d times, want 1: the response cannot have stalled", n)
	}
}
