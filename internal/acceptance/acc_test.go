package acceptance

import (
	"net/http"
	"strings"
	"testing"
)

func TestACC01_NoAuthRunsRegisteredOperation(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	p := start(t, config(httpOp("get_item", "/items/{id}", u.URL, "/v1/{{id}}", idInput())), options{})
	wantBody(t, p.get(t, "/items/a1"), `{"ok":true}`)
	if u.count() != 1 {
		t.Errorf("upstream received %d requests, want 1", u.count())
	}
}

func TestACC02_NoAuthStillSendsUpstreamCredentials(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	cfg := config(httpOp("get_item", "/items/{id}", u.URL, "/v1/{{id}}", idInput()))
	setPath(cfg, "operations.0.http.credentials", M{"bearer": M{"secret_env": "UP_TOKEN"}})
	token := unique("tok-")
	p := start(t, cfg, options{env: map[string]string{"UP_TOKEN": token}})
	wantOK(t, p.get(t, "/items/a1"))
	if got := u.last(t).header.Values("Authorization"); len(got) != 1 || got[0] != "Bearer "+token {
		t.Errorf("Authorization = %q, want the configured bearer token", got)
	}
}

// guarded starts a naya whose executors count invocations.
func guarded(t *testing.T, token string) (*proc, func() int) {
	t.Helper()
	u := newUpstream(t, nil)
	d := newDummy(t, "tool")
	cfg := config(
		httpOp("get_item", "/items/{id}", u.URL, "/v1/{{id}}", idInput()),
		cliOp("run_item", "/run/{id}", d.exe, A{"--id={{id}}"}, d.env(M{"echo": true}), idInput()))
	env := map[string]string{}
	if token != "" {
		setPath(cfg, "server.auth", M{"bearer": M{"secret_env": "NAYA_TOKEN"}})
		env["NAYA_TOKEN"] = token
	}
	return start(t, cfg, options{env: env}), func() int { return u.count() + len(d.starts(t)) }
}

var badTokens = func(token string) map[string][]string {
	return map[string][]string{
		"no_header":     nil,
		"wrong_token":   {"Authorization", "Bearer " + unique("bad-")},
		"token_prefix":  {"Authorization", "Bearer " + token[:len(token)-1]},
		"token_longer":  {"Authorization", "Bearer " + token + "x"},
		"empty_token":   {"Authorization", "Bearer "},
		"other_scheme":  {"Authorization", "Basic " + token},
		"without_label": {"Authorization", token},
	}
}

func rejection(t *testing.T, r *response) string {
	t.Helper()
	e := wantError(t, r, 401, "UNAUTHORIZED")
	h := r.header.Clone()
	h.Del("Date")
	h.Del("X-Request-Id")
	return mustJSON(h) + strings.ReplaceAll(string(r.body), e.RequestID, "ID")
}

func TestACC03_BearerRejectionHidesOperations(t *testing.T) {
	t.Parallel()
	token := unique("tok-")
	p, runs := guarded(t, token)
	for name, h := range badTokens(token) {
		t.Run(name, func(t *testing.T) {
			want := rejection(t, p.get(t, "/items/a1", h...))
			for _, target := range []string{"/no/such/operation", "/run/a1", "/items/INVALID", "/items/a1?undefined=1"} {
				if got := rejection(t, p.get(t, target, h...)); got != want {
					t.Errorf("%s is distinguishable:\n got %s\nwant %s", target, got, want)
				}
			}
			// Authentication precedes the choice of the operation (SPEC §6).
			for _, target := range []string{"/items/a1", "/no/such/operation"} {
				if got := rejection(t, p.do(t, request{method: "POST", target: target, headers: h})); got != want {
					t.Errorf("POST %s is distinguishable:\n got %s\nwant %s", target, got, want)
				}
			}
		})
	}
	if runs() != 0 {
		t.Errorf("executors ran %d times, want 0", runs())
	}
	auth := []string{"Authorization", "Bearer " + token}
	wantOK(t, p.get(t, "/items/a1", auth...))
	wantOK(t, p.get(t, "/run/a1", auth...))
	wantError(t, p.get(t, "/no/such/operation", auth...), 404, "OPERATION_NOT_FOUND")
}

// checkOrigin runs every refused source from SPEC §10.2 against one target.
func checkOrigin(t *testing.T, p *proc, target string, auth []string) {
	port := p.addr[strings.LastIndexByte(p.addr, ':'):]
	for name, host := range map[string]string{
		"foreign_host": "evil.example" + port, "foreign_host_no_port": "evil.example",
		"loopback_no_port": "127.0.0.1", "loopback_other_port": "127.0.0.1:1",
		"localhost_other_port": "localhost:1", "localhost_as_prefix": "localhost.evil.example" + port,
		"ip_as_prefix": "127.0.0.1.evil.example" + port, "localhost_as_suffix": "evil-localhost" + port,
		"any_address": "0.0.0.0" + port, "empty": "EMPTY",
	} {
		t.Run("host_"+name, func(t *testing.T) {
			wantError(t, p.do(t, request{target: target, host: host, headers: auth}), 403, "FORBIDDEN")
		})
	}
	for name, h := range map[string][]string{
		"origin_foreign":        {"Origin", "https://evil.example"},
		"origin_null":           {"Origin", "null"},
		"origin_self":           {"Origin", "http://" + p.addr},
		"origin_empty":          {"Origin", ""},
		"sec_fetch_cross_site":  {"Sec-Fetch-Site", "cross-site"},
		"sec_fetch_same_site":   {"Sec-Fetch-Site", "same-site"},
		"sec_fetch_same_origin": {"Sec-Fetch-Site", "same-origin"},
	} {
		t.Run(name, func(t *testing.T) {
			wantError(t, p.get(t, target, append(h, auth...)...), 403, "FORBIDDEN")
		})
	}
	t.Run("before_authentication", func(t *testing.T) {
		wantError(t, p.get(t, target, "Origin", "null"), 403, "FORBIDDEN")
	})
}

func checkAllowedSources(t *testing.T, p *proc, target string, auth []string) {
	t.Helper()
	port := p.addr[strings.LastIndexByte(p.addr, ':'):]
	for _, h := range []string{"127.0.0.1", "localhost", "[::1]"} {
		wantOK(t, p.do(t, request{target: target, host: h + port, headers: auth}))
	}
	wantOK(t, p.get(t, target, append([]string{"Sec-Fetch-Site", "none"}, auth...)...))
}

func TestACC04_ForeignSourcesAreForbidden(t *testing.T) {
	t.Parallel()
	for name, token := range map[string]string{"auth_none": "", "auth_bearer": unique("tok-")} {
		t.Run(name, func(t *testing.T) {
			p, runs := guarded(t, token)
			var auth []string
			if token != "" {
				auth = []string{"Authorization", "Bearer " + token}
			}
			for _, target := range []string{"/items/a1", "/run/a1"} {
				checkOrigin(t, p, target, auth)
			}
			if runs() != 0 {
				t.Errorf("executors ran %d times, want 0", runs())
			}
			checkAllowedSources(t, p, "/items/a1", auth)
		})
	}
	t.Run("host_is_free_when_not_loopback", func(t *testing.T) {
		token := unique("tok-")
		c := baseHTTP()
		setPath(c, "operations.0.http.base_url", newUpstream(t, nil).URL)
		setPath(c, "server", M{"listen": "0.0.0.0:PORT", "auth": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}})
		p := start(t, c, options{env: map[string]string{"NAYA_TOKEN": token}})
		auth := []string{"Authorization", "Bearer " + token}
		wantOK(t, p.do(t, request{target: "/items/a1", host: "naya.internal", headers: auth}))
		wantError(t, p.do(t, request{target: "/items/a1", host: "naya.internal", headers: append(auth, "Origin", "null")}), 403, "FORBIDDEN")
	})
}

func TestACC05_NoCORSHeaders(t *testing.T) {
	t.Parallel()
	p, _ := guarded(t, "")
	preflight := []string{"Origin", "https://evil.example", "Access-Control-Request-Method", "GET"}
	for name, r := range map[string]request{
		"success":           {target: "/items/a1"},
		"openapi":           {target: "/openapi.json"},
		"invalid_input":     {target: "/items/INVALID"},
		"not_found":         {target: "/none"},
		"method":            {method: "POST", target: "/items/a1"},
		"origin":            {target: "/items/a1", headers: preflight[:2]},
		"openapi_origin":    {target: "/openapi.json", headers: preflight[:2]},
		"preflight":         {method: "OPTIONS", target: "/items/a1", headers: preflight},
		"openapi_preflight": {method: "OPTIONS", target: "/openapi.json", headers: preflight},
	} {
		for k := range p.do(t, r).header {
			if strings.HasPrefix(http.CanonicalHeaderKey(k), "Access-Control-") {
				t.Errorf("%s: response has header %s", name, k)
			}
		}
	}
}

func TestACC06_OpenAPIEndpointIsProtected(t *testing.T) {
	t.Parallel()
	token := unique("tok-")
	auth := []string{"Authorization", "Bearer " + token}
	p, _ := guarded(t, token)
	for name, h := range badTokens(token) {
		t.Run(name, func(t *testing.T) {
			got := rejection(t, p.get(t, "/openapi.json", h...))
			if want := rejection(t, p.get(t, "/no/such/operation", h...)); got != want {
				t.Errorf("/openapi.json is distinguishable:\n got %s\nwant %s", got, want)
			}
		})
	}
	checkOrigin(t, p, "/openapi.json", auth)
	checkAllowedSources(t, p, "/openapi.json", auth)

	open, _ := guarded(t, "")
	t.Run("auth_none", func(t *testing.T) {
		checkOrigin(t, open, "/openapi.json", nil)
		checkAllowedSources(t, open, "/openapi.json", nil)
	})
}
