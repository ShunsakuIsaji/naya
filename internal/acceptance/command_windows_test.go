package acceptance

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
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
		filepath.Join(onPath, "both.exe"), filepath.Join(onPath, "two.exe"), filepath.Join(onPath, "old.com"),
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
		"com_by_name": {"old", filepath.Join(onPath, "old.com")}, "com_with_extension": {"old.com", filepath.Join(onPath, "old.com")},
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
			"Home", "home", "UserProfile", "HomeDrive", "homepath", "AppData", "LocalAppData",
			noCurrentDirectory, strings.ToLower(noCurrentDirectory), strings.ToUpper(noCurrentDirectory)} {
			t.Run(credentials+"_forbidden_"+n, func(t *testing.T) {
				t.Parallel()
				wantStartupError(t, cfg(credentials, n), "", nil, "env", n)
			})
		}
		// Not even the value that naya gives, nor one that is copied.
		for form, v := range map[string]M{"same_value": {"value": "1"}, "from_env": {"from_env": "SOURCE_VAR"}} {
			t.Run(credentials+"_forbidden_"+noCurrentDirectory+"_"+form, func(t *testing.T) {
				t.Parallel()
				c := cfg(credentials)
				setPath(c, "operations.0.cli.env."+noCurrentDirectory, v)
				wantStartupError(t, c, "", map[string]string{"SOURCE_VAR": "1"}, "env", noCurrentDirectory)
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

// SPEC §7.4, CLI-06 and CLI-07: the child gets 1, and gets it once, whatever
// naya has under this name.
func TestCLI06_NoDefaultCurrentDirectory(t *testing.T) {
	t.Parallel()
	for _, credentials := range []string{"ambient", "explicit"} {
		for form, naya := range map[string]map[string]string{
			"missing": {}, "same": {noCurrentDirectory: "1"}, "other_value": {noCurrentDirectory: "other"}, "empty": {noCurrentDirectory: ""},
			"lower_case": {strings.ToLower(noCurrentDirectory): "0"}, "upper_case": {strings.ToUpper(noCurrentDirectory): "0"},
		} {
			t.Run(credentials+"_"+form, func(t *testing.T) {
				t.Parallel()
				d := newDummy(t, "tool")
				c := config(cliOp("run", "/run", d.exe, A{}, d.env(M{"stdout": "{}"}), nil))
				setPath(c, "operations.0.cli.credentials", credentials)
				// baseEnviron makes a new HOME each time, so naya and the
				// expectation must share one.
				penv := baseEnviron(t)
				for k, v := range naya {
					penv[k] = v
				}
				p := start(t, c, options{env: penv})
				wantOK(t, p.get(t, "/run"))
				got := d.only(t).Env
				want := expectedEnviron(t, credentials, penv, got)
				want["DUMMY"] = d.behavior(M{"stdout": "{}"})
				wantEnv(t, got, want)
				if v := envValues(got, noCurrentDirectory); !slices.Equal(v, []string{"1"}) {
					t.Errorf("%s = %q, want 1 once", noCurrentDirectory, v)
				}
			})
		}
	}
}

// inRoot creates files in the working directory of every CLI, the root of the
// drive of Windows, and removes them at the end.
//
// Creating files there needs an administrator, which the CI runner is. On CI, a
// failure therefore fails the test. Elsewhere, a refusal by the system says
// nothing about naya, so it is logged and ok is false; the values of the
// variable are still checked by CLI-06 and CLI-07.
func inRoot(t *testing.T, files map[string]func(path string) error) (ok bool) {
	t.Helper()
	const privilegeNotHeld = syscall.Errno(1314) // what an ordinary user gets for a file in the root
	for name, create := range files {
		path := filepath.VolumeName(systemRoot()) + `\` + name
		t.Cleanup(func() {
			// The image of a process that has just ended may be in use a little longer.
			deadline := time.Now().Add(10 * time.Second)
			for {
				err := os.Remove(path)
				if err == nil || errors.Is(err, fs.ErrNotExist) {
					return
				}
				if time.Now().After(deadline) {
					t.Errorf("%s is left behind: %v", path, err)
					return
				}
				time.Sleep(20 * time.Millisecond)
			}
		})
		err := create(path)
		if os.Getenv("CI") == "" && (errors.Is(err, fs.ErrPermission) || errors.Is(err, privilegeNotHeld)) {
			t.Logf("NOT CHECKED: this user cannot create files in the working directory of a CLI: %v", err)
			return false
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	return true
}

// SPEC §7.4: a batch file that calls a program by its name does not get one
// from the working directory.
func TestWIN08_BatchFilesDoNotSearchTheWorkingDirectory(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	exe, script := unique("naya-test-exe-"), unique("naya-test-cmd-")
	if !inRoot(t, map[string]func(string) error{
		exe + ".exe": func(path string) error {
			b, err := os.ReadFile(dummyBin)
			if err != nil {
				return err
			}
			return os.WriteFile(path, b, 0o700)
		},
		script + ".cmd": func(path string) error {
			return os.WriteFile(path, []byte("@echo off\r\n\"%DUMMY_EXE%\" from-root\r\n"), 0o700)
		},
	}) {
		return
	}
	root := filepath.VolumeName(systemRoot()) + `\`
	const after = "\r\n\"%DUMMY_EXE%\" after\r\n"
	// This shows that the variable alone keeps cmd.exe from finding the files.
	const search = "set " + noCurrentDirectory + "=\r\n"
	cases := map[string]struct {
		body string
		want []string // the last argument of each program that ran
	}{
		"exe":               {exe + " from-root" + after, []string{"after"}},
		"exe_extension":     {exe + ".exe from-root" + after, []string{"after"}},
		"exe_call":          {"call " + exe + " from-root" + after, []string{"after"}},
		"exe_block":         {"if 1==1 (\r\n" + exe + " from-root\r\n)" + after, []string{"after"}},
		"cmd":               {script + after, []string{"after"}},
		"cmd_extension":     {script + ".cmd" + after, []string{"after"}},
		"cmd_call":          {"call " + script + after, []string{"after"}},
		"control_exe_path":  {"\"" + root + exe + ".exe\" from-root" + after, []string{"from-root", "after"}},
		"control_cmd_path":  {"call \"" + root + script + ".cmd\"" + after, []string{"from-root", "after"}},
		"control_exe_unset": {search + exe + " from-root" + after, []string{"from-root", "after"}},
		"control_cmd_unset": {search + "call " + script + after, []string{"from-root", "after"}},
	}
	var ops []M
	for id, c := range cases {
		for _, ext := range []string{".cmd", ".bat"} {
			op := scriptOp(id+"_"+ext[1:], newScript(t, d, id+ext, c.body), A{}, d.scriptEnv(M{"stdout": "{}"}), nil)
			op["response"] = M{"format": "text", "extract": "{}"}
			ops = append(ops, op)
		}
	}
	p := start(t, config(ops...), options{debug: true})
	for _, op := range ops {
		id := op["id"].(string)
		t.Run(id, func(t *testing.T) {
			before := len(d.starts(t))
			wantOK(t, slowGet(t, p, "/"+id))
			var got []string
			for _, s := range d.starts(t)[before:] {
				wantRootDirectory(t, s)
				got = append(got, s.Argv[len(s.Argv)-1])
				t.Logf("ran %s %q", s.Exe, s.Argv[1:])
			}
			if want := cases[id[:strings.LastIndexByte(id, '_')]].want; !slices.Equal(got, want) {
				t.Errorf("the programs that ran got %q, want %q", got, want)
			}
		})
	}
}
