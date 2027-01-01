package acceptance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// wantStartupError checks that naya does not start with c, that --check-env
// says so as well, and that both point at the operation. Whether the plain
// `naya validate` already finds the mistake is not specified.
func wantStartupError(t *testing.T, c M, dir string, env map[string]string, words ...string) {
	t.Helper()
	text, port := prepare(t, c)
	out := refusedIn(t, dir, text, port, env)
	wantLocated(t, c, out, 0, words)
	code, stdout, stderr := runCLIIn(t, dir, env, "validate", "-c", writeConfig(t, text), "--check-env")
	if code != 1 {
		t.Errorf("naya validate --check-env: exit code = %d, want 1\n%s%s", code, stdout, stderr)
	}
	wantLocated(t, c, stdout+stderr, 0, words)
	t.Logf("naya says: %s", strings.TrimSpace(out))
}

// wantUsable is the opposite. It calls the only operation once.
func wantUsable(t *testing.T, c M, dir string, env map[string]string) *proc {
	t.Helper()
	p := start(t, c, options{dir: dir, env: env, debug: true})
	code, stdout, stderr := runCLIIn(t, dir, env, "validate", "-c", writeConfig(t, toYAML(t, c)), "--check-env")
	if code != 0 {
		t.Errorf("naya validate --check-env: exit code = %d, want 0\n%s%s", code, stdout, stderr)
	}
	return p
}

func TestWIN08_CommandsThatAreNotResolved(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool") // C:\...\tool.exe, which every refused form would find
	work := d.path("work")
	onPath := d.path("bin")
	for _, dir := range []string{work, onPath, filepath.Join(work, "sub")} {
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		filepath.Join(work, "here.exe"), filepath.Join(work, "sub", "here.exe"), filepath.Join(work, "both.exe"),
		filepath.Join(onPath, "both.exe"), filepath.Join(onPath, "two.exe"),
	} {
		placeDummy(t, path)
	}
	newScript(t, d, `work\here2.cmd`, forwardBatch)
	for _, name := range []string{"script1.cmd", "script2.bat", "script3.ps1", "two.cmd"} {
		newScript(t, d, filepath.Join("bin", name), forwardBatch)
	}
	env := func(more ...string) map[string]string {
		m := map[string]string{"PATH": pathList(onPath, systemDir())}
		for i := 0; i+1 < len(more); i += 2 {
			m[more[i]] = more[i+1]
		}
		return m
	}
	cfg := func(command string) M {
		return config(cliOp("run_tool", "/run", command, A{"x"}, d.scriptEnv(M{"stdout": "{}"}), nil))
	}
	drive := filepath.VolumeName(work)
	rooted := strings.TrimPrefix(filepath.Join(work, "here.exe"), drive)

	for name, c := range map[string]struct {
		command string
		env     map[string]string
		words   []string
	}{
		// A name without extension that leads to a script. The message must tell
		// to write the extension.
		"name_of_cmd":              {"script1", env(), []string{"command", "extension|拡張子|.cmd|.CMD"}},
		"name_of_bat":              {"script2", env(), []string{"command", "extension|拡張子|.bat|.BAT"}},
		"name_of_ps1":              {"script3", env(), []string{"command"}},
		"name_of_ps1_in_PATHEXT":   {"script3", env("PATHEXT", ".EXE;.PS1"), []string{"command", "extension|拡張子|.ps1|.PS1"}},
		"path_of_cmd":              {filepath.Join(onPath, "script1"), env(), []string{"command"}},
		"cmd_comes_before_exe":     {"two", env("PATHEXT", ".CMD;.EXE"), []string{"command", "extension|拡張子|.cmd|.CMD"}},
		"parent_directory":         {`..\tool`, env(), []string{"command"}},
		"parent_directory_exe":     {`..\tool.exe`, env(), []string{"command"}},
		"parent_directory_slash":   {`../tool.exe`, env(), []string{"command"}},
		"current_directory":        {`.\here.exe`, env(), []string{"command"}},
		"subdirectory":             {`sub\here.exe`, env(), []string{"command"}},
		"drive_only":               {drive + "here", env(), []string{"command"}},
		"drive_only_exe":           {drive + "here.exe", env(), []string{"command"}},
		"drive_only_subdirectory":  {drive + `sub\here.exe`, env(), []string{"command"}},
		"root_without_drive":       {rooted, env(), []string{"command"}},
		"root_without_drive_slash": {filepath.ToSlash(rooted), env(), []string{"command"}},
		"only_here":                {"here", env(), []string{"command"}},
		"only_here_exe":            {"here.exe", env(), []string{"command"}},
		"only_here_script":         {"here2.cmd", env(), []string{"command"}},
		"only_here_dot_in_PATH":    {"here.exe", env("PATH", pathList(".", systemDir())), []string{"command"}},
		"only_here_empty_in_PATH":  {"here.exe", env("PATH", pathList("", systemDir(), "")), []string{"command"}},
		"only_here_no_PATH":        {"here.exe", env("PATH", unset), []string{"command"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			wantStartupError(t, cfg(c.command), work, c.env, c.words...)
		})
	}
	for name, c := range map[string]struct{ command, exe string }{
		"exe_by_name": {"both", filepath.Join(onPath, "both.exe")}, "exe_with_extension": {"both.exe", filepath.Join(onPath, "both.exe")},
		"exe_before_cmd": {"two", filepath.Join(onPath, "two.exe")}, "absolute": {d.exe, d.exe},
		"absolute_without_extension": {strings.TrimSuffix(d.exe, ".exe"), d.exe}, "absolute_with_slashes": {filepath.ToSlash(d.exe), d.exe},
	} {
		t.Run("usable_"+name, func(t *testing.T) {
			t.Parallel()
			// A dummy of its own would change the paths, so the records are told
			// apart by a marker.
			mark := unique("mark-")
			conf := cfg(c.command)
			setPath(conf, "operations.0.cli.args", A{mark})
			p := wantUsable(t, conf, work, env())
			wantOK(t, p.get(t, "/run"))
			ran := 0
			for _, s := range d.starts(t) {
				if s.Argv[len(s.Argv)-1] == mark {
					ran++
					if !sameText(filepath.Clean(s.Exe), c.exe) {
						t.Errorf("%s ran, want %s", s.Exe, c.exe)
					}
				}
			}
			if ran != 1 {
				t.Errorf("%d programs ran, want 1", ran)
			}
		})
	}
}

func TestWIN09_FixedArgumentsOfScripts(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	commands := map[string]string{
		"cmd": newScript(t, d, "run.cmd", forwardBatch), "bat": newScript(t, d, "run.bat", forwardBatch), "ps1": newScript(t, d, "run.ps1", forwardPS),
	}
	cfg := func(command string, arg any) M {
		return config(cliOp("run_script", "/run", command, A{"first", arg, "v={{v}}"}, d.scriptEnv(M{"stdout": "{}"}), M{"v": str("^[a-z]+$")}))
	}
	batch := []any{`\`, `a\`, `C:\dir\`, M{"literal": "{{%}}"}, M{"literal": `{{a}}\`},
		// The fixed part of an argument with a placeholder.
		"%{{v}}%", "a&{{v}}", `"{{v}}"`, `{{v}}\`}
	for _, c := range `"%!^&|<>` {
		batch = append(batch, string(c), "a"+string(c)+"b")
	}
	bad := map[string][]any{
		"cmd": batch, "bat": batch,
		"ps1": {`"`, `a"b`, "--%", `\`, `a\`, `C:\dir\`, M{"literal": "--%"}, M{"literal": `{{"}}`}, M{"literal": `{{a}}\`}, `"{{v}}"`, `{{v}}\`},
	}
	good := map[string][]any{
		"cmd": {"-x", "/x", `a\b`, "--", "a b", "a;b,c=d", "(a)", "日本語", M{"literal": "{{.Names}}"}, "$a'`"},
		"ps1": {"x", `a\b`, "a--%", "50%", "a&b|c<d>e^f!", "日本語", M{"literal": "{{.Names}}"}},
	}
	good["bat"] = good["cmd"]
	for kind, args := range bad {
		for _, arg := range args {
			t.Run("refused_"+kind+"_"+mustJSON(arg), func(t *testing.T) {
				t.Parallel()
				wantStartupError(t, cfg(commands[kind], arg), "", nil, "args")
			})
		}
	}
	for _, arg := range []string{"-Name", "--%x", "-%"} {
		t.Run("usable_ps1_"+arg, func(t *testing.T) {
			t.Parallel()
			wantUsable(t, cfg(commands["ps1"], arg), "", nil)
		})
	}
	// The rules are about scripts only.
	for _, arg := range append(batch, "--%") {
		t.Run("usable_exe_"+mustJSON(arg), func(t *testing.T) {
			t.Parallel()
			wantUsable(t, cfg(d.exe, arg), "", nil)
		})
	}
	for kind, args := range good {
		t.Run("usable_"+kind, func(t *testing.T) {
			t.Parallel()
			own := newDummy(t, "tool")
			list := A{}
			var want []string
			for _, a := range args {
				list = append(list, a)
				if m, ok := a.(M); ok {
					a = m["literal"]
				}
				want = append(want, a.(string))
			}
			if kind == "ps1" { // named like a parameter, "-x" would not be in $args
				want = append([]string{"first"}, want...)
				list = append(A{"first"}, list...)
			}
			p := wantUsable(t, config(scriptOp("run", commands[kind], list, own.scriptEnv(M{"stdout": "{}"}), nil)), "", nil)
			wantOK(t, slowGet(t, p, "/run"))
			wantArgs(t, own, want...)
		})
	}
}

// SPEC §7.4: the path of a batch file is part of the same command line.
func TestWIN09_PathsOfBatchFiles(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	for name, dir := range map[string]string{"percent": "50%", "variable": "%OS%", "exclamation": "a!b", "caret": "a^b", "and": "a&b"} { // the others cannot be in a name
		for _, ext := range []string{".cmd", ".bat"} {
			path := newScript(t, d, filepath.Join(dir, "x"+ext), forwardBatch)
			byName := newScript(t, d, name+strings.Trim(dir, `\`)+ext, forwardBatch)
			for form, command := range map[string]string{"directory": path, "file": byName, "name": filepath.Base(byName)} {
				t.Run(name+ext+"_"+form, func(t *testing.T) {
					t.Parallel()
					c := config(cliOp("run_script", "/run", command, A{}, d.scriptEnv(nil), nil))
					wantStartupError(t, c, "", map[string]string{"PATH": pathList(d.dir, systemDir())}, "command")
				})
			}
		}
	}
}

func TestWIN09_EnvironmentNames(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	cfg := func(credentials string, names ...string) M {
		env := d.env(M{"stdout": "{}"})
		for _, n := range names {
			env[n] = M{"value": "value-of-" + n}
		}
		c := config(cliOp("run_tool", "/run", d.exe, A{}, env, nil))
		setPath(c, "operations.0.cli.credentials", credentials)
		return c
	}
	for _, credentials := range []string{"explicit", "ambient"} {
		for _, n := range []string{"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA",
			"Home", "home", "UserProfile", "HomeDrive", "homepath", "AppData", "LocalAppData"} {
			t.Run(credentials+"_forbidden_"+n, func(t *testing.T) {
				t.Parallel()
				wantStartupError(t, cfg(credentials, n), "", nil, "env", n)
			})
		}
		for _, pair := range [][]string{{"Path", "PATH"}, {"Foo", "FOO"}, {"a", "A"}, {"Temp", "TEMP"}, {"foo_Bar1", "FOO_bar1"}} {
			t.Run(credentials+"_repeated_"+pair[0], func(t *testing.T) {
				t.Parallel()
				wantStartupError(t, cfg(credentials, pair...), "", nil, "env", pair[0]+"|"+pair[1])
			})
		}
		// Each name of these once is fine, and replaces the inherited value.
		t.Run(credentials+"_override", func(t *testing.T) {
			t.Parallel()
			own := newDummy(t, "tool")
			c := cfg(credentials, "Path", "User", "Foo", "HOMES")
			setPath(c, "operations.0.cli.env.DUMMY", M{"value": own.behavior(M{"stdout": "{}"})})
			p := wantUsable(t, c, "", nil)
			wantOK(t, p.get(t, "/run"))
			for _, n := range []string{"Path", "User", "Foo", "HOMES"} {
				if got := envValues(own.only(t).Env, n); len(got) != 1 || got[0] != "value-of-"+n {
					t.Errorf("%s = %q, want the configured value once", n, got)
				}
			}
		})
	}
}
