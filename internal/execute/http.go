package execute

import (
	"compress/flate"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/ShunsakuIsaji/naya/internal/config"
)

// transport sends every request on a fresh HTTP/1.1 connection, because
// net/http silently resends requests when a reused connection breaks.
// It is used without http.Client, so redirects are never followed.
var transport = &http.Transport{
	Proxy:             nil,
	DisableKeepAlives: true,
	Protocols:         http1Only(),
}

func http1Only() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	return p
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

	resp, err := transport.RoundTrip(req)
	if err != nil {
		return nil, fail(UpstreamUnreachable)
	}
	defer resp.Body.Close()
	res.UpstreamStatus = resp.StatusCode
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &Error{Code: UpstreamError, Details: map[string]any{"upstream_status": resp.StatusCode}}
	}
	// net/http removes the header after decoding gzip. Anything left is an
	// encoding that was not requested.
	if e := resp.Header.Get("Content-Encoding"); e != "" && !strings.EqualFold(e, "identity") {
		return nil, fail(ExtractionFailed)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(max)+1))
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
