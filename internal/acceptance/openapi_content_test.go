package acceptance

import (
	"fmt"
	"mime"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// answer returns the published answer of GET path for a status, and the
// pointer to it.
func answer(t *testing.T, doc M, path, status string) (M, string) {
	t.Helper()
	ptr := pointer("paths", path, "get", "responses", status)
	paths, _ := doc["paths"].(M)
	item, _ := paths[path].(M)
	get, _ := item["get"].(M)
	list, _ := get["responses"].(M)
	a, _ := list[status].(M)
	if a == nil {
		t.Fatalf("no answer %s is published for %s", status, path)
	}
	if ref, ok := a["$ref"].(string); ok {
		ptr = strings.TrimPrefix(ref, "#")
		a = resolve(t, doc, ptr)
	}
	return a, ptr
}

// checkPublished compares a real answer with what the document says about it.
func checkPublished(t *testing.T, doc M, path string, r *response) {
	t.Helper()
	a, ptr := answer(t, doc, path, fmt.Sprint(r.status))
	kind, _, err := mime.ParseMediaType(r.header.Get("Content-Type"))
	if err != nil {
		t.Errorf("Content-Type %q: %v", r.header.Get("Content-Type"), err)
	}
	content, _ := a["content"].(M)
	media, _ := content[kind].(M)
	if media == nil {
		t.Fatalf("%s %d is sent as %q, but published for %v", path, r.status, kind, names(content))
	}
	if media["schema"] == nil {
		t.Fatalf("%s %d is published without a schema", path, r.status)
	}
	s, err := compiler(t, doc).Compile(docURL + "#" + ptr + pointer("content", kind, "schema"))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Validate(any(jsonDoc(t, []byte(`{"v":`+string(r.body)+`}`))["v"])); err != nil {
		t.Errorf("%s %d does not match its published schema: %v\n%s", path, r.status, err, clip(string(r.body)))
	}
}

// SPEC §12: the schema of the 200 answer is the one of the definition. The
// same documents are judged by the published schema and by naya itself, so
// that each keyword of §4.1 counts in both.
func TestAPI02_OutputSchemaIsPublished(t *testing.T) {
	t.Parallel()
	cases := map[string]struct {
		schema    M
		good, bad []string
	}{
		"type":        {M{"type": "string"}, []string{`"a"`}, []string{`1`, `null`, `["a"]`}},
		"types":       {M{"type": A{"string", "null"}}, []string{`"a"`, `null`}, []string{`1`, `{}`}},
		"integer":     {integer(), []string{`1`, `-9007199254740993`}, []string{`1.5`, `"1"`, `true`}},
		"required":    {M{"type": "object", "additionalProperties": true, "properties": M{"a": integer(), "b": integer()}, "required": A{"a"}}, []string{`{"a":1}`, `{"a":1,"b":2,"c":3}`}, []string{`{}`, `{"b":1}`}},
		"additional":  {M{"type": "object", "additionalProperties": false, "properties": M{"a": integer()}}, []string{`{}`, `{"a":1}`}, []string{`{"b":1}`, `{"a":"x"}`}},
		"items":       {M{"type": "array", "items": object(M{"a": integer()})}, []string{`[]`, `[{"a":1}]`}, []string{`[{"a":1},{}]`, `[1]`}},
		"minItems":    {M{"type": "array", "items": integer(), "minItems": 2}, []string{`[1,2]`}, []string{`[1]`}},
		"maxItems":    {M{"type": "array", "items": integer(), "maxItems": 2}, []string{`[1,2]`}, []string{`[1,2,3]`}},
		"enum":        {M{"type": "string", "enum": A{"a", "b"}}, []string{`"b"`}, []string{`"c"`, `""`}},
		"enum_number": {M{"type": A{"string", "integer"}, "enum": A{10, "x"}}, []string{`10`, `"x"`}, []string{`"10"`, `11`}},
		"const":       {M{"type": "string", "const": "a"}, []string{`"a"`}, []string{`"b"`}},
		"pattern":     {M{"type": "string", "pattern": "^a+$"}, []string{`"aa"`}, []string{`"ab"`}},
		"minLength":   {M{"type": "string", "minLength": 2}, []string{`"あい"`}, []string{`"あ"`}},
		"maxLength":   {M{"type": "string", "maxLength": 2}, []string{`"あい"`}, []string{`"あいう"`}},
		"minimum":     {M{"type": "number", "minimum": 1.5}, []string{`1.5`}, []string{`1.4`}},
		"maximum":     {M{"type": "number", "maximum": 1.5}, []string{`1.5`}, []string{`1.6`}},
	}
	bodies := map[string]string{}
	schemas := map[string]M{}
	for name, c := range cases {
		c.schema["description"] = "Meaning of " + name
		for i, b := range append(slices.Clone(c.good), c.bad...) {
			id := strings.ToLower(fmt.Sprintf("%s_%d", name, i))
			bodies[id], schemas[id] = b, c.schema
		}
	}
	p := scripted(t, bodies, func(op M) { op["output"] = schemas[op["id"].(string)] })
	doc := jsonDoc(t, p.get(t, "/openapi.json").body)
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			for i, b := range append(slices.Clone(c.good), c.bad...) {
				path := "/" + strings.ToLower(fmt.Sprintf("%s_%d", name, i))
				a, ptr := answer(t, doc, path, "200")
				if !strings.Contains(mustJSON(a["content"]), "Meaning of "+name) {
					t.Errorf("%s: the description of the schema is not published: %s", path, mustJSON(a))
				}
				s, err := compiler(t, doc).Compile(docURL + "#" + ptr + "/content/application~1json/schema")
				if err != nil {
					t.Fatal(err)
				}
				published := s.Validate(jsonDoc(t, []byte(`{"v":`+b+`}`))["v"])
				if ok := i < len(c.good); (published == nil) != ok {
					t.Errorf("%s: the published schema accepts it: %v, want %v (%v)", b, !ok, ok, published)
				}
				if r := p.get(t, path); i < len(c.good) {
					wantBody(t, r, b)
				} else {
					wantError(t, r, 502, "INVALID_OUTPUT")
				}
			}
		})
	}
}

// SPEC §12: the real answers are the published ones.
func TestAPI02_AnswersMatchTheDocument(t *testing.T) {
	t.Parallel()
	w := newErrorWorld(t, false)
	doc := jsonDoc(t, w.p.get(t, "/openapi.json", w.auth...).body)
	seen := map[int]bool{}
	for _, s := range w.scenarios {
		if s.status == 404 || s.status == 405 {
			continue // not published, because a GET of a registered path cannot cause them
		}
		t.Run(s.name, func(t *testing.T) {
			path := "/" + s.op
			if s.op == "" {
				path = "/ok"
			} else if s.op == "item" {
				path = "/item/{id}"
			}
			r := s.run(t)
			s.check(t, r)
			checkPublished(t, doc, path, r)
			seen[r.status] = true
		})
	}
	for _, status := range []int{200, 400, 401, 403, 502, 503, 504} {
		if !seen[status] {
			t.Errorf("no answer with %d was compared", status)
		}
	}
}

// SPEC §12: the document says which operations need the token.
func TestAPI02_AuthIsRequiredByTheDocument(t *testing.T) {
	t.Parallel()
	for name, auth := range map[string]any{"none": "none", "bearer": M{"bearer": M{"secret_env": "NAYA_TOKEN"}}} {
		c := baseHTTP()
		setPath(c, "server.auth", auth)
		_, out, _ := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, c)))
		doc := jsonDoc(t, []byte(out))
		get := doc["paths"].(M)["/items/{id}"].(M)["get"].(M)
		need, ok := get["security"].(A) // replaces the one of the document
		if !ok {
			need, _ = doc["security"].(A)
		}
		if name == "none" {
			if len(need) != 0 {
				t.Errorf("auth: none publishes the requirement %v", need)
			}
			continue
		}
		schemes := resolve(t, doc, "/components/securitySchemes")
		if len(need) != 1 || len(need[0].(M)) != 1 || schemes[names(need[0].(M))[0]] == nil {
			t.Errorf("auth: bearer publishes the requirement %v, want one of %v", need, names(schemes))
		}
	}
}

// texts collects every description in v.
func texts(v any) string {
	var out []string
	switch n := v.(type) {
	case M:
		for _, k := range names(n) {
			if s, ok := n[k].(string); ok && (k == "description" || k == "summary") {
				out = append(out, s)
			} else {
				out = append(out, texts(n[k]))
			}
		}
	case A:
		for _, e := range n {
			out = append(out, texts(e))
		}
	}
	return strings.Join(out, "\n")
}

// SPEC §4.3 and §5: a schema cannot say that 010 is not an integer, so the
// document says it in words. The words are not specified; these alternatives
// are what a reader needs to know.
func TestAPI04_ConversionRulesAreDescribed(t *testing.T) {
	t.Parallel()
	one := func(id string, s M) string {
		op := httpOp(id, "/"+id, deadBase, "/x", M{"v": s})
		op["http"].(M)["query"] = M{"q": "{{v}}"}
		_, out, _ := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, config(op))))
		return texts(jsonDoc(t, []byte(out)))
	}
	for name, c := range map[string]struct {
		schema M
		words  []string
	}{
		"integer": {integer(), []string{`leading zero|先頭の?(0|ゼロ)|\[1-9\]\[0-9\]\*`, `decimal|10進|\[1-9\]\[0-9\]\*`}},
		"boolean": {boolean(), []string{`\btrue\b`, `\bfalse\b`}},
	} {
		text := one(name, c.schema)
		for _, w := range c.words {
			if !regexp.MustCompile(`(?i)` + w).MatchString(text) {
				t.Errorf("%s: no description matches %q: %s", name, w, text)
			}
		}
	}
	if s := one("text", M{"type": "string", "maxLength": 9}); s == "" {
		t.Error("nothing is described")
	}
}
