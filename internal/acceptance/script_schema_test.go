package acceptance

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The constraints of SPEC §4.3 for scripts depend on the extension of
// `command` only, so everything in this file holds on every system. The tests
// in scripts_windows_test.go compare them with what naya serves.

var (
	batchCommands      = []string{"tool.cmd", "tool.bat", "tool.CMD", "tool.Bat"}
	powerShellCommands = []string{"tool.ps1", "tool.PS1"}
	otherCommands      = []string{"tool", "tool.exe", "tool.cmd.exe", "tool.ps1x", "cmd", "toolcmd"}
)

// scriptOps has one operation for each place of a value: at the head of an
// argument, after fixed text, and before fixed text.
func scriptOps(prefix, command string, env M) []M {
	var ops []M
	for place, arg := range map[string]string{"head": "{{v}}", "inner": "v={{v}}", "before": "{{v}}.txt"} {
		id := prefix + "_" + place
		ops = append(ops, cliOp(id, "/"+id, command, A{"fixed", arg, "last"}, env, M{"v": str("^.*$")}))
	}
	return ops
}

// scriptAccepts is the table of SPEC §4.3, for a place of scriptOps.
func scriptAccepts(extension, place, v string) bool {
	dashes := []string{"-"}
	banned := ""
	switch strings.ToLower(extension) {
	case ".cmd", ".bat":
		banned = `"%!^&|<>`
	case ".ps1":
		banned = `"`
		dashes = []string{"-", "\u2013", "\u2014", "\u2015"}
	}
	if banned != "" && (strings.ContainsAny(v, banned) || strings.HasSuffix(v, `\`)) {
		return false
	}
	return place == "inner" || !slices.ContainsFunc(dashes, func(d string) bool { return strings.HasPrefix(v, d) })
}

// scriptValues are refused by one of the rules, or look like such values.
func scriptValues() []string {
	var out []string
	for _, c := range `"%!^&|<>` {
		out = append(out, string(c), "a"+string(c)+"b", string(c)+"b", "a"+string(c))
	}
	out = append(out, `\`, `a\`, `a\\`, `a b\`, `\\`, `a"\`, `%PATH%`, `!x!`, `"a"`, "a\u3042&",
		"-x", "--", "\u2013x", "\u2014x", "\u2015x", "\u2013", "a\u2013x", "x-", "-\u2013",
		// Accepted in all places.
		"", "a", `\a`, `a\b`, `a\ `, `C:\a\b`, "a'b", "a`b", "a;b", "a,b", "a=b", "(a)", "a b", " a", "a ", "*", "?", "$(a)", "@a", "#", "~", "/?", "+a", "{a}", "[a]",
		"\u2010x", "\u2011x", "\u2012x", "\u2212x", "\uff0dx", // dashes that are not in the table
		"\uff02", "\uff05", "\uff01", "\uff3e", "\uff06", "\uff5c", "\uff1c", "\uff1e", "a\uff3c", // full-width forms
		"\u201ca\u201d", "\u65e5\u672c\u8a9e", "\U0001f600")
	return out
}

func TestWIN06_ScriptConstraintsArePublished(t *testing.T) {
	t.Parallel()
	for _, command := range slices.Concat(batchCommands, powerShellCommands, otherCommands) {
		t.Run(command, func(t *testing.T) {
			t.Parallel()
			ext := ""
			if i := strings.LastIndexByte(command, '.'); i >= 0 {
				ext = command[i:]
			}
			ops := scriptOps("op", command, nil)
			code, out, errOut := runCLI(t, nil, "openapi", "-c", writeConfig(t, toYAML(t, config(ops...))))
			if code != 0 {
				t.Fatalf("naya openapi: exit code = %d, want 0\n%s", code, errOut)
			}
			doc := jsonDoc(t, []byte(out))
			for _, place := range []string{"head", "inner", "before"} {
				ps := params(t, doc, "/op_"+place)
				if len(ps) != 1 {
					t.Fatalf("%d parameters, want 1", len(ps))
				}
				for _, v := range scriptValues() {
					err := ps[0].schema.Validate(v)
					if want := scriptAccepts(ext, place, v); (err == nil) != want {
						t.Errorf("%s: the published schema accepts %q = %v, want %v (%v)", place, v, err == nil, want, err)
					}
				}
			}
			mustNotContain(t, "the document", out, "tool") // SPEC §12
		})
	}
}

// SPEC §4.3: the values of enum and const must satisfy the added constraints.
func TestWIN06_FixedValuesMustFitScripts(t *testing.T) {
	t.Parallel()
	cases := map[string][]string{".cmd": {"50%", "a&b", `a\`, `"`, "a!", "a^", "a|b", "<", ">"}, ".bat": {"50%", `a\`}, ".ps1": {`a"b`, `a\`, "\u2013x"}}
	for ext, values := range cases {
		for i, v := range values {
			for _, keyword := range []string{"enum", "const"} {
				t.Run(fmt.Sprintf("%s_%s_%d", keyword, ext, i), func(t *testing.T) {
					t.Parallel()
					check := func(command, v string) (int, string) {
						s := M{"type": "string", "enum": A{"a", v}}
						if keyword == "const" {
							s = M{"type": "string", "const": v, "pattern": "^.*$", "maxLength": 9}
						}
						c := config(cliOp("op", "/op", command, A{"{{v}}"}, nil, M{"v": s}))
						code, out, errOut := runCLI(t, nil, "validate", "-c", writeConfig(t, toYAML(t, c)))
						return code, out + errOut
					}
					if code, out := check("tool.exe", v); code != 0 {
						t.Errorf("%q for an .exe file: exit code = %d, want 0\n%s", v, code, out)
					}
					if code, out := check("tool"+ext, "b"); code != 0 {
						t.Errorf("a harmless value: exit code = %d, want 0\n%s", code, out)
					}
					code, out := check("tool"+ext, v)
					if code != 1 || !strings.Contains(out, keyword) {
						t.Errorf("%q: exit code = %d, want 1 and an error about %s\n%s", v, code, keyword, out)
					}
				})
			}
		}
	}
}

// validateArgs runs `naya validate` for an operation with these arguments. The
// configuration is JSON, which is YAML too and keeps every character as it is.
func validateArgs(t *testing.T, command string, args A, in M) (cfg M, code int, out string) {
	t.Helper()
	cfg = config(cliOp("run_script", "/run", command, args, nil, in))
	code, stdout, stderr := runCLI(t, nil, "validate", "-c", writeConfig(t, mustJSON(cfg)))
	return cfg, code, stdout + stderr
}

func wantArgsRefused(t *testing.T, command string, args A, in M) {
	t.Helper()
	cfg, code, out := validateArgs(t, command, args, in)
	if code != 1 {
		t.Errorf("%s %s: exit code = %d, want 1\n%s", command, mustJSON(args), code, out)
		return
	}
	wantLocated(t, cfg, out, 0, []string{"args"})
}

func wantArgsValid(t *testing.T, command string, args A, in M) {
	t.Helper()
	if _, code, out := validateArgs(t, command, args, in); code != 0 {
		t.Errorf("%s %s: exit code = %d, want 0\n%s", command, mustJSON(args), code, out)
	}
}

// PowerShell takes the argument after one like "-Id:" as the value of Id. If an
// input can turn an argument into that form, it changes how many arguments the
// script gets (SPEC §7.3, §7.4, INV-003).
func TestWIN09_InputCannotTakeTheNextPowerShellArgument(t *testing.T) {
	t.Parallel()
	text := func(pattern string, minLength int) M {
		return M{"type": "string", "pattern": pattern, "minLength": minLength, "maxLength": 64}
	}
	enum := func(values ...any) M { return M{"type": "string", "enum": A(values)} }
	cases := []struct {
		name, arg string
		v         M
		ok        bool
	}{
		{"value_any", "-Id:{{v}}", str("^.*$"), false},
		{"value_letters_or_empty", "-Id:{{v}}", str("^[a-z]*$"), false},
		{"value_enum_with_empty", "-Id:{{v}}", enum("a", ""), false},
		{"value_min_length", "-Id:{{v}}", text("^.*$", 1), true},
		{"value_pattern", "-Id:{{v}}", str("^.+$"), true},
		{"value_letters", "-Id:{{v}}", str("^[a-z]+$"), true},
		{"value_enum", "-Id:{{v}}", enum("a", "b"), true},
		{"value_integer", "-Id:{{v}}", M{"type": "integer", "minimum": 0, "maximum": 9}, true},
		{"value_then_text", "-Id:{{v}}.txt", str("^.*$"), true},
		{"colon_after_name", "-{{v}}:", str("^[a-z]+$"), false},
		{"colon_after_any", "-{{v}}:", str("^.*$"), false},
		{"two_dashes", "--Id:{{v}}", str("^[a-z]*$"), false},
		{"empty_before_name", "{{v}}-Id:", str("^[a-z]*$"), false},
		{"name_any", "-{{v}}", str("^.*$"), false},
		{"name_any_not_empty", "-{{v}}", text("^.*$", 1), false},
		{"name_colon_in_class", "-{{v}}", str("^[a-z:]+$"), false},
		{"name_enum_with_colon", "-{{v}}", enum("b", "a:"), false},
		{"name_end_any", "-Id{{v}}", str("^.*$"), false},
		{"name_letters", "-{{v}}", str("^[a-z]+$"), true},
		{"name_enum", "-{{v}}", enum("a", "b"), true},
		{"no_dash", "Id:{{v}}", str("^.*$"), true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			in := M{"v": c.v}
			for _, command := range powerShellCommands {
				// PowerShell reads the other dashes of SPEC §4.3 as "-".
				for _, dash := range []string{"-", "\u2013", "\u2014", "\u2015"} {
					args := A{"first", strings.Replace(c.arg, "-", dash, 1), "last"}
					if c.ok {
						wantArgsValid(t, command, args, in)
					} else {
						wantArgsRefused(t, command, args, in)
					}
				}
			}
			for _, command := range otherCommands {
				wantArgsValid(t, command, A{"first", c.arg, "last"}, in)
			}
		})
	}
	t.Run("two_values", func(t *testing.T) {
		t.Parallel()
		args := A{"-Id:{{v}}{{w}}", "last"}
		wantArgsRefused(t, "tool.ps1", args, M{"v": str("^[a-z]*$"), "w": str("^[a-z]*$")})
		wantArgsValid(t, "tool.exe", args, M{"v": str("^[a-z]*$"), "w": str("^[a-z]*$")})
	})
	// A fixed "-Path:" takes the next argument too. SPEC §7.4 refuses arguments
	// that can have this form and lets the check err on the safe side.
	t.Run("fixed", func(t *testing.T) {
		t.Parallel()
		others := slices.Concat(batchCommands, otherCommands)
		for _, dash := range []string{"-", "\u2013", "\u2014", "\u2015"} {
			for _, arg := range []any{dash + "Path:", M{"literal": dash + "Path:"}} {
				for _, command := range powerShellCommands {
					wantArgsRefused(t, command, A{"first", arg, "last"}, M{})
				}
				for _, command := range others {
					wantArgsValid(t, command, A{"first", arg, "last"}, M{})
				}
			}
			for _, text := range []string{dash + "Path", dash + "Path:value"} {
				for _, arg := range []any{text, M{"literal": text}} {
					for _, command := range slices.Concat(powerShellCommands, others) {
						wantArgsValid(t, command, A{"first", arg, "last"}, M{})
					}
				}
			}
		}
		for _, command := range slices.Concat(powerShellCommands, others) {
			wantArgsValid(t, command, A{"first", "Path:", M{"literal": "Path:"}, "last"}, M{})
			wantArgsValid(t, command, A{"-Id", "{{v}}", "last"}, M{"v": str("^.*$")})
		}
	})
}

// cmd.exe ends the command at a line feed and drops a carriage return, so the
// arguments of SPEC §7.3 would not arrive as they are written.
func TestWIN09_LineBreaksInFixedArguments(t *testing.T) {
	t.Parallel()
	in := M{"v": str("^[a-z]+$")}
	for name, br := range map[string]string{"lf": "\n", "cr": "\r", "crlf": "\r\n", "tab": "\t"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			for _, arg := range []any{"a" + br + "b", br + "a", "a" + br, br, M{"literal": "{{a}}" + br + "b"}, "a" + br + "{{v}}", "{{v}}" + br + "b", "{{v}}" + br} {
				args, inputs := A{"first", arg, "last"}, M{}
				if s, ok := arg.(string); ok && strings.Contains(s, "{{v}}") {
					inputs = in
				}
				for _, command := range batchCommands {
					if name == "tab" {
						wantArgsValid(t, command, args, inputs)
					} else {
						wantArgsRefused(t, command, args, inputs)
					}
				}
				for _, command := range []string{"tool.ps1", "tool.exe", "tool"} {
					wantArgsValid(t, command, args, inputs)
				}
			}
		})
	}
}

// SPEC §7.4: the rules for fixed arguments hold for the fixed parts of an
// argument with placeholders too.
func TestWIN09_FixedPartsAroundPlaceholders(t *testing.T) {
	t.Parallel()
	letters := str("^[a-z]+$")
	in := M{"v": letters, "w": letters}
	for kind, c := range map[string]struct {
		commands   []string
		bad, clean string
	}{
		"batch":      {batchCommands, `"%!^&|<>`, `;,=()'@$ ` + "`"},
		"powershell": {powerShellCommands, `"`, `%!^&|<>;,=()'@$ ` + "`"},
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			try := func(chars string, want func(*testing.T, string, A, M)) {
				for _, ch := range chars {
					s := string(ch)
					for _, arg := range []string{s + "{{v}}", "a" + s + "{{v}}", "{{v}}" + s, "{{v}}" + s + "b", "{{v}}" + s + "{{w}}"} {
						inputs := M{"v": letters}
						if strings.Contains(arg, "{{w}}") {
							inputs = in
						}
						want(t, c.commands[0], A{"first", arg, "last"}, inputs)
						wantArgsValid(t, "tool.exe", A{"first", arg, "last"}, inputs)
					}
				}
			}
			try(c.bad, wantArgsRefused)
			try(c.clean, wantArgsValid)
			for _, command := range c.commands[1:] {
				wantArgsRefused(t, command, A{"first", `a"{{v}}`, "last"}, M{"v": letters})
			}
		})
	}
}

// SPEC §7.4: no input may make an argument of a script end with a backslash or,
// for PowerShell, turn it into "--%".
func TestWIN09_ArgumentsThatCanExpandToForbiddenOnes(t *testing.T) {
	t.Parallel()
	letters, optional := str("^[a-z]+$"), str("^[a-z]*$")
	enum := func(values ...any) M { return M{"type": "string", "enum": A(values)} }
	integer := M{"type": "integer", "minimum": 0, "maximum": 9}
	scripts := slices.Concat(batchCommands[:2], powerShellCommands[:1])
	for _, c := range []struct {
		name, arg string
		in        M
		commands  []string
		ok        bool
	}{
		{"backslash_last", `{{v}}\`, M{"v": letters}, scripts, false},
		{"backslash_last_integer", `{{v}}\`, M{"v": integer}, scripts, false},
		{"backslash_then_empty", `a\{{v}}`, M{"v": optional}, scripts, false},
		{"backslash_then_any", `C:\dir\{{v}}`, M{"v": str("^.*$")}, scripts, false},
		{"backslash_then_empty_enum", `a\{{v}}`, M{"v": enum("a", "")}, scripts, false},
		{"backslash_then_two_empty", `a\{{v}}{{w}}`, M{"v": optional, "w": optional}, scripts, false},
		{"backslash_then_letters", `a\{{v}}`, M{"v": letters}, scripts, true},
		{"backslash_then_integer", `a\{{v}}`, M{"v": integer}, scripts, true},
		{"backslash_then_enum", `a\{{v}}`, M{"v": enum("a", "b")}, scripts, true},
		{"backslash_then_one_empty", `a\{{v}}{{w}}`, M{"v": optional, "w": letters}, scripts, true},
		{"backslash_then_text", `a\{{v}}.txt`, M{"v": optional}, scripts, true},
		{"stop_parsing_then_empty", "--%{{v}}", M{"v": optional}, powerShellCommands, false},
		{"stop_parsing_after_empty", "{{v}}--%", M{"v": optional}, powerShellCommands, false},
		{"stop_parsing_around_empty", "--{{v}}%", M{"v": optional}, powerShellCommands, false},
		{"stop_parsing_percent", "--{{v}}", M{"v": str("^[a-z%]+$")}, powerShellCommands, false},
		{"stop_parsing_enum", "--{{v}}", M{"v": enum("a", "%")}, powerShellCommands, false},
		{"stop_parsing_half", "-{{v}}", M{"v": enum("a", "-%")}, powerShellCommands, false},
		{"stop_parsing_letters", "--{{v}}", M{"v": letters}, powerShellCommands, true},
		{"stop_parsing_then_letters", "--%{{v}}", M{"v": letters}, powerShellCommands, true},
		{"stop_parsing_after_letters", "{{v}}--%", M{"v": letters}, powerShellCommands, true},
		// A placeholder has the same value everywhere in an argument.
		{"stop_parsing_repeated_never", "-{{name}}{{name}}", M{"name": str("^[-%]$")}, powerShellCommands, true},
		{"stop_parsing_repeated_around_never", "-{{v}}%{{v}}", M{"v": enum("", "-")}, powerShellCommands, true},
		{"stop_parsing_repeated_empty", "-{{v}}{{v}}-%", M{"v": optional}, powerShellCommands, false},
		{"stop_parsing_repeated_around_empty", "{{v}}--%{{v}}", M{"v": optional}, powerShellCommands, false},
		{"stop_parsing_two_values", "-{{a}}{{b}}", M{"a": str("^[-%]$"), "b": str("^[-%]$")}, powerShellCommands, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			args := A{"first", c.arg, "last"}
			for _, command := range c.commands {
				if c.ok {
					wantArgsValid(t, command, args, c.in)
				} else {
					wantArgsRefused(t, command, args, c.in)
				}
			}
			wantArgsValid(t, "tool.exe", args, c.in)
		})
	}
}

// SPEC §7.4: a path of a batch file with a line break is a startup error. No
// file of Windows can have such a name, and other systems do not run batch
// files at all, so only the refusal can be seen, not the reason.
func TestWIN09_LineBreaksInPathsOfBatchFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, br := range map[string]string{"lf": "\n", "cr": "\r", "crlf": "\r\n"} {
		for _, ext := range []string{".cmd", ".bat"} {
			for form, command := range map[string]string{"directory": filepath.Join(dir, "a"+br+"b", "x"+ext), "file": filepath.Join(dir, "a"+br+"b"+ext), "name": "a" + br + "b" + ext} {
				t.Run(name+ext+"_"+form, func(t *testing.T) {
					t.Parallel()
					cfg := config(cliOp("run_script", "/run", command, A{}, nil, M{}))
					_, port := prepare(t, cfg)
					text := mustJSON(cfg) // keeps the line break as it is
					wantLocated(t, cfg, refused(t, text, port, nil), 0, []string{"command"})
					code, out, errOut := runCLI(t, nil, "validate", "-c", writeConfig(t, text), "--check-env")
					if code != 1 {
						t.Errorf("naya validate --check-env: exit code = %d, want 1\n%s%s", code, out, errOut)
					}
					wantLocated(t, cfg, out+errOut, 0, []string{"command"})
					t.Logf("naya says: %s", strings.TrimSpace(out+errOut))
				})
			}
		}
	}
}
