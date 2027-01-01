package server

import (
	"io"
	"net"
	"runtime"
	"sync"
	"time"
)

const (
	// maxKept bounds what is kept of the data that a client sends while an
	// operation runs. It has room for the largest request.
	maxKept = 32 << 10
	// lingerTimeout bounds how long a client may take to close after it was
	// told that the connection ends.
	lingerTimeout = 500 * time.Millisecond

	// Windows accepts a send of any size as a whole while less than the send
	// buffer is waiting, so that a large response would never block. Together,
	// these bound what it holds for a client that does not read. Setting the
	// buffer also stops Windows from enlarging it. It limits the throughput to
	// its size per round trip, so it is not smaller.
	windowsMaxSend    = 64 << 10
	windowsSendBuffer = 1 << 20
)

// clientConn detects that the client has disconnected while an operation runs
// (SPEC §11). net/http does so only until the client sends another byte, for
// example a pipelined request. From then on clientConn itself reads ahead, as
// the end of the connection is visible only behind all the data before it.
//
// It also limits the time to read the header of a request on a reused
// connection. net/http does so only from the fourth byte on, and allows
// IdleTimeout for the first three.
//
// Finally, it limits the time to write the responses that net/http sends by
// itself, for example to a malformed request, and the time that net/http then
// waits for the rest of a body.
type clientConn struct {
	*net.TCPConn

	mu      sync.Mutex
	gone    func()        // called on disconnection; nil if no operation runs
	reading bool          // net/http is waiting for data in Read
	ahead   chan struct{} // closed when reading ahead ends; nil if not reading ahead
	kept    []byte        // data read ahead, for net/http to read later
	dropped bool          // too much was read ahead; the connection must end

	idle     bool      // net/http is waiting for the next request
	inHeader bool      // a header is awaited or read, or a body is being limited
	headerBy time.Time // when the header that has begun must be complete, on a reused connection
	room     int       // size of the read buffer of net/http

	writeLimited bool // a write deadline is set
}

type clientConnKey struct{}

// clientListener makes net/http use clientConn.
type clientListener struct{ *net.TCPListener }

func (l clientListener) Accept() (net.Conn, error) {
	c, err := l.AcceptTCP()
	if err != nil {
		return nil, err
	}
	if runtime.GOOS == "windows" {
		c.SetWriteBuffer(windowsSendBuffer)
	}
	return &clientConn{TCPConn: c}, nil
}

// SetReadDeadline is called by net/http, the handler, and Write. Only the limit
// for an idle connection is longer than headerTimeout, and the deadline is
// removed once a header has been read.
func (c *clientConn) SetReadDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t.IsZero() {
		c.headerBy = t
	} else if !c.headerBy.IsZero() {
		t = c.headerBy // net/http would start again at the fourth byte
	}
	c.idle = time.Until(t) > headerTimeout
	c.inHeader = time.Until(t) > 0 // net/http interrupts a Read with a time in the past
	return c.TCPConn.SetReadDeadline(t)
}

// SetWriteDeadline is called by the handler for its response, and with the
// zero time once a response has ended. SetDeadline would bypass it, but
// net/http calls that only for hijacked connections.
func (c *clientConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeLimited = !t.IsZero()
	return c.TCPConn.SetWriteDeadline(t)
}

// Write starts the time limits for a response that the handler did not limit.
// Further writes of the same response do not extend them. The connection ends
// after every such response, so the read deadline cannot affect a next request.
func (c *clientConn) Write(p []byte) (int, error) {
	c.mu.Lock()
	limited := c.writeLimited
	c.mu.Unlock()
	if !limited {
		now := time.Now()
		c.SetWriteDeadline(now.Add(writeTimeout))
		c.SetReadDeadline(now.Add(bodyTimeout))
	}
	if runtime.GOOS != "windows" {
		return c.TCPConn.Write(p)
	}
	for n := 0; ; {
		m, err := c.TCPConn.Write(p[n:min(n+windowsMaxSend, len(p))])
		n += m
		if err != nil || n == len(p) {
			return n, err
		}
	}
}

// beginHeader starts the time limit for a header. c.mu must be held.
func (c *clientConn) beginHeader() {
	c.idle = false
	c.headerBy = time.Now().Add(headerTimeout)
	c.TCPConn.SetReadDeadline(c.headerBy)
}

// Read is called only by net/http. After a header, it reads a single byte to
// notice a disconnection. That byte goes to kept instead, so that maxKept
// covers it; net/http accepts that such a Read returns nothing.
func (c *clientConn) Read(p []byte) (int, error) {
	c.mu.Lock()
	watching := !c.inHeader && len(p) == 1
	for c.ahead != nil {
		done := c.ahead
		c.mu.Unlock()
		<-done
		c.mu.Lock()
	}
	if c.dropped {
		c.mu.Unlock()
		return 0, io.EOF
	}
	if watching && len(c.kept) > 0 {
		c.mu.Unlock()
		return 0, nil
	}
	// The first Read offers the whole buffer. A later one offers less if the
	// buffer already holds the beginning of the next request.
	c.room = max(c.room, len(p))
	if c.idle && (len(c.kept) > 0 || len(p) < c.room) {
		c.beginHeader()
	}
	if len(c.kept) > 0 {
		n := copy(p, c.kept)
		c.kept = c.kept[n:]
		if len(c.kept) == 0 {
			c.kept = nil // frees the memory
		}
		c.mu.Unlock()
		return n, nil
	}
	c.reading = true
	c.mu.Unlock()

	n, err := c.TCPConn.Read(p)

	c.mu.Lock()
	defer c.mu.Unlock()
	c.reading = false
	if n > 0 && c.idle {
		c.beginHeader()
	}
	if n > 0 && c.gone != nil {
		c.readAhead() // net/http has stopped watching
	}
	if watching && n > 0 {
		c.kept = append(c.kept, p[:n]...)
		return 0, err
	}
	return n, err
}

// watch calls gone if the client disconnects before unwatch is called. While
// net/http is waiting in Read, it notices that by itself.
func (c *clientConn) watch(gone func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone = gone
	if !c.reading && c.ahead == nil {
		c.readAhead()
	}
}

// unwatch ends watch. It reports whether data was dropped, in which case the
// connection cannot be used for another request.
func (c *clientConn) unwatch() (dropped bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gone = nil
	if done := c.ahead; done != nil {
		c.TCPConn.SetReadDeadline(time.Unix(1, 0)) // interrupts readAhead
		c.mu.Unlock()
		<-done
		c.mu.Lock()
	}
	return c.dropped
}

// readAhead reads in the background until the connection ends or unwatch is
// called. c.mu must be held.
func (c *clientConn) readAhead() {
	done := make(chan struct{})
	c.ahead = done
	go func() {
		defer close(done)
		buf := make([]byte, maxKept)
		for {
			n, err := c.TCPConn.Read(buf)
			c.mu.Lock()
			if len(c.kept)+n > maxKept {
				c.dropped, c.kept = true, nil
			}
			if !c.dropped {
				c.kept = append(c.kept, buf[:n]...)
			}
			if err != nil {
				if c.gone != nil {
					c.gone()
				}
				c.TCPConn.SetReadDeadline(time.Time{})
				c.ahead = nil
				c.mu.Unlock()
				return
			}
			c.mu.Unlock()
		}
	}()
}

// linger ends a connection with dropped data after the response was sent.
// Closing it with unread data would reset it, and the client could lose the
// response.
func (c *clientConn) linger() {
	c.CloseWrite()
	c.TCPConn.SetReadDeadline(time.Now().Add(lingerTimeout))
	io.Copy(io.Discard, c.TCPConn)
}
