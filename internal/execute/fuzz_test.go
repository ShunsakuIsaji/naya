package execute_test

import (
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"

	"github.com/ShunsakuIsaji/naya/internal/config"
	"github.com/ShunsakuIsaji/naya/internal/execute"
)

const fuzzSecret = "managed-secret-42"

type contract struct {
	format, extract, output string
}

// contracts pair an extraction with an output schema in JSON.
var contracts = []contract{
	{"json", ".", `{"type":"object","required":["id","n"],"additionalProperties":false,"properties":{"id":{"type":"string","minLength":1,"maxLength":4,"pattern":"^[a-z]+$"},"n":{"type":"integer","minimum":-3,"maximum":9007199254740993}}}`},
	{"json", ".", `{"type":["array","null"],"minItems":1,"maxItems":3,"items":{"type":["string","number","boolean","null"],"enum":["a",1,2.5,true,null,9007199254740993]}}`},
	{"json", ".[]", `{"type":["object","string","integer"],"additionalProperties":true,"maxLength":3,"required":["a"],"properties":{"a":{"type":"boolean","const":true}}}`},
	{"json", "{items: .items, more: (.more // false)}", `{"type":"object","required":["items","more"],"additionalProperties":false,"properties":{"more":{"type":"boolean"},"items":{"type":"array","items":{"type":"object","required":["k"],"additionalProperties":false,"properties":{"k":{"type":"string"}}}}}}`},
	{"json", ".a + .b", `{"type":["number","string","array","object"],"additionalProperties":true,"minimum":0,"maxLength":5,"properties":{}}`},
	{"text", "{t: ., n: length}", `{"type":"object","required":["t","n"],"additionalProperties":false,"properties":{"t":{"type":"string","maxLength":8},"n":{"type":"integer","maximum":8}}}`},
	{"text", `split("\n") | map(tonumber)`, `{"type":"array","maxItems":3,"items":{"type":"integer","minimum":0}}`},
}

// FuzzExternalOutput checks INV-004: for arbitrary external output, a success
// satisfies the output schema according to an independent validator. It also
// checks that a managed secret never passes.
func FuzzExternalOutput(f *testing.F) {
	secret64 := base64.StdEncoding.EncodeToString([]byte(fuzzSecret)) // transformed secrets are out of scope
	for i := range contracts {
		for _, s := range []string{
			`{"id":"abc","n":1}`, `{"id":"abc","n":1.0}`, `{"id":"abc","n":9007199254740993}`, `{"id":"abc","n":9007199254740994}`, `{"id":"abc","n":1,"x":2}`,
			`{"id":"ABC"}`, `{"id":"a","id":"b","n":1}`, `["a",1,2.5]`, `[1.0]`, `[9007199254740992]`, `[]`, `null`, ``, ` `, `[{"a":true}]`, `[{"a":false}]`, `["abcd"]`,
			`{"items":[]}`, `{"items":[{"k":"v"}],"more":true}`, `{}`, `{"a":1,"b":2}`, `{"a":"x","b":"y"}`, `{"a":0.1,"b":0.2}`, `{"a":1e400,"b":-1e400}`, `{"a":{"c":1},"b":{}}`,
			"1\n2\n3", "1.5", "nan", "infinite", "\xff\xfe", "{} {}", "{}x", `"\ud800"`, "\"\xff\"", `{"a":"` + fuzzSecret + `","b":""}`,
			`{"a":{"` + fuzzSecret + `":1},"b":{}}`, `["` + secret64 + `"]`, "\ufeff{}", `{"a":-0,"b":-0.0}`, `[[[[[[]]]]]]`, `{"a":1E+2,"b":0}`,
		} {
			f.Add(uint8(i), []byte(s))
		}
	}

	var payload atomic.Pointer[[]byte]
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write(*payload.Load()) }))
	f.Cleanup(up.Close)

	ops := []any{}
	var schemas []*jsonschema.Schema
	for i, c := range contracts {
		var out any
		if err := yaml.Unmarshal([]byte(c.output), &out); err != nil {
			f.Fatal(err)
		}
		ops = append(ops, map[string]any{
			"id": fmt.Sprintf("op%d", i), "description": "d", "route": map[string]any{"method": "GET", "path": fmt.Sprintf("/op%d", i)},
			"read_only": true, "timeout": "10s", "input": map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{}},
			"http": map[string]any{"method": "GET", "base_url": up.URL, "path": "/x", "allow_insecure_http": true,
				"credentials": map[string]any{"bearer": map[string]any{"secret_env": "S"}}},
			"response": map[string]any{"format": c.format, "extract": c.extract}, "output": out,
		})
		doc, err := jsonschema.UnmarshalJSON(strings.NewReader(c.output))
		if err != nil {
			f.Fatal(err)
		}
		compiler := jsonschema.NewCompiler()
		if err := compiler.AddResource("mem:///s.json", doc); err != nil {
			f.Fatal(err)
		}
		schemas = append(schemas, compiler.MustCompile("mem:///s.json"))
	}
	text, err := yaml.Marshal(map[string]any{"version": "1", "server": map[string]any{"auth": "none"}, "operations": ops})
	if err != nil {
		f.Fatal(err)
	}
	c, err := config.Parse("naya.yaml", text)
	if err != nil {
		f.Fatal(err)
	}
	if err := c.ResolveEnv(func(k string) (string, bool) { return fuzzSecret, k == "S" }); err != nil {
		f.Fatal(err)
	}

	f.Fuzz(func(t *testing.T, which uint8, data []byte) {
		i := int(which) % len(contracts)
		payload.Store(&data)
		res, failure := execute.Run(context.Background(), c, c.Operations[i], map[string]string{})
		if failure != nil {
			switch failure.Code {
			case execute.ExtractionFailed, execute.InvalidOutput, execute.OutputLimitExceeded:
			default:
				t.Fatalf("unexpected failure %s", failure.Code)
			}
			return
		}
		v, err := jsonschema.UnmarshalJSON(strings.NewReader(string(res.Body)))
		if err != nil {
			t.Fatalf("success is not one JSON document: %v: %q", err, res.Body)
		}
		if err := schemas[i].Validate(v); err != nil {
			t.Fatalf("success violates the output schema: %v: %s", err, res.Body)
		}
		if strings.Contains(string(res.Body), fuzzSecret) || containsString(v, fuzzSecret) {
			t.Fatalf("success contains a managed secret: %s", res.Body)
		}
	})
}

func containsString(v any, s string) bool {
	switch n := v.(type) {
	case string:
		return strings.Contains(n, s)
	case []any:
		for _, e := range n {
			if containsString(e, s) {
				return true
			}
		}
	case map[string]any:
		for k, e := range n {
			if strings.Contains(k, s) || containsString(e, s) {
				return true
			}
		}
	}
	return false
}
