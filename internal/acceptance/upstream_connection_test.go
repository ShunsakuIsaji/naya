package acceptance

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// deafPort returns a port on which connections are never established: attempts
// get no answer, neither an acceptance nor a refusal.
func deafPort(t *testing.T) int {
	t.Helper()
	port := silentPort(t)
	// Full means that several attempts in a row get no answer.
	for unanswered, tries := 0, 0; unanswered < 3; tries++ {
		if tries == 50 {
			t.Fatal("the queue of the listening socket does not fill up")
		}
		c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), 200*time.Millisecond)
		if err == nil {
			t.Cleanup(func() { c.Close() })
			unanswered = 0
			continue
		}
		if ne, ok := err.(net.Error); !ok || !ne.Timeout() {
			t.Fatalf("the port answers instead of keeping silent: %v", err)
		}
		unanswered++
	}
	return port
}

// SPEC §9 and §11: the end of the time is reported as such, always, even when
// it comes while the connection is being made. A refusal before that is not.
func TestHTP10_ConnectionThatIsNeverEstablished(t *testing.T) {
	t.Parallel()
	// Windows keeps abandoned attempts in the queue of a port and refuses further
	// ones after about 200. So the attempts are spread over several ports, each
	// of which gets 40 and the few of deafPort.
	const rounds, parallel, ports = 25, 8, 5
	dead := deadPort(t)
	op := func(id, scheme string, port int, timeout string) M {
		o := httpOp(id, "/"+id, scheme+"://127.0.0.1:"+strconv.Itoa(port), "/x", nil)
		o["timeout"] = timeout
		return o
	}
	ops := []M{op("refused", "http", dead, "10s"), op("refused_tls", "https", dead, "10s")}
	for i := range ports {
		deaf, id := deafPort(t), fmt.Sprintf("deaf%d", i)
		ops = append(ops, op(id, "http", deaf, "200ms"), op(id+"_tls", "https", deaf, "200ms"))
	}
	cfg := config(ops...)
	setPath(cfg, "server.max_concurrency", 2*parallel)
	p := start(t, cfg, options{})
	var wrong []string
	for round := range rounds {
		var late, early []*pending
		for i := range parallel {
			tls := []string{"", "_tls"}[i%2]
			late = append(late, p.async(request{target: fmt.Sprintf("/deaf%d%s", round%ports, tls)}))
			early = append(early, p.async(request{target: "/refused" + tls}))
		}
		for i, q := range late {
			r := q.wait(t)
			if r.status != 504 {
				// The time tells a refusal, which comes at once, from a deadline that
				// is reported as something else.
				wrong = append(wrong, fmt.Sprintf("round %d, request %d, port %d: %d after %v %.60s", round, i, round%ports, r.status, r.took, r.body))
				continue
			}
			wantError(t, r, 504, "EXECUTION_TIMEOUT")
			if r.took < 200*time.Millisecond-clockTick || r.took > 1200*time.Millisecond {
				t.Errorf("answered after %v, want between 200ms and 1.2s", r.took)
			}
		}
		for _, q := range early {
			r := q.wait(t)
			wantError(t, r, 502, "UPSTREAM_UNREACHABLE")
			if r.took > 5*time.Second {
				t.Errorf("a refused connection was reported after %v", r.took)
			}
		}
	}
	if len(wrong) > 0 {
		t.Errorf("of %d requests with a time limit of 200ms, %d were not answered with 504:\n%s", rounds*parallel, len(wrong), strings.Join(wrong, "\n"))
	}
}

// issue creates a certificate for host that is valid until the given time.
// Without an issuer it creates an authority.
func issue(t *testing.T, issuer *tls.Certificate, host string, until time.Time) tls.Certificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{
		SerialNumber: big.NewInt(time.Now().UnixNano()), Subject: pkix.Name{CommonName: "naya acceptance " + host},
		NotBefore: time.Now().Add(-48 * time.Hour), NotAfter: until, BasicConstraintsValid: true,
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	parent, signer := c, any(key)
	if issuer == nil {
		c.IsCA, c.KeyUsage, c.ExtKeyUsage = true, x509.KeyUsageCertSign, nil
	} else {
		if ip := net.ParseIP(host); ip != nil {
			c.IPAddresses = []net.IP{ip}
		} else {
			c.DNSNames = []string{host}
		}
		if parent, err = x509.ParseCertificate(issuer.Certificate[0]); err != nil {
			t.Fatal(err)
		}
		signer = issuer.PrivateKey
	}
	der, err := x509.CreateCertificate(rand.Reader, c, parent, &key.PublicKey, signer)
	if err != nil {
		t.Fatal(err)
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}
}

// SPEC §7.2: a trusted server is used, over HTTP/1.1 although it offers
// HTTP/2, and with a new connection each time. Trust is needed for the issuer,
// the name and the time.
func TestHTP06_HTTPSUpstream(t *testing.T) {
	t.Parallel()
	tomorrow := time.Now().Add(24 * time.Hour)
	ca, otherCA := issue(t, nil, "ca", tomorrow), issue(t, nil, "other ca", tomorrow)
	file := filepath.Join(t.TempDir(), "ca.pem")
	if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: ca.Certificate[0]}), 0o600); err != nil {
		t.Fatal(err)
	}
	type server struct {
		url               string
		requests, connect atomic.Int32
		proto             atomic.Value
	}
	serve := func(cert tls.Certificate) *server {
		s := &server{}
		h := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			s.requests.Add(1)
			s.proto.Store(r.Proto)
			io.WriteString(w, `{"ok":true}`)
		}))
		h.EnableHTTP2 = true
		h.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		h.Config.ErrorLog = log.New(io.Discard, "", 0) // refused handshakes are expected
		h.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				s.connect.Add(1)
			}
		}
		h.StartTLS()
		t.Cleanup(h.Close)
		s.url = h.URL
		return s
	}
	good := serve(issue(t, &ca, "127.0.0.1", tomorrow))
	bad := map[string]*server{
		"other_name":   serve(issue(t, &ca, "naya.example", tomorrow)),
		"expired":      serve(issue(t, &ca, "127.0.0.1", time.Now().Add(-24*time.Hour))),
		"other_issuer": serve(issue(t, &otherCA, "127.0.0.1", tomorrow)),
	}

	// The server really speaks HTTP/2 to whoever wants it.
	pool := x509.NewCertPool()
	if b, err := os.ReadFile(file); err != nil || !pool.AppendCertsFromPEM(b) {
		t.Fatalf("no usable certificate file: %v", err)
	}
	client := &http.Client{Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, ForceAttemptHTTP2: true}}
	res, err := client.Get(good.url)
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	client.CloseIdleConnections()
	if res.Proto != "HTTP/2.0" {
		t.Fatalf("the test server answers with %s, want HTTP/2.0", res.Proto)
	}
	good.requests.Store(0)
	good.connect.Store(0)

	ops := []M{httpOp("good", "/good", good.url, "/x", nil)}
	for id, s := range bad {
		ops = append(ops, httpOp(id, "/"+id, s.url, "/x", nil))
	}
	p := start(t, config(ops...), options{env: map[string]string{"SSL_CERT_FILE": file, "SSL_CERT_DIR": t.TempDir()}})
	for i := int32(1); i <= 3; i++ {
		wantBody(t, p.get(t, "/good"), `{"ok":true}`)
		if got := good.proto.Load(); got != "HTTP/1.1" {
			t.Errorf("the request used %v, want HTTP/1.1", got)
		}
		if r, c := good.requests.Load(), good.connect.Load(); r != i || c != i {
			t.Errorf("after %d calls: %d requests over %d connections, want one each", i, r, c)
		}
	}
	for id, s := range bad {
		t.Run(id, func(t *testing.T) {
			wantError(t, p.get(t, "/"+id), 502, "UPSTREAM_UNREACHABLE")
			if n := s.requests.Load(); n != 0 {
				t.Errorf("the server received %d requests, want 0", n)
			}
		})
	}
}

// SPEC §7.2: connections are not reused over plain HTTP either, and every 2xx
// is a success.
func TestHTP07_EachCallHasItsOwnConnection(t *testing.T) {
	t.Parallel()
	var connections atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		code, _ := strconv.Atoi(r.URL.Path[1:])
		w.WriteHeader(code)
		io.WriteString(w, `{"ok":true}`)
	}))
	s.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	s.Start()
	t.Cleanup(s.Close)
	p := start(t, config(httpOp("get", "/get/{c}", s.URL, "/{{c}}", M{"c": integer()})), options{})
	for i, code := range []string{"200", "202", "206", "226", "299"} {
		wantBody(t, p.get(t, "/get/"+code), `{"ok":true}`)
		if n := connections.Load(); int(n) != i+1 {
			t.Errorf("%d connections after %d calls, want one each", n, i+1)
		}
	}
}
