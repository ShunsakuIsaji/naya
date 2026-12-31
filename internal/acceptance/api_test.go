package acceptance

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/santhosh-tekuri/jsonschema/v6"
)

// contractConfig covers every input type and every position where naya adds
// constraints. Each operation has the single input "v".
func contractConfig(t *testing.T) (M, *dummy, *upstream) {
	t.Helper()
	d := newDummy(t, "tool")
	u := newUpstream(t, nil)
	cli := func(id, route, arg string, s M) M {
		return cliOp(id, route, d.exe, A{arg}, d.env(M{"echo": true}), M{"v": s})
	}
	query := func(id string, s M) M {
		op := httpOp(id, "/"+id, u.URL, "/x", M{"v": s})
		op["http"].(M)["query"] = M{"q": "{{v}}"}
		return op
	}
	return config(
		cli("arg_head", "/arg_head", "{{v}}", str("^.*$")),
		cli("arg_inner", "/arg_inner", "--v={{v}}", M{"type": "string", "pattern": "^.*$", "minLength": 1, "maxLength": 4}),
		cli("arg_enum", "/arg_enum", "{{v}}", M{"type": "string", "enum": A{"a", "b-c", "é"}}),
		cli("arg_int", "/arg_int", "{{v}}", integer()),
		cli("arg_int_inner", "/arg_int_inner/{v}", "--v={{v}}", M{"type": "integer", "minimum": -5, "maximum": 100}),
		cli("arg_bool", "/arg_bool", "{{v}}", boolean()),
		httpOp("url_path", "/url_path", u.URL, "/x/{{v}}/y", M{"v": str("^.*$")}),
		httpOp("url_path_from_path", "/url_path_from_path/{v}", u.URL, "/x/{{v}}", M{"v": str("^[^a]*$")}),
		query("url_query", M{"type": "string", "minLength": 2, "maxLength": 5}),
		query("url_query_int", M{"type": "integer", "minimum": 0}),
	), d, u
}

const docURL = "mem:///openapi.json"

func compiler(t *testing.T, doc any) *jsonschema.Compiler {
	t.Helper()
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft2020)
	c.UseLoader(jsonschema.SchemeURLLoader{}) // never load anything external
	if err := c.AddResource(docURL, doc); err != nil {
		t.Fatal(err)
	}
	return c
}

func pointer(keys ...string) string {
	var b strings.Builder
	for _, k := range keys {
		b.WriteString("/" + strings.NewReplacer("~", "~0", "/", "~1", "{", "%7B", "}", "%7D").Replace(k))
	}
	return b.String()
}

func jsonDoc(t *testing.T, b []byte) M {
	t.Helper()
	v, err := jsonschema.UnmarshalJSON(strings.NewReader(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	m, ok := v.(M)
	if !ok {
		t.Fatalf("OpenAPI document is %T, want an object", v)
	}
	return m
}

type param struct {
	name, in string
	schema   *jsonschema.Schema
}

// params returns the parameters of GET path with independently compiled schemas.
func params(t *testing.T, doc M, path string) []param {
	t.Helper()
	paths, _ := doc["paths"].(M)
	item, _ := paths[path].(M)
	get, _ := item["get"].(M)
	if get == nil {
		t.Fatalf("OpenAPI has no GET %s", path)
	}
	var out []param
	for _, src := range []struct {
		list any
		ptr  string
	}{{item["parameters"], pointer("paths", path, "parameters")}, {get["parameters"], pointer("paths", path, "get", "parameters")}} {
		list, _ := src.list.(A)
		for i, raw := range list {
			ptr := fmt.Sprintf("%s/%d", src.ptr, i)
			o := raw.(M)
			if ref, ok := o["$ref"].(string); ok {
				ptr = strings.TrimPrefix(ref, "#")
				o = resolve(t, doc, ptr)
			}
			s, err := compiler(t, doc).Compile(docURL + "#" + ptr + "/schema")
			if err != nil {
				t.Fatalf("schema of %s: %v", path, err)
			}
			out = append(out, param{fmt.Sprint(o["name"]), fmt.Sprint(o["in"]), s})
			if o["required"] != true {
				t.Errorf("%s: parameter %v is not required", path, o["name"])
			}
		}
	}
	return out
}

func resolve(t *testing.T, doc M, ptr string) M {
	t.Helper()
	cur := doc
	for _, k := range strings.Split(strings.TrimPrefix(ptr, "/"), "/") {
		next, ok := cur[strings.NewReplacer("~1", "/", "~0", "~").Replace(k)].(M)
		if !ok {
			t.Fatalf("dangling reference %s", ptr)
		}
		cur = next
	}
	return cur
}

func TestAPI01_DocumentIsValidOpenAPI31(t *testing.T) {
	t.Parallel()
	f, err := os.Open("testdata/openapi31/schema.json")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	official, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		t.Fatal(err)
	}
	const id = "https://spec.openapis.org/oas/3.1/schema/2022-10-07"
	if official.(M)["$id"] != id {
		t.Fatalf("unexpected schema: %v", official.(M)["$id"])
	}
	c := jsonschema.NewCompiler()
	c.UseLoader(jsonschema.SchemeURLLoader{})
	if err := c.AddResource(id, official); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile(id)
	if err != nil {
		t.Fatal(err)
	}
	if schema.Validate(M{"openapi": "3.1.0"}) == nil {
		t.Fatal("the validator accepts an incomplete document")
	}

	cfg, _, _ := contractConfig(t)
	bearer := baseHTTP()
	setPath(bearer, "server.auth", M{"bearer": M{"secret_env": "NAYA_TOKEN"}})
	for name, text := range map[string]string{"all_kinds": toYAML(t, cfg), "bearer": toYAML(t, bearer), "spec_example": specExample(t)} {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runCLI(t, nil, "openapi", "-c", writeConfig(t, text))
			if code != 0 {
				t.Fatalf("exit code = %d\n%s", code, errOut)
			}
			doc := jsonDoc(t, []byte(out))
			if err := schema.Validate(doc); err != nil {
				t.Errorf("not a valid OpenAPI 3.1 document: %v\n%s", err, clip(out))
			}
			// The official schema does not look inside Schema Objects.
			forEachSchema(doc, "", func(ptr string) {
				if _, err := compiler(t, doc).Compile(docURL + "#" + ptr); err != nil {
					t.Errorf("schema at %s: %v", ptr, err)
				}
			})
		})
	}
}

// forEachSchema visits every "schema" member and components.schemas entry.
func forEachSchema(v any, ptr string, visit func(ptr string)) {
	switch n := v.(type) {
	case M:
		for k, child := range n {
			p := ptr + pointer(k)
			if k == "schema" || ptr == "/components/schemas" {
				visit(p)
			} else {
				forEachSchema(child, p, visit)
			}
		}
	case A:
		for i, child := range n {
			forEachSchema(child, fmt.Sprintf("%s/%d", ptr, i), visit)
		}
	}
}

func TestAPI02_ExactlyTheRegisteredOperations(t *testing.T) {
	t.Parallel()
	cfg, _, _ := contractConfig(t)
	want := map[string]M{}
	for _, o := range cfg["operations"].(A) {
		want[o.(M)["route"].(M)["path"].(string)] = o.(M)
	}
	p := start(t, cfg, options{})
	doc := jsonDoc(t, p.get(t, "/openapi.json").body)
	paths, _ := doc["paths"].(M)
	for path, raw := range paths {
		op := want[path]
		if op == nil {
			t.Errorf("unregistered path %s is published", path)
			continue
		}
		for k := range raw.(M) {
			if slices.Contains([]string{"put", "post", "delete", "options", "head", "patch", "trace"}, k) {
				t.Errorf("%s publishes method %s", path, k)
			}
		}
		get, _ := raw.(M)["get"].(M)
		if get["operationId"] != op["id"] {
			t.Errorf("%s: operationId = %v, want %v", path, get["operationId"], op["id"])
		}
		if !strings.Contains(mustJSON(get), op["description"].(string)) {
			t.Errorf("%s: description %q is missing", path, op["description"])
		}
		in := "query"
		if strings.Contains(path, "{v}") {
			in = "path"
		}
		if ps := params(t, doc, path); len(ps) != 1 || ps[0].name != "v" || ps[0].in != in {
			t.Errorf("%s: parameters = %+v, want only v in %s", path, ps, in)
		}
	}
	for path := range want {
		if paths[path] == nil {
			t.Errorf("registered path %s is missing", path)
		}
	}

	t.Run("auth_scheme", func(t *testing.T) {
		if strings.Contains(mustJSON(doc), `"scheme":"bearer"`) {
			t.Error("auth: none publishes a bearer scheme")
		}
		c := baseHTTP()
		setPath(c, "server.auth", M{"bearer": M{"secret_env": "NAYA_TOKEN"}})
		_, out, _ := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, c)))
		found := false
		schemes, _ := resolve(t, jsonDoc(t, []byte(out)), "/components/securitySchemes"), 0
		for _, s := range schemes {
			m, _ := s.(M)
			found = found || m["type"] == "http" && strings.EqualFold(fmt.Sprint(m["scheme"]), "bearer")
		}
		if !found {
			t.Errorf("auth: bearer is not published: %v", schemes)
		}
	})
}

// candidates generates type-correct wire values and their JSON counterparts.
func candidates(kind string) map[string]any {
	out := map[string]any{}
	switch kind {
	case "boolean":
		out["true"], out["false"] = true, false
	case "integer":
		r := rand.New(rand.NewPCG(1, 2))
		values := []int64{0, 1, -1, 5, -5, -6, 99, 100, 101, 1 << 53, 1<<53 + 1, -(1 << 53) - 1, 1<<63 - 1, -1 << 63}
		for range 20 {
			values = append(values, r.Int64()>>r.IntN(63), -(r.Int64() >> r.IntN(63)))
		}
		for _, n := range values {
			s := strconv.FormatInt(n, 10)
			out[s], _ = jsonschema.UnmarshalJSON(strings.NewReader(s))
		}
	default:
		add := func(s string) { out[s] = s }
		for _, s := range []string{
			"", "a", "b-c", "é", "-", "--", "-x", "x-", ".", "..", "...", ".a", "/", "a/b", "/a", "%2F", "%2e", "a b", " ", "+", "a+b",
			"\x00", "a\x00", "\x01", "\t", "a\n", "\n", "\r", "a\nb", "\x1f", "\x7f", "a\x7f", "\u0080", "\u0085", "\u009f", "\u00a0",
			"\u200b", "\u2028", "\ufeff", "\ufffd", "−x", "–", "abcd", "abcde", "abcdef", "ああああ", "あああああ", "😀😀😀😀", "😀😀😀😀😀",
			"e\u0301e\u0301", "&=?#", "a;b", "{{v}}", "\\", `"`, "true", "10", "null",
			strings.Repeat("x", 64), strings.Repeat("x", 65), strings.Repeat("é", 64), strings.Repeat("é", 65),
		} {
			add(s)
		}
		alphabet := []rune("-./%ab \n\x00\x1b\x7f\u0085é😀{}?#&=+;~*")
		r := rand.New(rand.NewPCG(3, 4))
		for range 120 {
			var b strings.Builder
			for range r.IntN(6) {
				b.WriteRune(alphabet[r.IntN(len(alphabet))])
			}
			add(b.String())
		}
	}
	return out
}

func TestAPI03_SchemaAndServerAgree(t *testing.T) {
	t.Parallel()
	cfg, d, u := contractConfig(t)
	p := start(t, cfg, options{})
	doc := jsonDoc(t, p.get(t, "/openapi.json").body)
	for _, raw := range cfg["operations"].(A) {
		op := raw.(M)
		path := op["route"].(M)["path"].(string)
		t.Run(op["id"].(string), func(t *testing.T) {
			ps := params(t, doc, path)
			if len(ps) != 1 {
				t.Fatalf("%d parameters, want 1", len(ps))
			}
			kind := op["input"].(M)["properties"].(M)["v"].(M)["type"].(string)
			accepted, rejected := 0, 0
			for wire, value := range candidates(kind) {
				if !utf8.ValidString(wire) || wire == "" && ps[0].in == "path" {
					continue // an empty segment is a routing question, not a value
				}
				target := path + "?v=" + pct(wire)
				if ps[0].in == "path" {
					target = strings.Replace(path, "{v}", pct(wire), 1)
				}
				runs := u.count() + len(d.starts(t))
				r := p.get(t, target)
				ran := u.count() + len(d.starts(t)) - runs
				schemaErr := ps[0].schema.Validate(value)
				switch {
				case schemaErr == nil && (r.status != 200 || ran != 1):
					t.Errorf("%q: schema accepts, API answers %d (executor ran %d times): %s", wire, r.status, ran, r.body)
				case schemaErr != nil && (r.status != 400 || ran != 0):
					t.Errorf("%q: schema rejects, API answers %d (executor ran %d times); %v", wire, r.status, ran, schemaErr)
				}
				if schemaErr == nil {
					accepted++
				} else {
					rejected++
				}
			}
			if accepted == 0 || rejected == 0 && kind != "boolean" {
				t.Errorf("one-sided sample: %d accepted, %d rejected", accepted, rejected)
			}
		})
	}
}

func TestAPI04_AddedConstraintsArePublished(t *testing.T) {
	t.Parallel()
	cfg, _, _ := contractConfig(t)
	p := start(t, cfg, options{})
	doc := jsonDoc(t, p.get(t, "/openapi.json").body)
	control := []any{"\x00", "a\x00b", "a\nb", "a\n", "\t", "a\x1b"}
	num := func(s string) any { v, _ := jsonschema.UnmarshalJSON(strings.NewReader(s)); return v }
	for path, c := range map[string]struct{ reject, accept []any }{
		"/arg_head":               {append([]any{"-", "--", "-x"}, control...), []any{"", "x", "x-", "a.b/c"}},
		"/arg_inner":              {control, []any{"-", "--", "-x", "."}},
		"/arg_int":                {[]any{num("-1"), num("-9223372036854775808")}, []any{num("0"), num("7")}},
		"/arg_int_inner/{v}":      {[]any{num("-6")}, []any{num("-5"), num("-1")}},
		"/url_path":               {append([]any{"", ".", "..", "/", "a/b", "/a", "a/"}, control...), []any{"...", ".a", "a.", "-x", "a b"}},
		"/url_path_from_path/{v}": {append([]any{"", ".", "..", "b/c"}, control...), []any{"...", ".b", "-x"}},
		"/url_query":              {control, []any{"..", "-x", "a/b", "//"}},
	} {
		t.Run(path, func(t *testing.T) {
			ps := params(t, doc, path)
			if len(ps) != 1 {
				t.Fatalf("%d parameters, want 1", len(ps))
			}
			for _, v := range c.reject {
				if ps[0].schema.Validate(v) == nil {
					t.Errorf("published schema accepts %q", fmt.Sprint(v))
				}
			}
			for _, v := range c.accept {
				if err := ps[0].schema.Validate(v); err != nil {
					t.Errorf("published schema rejects %q: %v", fmt.Sprint(v), err)
				}
			}
		})
	}
}

func TestAPI05_CommandAndEndpointAgree(t *testing.T) {
	t.Parallel()
	for name, auth := range map[string]any{"none": "none", "bearer": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}} {
		t.Run(name, func(t *testing.T) {
			cfg, _, _ := contractConfig(t)
			setPath(cfg, "server.auth", auth)
			token := unique("tok-")
			p := start(t, cfg, options{env: map[string]string{"NAYA_TOKEN": token}}) // also fixes server.listen in cfg
			served := wantOK(t, p.get(t, "/openapi.json", "Authorization", "Bearer "+token))
			code, out, errOut := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, cfg)))
			if code != 0 {
				t.Fatalf("exit code = %d\n%s", code, errOut)
			}
			if a, b := mustJSON(served), mustJSON(decodeJSON(t, []byte(out))); a != b {
				t.Errorf("documents differ:\n/openapi.json %s\nnaya openapi  %s", clip(a), clip(b))
			}
		})
	}
}
