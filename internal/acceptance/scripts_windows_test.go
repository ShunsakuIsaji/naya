package acceptance

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// The scripts pass their arguments on to the dummy executable, which records
// them as it gets them. Writing them to a file from the script itself would
// depend on code pages and on how the shell reads the characters.
const (
	forwardBatch   = "\"%DUMMY_EXE%\" %*\r\n"
	forwardByParts = "\"%DUMMY_EXE%\" \"%~1\" \"%~2\" \"%~3\" \"%~4\"\r\n"
	forwardPS      = "& $env:DUMMY_EXE @args\r\nexit $LASTEXITCODE\r\n"
	// Scripts that use a command such as New-Object took over 20 s per run on the
	// CI machine, others 0.3 s, probably because PowerShell searches all installed
	// modules for it. TestWIN04_Interpreters still relies on that search.
	importUtility = "Import-Module \"$PSHOME\\Modules\\Microsoft.PowerShell.Utility\\Microsoft.PowerShell.Utility.psd1\"\r\n"
)

// newScript writes a script next to the dummy. Every script first leaves a
// trace, which shows that it ran even if the dummy did not.
func newScript(t *testing.T, d *dummy, name, body string) string {
	t.Helper()
	path := d.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	text := "@echo off\r\necho started>>\"%SCRIPT_TRACE%\"\r\n" + body
	if strings.EqualFold(filepath.Ext(name), ".ps1") {
		// The mark makes PowerShell 5.1 read the file as UTF-8.
		text = "\ufeff$ErrorActionPreference = 'Stop'\r\n[IO.File]::AppendAllText($env:SCRIPT_TRACE, \"started`r`n\")\r\n" + body
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// scriptEnv is d.env for scripts of newScript.
func (d *dummy) scriptEnv(b M) M {
	env := d.env(b)
	env["DUMMY_EXE"], env["SCRIPT_TRACE"] = M{"value": d.exe}, M{"value": d.path("trace.txt")}
	return env
}

// traces counts the scripts that have begun.
func (d *dummy) traces(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(d.path("trace.txt"))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return strings.Count(string(b), "started")
}

// scriptOp leaves room for the slow start of PowerShell.
func scriptOp(id, script string, args A, env M, in M) M {
	op := cliOp(id, "/"+id, script, args, env, in)
	op["timeout"] = "60s"
	return op
}

func slowGet(t *testing.T, p *proc, target string) *response {
	t.Helper()
	return p.do(t, request{target: target, timeout: 70 * time.Second})
}

func anyText() M { return M{"v": M{"type": "string", "pattern": "^.*$", "maxLength": 20000}} }

// scriptForms are the ways in which scripts of these tests pass arguments on.
var scriptForms = []struct{ id, name, body string }{
	{"cmd_all", "all.cmd", forwardBatch}, {"cmd_parts", "parts.cmd", forwardByParts},
	{"bat_all", "all.bat", forwardBatch}, {"bat_parts", "parts.bat", forwardByParts},
	{"upper_cmd", "upper.CMD", forwardBatch}, {"mixed_bat", "mixed.Bat", forwardBatch},
	{"ps1", "all.ps1", forwardPS}, {"upper_ps1", "upper.PS1", forwardPS},
}

func TestWIN04_ScriptsGetOneArgument(t *testing.T) {
	t.Parallel()
	values := []string{
		"a b", " lead", "trail ", "a  b", "a;b", "; x", "$(calc)", "$(touch x)", "*", "*.*", "日本語", "日本 語;*", "😀",
		"a,b", "a=b", "(a)", ") x (", "a`b", "'a'", "$env:OS", "[a]", "{a}", "@x", "#", "~", "?", "/?", "/c", `a\b`, `\a`, "+x", ":x", "010", "é",
	}
	for _, form := range scriptForms {
		values := values
		if strings.HasPrefix(form.id, "upper") || strings.HasPrefix(form.id, "mixed") {
			values = values[:12] // only the recognition of the extension differs
		}
		t.Run(form.id, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			op := scriptOp("run", newScript(t, d, form.name, form.body), A{"fixed", "{{v}}", "v={{v}}", "last word"}, d.scriptEnv(M{"stdout": `{"ok":true}`}), anyText())
			p := start(t, config(op), options{debug: true})
			for _, v := range values {
				t.Run(v, func(t *testing.T) {
					before := len(d.starts(t))
					wantBody(t, slowGet(t, p, "/run?v="+pct(v)), `{"ok":true}`)
					if n := len(d.starts(t)) - before; n != 1 {
						t.Fatalf("the script called the program %d times, want 1", n)
					}
					wantArgs(t, d, "fixed", v, "v="+v, "last word")
				})
			}
			for _, s := range d.starts(t) {
				wantRootDirectory(t, s)
			}
		})
	}
}

// PowerShell 5.1 drops empty arguments when it calls a program, so this script
// reports by itself what it got.
func TestWIN04_PowerShellReportsItsArguments(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const utf8 = importUtility + "[Console]::OutputEncoding = New-Object Text.UTF8Encoding $false\r\n"
	list := newScript(t, d, "list.ps1", utf8+"[Console]::Out.Write((ConvertTo-Json -Compress -InputObject @{args = @($args)}))\r\n")
	named := newScript(t, d, "named.ps1", "") // param must come first, so the common beginning is not used
	if err := os.WriteFile(named, []byte("param([string]$First, [string]$Value, [string]$Last)\r\n"+utf8+
		"[Console]::Out.Write((ConvertTo-Json -Compress -InputObject @{args = @($First, $Value, $Last)}))\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	p := start(t, config(
		scriptOp("list", list, A{"fixed", "{{v}}", "last"}, d.scriptEnv(nil), anyText()),
		scriptOp("named", named, A{"-First", "fixed", "-Value", "{{v}}", "-Last", "last"}, d.scriptEnv(nil), anyText()),
	), options{debug: true})
	for _, id := range []string{"list", "named"} {
		for _, v := range []string{"", "a b", "a;b", "$(1+1)", "*", "日本語", "50%", "a&b", "a|b", "<a>", "a^b!", "'", "$true", "010", "1,2", "a–b"} {
			t.Run(id+"_"+v, func(t *testing.T) {
				wantBody(t, slowGet(t, p, "/"+id+"?v="+pct(v)), mustJSON(M{"args": A{"fixed", v, "last"}}))
			})
		}
	}
}

// WIN-05 with the other half of WIN-06 and API-03: each value is refused or
// runs unchanged as the table of SPEC §4.3 and the published schema say.
func TestWIN05_RefusedValuesNeverReachScripts(t *testing.T) {
	t.Parallel()
	for _, form := range scriptForms {
		if form.id == "cmd_parts" || form.id == "bat_parts" || strings.HasPrefix(form.id, "upper") || strings.HasPrefix(form.id, "mixed") {
			continue // the same constraint; WIN-04 covers these forms
		}
		t.Run(form.id, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			script := newScript(t, d, form.name, form.body)
			p := start(t, config(scriptOps("op", script, d.scriptEnv(M{"stdout": `{"ok":true}`}))...), options{debug: true})
			doc := jsonDoc(t, p.get(t, "/openapi.json").body)
			var accepted [][2]string
			refused := 0
			for _, place := range []string{"head", "inner", "before"} {
				schema := params(t, doc, "/op_"+place)[0].schema
				for _, v := range scriptValues() {
					want := scriptAccepts(filepath.Ext(script), place, v)
					if published := schema.Validate(v) == nil; published != want {
						t.Errorf("%s: the published schema accepts %q = %v, want %v", place, v, published, want)
					}
					if want {
						accepted = append(accepted, [2]string{place, v})
						continue
					}
					refused++
					r := p.get(t, "/op_"+place+"?v="+pct(v))
					if r.status != 400 {
						t.Errorf("%s: %q was not refused", place, v)
					}
					e := wantError(t, r, 400, "INVALID_INPUT")
					wantDetail(t, e, "rule", "not")
					wantDetail(t, e, "field", "v")
				}
			}
			if runs, traces := len(d.starts(t)), d.traces(t); runs != 0 || traces != 0 || refused == 0 {
				t.Fatalf("%d refused values: the script ran %d times and the program %d times, want 0", refused, traces, runs)
			}
			for _, c := range accepted {
				place, v := c[0], c[1]
				arg := map[string]string{"head": v, "inner": "v=" + v, "before": v + ".txt"}[place]
				if arg == "" && form.id == "ps1" {
					continue // dropped by PowerShell on the way to the dummy; see the test above
				}
				if place == "before" && form.id == "ps1" {
					continue // a quarter of the time of this test for the same rule as at the head
				}
				t.Run(place+"_"+v, func(t *testing.T) {
					before := len(d.starts(t))
					wantBody(t, slowGet(t, p, "/op_"+place+"?v="+pct(v)), `{"ok":true}`)
					if n := len(d.starts(t)) - before; n != 1 {
						t.Fatalf("the script called the program %d times, want 1", n)
					}
					wantArgs(t, d, "fixed", arg, "last")
				})
			}
		})
	}
}

// otherProgram is on the PATH of the scripts of WIN-07. No value may run it.
const otherProgram = "naya-other"

// startWithOther serves a batch file as /run?v= and, as /control, one that runs
// otherProgram.
func startWithOther(t *testing.T, body string) (*proc, *dummy) {
	t.Helper()
	d := newDummy(t, "tool")
	placeDummy(t, d.path(otherProgram+".exe"))
	env := d.scriptEnv(M{"stdout": "{}"})
	env["PATH"] = M{"value": pathList(d.dir, systemDir())}
	run := scriptOp("run", newScript(t, d, "run.cmd", body), A{"{{v}}"}, env, anyText())
	control := scriptOp("control", newScript(t, d, "control.cmd", otherProgram+"\r\n"), A{}, env, nil)
	for _, op := range []M{run, control} {
		op["response"] = M{"format": "text", "extract": "{}"}
	}
	return start(t, config(run, control), options{debug: true}), d
}

// wantControl shows that otherProgram would have been found and recorded.
func wantControl(t *testing.T, p *proc, d *dummy) {
	t.Helper()
	wantOK(t, slowGet(t, p, "/control"))
	if s := d.starts(t); !sameText(s[len(s)-1].Exe, d.path(otherProgram+".exe")) {
		t.Errorf("the control did not run %s but %s", otherProgram, s[len(s)-1].Exe)
	}
}

// WIN-07 covers two groups of batch files.
//
//   - TestWIN07_UnquotedArgumentsRunNothingElse: the argument without quotes of
//     the script (%1, %~1, %*) in plain commands, and %1, which still has the
//     quotes of naya, in "if" and "for". What a value turns into is up to the
//     script (SPEC §7.4), but it must not run anything else.
//   - TestWIN07_QuotedArgumentsRunNothingElse: "%~1", as SPEC §7.4 recommends,
//     in "if", "for", blocks and "call". The value must also arrive unchanged.
//
// Not covered are %~1 without quotes in "if", "for" or a block, and "%1", whose
// quotes end those of naya. cmd.exe reads the value as syntax there: on Windows
// Server, "1==1 naya-other" ran the other program in "if %~1==x". WIN-07 asks
// that no accepted value does so, while SPEC §4.3 accepts these values and §7.4
// leaves their use to the author of the script. Until that is decided, no test
// fixes either result.
func TestWIN07_UnquotedArgumentsRunNothingElse(t *testing.T) {
	t.Parallel()
	const other = otherProgram
	scripts := map[string]string{
		"as_given":     "\"%DUMMY_EXE%\" %1\r\n",
		"without":      "\"%DUMMY_EXE%\" %~1\r\n",
		"all":          "\"%DUMMY_EXE%\" %*\r\n",
		"call":         "call \"%DUMMY_EXE%\" %~1\r\n",
		"set":          "set X=%~1\r\n\"%DUMMY_EXE%\" %X%\r\n",
		"set_as_given": "set X=%1\r\n\"%DUMMY_EXE%\" %X%\r\n",
		"delayed":      "setlocal EnableDelayedExpansion\r\nset X=%~1\r\n\"%DUMMY_EXE%\" %~1 !X!\r\n",
		"echo":         "echo %~1 1>&2\r\n\"%DUMMY_EXE%\"\r\n",
		"if_as_given":  "if %1==x echo same 1>&2\r\n\"%DUMMY_EXE%\"\r\n",
		"for_as_given": "for %%i in (%1) do echo item 1>&2\r\n\"%DUMMY_EXE%\"\r\n",
	}
	var values []string
	for _, sep := range []string{" ", ";", ",", "=", "(", ")", ") ", " ( ", ";;", " ; ", "@", ":", "+", "`", "'", "$", "#", "~", "*", "?", "/", "[", "{", "-", "\u00a0", "\u2028", "\u3000", "\uff06", "\uff5c", "\uff1b", "\uff02"} {
		values = append(values, "a"+sep+other, sep+other)
	}
	values = append(values, other, "("+other+")", "a) else ("+other, "a) do "+other+" (", "1==1 "+other, "$("+other+")", "`"+other+"`",
		"call "+other, "a /c "+other, "a cmd /c "+other, ":: "+other, "rem "+other, "a \\"+other+" b")
	for name, body := range scripts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, d := startWithOther(t, body)
			for _, v := range values {
				if !scriptAccepts(".cmd", "head", v) {
					wantError(t, p.get(t, "/run?v="+pct(v)), 400, "INVALID_INPUT") // it starts with "-"
					continue
				}
				r := slowGet(t, p, "/run?v="+pct(v))
				// A batch file may well fail over such a value.
				if r.status != 200 && r.status != 502 {
					t.Errorf("%q: answer %d %s", v, r.status, r.body)
				}
				for _, s := range d.starts(t) {
					if !sameText(s.Exe, d.exe) {
						t.Fatalf("the value %q ran %q (answer %d %s)", v, s.Argv, r.status, r.body)
					}
				}
			}
			if d.traces(t) < len(values)/2 || len(d.starts(t)) == 0 {
				t.Errorf("%d values led to %d runs of the script and %d of the program only", len(values), d.traces(t), len(d.starts(t)))
			}
			wantControl(t, p, d)
		})
	}
}

func TestWIN07_QuotedArgumentsRunNothingElse(t *testing.T) {
	t.Parallel()
	const other = otherProgram
	const run = "\"%DUMMY_EXE%\" \"%~1\"" // each script does this exactly once
	scripts := map[string]string{
		"if":            "if \"%~1\"==\"x\" echo same 1>&2\r\n" + run + "\r\n",
		"if_else":       "if \"%~1\"==\"x\" (" + run + ") else (" + run + ")\r\n",
		"if_else_lines": "if \"%~1\"==\"x\" (\r\n" + run + "\r\n) else (\r\n" + run + "\r\n)\r\n",
		"for":           "for %%i in (\"%~1\") do \"%DUMMY_EXE%\" \"%%~i\"\r\n",
		"for_lines":     "for %%i in (\"%~1\") do (\r\n\"%DUMMY_EXE%\" \"%%~i\"\r\n)\r\n",
		"block":         "( " + run + " )\r\n",
		"block_lines":   "(\r\n" + run + "\r\n)\r\n",
		"block_skipped": "if 1==2 ( echo \"%~1\" )\r\n" + run + "\r\n",
		"block_true":    "if 1==1 ( " + run + " )\r\n",
		"call":          "call " + run + "\r\n",
		"call_label":    "call :sub \"%~1\"\r\nexit /b\r\n:sub\r\n" + run + "\r\nexit /b\r\n",
		"call_in_block": "if 1==1 (\r\ncall " + run + "\r\n)\r\n",
	}
	values := []string{
		"x", "1==1 " + other, "1==1 " + other + " ", "not 1==2 " + other, "a neq b " + other, " neq 1 " + other,
		"==1 (echo no) else " + other, "a) else " + other, ") else " + other, "a) else (" + other, "a) do " + other + " (", ") do " + other + " (",
		"a) " + other, ") " + other, "a)", ")", "(", "f(x)", "(" + other + ")", other, "a b", "a,b;c=d",
	}
	for name, body := range scripts {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p, d := startWithOther(t, body)
			for _, v := range values {
				before := len(d.starts(t))
				r := slowGet(t, p, "/run?v="+pct(v))
				if r.status != 200 {
					t.Errorf("%q: answer %d %s, want 200", v, r.status, r.body)
				}
				runs := d.starts(t)[before:]
				for _, s := range runs {
					if !sameText(s.Exe, d.exe) {
						t.Fatalf("the value %q ran %q", v, s.Argv)
					}
				}
				if len(runs) != 1 || !slices.Equal(runs[0].Argv[1:], []string{v}) {
					t.Errorf("%q: the program ran as %+v, want once with the value", v, runs)
				}
			}
			wantControl(t, p, d)
		})
	}
}

// A value joined to the name of a parameter stays one string, and the argument
// after it stays what it is.
func TestWIN04_PowerShellJoinedParameter(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	var ops []M
	for kind, declared := range map[string]string{"untyped": "$Id", "string": "[string]$Id"} {
		script := d.path(kind + ".ps1") // param must come first, so newScript does not fit
		if err := os.WriteFile(script, []byte("param("+declared+", $Next)\r\n"+
			"[Console]::Out.Write($Id.GetType().Name + '<' + $Id + '> ' + $Next.GetType().Name + '<' + $Next + '> ' + $args.Count)\r\nexit 0\r\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		for form, next := range map[string]A{"named": {"-Next", "the next"}, "plain": {"the next"}} {
			op := scriptOp(kind+"_"+form, script, append(A{"-Id:{{v}}"}, next...), d.scriptEnv(nil), M{"v": str("^.+$")})
			op["response"] = M{"format": "text", "extract": "{out: .}"}
			ops = append(ops, op)
		}
	}
	p := start(t, config(ops...), options{debug: true})
	for _, op := range ops {
		id := op["id"].(string)
		for _, v := range []string{"$true", "a b", "a,b"} {
			t.Run(id+"_"+v, func(t *testing.T) {
				wantBody(t, slowGet(t, p, "/"+id+"?v="+pct(v)), mustJSON(M{"out": "String<" + v + "> String<the next> 0"}))
			})
		}
	}
}

func TestWIN10_ScriptExitCodeAndEncoding(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	const text = `{"v":"日本語 é"}`
	shiftJIS := []byte("{\"v\":\"\x93\xfa\x96\x7b\"}")
	raw := M{"stdout_b64": base64.StdEncoding.EncodeToString(shiftJIS)}
	const write = "$b = [Convert]::FromBase64String('BASE64')\r\n$s = [Console]::OpenStandardOutput()\r\n$s.Write($b, 0, $b.Length)\r\n$s.Flush()\r\n"
	const utf8 = importUtility + "[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false\r\n"
	type script struct {
		name, body string
		b          M
		code       string // 3, an error code, or empty for success with text
	}
	scripts := map[string]script{
		"cmd_3":         {"exit3.cmd", forwardBatch + "exit /b 3\r\n", M{"stdout": text}, "3"},
		"cmd_3_plain":   {"exit3plain.cmd", forwardBatch + "exit 3\r\n", M{"stdout": text}, "3"},
		"cmd_3_program": {"program.cmd", forwardBatch, M{"stdout": text, "exit": 3}, "3"},
		"bat_3":         {"exit3.bat", forwardBatch + "exit /b 3\r\n", M{"stdout": text}, "3"},
		"ps1_3":         {"exit3.ps1", "& $env:DUMMY_EXE\r\nexit 3\r\n", M{"stdout": "{}"}, "3"},
		"ps1_3_program": {"program.ps1", forwardPS, M{"stdout": "{}", "exit": 3}, "3"},
		"cmd_sjis":      {"sjis.cmd", forwardBatch, raw, "EXTRACTION_FAILED"},
		"bat_sjis":      {"sjis.bat", forwardBatch, raw, "EXTRACTION_FAILED"},
		"ps1_sjis":      {"sjis.ps1", strings.Replace(write, "BASE64", raw["stdout_b64"].(string), 1), nil, "EXTRACTION_FAILED"},
		"cmd_utf8":      {"utf8.cmd", forwardBatch, M{"stdout": text}, ""},
		"bat_utf8":      {"utf8.bat", forwardBatch, M{"stdout": text}, ""},
		"cmd_utf8_echo": {"echo.cmd", "chcp 65001 >nul\r\necho " + text + "\r\n", nil, ""},
		"ps1_utf8":      {"utf8.ps1", utf8 + "Write-Output '" + text + "'\r\n", nil, ""},
		"ps1_utf8_out":  {"out.ps1", utf8 + "[Console]::Out.Write('" + text + "')\r\n", nil, ""},
	}
	var ops []M
	for id, s := range scripts {
		for _, format := range []string{"json", "text"} {
			op := scriptOp(id+"_"+format, newScript(t, d, s.name, s.body), A{}, d.scriptEnv(s.b), nil)
			if format == "text" {
				op["response"] = M{"format": "text", "extract": "{t: sub(\"[\\r\\n]+$\"; \"\")}"}
			}
			ops = append(ops, op)
		}
	}
	p := start(t, config(ops...), options{debug: true})
	for id, s := range scripts {
		for _, format := range []string{"json", "text"} {
			t.Run(id+"_"+format, func(t *testing.T) {
				r := slowGet(t, p, "/"+id+"_"+format)
				switch {
				case s.code == "3":
					wantDetail(t, wantError(t, r, 502, "EXECUTION_FAILED"), "exit_code", "3")
				case s.code != "":
					wantError(t, r, 502, s.code)
				case format == "json":
					wantBody(t, r, text)
				default:
					wantBody(t, r, mustJSON(M{"t": text}))
				}
			})
		}
	}
}

// SPEC §7.4: how the system's own interpreters are started. The options are
// taken from the command line, because their effect would need changes to the
// registry or to the profile of the user.
func TestWIN04_Interpreters(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	// Programs with the names of the interpreters come first in PATH, and
	// ComSpec names one of them.
	fakes := d.path("fakes")
	if err := os.Mkdir(fakes, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"cmd.exe", "powershell.exe", "pwsh.exe"} {
		placeDummy(t, filepath.Join(fakes, name))
	}
	batch := newScript(t, d, "host.cmd", "set \"HOST_LINE=%CMDCMDLINE%\"\r\n\"%DUMMY_EXE%\" \"!OS!\"\r\n")
	shell := newScript(t, d, "host.ps1", "$env:HOST_LINE = [Environment]::CommandLine\r\n$env:HOST_VERSION = \"$($PSVersionTable.PSVersion.Major).$($PSVersionTable.PSVersion.Minor)\"\r\n"+
		"$env:HOST_POLICY = \"$(Get-ExecutionPolicy -Scope Process)\"\r\n& $env:DUMMY_EXE\r\n")
	p := start(t, config(
		scriptOp("batch", batch, A{"x"}, d.scriptEnv(M{"stdout": "{}"}), nil), scriptOp("shell", shell, A{"x"}, d.scriptEnv(M{"stdout": "{}"}), nil),
	), options{debug: true, env: map[string]string{"PATH": pathList(fakes, systemDir(), systemRoot()), "ComSpec": filepath.Join(fakes, "cmd.exe")}})
	host := func(t *testing.T, id, exe string) (s event, before string) {
		t.Helper()
		n := len(d.starts(t))
		wantOK(t, slowGet(t, p, "/"+id))
		starts := d.starts(t)[n:]
		if len(starts) != 1 || !sameText(starts[0].Exe, d.exe) {
			t.Fatalf("these programs ran, want only %s: %+v", d.exe, starts)
		}
		s = starts[0]
		if !sameText(s.Parent, exe) {
			t.Errorf("the script was run by %s, want %s", s.Parent, exe)
		}
		lines := envValues(s.Env, "HOST_LINE")
		if len(lines) != 1 {
			t.Fatalf("no command line was recorded: %q", s.Env)
		}
		t.Logf("command line: %s", lines[0])
		before, _, ok := strings.Cut(strings.ToLower(lines[0]), map[string]string{"batch": "/c", "shell": "-file"}[id])
		if !ok {
			t.Fatalf("the command line does not name a script: %s", lines[0])
		}
		return s, before
	}
	t.Run("batch", func(t *testing.T) {
		s, before := host(t, "batch", systemDir("cmd.exe"))
		if !regexp.MustCompile(`/d\b`).MatchString(before) {
			t.Errorf("AutoRun is not disabled: %s", before)
		}
		if !strings.Contains(before, "/v:off") {
			t.Errorf("delayed expansion is not disabled: %s", before)
		}
		if got := s.Argv[1:]; !slices.Equal(got, []string{"!OS!"}) {
			t.Errorf("a fixed text with ! arrived as %q", got)
		}
	})
	t.Run("shell", func(t *testing.T) {
		s, before := host(t, "shell", systemDir("WindowsPowerShell", "v1.0", "powershell.exe"))
		for name, option := range map[string]string{"-noprofile": `\s[-/]nop[a-z]*`, "-noninteractive": `\s[-/]noni[a-z]*`} {
			if !regexp.MustCompile(option).MatchString(before) {
				t.Errorf("%s is missing: %s", name, before)
			}
		}
		if strings.Contains(before, "executionpolicy") || regexp.MustCompile(`\s[-/]ex?p?\b`).MatchString(before) {
			t.Errorf("the execution policy is changed: %s", before)
		}
		for name, want := range map[string]string{"HOST_VERSION": "5.1", "HOST_POLICY": "Undefined"} {
			if got := envValues(s.Env, name); !slices.Equal(got, []string{want}) {
				t.Errorf("%s = %q, want %s", name, got, want)
			}
		}
	})
}

// SPEC §7.3 and §7.4: scripts are found by name as well, with their extension,
// and may be in a directory with characters that are special elsewhere.
func TestWIN04_ScriptLocations(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	var ops []M
	want := M{}
	add := func(id, command, path string) {
		ops = append(ops, scriptOp(id, command, A{"{{v}}", "last"}, d.scriptEnv(M{"stdout": "{}"}), anyText()))
		want[id] = path
	}
	for ext, body := range map[string]string{".cmd": forwardBatch, ".bat": forwardBatch, ".ps1": forwardPS} {
		kind := ext[1:]
		add(kind+"_by_name", "naya-script"+ext, newScript(t, d, "naya-script"+ext, body))
		for id, dir := range map[string]string{"spaces": "a b  c", "signs": "a (1);x,y=z'$@#~+", "japanese": "日本語"} {
			path := newScript(t, d, filepath.Join(dir, "the script"+ext), body)
			add(kind+"_"+id, path, path)
		}
	}
	// The table of SPEC §7.4 restricts only the paths of batch files.
	for id, dir := range map[string]string{"and": "a&b", "percent": "50%", "others": "a^b!c"} {
		path := newScript(t, d, filepath.Join(dir, "x.ps1"), forwardPS)
		add("ps1_"+id, path, path)
	}
	p := start(t, config(ops...), options{debug: true, env: map[string]string{"PATH": pathList(d.dir, systemDir())}})
	record := p.startup(t)
	if !slices.ContainsFunc(names(record), func(k string) bool { return sameText(mustJSON(record[k]), mustJSON(want)) }) {
		t.Errorf("startup record %s lacks the paths of the scripts %s", mustJSON(record), mustJSON(want))
	}
	for _, id := range names(want) {
		t.Run(id, func(t *testing.T) {
			wantOK(t, slowGet(t, p, "/"+id+"?v="+pct("a b;c")))
			wantArgs(t, d, "a b;c", "last")
		})
	}
}

// SPEC §7.3 applies to scripts as well: no input, no console of naya, and a
// job of their own.
func TestCLI09_ScriptsHaveNoInput(t *testing.T) {
	t.Parallel()
	for ext, body := range map[string]string{".cmd": "set /p X=\r\n" + forwardBatch, ".ps1": "$null = [Console]::In.ReadToEnd()\r\n" + forwardPS} {
		t.Run(ext, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			p := start(t, config(scriptOp("run", newScript(t, d, "input"+ext, body), A{"x"}, d.scriptEnv(M{"read_stdin": true, "stdout": "{}"}), nil)), options{debug: true})
			wantOK(t, slowGet(t, p, "/run"))
			if in := d.events(t, "stdin"); len(in) != 1 || in[0].Bytes != 0 {
				t.Errorf("stdin events = %+v, want EOF without data", in)
			}
			s := d.only(t)
			wantOwnGroup(t, p, s)
			wantOwnConsole(t, p, s)
		})
	}
}

// SPEC §4.3 allows values of any length, but cmd.exe does not take more than
// 8191 characters. Such a value must not arrive in parts.
func TestWIN04_LongValueIsNotCut(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(scriptOp("run", newScript(t, d, "long.cmd", forwardBatch), A{"{{v}}", "last"}, d.scriptEnv(M{"stdout": "{}"}), anyText())), options{debug: true})
	for _, n := range []int{4000, 7500, 8100, 8191, 8192, 9000, 16000} {
		v := strings.Repeat("v", n-1) + "w"
		before := len(d.starts(t))
		r := slowGet(t, p, "/run?v="+v)
		runs := d.starts(t)[before:]
		if r.status == 200 || n <= 4000 {
			wantOK(t, r)
		} else {
			t.Logf("%d characters: %d %s", n, r.status, r.body)
		}
		for _, s := range runs {
			if got := s.Argv[1:]; !slices.Equal(got, []string{v, "last"}) {
				t.Errorf("%d characters arrived as %d arguments, %s", n, len(got), clip(strings.Join(got, " | ")))
			}
		}
		if r.status == 200 && len(runs) != 1 {
			t.Errorf("%d characters: success, but the program ran %d times", n, len(runs))
		}
	}
}
