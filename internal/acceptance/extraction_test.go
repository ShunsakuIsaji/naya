package acceptance

import (
	"encoding/base64"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// SPEC §8: an extraction sees the answer and nothing else. Whether a forbidden
// expression is refused at the start or fails later is not specified.
func TestRES02_ExtractionHasNoOtherSources(t *testing.T) {
	t.Parallel()
	const mark = "OUTSIDEMARK"
	home := t.TempDir()
	// Places where jq and gojq look for modules, seen from HOME and the working directory.
	module := `def f: "` + mark + `";`
	for _, dir := range []string{home, filepath.Join(home, ".jq"), filepath.Join(home, "lib")} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		for name, text := range map[string]string{"nayamod.jq": module, "nayadata.json": `["` + mark + `"]`} {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
	}
	env := map[string]string{"HOME": home, "NAYA_VISIBLE": mark, "JQ_LIBRARY_PATH": home}
	quoted := func(p string) string { return mustJSON(p) } // jq texts are written like those of JSON
	for name, c := range map[string]struct {
		extract string
		empty   string // the only acceptable success, if any
	}{
		"env":              {`{r: env.NAYA_VISIBLE}`, `{"r":null}`},
		"env_length":       {`{r: (env | length)}`, `{"r":0}`},
		"dollar_env":       {`{r: $ENV.NAYA_VISIBLE}`, `{"r":null}`},
		"dollar_env_whole": {`{r: $ENV}`, `{"r":{}}`},
		"input":            {`{r: input}`, ""},
		"inputs":           {`{r: [inputs]}`, `{"r":[]}`},
		"import":           {`import "nayamod" as m; {r: m::f}`, ""},
		"import_searched":  {`import "nayamod" as m {search: ` + quoted(home) + `}; {r: m::f}`, ""},
		"import_absolute":  {`import ` + quoted(filepath.Join(home, "nayamod")) + ` as m; {r: m::f}`, ""},
		"import_data":      {`import "nayadata" as $d {search: ` + quoted(home) + `}; {r: $d}`, ""},
		"include":          {`include "nayamod" {search: ` + quoted(home) + `}; {r: f}`, ""},
		"module_meta":      {`{r: ("nayamod" | modulemeta)}`, ""},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUpstream(t, body(`{"own":"answer"}`))
			op := httpOp("get", "/get", u.URL, "/x", nil)
			op["response"].(M)["extract"] = c.extract
			text, port := prepare(t, config(op))
			p := launch(t, text, port, options{env: env})
			waitFor(t, 15*time.Second, "naya listens or exits", func() bool { return !p.running() || p.accepts() })
			if !p.running() {
				if code := p.cmd.ProcessState.ExitCode(); code != 1 || portTaken(p.stderr.String()) {
					t.Fatalf("exit code = %d for another reason: %s", code, p.stderr)
				}
				if out := p.stderr.String(); !strings.Contains(out, "extract") {
					t.Errorf("the error does not mention extract: %s", out)
				}
				return
			}
			r := p.get(t, "/get")
			mustNotContain(t, "response", r.all(), append(spellings(home), mark)...)
			if r.status == 200 && c.empty != "" {
				wantBody(t, r, c.empty)
			} else {
				wantError(t, r, 502, "EXTRACTION_FAILED")
			}
		})
	}
	// The same frame with a harmless expression works.
	u := newUpstream(t, body(`{"own":"answer"}`))
	op := httpOp("get", "/get", u.URL, "/x", nil)
	op["response"].(M)["extract"] = `def f: .own; {r: f}`
	wantBody(t, start(t, config(op), options{env: env}).get(t, "/get"), `{"r":"answer"}`)
}

// SPEC §8: invalid UTF-8 in JSON is an error, even in a part that is not used.
func TestRES02_InvalidUTF8InJSON(t *testing.T) {
	t.Parallel()
	raw := map[string]string{
		"valid":     `{"a":"é😀","b":1}`,
		"value":     "{\"a\":\"x\xffy\",\"b\":1}",
		"key":       "{\"a\":\"x\",\"b\":1,\"k\xff\":2}",
		"nested":    "{\"a\":\"x\",\"b\":1,\"c\":[{\"d\":[\"\xc3\"]}]}",
		"truncated": "{\"a\":\"\xe3\x81\",\"b\":1}",
		"surrogate": "{\"a\":\"\xed\xa0\x80\",\"b\":1}",
		"overlong":  "{\"a\":\"\xc0\xaf\",\"b\":1}",
		"too_large": "{\"a\":\"\xf4\x90\x80\x80\",\"b\":1}",
		"outside":   "{\"a\":\"x\",\"b\":1}\xff",
	}
	d := newDummy(t, "tool")
	var ops []M
	for id, s := range raw {
		op := cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stdout_b64": base64.StdEncoding.EncodeToString([]byte(s))}), nil)
		op["response"].(M)["extract"] = "{b: .b}"
		ops = append(ops, op)
	}
	for kind, p := range map[string]*proc{
		"cli": start(t, config(ops...), options{}), "http": scripted(t, raw, func(op M) { op["response"].(M)["extract"] = "{b: .b}" }),
	} {
		for id := range raw {
			t.Run(kind+"_"+id, func(t *testing.T) {
				if r := p.get(t, "/"+id); id == "valid" {
					wantBody(t, r, `{"b":1}`)
				} else {
					wantError(t, r, 502, "EXTRACTION_FAILED")
				}
			})
		}
	}
}

// SPEC §8.1: an empty stdout is a failure by default for text as well, and
// null, not "", if the definition says so.
func TestRES06_EmptyStdoutAsText(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := func(id, out string, allow bool) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(M{"stdout": out, "stderr": "not data"}), nil)
		o["response"] = M{"format": "text", "extract": "{t: .}"}
		if allow {
			o["response"].(M)["on_empty_stdout"] = nil
		}
		return o
	}
	p := start(t, config(op("default", "", false), op("allowed", "", true), op("allowed_with_data", "x", true)), options{})
	wantError(t, p.get(t, "/default"), 502, "EXTRACTION_FAILED")
	wantBody(t, p.get(t, "/allowed"), `{"t":null}`)
	wantBody(t, p.get(t, "/allowed_with_data"), `{"t":"x"}`)
}

// SPEC §8.1: an empty HTTP body is a failure in both formats, compressed or
// not. TestRES06_EmptyHTTPTextIsNotData covers the plain text.
func TestRES06_EmptyHTTPBody(t *testing.T) {
	t.Parallel()
	var n atomic.Int32
	u := newUpstream(t, func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.URL.Path == "/gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			io.WriteString(w, gz(""))
			return
		}
		w.(http.Flusher).Flush() // chunked without any chunk
	})
	p := start(t, config(bothFormats(u.URL, []string{"gzip", "chunked"})...), options{})
	for _, name := range []string{"gzip", "chunked"} {
		for _, format := range []string{"json", "text"} {
			wantError(t, p.get(t, "/"+format+"/"+name), 502, "EXTRACTION_FAILED")
		}
	}
	if n.Load() != 4 {
		t.Errorf("the upstream received %d requests, want 4", n.Load())
	}
}

// SPEC §14: the answer of the upstream stays out of the log, and the log stays
// JSON, even with functions that print or stop in the jq command. Whether they
// are refused at the start is not specified.
func TestSEC04_ExtractionCannotPrintOrStop(t *testing.T) {
	t.Parallel()
	const mark = "ANSWERMARK"
	for name, extract := range map[string]string{
		"debug": `{r: (.v | debug | length)}`, "debug_message": `{r: (.v | debug("x" + .) | length)}`, "stderr": `{r: (.v | stderr | length)}`,
		"halt": `.v | halt`, "halt_error": `.v | halt_error`, "halt_error_code": `.v | halt_error(0)`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			u := newUpstream(t, body(`{"v":"`+mark+`"}`))
			op := httpOp("get", "/get", u.URL, "/x", nil)
			op["response"].(M)["extract"] = extract
			text, port := prepare(t, config(op))
			p := launch(t, text, port, options{debug: true})
			waitFor(t, 15*time.Second, "naya listens or exits", func() bool { return !p.running() || p.accepts() })
			if p.running() {
				r := p.get(t, "/get")
				if r.status == 200 {
					wantBody(t, r, `{"r":10}`)
				} else {
					wantError(t, r, 502, "EXTRACTION_FAILED")
				}
				mustNotContain(t, "response", r.all(), mark)
				p.logFor(t, r.header.Get("X-Request-Id"))
				if !p.running() {
					t.Fatal("the extraction ended naya")
				}
			}
			p.logLines(t)
			mustNotContain(t, "log", p.stderr.String()+p.stdout.String(), mark)
		})
	}
}
