package acceptance

import (
	"fmt"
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
	// Here no input decides what the next argument belongs to.
	t.Run("fixed", func(t *testing.T) {
		t.Parallel()
		for _, command := range slices.Concat(powerShellCommands, otherCommands) {
			wantArgsValid(t, command, A{"-Path:", "last"}, M{})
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
