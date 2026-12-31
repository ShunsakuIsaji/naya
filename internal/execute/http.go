package execute

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

// newTransport sends every request on a fresh HTTP/1.1 connection, because
// net/http silently resends requests when a reused connection breaks.
// It is used without http.Client, so redirects are never followed.
//
// Connections end with ctx. By itself net/http would go on connecting and
// waiting for the TLS handshake, as it detaches both from the request.
func newTransport(ctx context.Context) *http.Transport {
	http1 := new(http.Protocols)
	http1.SetHTTP1(true)
	return &http.Transport{
		Proxy:              nil,
		DisableKeepAlives:  true,
		DisableCompression: true, // decoded by readGzip
		Protocols:          http1,
		DialContext: func(_ context.Context, network, addr string) (net.Conn, error) {
			conn, err := new(net.Dialer).DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			context.AfterFunc(ctx, func() { conn.Close() })
			return conn, nil
		},
	}
}

func runHTTP(ctx context.Context, h *config.HTTP, max int, values map[string]string, res *Result) ([]byte, *Error) {
	var target strings.Builder
	target.WriteString(h.BaseURL)
	for _, s := range h.Path {
		target.WriteByte('/')
		if s.Var != "" {
			target.WriteString(url.PathEscape(values[s.Var]))
		} else {
			target.WriteString(s.Literal)
		}
	}
	for i, q := range h.Query {
		if i == 0 {
			target.WriteByte('?')
		} else {
			target.WriteByte('&')
		}
		target.WriteString(url.QueryEscape(q.Name) + "=" + url.QueryEscape(q.Value.Expand(values)))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return nil, fail(Internal)
	}
	for k, v := range h.Headers {
		req.Header.Set(k, v)
	}
	if h.Credential != nil {
		req.Header.Set(h.CredentialHeader, h.CredentialPrefix+h.Credential.Value)
	}

	// A range would apply to the compressed form, so gzip is not requested then.
	if req.Header.Get("Range") == "" {
		req.Header.Set("Accept-Encoding", "gzip")
	}

	resp, err := newTransport(ctx).RoundTrip(req)
	if err != nil {
		return nil, fail(UpstreamUnreachable)
	}
	defer resp.Body.Close()
	res.UpstreamStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Code: UpstreamError, Details: map[string]any{"upstream_status": resp.StatusCode}}
	}
	compressed, ok := gzipped(resp.Header)
	if !ok {
		return nil, fail(ExtractionFailed)
	}
	var body []byte
	if compressed {
		body, err = readGzip(resp.Body, max+1)
	} else {
		body, err = io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
	}
	var corrupt flate.CorruptInputError
	switch {
	case len(body) > max:
		return body, fail(OutputLimitExceeded)
	case errors.Is(err, gzip.ErrHeader), errors.Is(err, gzip.ErrChecksum), errors.As(err, &corrupt):
		return body, fail(ExtractionFailed)
	case err != nil:
		return body, fail(UpstreamUnreachable)
	}
	return body, nil
}

// gzipped reports whether the body is compressed with gzip. ok is false for
// any other encoding, including gzip applied twice.
func gzipped(h http.Header) (compressed, ok bool) {
	for _, line := range h["Content-Encoding"] {
		for _, e := range strings.Split(line, ",") {
			e = strings.TrimSpace(e)
			switch {
			case e == "", strings.EqualFold(e, "identity"):
			case strings.EqualFold(e, "gzip") && !compressed:
				compressed = true
			default:
				return false, false
			}
		}
	}
	return compressed, true
}

// readGzip returns at most limit decompressed bytes. Unlike gzip.Reader, it
// tells data that is not gzip (gzip.ErrHeader) from gzip that ends early, even
// if there is less data than a gzip header.
func readGzip(r io.Reader, limit int) ([]byte, error) {
	const headerLen = 10
	magic := []byte{0x1f, 0x8b, 8}
	in := bufio.NewReader(r)
	var out bytes.Buffer
	var z gzip.Reader
	for { // each member of the file
		head, err := in.Peek(headerLen)
		if err != nil && err != io.EOF {
			return out.Bytes(), err
		}
		if len(head) == 0 {
			return out.Bytes(), nil
		}
		if n := min(len(head), len(magic)); !bytes.Equal(head[:n], magic[:n]) {
			return out.Bytes(), gzip.ErrHeader
		}
		if err := z.Reset(in); err != nil {
			return out.Bytes(), err
		}
		z.Multistream(false)
		_, err = out.ReadFrom(io.LimitReader(&z, int64(limit-out.Len())))
		if err != nil || out.Len() == limit {
			return out.Bytes(), err
		}
	}
}
