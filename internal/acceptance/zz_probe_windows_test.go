package acceptance

import (
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"
)

// TEMPORARY: this file measures how scripts treat accepted values and fixed
// arguments, to support a decision about SPEC §4.3 and §7.4. It asserts
// nothing and is to be deleted after one CI run. Look for lines with PROBE.

const probeOther = "naya-other.exe" // running it is what a value must not achieve

type prober struct {
	t     *testing.T
	d     *dummy
	other string
}

func newProber(t *testing.T) *prober {
	d := newDummy(t, "tool")
	other := d.path(probeOther)
	placeDummy(t, other)
	return &prober{t, d, other}
}

// short makes paths readable.
func (b *prober) short(s string) string {
	return strings.NewReplacer(b.other, "<OTHER>", b.d.exe, "<TOOL>", b.d.dir, "<DIR>").Replace(s)
}

func (b *prober) op(id, script string, args A, in M) M {
	op := scriptOp(id, script, args, b.d.scriptEnv(M{"echo": true}), in)
	op["response"] = M{"format": "text", "extract": "{out: .}"}
	return op
}

// start returns nil if naya does not start, and logs why.
func (b *prober) start(label string, ops ...M) *proc {
	text, port := prepare(b.t, config(ops...))
	p := launch(b.t, text, port, options{debug: true})
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if !p.running() {
			b.t.Logf("PROBE %s START-REFUSED exit=%d stderr=%q", label, p.cmd.ProcessState.ExitCode(), b.short(p.stderr.String()))
			return nil
		}
		if p.accepts() {
			return p
		}
	}
	b.t.Logf("PROBE %s START-TIMEOUT stderr=%q", label, b.short(p.stderr.String()))
	return nil
}

// run calls one operation and logs everything that can be seen of it.
func (b *prober) run(p *proc, label, target, value string) {
	b.t.Helper()
	before, traces := len(b.d.starts(b.t)), b.d.traces(b.t)
	r, err := p.send(request{target: target, timeout: 70 * time.Second})
	if err != nil {
		b.t.Logf("PROBE %s value=%q NO-ANSWER %v", label, b.short(value), err)
		return
	}
	other, calls := 0, []string{}
	for _, s := range b.d.starts(b.t)[before:] {
		name := "tool"
		if !sameText(s.Exe, b.d.exe) {
			other++
			name = "OTHER"
		}
		calls = append(calls, name+mustJSON(s.Argv[1:]))
	}
	verdict := "other=no "
	if other > 0 {
		verdict = "other=RAN"
	}
	// What the script wrote to stderr is in the log only.
	var logged []string
	if id := r.header.Get("X-Request-Id"); r.status != 200 && r.status != 400 && id != "" {
		for deadline := time.Now().Add(2 * time.Second); len(logged) == 0 && time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			for line := range strings.Lines(p.stderr.String()) {
				if strings.Contains(line, id) {
					logged = append(logged, line)
				}
			}
		}
	}
	answer := strings.ReplaceAll(string(r.body), `\\`, `\`)
	var text struct{ Out *string }
	if json.Unmarshal(r.body, &text) == nil && text.Out != nil {
		answer = strings.NewReplacer("\r", `\r`, "\n", `\n`).Replace(*text.Out)
	}
	b.t.Logf("PROBE %s %s value=%q status=%d script-runs=%d calls=%s answer=%s log=%q took=%v", label, verdict, b.short(value), r.status,
		b.d.traces(b.t)-traces, b.short(strings.ReplaceAll(strings.Join(calls, " "), `\\`, `\`)), b.short(answer),
		b.short(strings.ReplaceAll(strings.Join(logged, ""), `\\`, `\`)), r.took.Round(time.Millisecond))
}

func TestProbeBatch(t *testing.T) {
	t.Parallel()
	const end = "\r\necho end\r\nexit /b 0\r\n"
	scripts := map[string]string{
		"control": "%~1", // shows that OTHER is noticed when it runs

		// Without the quotes of the argument.
		"if_bare":          "if %~1==x echo y",
		"for_bare":         "for %%i in (%~1) do echo item %%i",
		"block_bare":       "( echo %~1 )",
		"block_lines_bare": "(\r\necho %~1\r\n)",
		"if_true_bare":     "if 1==1 ( echo %~1 )",
		"if_false_bare":    "if 1==2 ( echo %~1 )",
		"if_lines_bare":    "if 1==2 (\r\necho %~1\r\n)",

		// Quoted by the script, as SPEC §7.4 recommends.
		"if_quoted":    "if \"%~1\"==\"x\" (echo same) else (echo different)",
		"for_quoted":   "for %%i in (\"%~1\") do echo item %%~i",
		"block_quoted": "if 1==2 ( echo \"%~1\" )",

		// With the quotes of the argument left in place.
		"if_given":    "if %1==x echo y",
		"for_given":   "for %%i in (%1) do echo item %%i",
		"block_given": "if 1==2 ( echo %1 )",

		// With quotes around those that are there already.
		"if_twice":    "if \"%1\"==\"x\" echo y",
		"for_twice":   "for %%i in (\"%1\") do echo item %%i",
		"block_twice": "if 1==2 ( echo \"%1\" )",
	}
	for _, name := range names(scripts) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			b := newProber(t)
			values := []string{
				"x", "1==1 " + b.other, "1==1 " + b.other + " ", "not 1==2 " + b.other, "a neq b " + b.other, " neq 1 " + b.other,
				"==1 (echo no) else " + b.other, "a) do " + b.other + " (", ") do " + b.other + " (",
				"a) else " + b.other, "a) else (" + b.other, "a) " + b.other, "a)", ")", "f(x)", "(", "a b", "a,b;c=d",
			}
			if name == "control" {
				values = []string{b.other}
			}
			p := b.start("a "+name, b.op("run", newScript(t, b.d, "probe.cmd", scripts[name]+end), A{"{{v}}"}, anyText()))
			if p == nil {
				return
			}
			for _, v := range values {
				b.run(p, "a "+name, "/run?v="+pct(v), v)
			}
		})
	}
}

func TestProbePowerShell(t *testing.T) {
	t.Parallel()
	// Only .NET and the language itself: commands from modules take long to load.
	const report = "[IO.File]::AppendAllText($env:SCRIPT_TRACE, \"started`r`n\")\r\n" +
		"function T($v) {\r\n  if ($null -eq $v) { return 'null' }\r\n" +
		"  if ($v -is [array]) { $s = ''; foreach ($e in $v) { $s += (T $e) + ';' }; return $v.GetType().Name + '{' + $s + '}' }\r\n" +
		"  return $v.GetType().Name + '<' + $v + '>'\r\n}\r\n" +
		"[Console]::Out.Write('Id=' + (T $Id) + ' bound=' + $PSBoundParameters.ContainsKey('Id') + ' Next=' + (T $Next) + ' args=' + (T $args))\r\nexit 0\r\n"
	forms := map[string]A{
		"joined_then_named": {"-Id:{{v}}", "-Next", "N"}, "joined_then_plain": {"-Id:{{v}}", "tail"}, "joined_last": {"-Id:{{v}}"},
		"separate_then_named": {"-Id", "{{v}}", "-Next", "N"}, "separate_then_plain": {"-Id", "{{v}}", "tail"},
	}
	values := []string{"a", "", "$true", "$false", "a b", "a,b", "@x", "$x", "@(1)", "{a}", "$(1+1)", "010", "'a'", "a;b", "-Next", ":x"}
	for kind, declared := range map[string]string{"untyped": "$Id", "string": "[string]$Id", "strings": "[string[]]$Id", "switch": "[switch]$Id"} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			b := newProber(t)
			script := b.d.path("probe.ps1") // param must come first, so newScript does not fit
			if err := os.WriteFile(script, []byte("param("+declared+", $Next)\r\n"+report), 0o600); err != nil {
				t.Fatal(err)
			}
			var ops []M
			for _, form := range names(forms) {
				ops = append(ops, b.op(form, script, forms[form], anyText()))
			}
			p := b.start("b "+kind, ops...)
			if p == nil {
				return
			}
			for _, form := range names(forms) {
				if kind == "switch" && strings.HasPrefix(form, "separate") {
					continue // a switch takes no separate value
				}
				for _, v := range values {
					b.run(p, "b "+kind+" "+form, "/"+form+"?v="+pct(v), v)
				}
			}
		})
	}
}

func TestProbeFixedArguments(t *testing.T) {
	t.Parallel()
	bodies := map[string]string{".cmd": forwardBatch, ".ps1": forwardPS}
	for _, ext := range names(bodies) {
		t.Run(ext, func(t *testing.T) {
			t.Parallel()
			b := newProber(t)
			script := newScript(t, b.d, "probe"+ext, bodies[ext])
			fixed := []string{"a b", "a\tb", "\ta", "a\t", "a\nb", "a\rb", "a\r\nb", "\na", "a\n", "a\n" + b.other, "a\r\n" + b.other + "\r\n"}
			for i, v := range fixed {
				label := fmt.Sprintf("c %s #%d", ext, i)
				// Each has a naya of its own, as the configuration may be refused.
				p := b.start(fmt.Sprintf("%s value=%q", label, b.short(v)), b.op("run", script, slices.Concat(A{"first"}, A{v, "last"}), nil))
				if p != nil {
					b.run(p, label, "/run", v)
				}
			}
		})
	}
}
