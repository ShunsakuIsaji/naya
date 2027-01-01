package acceptance

import (
	"net/url"
	"slices"
	"strings"
	"testing"
)

func integer() M { return M{"type": "integer"} }
func boolean() M { return M{"type": "boolean"} }

// inputWorld exposes the same inputs through both executors.
type inputWorld struct {
	p *proc
	u *upstream
	d *dummy
}

func (w inputWorld) runs(t *testing.T) int { return w.u.count() + len(w.d.starts(t)) }

func newInputWorld(t *testing.T) inputWorld {
	t.Helper()
	w := inputWorld{u: newUpstream(t, nil), d: newDummy(t, "tool")}
	in := func() M {
		return M{
			"id":   M{"type": "string", "pattern": "^[a-z0-9%+-]+$", "maxLength": 8},
			"text": M{"type": "string", "maxLength": 5},
			"mode": M{"type": "string", "enum": A{"fast", "slow"}},
			"n":    M{"type": "integer", "minimum": -5, "maximum": 100},
			"flag": boolean(),
		}
	}
	h := httpOp("via_http", "/h/{id}", w.u.URL, "/v1/{{id}}", in())
	h["http"].(M)["query"] = M{"text": "{{text}}", "mode": "{{mode}}", "n": "{{n}}", "flag": "{{flag}}"}
	cin := in()
	cin["text"] = M{"type": "string", "maxLength": 5, "pattern": "^.*$"}
	c := cliOp("via_cli", "/c/{id}", w.d.exe,
		A{"id={{id}}", "text={{text}}", "mode={{mode}}", "n={{n}}", "flag={{flag}}"}, w.d.env(M{"echo": true}), cin)
	w.p = start(t, config(h, c), options{})
	return w
}

const goodQuery = "text=ab&mode=fast&n=7&flag=true"

func TestINP01_ValidInputReachesExecutor(t *testing.T) {
	t.Parallel()
	w := newInputWorld(t)
	for _, c := range []struct {
		name, id, query      string
		wantID               string
		text, mode, n, flags string
	}{
		{"plain", "a1", goodQuery, "a1", "ab", "fast", "7", "true"},
		{"other_order", "a1", "flag=false&n=0&mode=slow&text=x", "a1", "x", "slow", "0", "false"},
		{"negative_integer", "a-1", "text=x&mode=slow&n=-5&flag=false", "a-1", "x", "slow", "-5", "false"},
		{"upper_bounds", "abcdefgh", "text=abcde&mode=slow&n=100&flag=true", "abcdefgh", "abcde", "slow", "100", "true"},
		{"length_counts_characters", "a", "text=" + pct("あいうえお") + "&mode=slow&n=1&flag=true", "a", "あいうえお", "slow", "1", "true"},
		{"empty_string_is_a_value", "a", "text=&mode=slow&n=1&flag=true", "a", "", "slow", "1", "true"},
		{"percent_encoded", "%61%31", "text=%26%3D%20%23&mode=%66ast&n=%37&flag=true", "a1", "&= #", "fast", "7", "true"},
		{"decoded_once", "%2541", "text=%2541&mode=fast&n=7&flag=true", "%41", "%41", "fast", "7", "true"},
		{"plus_is_space", "a1", "text=a+b&mode=fast&n=7&flag=true", "a1", "a b", "fast", "7", "true"},
		{"encoded_plus", "a1", "text=a%2Bb&mode=fast&n=7&flag=true", "a1", "a+b", "fast", "7", "true"},
		{"semicolon_is_part_of_value", "a1", "text=a;n=1&mode=fast&n=7&flag=true", "a1", "a;n=1", "fast", "7", "true"},
		{"plus_in_path", "a+b", goodQuery, "a+b", "ab", "fast", "7", "true"},
	} {
		t.Run(c.name, func(t *testing.T) {
			wantOK(t, w.p.get(t, "/h/"+c.id+"?"+c.query))
			got, err := url.ParseRequestURI(w.u.last(t).uri)
			if err != nil {
				t.Fatal(err)
			}
			if got.Path != "/v1/"+c.wantID {
				t.Errorf("upstream path = %q, want %q", got.Path, "/v1/"+c.wantID)
			}
			want := url.Values{"text": {c.text}, "mode": {c.mode}, "n": {c.n}, "flag": {c.flags}}
			if g := got.Query().Encode(); g != want.Encode() {
				t.Errorf("upstream query = %s, want %s", g, want.Encode())
			}
			wantOK(t, w.p.get(t, "/c/"+c.id+"?"+c.query))
			args := []string{"id=" + c.wantID, "text=" + c.text, "mode=" + c.mode, "n=" + c.n, "flag=" + c.flags}
			if g := w.d.lastArgs(t); !slices.Equal(g, args) {
				t.Errorf("arguments = %q, want %q", g, args)
			}
		})
	}
}

func TestINP02_UnknownPathsAndMethods(t *testing.T) {
	t.Parallel()
	w := newInputWorld(t)
	for _, target := range []string{"/", "/none", "/h", "/h/a1/more", "/h/a1/", "/H/a1", "/v1/a1", "/openapi.json/x", "/openapi"} {
		for _, method := range []string{"GET", "POST"} {
			t.Run(method+" "+target, func(t *testing.T) {
				wantError(t, w.p.do(t, request{method: method, target: target + "?" + goodQuery}), 404, "OPERATION_NOT_FOUND")
			})
		}
		if r := w.p.do(t, request{method: "HEAD", target: target}); r.status != 404 {
			t.Errorf("HEAD %s = %d, want 404", target, r.status)
		}
	}
	for _, target := range []string{"/h/a1?" + goodQuery, "/c/a1?" + goodQuery, "/openapi.json"} {
		for _, method := range []string{"POST", "PUT", "PATCH", "DELETE", "OPTIONS", "TRACE"} {
			t.Run(method+" "+target, func(t *testing.T) {
				wantError(t, w.p.do(t, request{method: method, target: target}), 405, "METHOD_NOT_ALLOWED")
			})
		}
		t.Run("HEAD "+target, func(t *testing.T) {
			r := w.p.do(t, request{method: "HEAD", target: target})
			if r.status != 405 || len(r.body) != 0 {
				t.Errorf("HEAD = %d with %d body bytes, want 405 without body", r.status, len(r.body))
			}
		})
	}
	if n := w.runs(t); n != 0 {
		t.Errorf("executors ran %d times, want 0", n)
	}
}

// reject checks a 400 through both executors without starting either.
func (w inputWorld) reject(t *testing.T, name, id, query string) {
	t.Run(name, func(t *testing.T) {
		before := w.runs(t)
		for _, prefix := range []string{"/h/", "/c/"} {
			wantError(t, w.p.get(t, prefix+id+"?"+query), 400, "INVALID_INPUT")
		}
		if n := w.runs(t) - before; n != 0 {
			t.Errorf("executors ran %d times, want 0", n)
		}
	})
}

func (w inputWorld) accept(t *testing.T) {
	t.Helper()
	wantOK(t, w.p.get(t, "/h/a1?"+goodQuery))
	wantOK(t, w.p.get(t, "/c/a1?"+goodQuery))
}

func TestINP03_SchemaViolations(t *testing.T) {
	t.Parallel()
	w := newInputWorld(t)
	w.accept(t)
	parts := strings.Split(goodQuery, "&")
	for i, part := range parts {
		rest := slices.Delete(slices.Clone(parts), i, i+1)
		w.reject(t, "missing_"+strings.Split(part, "=")[0], "a1", strings.Join(rest, "&"))
	}
	w.reject(t, "missing_all", "a1", "")
	w.reject(t, "pattern_in_path", "A1", goodQuery)
	w.reject(t, "maxLength_in_path", "abcdefghi", goodQuery)
	w.reject(t, "pattern_after_decoding", "a%0A", goodQuery)
	w.reject(t, "enum", "a1", "text=ab&mode=medium&n=7&flag=true")
	w.reject(t, "enum_case", "a1", "text=ab&mode=Fast&n=7&flag=true")
	w.reject(t, "maxLength", "a1", "text=abcdef&mode=fast&n=7&flag=true")
	w.reject(t, "maxLength_multibyte", "a1", "text="+pct("あいうえおか")+"&mode=fast&n=7&flag=true")
	w.reject(t, "minimum", "a1", "text=ab&mode=fast&n=-6&flag=true")
	w.reject(t, "maximum", "a1", "text=ab&mode=fast&n=101&flag=true")
	w.reject(t, "control_character", "a1", "text=a%00b&mode=fast&n=7&flag=true")
}

func TestINP04_MalformedRequests(t *testing.T) {
	t.Parallel()
	w := newInputWorld(t)
	w.accept(t)
	w.reject(t, "undefined_key", "a1", goodQuery+"&other=1")
	w.reject(t, "undefined_key_named_like_path_item", "a1", goodQuery+"&id=a1")
	w.reject(t, "duplicate_key", "a1", goodQuery+"&n=8")
	w.reject(t, "duplicate_key_same_value", "a1", goodQuery+"&n=7")
	w.reject(t, "duplicate_key_encoded", "a1", goodQuery+"&%6E=7")
	w.reject(t, "bad_escape_in_value", "a1", "text=%zz&mode=fast&n=7&flag=true")
	w.reject(t, "truncated_escape", "a1", "text=%4&mode=fast&n=7&flag=true")
	w.reject(t, "bad_escape_in_key", "a1", goodQuery+"&%zz=1")

	w.reject(t, "invalid_utf8_in_value", "a1", "text=%FF&mode=fast&n=7&flag=true")
	w.reject(t, "truncated_utf8_in_value", "a1", "text=a%E3%81&mode=fast&n=7&flag=true")
	w.reject(t, "invalid_utf8_in_key", "a1", goodQuery+"&%FF=1")

	w.reject(t, "semicolon_does_not_separate", "a1", "text=ab;mode=fast&n=7&flag=true")
	w.reject(t, "plus_in_integer", "a1", "text=ab&mode=fast&n=+7&flag=true")
	for name, r := range map[string]request{
		"openapi_query": {target: "/openapi.json?x=1"}, "openapi_body": {target: "/openapi.json", body: "x"},
	} {
		t.Run(name, func(t *testing.T) { wantError(t, w.p.do(t, r), 400, "INVALID_INPUT") })
	}

	before := w.runs(t)
	for _, prefix := range []string{"/h/", "/c/"} {
		for name, r := range map[string]request{"body": {body: "hello"}, "json_body": {body: "{}"}, "chunked_body": {body: "hello", chunked: true}} {
			r.target = prefix + "a1?" + goodQuery
			t.Run(name+prefix, func(t *testing.T) { wantError(t, w.p.do(t, r), 400, "INVALID_INPUT") })
		}
	}
	// The HTTP layer itself may refuse this one, so only the status is fixed.
	if r := w.p.get(t, "/h/%zz?"+goodQuery); r.status != 400 {
		t.Errorf("bad escape in path = %d, want 400", r.status)
	}
	if n := w.runs(t) - before; n != 0 {
		t.Errorf("executors ran %d times, want 0", n)
	}
	wantOK(t, w.p.get(t, "/h/a1?"+goodQuery, "Content-Length", "0"))
}

func TestINP05_StrictConversion(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(id, route string, schema M) M {
		return cliOp(id, route, d.exe, A{"v={{v}}"}, d.env(M{"echo": true}), M{"v": schema})
	}
	p := start(t, config(
		op("int_query", "/int", integer()), op("int_path", "/int/{v}", integer()),
		op("bool_query", "/bool", boolean()), op("bool_path", "/bool/{v}", boolean()),
	), options{})

	for kind, values := range map[string][]string{
		"int": {"0", "7", "-7", "9223372036854775807", "-9223372036854775808"}, "bool": {"true", "false"},
	} {
		for _, v := range values {
			for _, target := range []string{"/" + kind + "?v=" + v, "/" + kind + "/" + v} {
				wantOK(t, p.get(t, target))
				if got := d.lastArgs(t); !slices.Equal(got, []string{"v=" + v}) {
					t.Errorf("%s: arguments = %q", target, got)
				}
			}
		}
	}
	before := len(d.starts(t))
	for kind, values := range map[string][]string{
		"int": {"010", "1e3", "1.0", "", "9223372036854775808", "-9223372036854775809",
			"100000000000000000000000000", "-0", "00", "-01", "+1", " 1", "1 ", "0x1", "1_000", "true", "１"},
		"bool": {"TRUE", "1", "True", "0", "", "FALSE", "t", "yes", " true"},
	} {
		for _, v := range values {
			t.Run(kind+"_query_"+v, func(t *testing.T) {
				wantError(t, p.get(t, "/"+kind+"?v="+pct(v)), 400, "INVALID_INPUT")
			})
			if v == "" {
				continue // an empty path segment is covered by INP-07
			}
			t.Run(kind+"_path_"+v, func(t *testing.T) {
				wantError(t, p.get(t, "/"+kind+"/"+pct(v)), 400, "INVALID_INPUT")
			})
		}
	}
	if n := len(d.starts(t)) - before; n != 0 {
		t.Errorf("executor ran %d times, want 0", n)
	}
}

func TestINP06_StringsAreNotConverted(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	d := newDummy(t, "tool")
	h := httpOp("via_http", "/h/{a}", u.URL, "/v/{{a}}", M{"a": str("^.+$"), "b": M{"type": "string", "maxLength": 20}})
	h["http"].(M)["query"] = M{"b": "{{b}}"}
	c := cliOp("via_cli", "/c/{a}", d.exe, A{"{{a}}", "b={{b}}"}, d.env(M{"echo": true}), M{"a": str("^.+$"), "b": str("^.+$")})
	p := start(t, config(h, c), options{})
	for _, v := range []string{"010", "1e3", "1.0", "true", "TRUE", "null", "0x1F", "9223372036854775808"} {
		wantOK(t, p.get(t, "/h/"+v+"?b="+v))
		if got, want := u.last(t).uri, "/v/"+v+"?b="+v; got != want {
			t.Errorf("upstream URI = %q, want %q", got, want)
		}
		wantOK(t, p.get(t, "/c/"+v+"?b="+v))
		if got := d.lastArgs(t); !slices.Equal(got, []string{v, "b=" + v}) {
			t.Errorf("arguments = %q, want %q", got, v)
		}
	}
}

func TestINP07_NoRedirects(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	p := start(t, config(
		httpOp("get_device", "/devices/{id}", u.URL, "/v/{{id}}", idInput()),
		httpOp("get_x", "/x", u.URL, "/x", nil)), options{})
	for target, status := range map[string]int{
		// SPEC §5: no normalization, and no match means 404.
		"/devices//a": 404, "/devices/../x": 404, "//devices/a": 404, "//x": 404, "/./x": 404,
		"/devices/a/": 404, "/devices/./a": 404, "/x/": 404, "/devices/%2E%2E/x": 404, "/devices/a/../a": 404,
		// These match a route or are ambiguous, but must never redirect.
		"/devices/..": 0, "/devices/.": 0, "/devices/": 0, "/devices": 404,
	} {
		t.Run(target, func(t *testing.T) {
			r := p.get(t, target)
			if r.status >= 300 && r.status < 400 || r.header.Get("Location") != "" {
				t.Errorf("status = %d, Location = %q; want no redirect", r.status, r.header.Get("Location"))
			}
			if status != 0 {
				wantError(t, r, status, "OPERATION_NOT_FOUND")
			} else if r.status != 400 && r.status != 404 {
				t.Errorf("status = %d, want 400 or 404", r.status)
			}
		})
	}
	if u.count() != 0 {
		t.Errorf("upstream received %d requests, want 0", u.count())
	}
}

// wantRule checks the exact details of SPEC §9. An empty field must be absent.
func wantRule(t *testing.T, r *response, field, rule string) {
	t.Helper()
	want := M{"rule": rule}
	if field != "" {
		want["field"] = field
	}
	if got := wantError(t, r, 400, "INVALID_INPUT").Details; mustJSON(got) != mustJSON(want) {
		t.Errorf("details = %s, want %s", mustJSON(got), mustJSON(want))
	}
}

func TestINP08_InvalidInputNamesItemAndRule(t *testing.T) {
	t.Parallel()
	w := newInputWorld(t)
	// Every value contains this marker unless the type makes it impossible.
	const mark = "QZMARK"
	for _, c := range []struct{ name, id, query, item, rule, value string }{
		{"pattern", mark, goodQuery, "id", "pattern", mark},
		{"maxLength", "a1", "text=" + mark + "&mode=fast&n=7&flag=true", "text", "maxLength", mark},
		{"enum", "a1", "text=ab&mode=" + mark + "&n=7&flag=true", "mode", "enum", mark},
		{"minimum", "a1", "text=ab&mode=fast&n=-987654321&flag=true", "n", "minimum", "987654321"},
		{"maximum", "a1", "text=ab&mode=fast&n=987654321&flag=true", "n", "maximum", "987654321"},
		{"integer_type", "a1", "text=ab&mode=fast&n=" + mark + "&flag=true", "n", "type", mark},
		{"integer_overflow", "a1", "text=ab&mode=fast&n=9876543219876543210&flag=true", "n", "type", "987654321"},
		{"boolean_type", "a1", "text=ab&mode=fast&n=7&flag=" + mark, "flag", "type", mark},
		{"required", "a1", "text=ab&mode=fast&n=7", "flag", "required", ""},
		{"duplicate", "a1", goodQuery + "&text=" + mark, "text", "duplicate", mark},
		{"encoding_query", "a1", "text=" + mark + "%zz&mode=fast&n=7&flag=true", "text", "encoding", mark},
		{"utf8_query", "a1", "text=" + mark + "%FF&mode=fast&n=7&flag=true", "text", "encoding", mark},
		{"utf8_path", "a%FF", goodQuery, "id", "encoding", "%FF"},
		{"control_character", "a1", "text=a%01b&mode=fast&n=7&flag=true", "text", "not", "a%01b"},
		// No field: these are not about a defined item.
		{"undefined_key", "a1", goodQuery + "&" + mark + "=1", "", "additionalProperties", mark},
		{"undefined_key_value", "a1", goodQuery + "&other=" + mark, "", "additionalProperties", "other"},
		{"path_item_in_query", "a1", goodQuery + "&id=" + mark, "", "additionalProperties", mark},
		{"encoding_key", "a1", goodQuery + "&" + mark + "%zz=1", "", "encoding", mark},
		{"utf8_key", "a1", goodQuery + "&" + mark + "%FF=1", "", "encoding", mark},
	} {
		t.Run(c.name, func(t *testing.T) {
			for _, prefix := range []string{"/h/", "/c/"} {
				r := w.p.get(t, prefix+c.id+"?"+c.query)
				wantRule(t, r, c.item, c.rule)
				if c.value != "" {
					mustNotContain(t, "response", r.all(), c.value)
				}
			}
		})
	}
	t.Run("body", func(t *testing.T) {
		wantRule(t, w.p.do(t, request{target: "/h/a1?" + goodQuery, body: mark}), "", "body")
		wantRule(t, w.p.do(t, request{target: "/c/a1?" + goodQuery, body: mark, chunked: true}), "", "body")
	})

	d := newDummy(t, "tool")
	u := newUpstream(t, nil)
	p := start(t, config(
		echoOp(d, "head", A{"{{v}}"}, M{"v": str("^.*$")}),
		echoOp(d, "head_int", A{"{{v}}"}, M{"v": integer()}),
		echoOp(d, "constant", A{"{{v}}"}, M{"v": M{"type": "string", "pattern": "^.*$", "maxLength": 9, "const": "x"}}),
		echoOp(d, "short", A{"v={{v}}"}, M{"v": M{"type": "string", "pattern": "^.*$", "minLength": 3, "maxLength": 9}}),
		httpOp("segment", "/segment/{v}", u.URL, "/{{v}}", M{"v": str("^.*$")}),
	), options{})
	for target, rule := range map[string]string{
		"/head?v=-x": "not", "/head_int?v=-1": "minimum", "/constant?v=y": "const", "/short?v=ab": "minLength",
		"/segment/%2E%2E": "not", "/segment/a%2Fb": "not",
	} {
		t.Run(target, func(t *testing.T) { wantRule(t, p.get(t, target), "v", rule) })
	}
}

func TestINP03_LimitsBeyondFloatPrecision(t *testing.T) {
	t.Parallel()
	u := newUpstream(t, nil)
	op := func(id string, s M) M { return httpOp(id, "/"+id+"/{v}", u.URL, "/{{v}}", M{"v": s}) }
	const n = int64(9007199254740993) // 2^53 + 1 is not a float64
	p := start(t, config(
		op("enum", M{"type": "integer", "enum": A{n}}),
		op("min", M{"type": "integer", "minimum": n}),
		op("max", M{"type": "integer", "maximum": n}),
	), options{})
	for target, ok := range map[string]bool{
		"/enum/9007199254740993": true, "/enum/9007199254740992": false, "/enum/9007199254740994": false,
		"/min/9007199254740993": true, "/min/9007199254740992": false,
		"/max/9007199254740993": true, "/max/9007199254740994": false,
	} {
		if r := p.get(t, target); ok {
			wantOK(t, r)
		} else {
			wantError(t, r, 400, "INVALID_INPUT")
		}
	}
	if u.count() != 3 {
		t.Errorf("upstream received %d requests, want 3", u.count())
	}
}
