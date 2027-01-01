package acceptance

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestHTP01_RequestMatchesDefinition(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := httpOp("get_item", "/items/{id}", u.URL, "/api/{{id}}/details/{{n}}", M{"id": str("^[a-z]+$"), "n": integer(), "f": boolean()})
	op["http"].(M)["query"] = M{"fixed": "x y", "flag": "is-{{f}}"}
	op["http"].(M)["headers"] = M{"X-Fixed": "fixed value", "Accept": "application/vnd.test+json"}
	p := start(t, config(op), options{})
	wantOK(t, p.get(t, "/items/abc?n=5&f=true", "X-Client", "not-forwarded", "Cookie", "a=b"))
	if u.count() != 1 {
		t.Fatalf("upstream received %d requests, want 1", u.count())
	}
	got := u.last(t)
	target, err := url.ParseRequestURI(got.uri)
	if err != nil {
		t.Fatal(err)
	}
	if got.method != "GET" || target.EscapedPath() != "/api/abc/details/5" || got.body != "" {
		t.Errorf("got %s %s with body %q", got.method, got.uri, got.body)
	}
	if want := (url.Values{"fixed": {"x y"}, "flag": {"is-true"}}).Encode(); target.Query().Encode() != want {
		t.Errorf("query = %s, want %s", target.RawQuery, want)
	}
	if "http://"+got.host != u.URL {
		t.Errorf("Host = %s, want %s", got.host, u.URL)
	}
	for k, want := range map[string]string{"X-Fixed": "fixed value", "Accept": "application/vnd.test+json", "X-Client": "", "Cookie": "", "Authorization": ""} {
		if v := strings.Join(got.header.Values(k), "|"); v != want {
			t.Errorf("header %s = %q, want %q", k, v, want)
		}
	}
}

func TestHTP02_QueryValueStaysOneValue(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := httpOp("search", "/search", u.URL, "/s", M{"q": M{"type": "string", "maxLength": 64}})
	op["http"].(M)["query"] = M{"q": "{{q}}", "limit": "10"}
	p := start(t, config(op), options{})
	for _, v := range []string{"a b&c=d", "limit=99&limit=98", "a#b", "a%26b", "a+b", "a;b", "?x=/y", "日本語", ""} {
		t.Run(v, func(t *testing.T) {
			wantOK(t, p.get(t, "/search?q="+pct(v)))
			target, err := url.ParseRequestURI(u.last(t).uri)
			if err != nil {
				t.Fatal(err)
			}
			got, err := url.ParseQuery(target.RawQuery)
			if want := (url.Values{"q": {v}, "limit": {"10"}}); err != nil || got.Encode() != want.Encode() || target.Path != "/s" {
				t.Errorf("upstream saw %s (%v), want %v", u.last(t).uri, err, want)
			}
		})
	}
}

func TestHTP03_PathValueStaysOneSegment(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := func(id string, s M) M { return httpOp(id, "/"+id+"/{v}", u.URL, "/base/{{v}}/tail", M{"v": s}) }
	p := start(t, config(
		op("strict", str("^[a-z]+$")),
		op("listed", M{"type": "string", "enum": A{"abc", "x"}}),
		op("anything", str("^.+$")),
	), options{})
	for _, id := range []string{"strict", "listed", "anything"} {
		for _, v := range []string{".", "..", "%2E", "%2E%2E", "%2e%2e", ".%2E", "a%2Fb", "a%2fb", "%2F", "..%2Fadmin"} {
			t.Run(id+"_"+v, func(t *testing.T) {
				wantError(t, p.get(t, "/"+id+"/"+v), 400, "INVALID_INPUT")
			})
		}
	}
	if u.count() != 0 {
		t.Fatalf("upstream received %d requests, want 0", u.count())
	}
	for _, id := range []string{"strict", "listed", "anything"} {
		wantOK(t, p.get(t, "/"+id+"/abc"))
	}
	for _, v := range []string{"a b", "a?b=c", "a#b", "a%b", "a%2Fb", "...", "a;b", "é"} {
		wantOK(t, p.get(t, "/anything/"+pct(v)))
		uri := u.last(t).uri
		segs := strings.Split(uri, "/")
		if len(segs) != 4 || segs[1] != "base" || segs[3] != "tail" {
			t.Errorf("%q changed the path structure: %s", v, uri)
			continue
		}
		if got, err := url.PathUnescape(segs[2]); err != nil || got != v {
			t.Errorf("%q arrived as %q", v, segs[2])
		}
	}

	t.Run("enum_values_must_be_usable", func(t *testing.T) {
		mk := func(bad string) func(M) {
			return set("operations.0.input.properties.v.enum", A{"abc", bad})
		}
		base := func() M {
			return config(httpOp("listed", "/l/{v}", deadBase, "/b/{{v}}", M{"v": M{"type": "string", "enum": A{"abc"}}}))
		}
		runBad(t, nil, []badCase{
			{name: "dotdot", base: base, break_: mk(".."), words: []string{"enum"}},
			{name: "slash", base: base, break_: mk("a/b"), words: []string{"enum"}},
			{name: "empty", base: base, break_: mk(""), words: []string{"enum"}},
		})
	})
}

func TestHTP04_Credentials(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := func(id string, cred any) M {
		o := httpOp(id, "/"+id, u.URL, "/x", nil)
		o["http"].(M)["credentials"] = cred
		return o
	}
	bearer, key := unique("tok-"), unique("key-")
	p := start(t, config(
		op("with_bearer", M{"bearer": M{"secret_env": "UP_BEARER"}}),
		op("with_header", M{"header": M{"name": "X-API-Key", "secret_env": "UP_KEY"}}),
		op("with_none", "none"),
	), options{env: map[string]string{"UP_BEARER": bearer, "UP_KEY": key}})
	for id, want := range map[string][2]string{
		"with_bearer": {"Bearer " + bearer, ""}, "with_header": {"", key}, "with_none": {"", ""},
	} {
		// The caller's own credentials must not be forwarded either.
		wantOK(t, p.get(t, "/"+id, "Authorization", "Bearer client-token", "X-API-Key", "client-key", "Cookie", "s=1"))
		h := u.last(t).header
		if got := strings.Join(h.Values("Authorization"), "|"); got != want[0] {
			t.Errorf("%s: Authorization = %q, want %q", id, got, want[0])
		}
		if got := strings.Join(h.Values("X-API-Key"), "|"); got != want[1] {
			t.Errorf("%s: X-API-Key = %q, want %q", id, got, want[1])
		}
		dump := mustJSON(h)
		if want == [2]string{} {
			mustNotContain(t, id+" headers", dump, bearer, key)
		}
		mustNotContain(t, id+" headers", dump, "client-token", "client-key", "s=1")
	}
}

func TestHTP05_NonSuccessStatus(t *testing.T) {
	t.Parallel()
	target := newUpstream(t, nil)
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(strings.TrimPrefix(r.URL.Path, "/s/"))
		if code >= 300 && code < 400 {
			w.Header().Set("Location", target.URL+"/moved")
		}
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(code)
		if code != 304 {
			io.WriteString(w, `{"ok":true}`)
		}
	})
	p := start(t, config(httpOp("status", "/status/{c}", u.URL, "/s/{{c}}", M{"c": integer()})), options{})
	for i, code := range []int{300, 301, 302, 303, 304, 307, 308, 400, 401, 403, 404, 408, 429, 500, 502, 503, 504} {
		t.Run(strconv.Itoa(code), func(t *testing.T) {
			e := wantError(t, p.get(t, "/status/"+strconv.Itoa(code)), 502, "UPSTREAM_ERROR")
			wantDetail(t, e, "upstream_status", strconv.Itoa(code))
			if u.count() != i+1 {
				t.Errorf("upstream received %d requests in total, want %d", u.count(), i+1)
			}
		})
	}
	if target.count() != 0 {
		t.Errorf("redirect target received %d requests, want 0", target.count())
	}
	for _, code := range []string{"200", "201", "203"} {
		wantBody(t, p.get(t, "/status/"+code), `{"ok":true}`)
	}
}

// SPEC §7.2 and §9: 101 ends the exchange like a final answer, but is not 2xx.
func TestHTP05_SwitchingProtocolsIsNoSuccess(t *testing.T) {
	t.Parallel()
	const head = "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: other\r\n\r\n"
	answers := map[string]string{"with_data": head + `{"v":1}`, "without_data": head}
	url, count := rawUpstream(t, answers)
	p := start(t, config(bothFormats(url, names(answers))...), options{})
	for _, name := range names(answers) {
		for _, format := range []string{"json", "text"} {
			t.Run(format+"_"+name, func(t *testing.T) {
				wantDetail(t, wantError(t, p.get(t, "/"+format+"/"+name), 502, "UPSTREAM_ERROR"), "upstream_status", "101")
			})
		}
	}
	if n := count.Load(); n != 4 {
		t.Errorf("the upstream received %d requests, want 4", n)
	}
}

// offlineHost is refused by Go's own resolver without any DNS query (RFC 7686).
const offlineHost = "naya-acceptance.onion"

var goResolver = map[string]string{"GODEBUG": "netdns=go"}

func TestHTP06_Unreachable(t *testing.T) {
	t.Parallel()
	env := offline(t)
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, goResolver)
	tlsServer := makeUpstream(t, nil, true)
	plain := newUpstream(t, nil)
	op := func(id, base string) M { return httpOp(id, "/"+id, base, "/x", nil) }
	p := start(t, config(
		op("refused", deadBaseWith(deadPort(t))),
		op("unresolved", "http://"+offlineHost),
		op("untrusted", tlsServer.URL),
		op("not_tls", strings.Replace(plain.URL, "http://", "https://", 1)),
	), options{env: env})
	for _, id := range []string{"refused", "unresolved", "untrusted", "not_tls"} {
		t.Run(id, func(t *testing.T) {
			wantError(t, p.get(t, "/"+id), 502, "UPSTREAM_UNREACHABLE")
		})
	}
	if n := tlsServer.count() + plain.count(); n != 0 {
		t.Errorf("servers received %d requests, want 0", n)
	}
}

func TestHTP07_NoImplicitRetry(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var count atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				br := bufio.NewReader(c)
				for {
					if _, err := http.ReadRequest(br); err != nil {
						return
					}
					if count.Add(1) > 1 {
						return // close without answering
					}
					io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n{\"ok\":true}")
				}
			}()
		}
	}()
	p := start(t, config(httpOp("get", "/get", "http://"+l.Addr().String(), "/x", nil)), options{})
	wantBody(t, p.get(t, "/get"), `{"ok":true}`)
	wantError(t, p.get(t, "/get"), 502, "UPSTREAM_UNREACHABLE")
	if n := count.Load(); n != 2 {
		t.Errorf("server received %d requests, want 2", n)
	}
}

func TestHTP08_ProxyVariablesAreIgnored(t *testing.T) {
	t.Parallel()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var hits atomic.Int32
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			hits.Add(1)
			c.Close()
		}
	}()
	proxy := "http://" + l.Addr().String()
	env := map[string]string{"GODEBUG": "netdns=go"}
	for _, k := range []string{"HTTP_PROXY", "HTTPS_PROXY", "ALL_PROXY"} {
		env[k], env[strings.ToLower(k)] = proxy, proxy
	}
	u := newUpstream(t, nil)
	p := start(t, config(
		httpOp("local", "/local", u.URL, "/x", nil),
		// Go exempts loopback targets from proxies, so other hosts are the real test.
		httpOp("plain", "/plain", "http://"+offlineHost, "/x", nil),
		httpOp("tls", "/tls", "https://"+offlineHost, "/x", nil),
	), options{env: env})
	wantOK(t, p.get(t, "/local"))
	wantError(t, p.get(t, "/plain"), 502, "UPSTREAM_UNREACHABLE")
	wantError(t, p.get(t, "/tls"), 502, "UPSTREAM_UNREACHABLE")
	if n := hits.Load(); n != 0 {
		t.Errorf("proxy received %d connections, want 0", n)
	}
}

func TestHTP09_LimitCountsDecompressedBytes(t *testing.T) {
	t.Parallel()
	const limit = 100_000
	doc := func(size int) string { return `{"v":"` + strings.Repeat("a", size-8) + `"}` }
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		size, _ := strconv.Atoi(r.URL.Query().Get("size"))
		if r.URL.Query().Get("gz") == "false" {
			io.WriteString(w, doc(size))
			return
		}
		var z bytes.Buffer
		gz := gzip.NewWriter(&z)
		io.WriteString(gz, doc(size))
		gz.Close()
		if z.Len() >= limit {
			t.Errorf("compressed size %d is not below the limit", z.Len())
		}
		w.Header().Set("Content-Encoding", "gzip")
		w.Write(z.Bytes())
	})
	op := httpOp("get", "/get", u.URL, "/x", M{"size": integer(), "gz": boolean()})
	op["http"].(M)["query"] = M{"size": "{{size}}", "gz": "{{gz}}"}
	op["response"] = M{"format": "json", "extract": "{n: (.v | length)}", "max_bytes": limit}
	p := start(t, config(op), options{})
	for _, gz := range []string{"true", "false"} {
		t.Run("gzip_"+gz, func(t *testing.T) {
			wantBody(t, p.get(t, "/get?gz="+gz+"&size="+strconv.Itoa(limit)), `{"n":99992}`)
			wantError(t, p.get(t, "/get?gz="+gz+"&size="+strconv.Itoa(limit+1)), 502, "OUTPUT_LIMIT_EXCEEDED")
			wantError(t, p.get(t, "/get?gz="+gz+"&size=5000000"), 502, "OUTPUT_LIMIT_EXCEEDED")
		})
	}
}

func TestHTP10_StalledUpstreamTimesOut(t *testing.T) {
	t.Parallel()
	var u *upstream
	u = newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/partial" {
			io.WriteString(w, `{"v":`)
			w.(http.Flusher).Flush()
		}
		select {
		case <-r.Context().Done():
		case <-u.done:
		}
	})
	op := func(id string) M {
		o := httpOp(id, "/"+id, u.URL, "/"+id, nil)
		o["timeout"] = "1s"
		return o
	}
	p := start(t, config(op("partial"), op("silent")), options{})
	for _, id := range []string{"partial", "silent"} {
		t.Run(id, func(t *testing.T) {
			r := p.get(t, "/"+id)
			wantError(t, r, 504, "EXECUTION_TIMEOUT")
			if r.took < time.Second-clockTick || r.took > 2*time.Second {
				t.Errorf("answered after %v, want between 1s and 2s", r.took)
			}
		})
	}
}
