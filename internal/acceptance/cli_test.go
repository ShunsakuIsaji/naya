package acceptance

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func echoOp(d *dummy, id string, args A, in M) M {
	return cliOp(id, "/"+id, d.exe, args, d.env(M{"echo": true}), in)
}

func wantArgs(t *testing.T, d *dummy, want ...string) {
	t.Helper()
	if got := d.lastArgs(t); !slices.Equal(got, want) {
		t.Errorf("arguments = %q, want %q", got, want)
	}
}

func TestCLI01_ArgumentsMatchDefinition(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(echoOp(d, "run",
		A{"get", "--name={{a}}", "{{b}}", "", "two words", "{{a}}/{{b}}/{{n}}", "--flag={{f}}", "-x"},
		M{"a": str("^[a-z]+$"), "b": str("^[a-z]+$"), "n": integer(), "f": boolean()})), options{})
	wantOK(t, p.get(t, "/run?a=foo&b=bar&n=12&f=false"))
	d.only(t)
	wantArgs(t, d, "get", "--name=foo", "bar", "", "two words", "foo/bar/12", "--flag=false", "-x")
}

func TestCLI02_ShellSyntaxIsLiteral(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(echoOp(d, "run", A{"first", "{{v}}", "v={{v}}", "last"},
		M{"v": M{"type": "string", "pattern": "^.+$", "maxLength": 1024}})), options{})
	touched := filepath.Join(d.dir, "touched")
	for _, v := range []string{
		"a;b", "$(touch " + touched + ")", "`id`", "*", "/*", "a b  c", " lead", "a|b", "a&b", "a&&b", ">out", "$HOME", "${HOME}",
		"~", `"quoted"`, "'single'", `back\slash`, "{a,b}", "!!", "#c", "; echo $(id) * \"x y\"",
	} {
		t.Run(v, func(t *testing.T) {
			wantOK(t, p.get(t, "/run?v="+pct(v)))
			wantArgs(t, d, "first", v, "v="+v, "last")
		})
	}
	if _, err := os.Stat(touched); err == nil {
		t.Error("command substitution was executed")
	}
}

func TestCLI03_ValuesCannotBecomeOptions(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(
		echoOp(d, "head", A{"{{v}}"}, M{"v": str("^.+$")}),
		echoOp(d, "head_suffix", A{"{{v}}.txt"}, M{"v": str("^.+$")}),
		echoOp(d, "head_int", A{"{{v}}"}, M{"v": integer()}),
		echoOp(d, "inner", A{"--v={{v}}"}, M{"v": str("^.+$")}),
		echoOp(d, "inner_int", A{"--v={{v}}"}, M{"v": integer()}),
	), options{})
	for _, target := range []string{
		"/head?v=-x", "/head?v=--", "/head?v=-", "/head?v=--output=x", "/head?v=%2Dx", "/head_suffix?v=-x",
		"/head_int?v=-1", "/head_int?v=-9223372036854775808",
	} {
		t.Run(target, func(t *testing.T) { wantError(t, p.get(t, target), 400, "INVALID_INPUT") })
	}
	if n := len(d.starts(t)); n != 0 {
		t.Fatalf("executor ran %d times, want 0", n)
	}
	for target, want := range map[string]string{
		"/head?v=x-y": "x-y", "/head_suffix?v=a": "a.txt", "/head_int?v=0": "0", "/head_int?v=5": "5",
		"/inner?v=-x": "--v=-x", "/inner_int?v=-1": "--v=-1",
	} {
		wantOK(t, p.get(t, target))
		wantArgs(t, d, want)
	}

	t.Run("empty_value_before_another", func(t *testing.T) {
		p := start(t, config(
			echoOp(d, "maybe_empty", A{"{{a}}{{b}}"}, M{"a": str("^[a-z]*$"), "b": str("^.+$")}),
			echoOp(d, "maybe_empty_int", A{"{{a}}{{b}}"}, M{"a": str("^[a-z]*$"), "b": integer()}),
		), options{})
		before := len(d.starts(t))
		for _, target := range []string{"/maybe_empty?a=&b=-x", "/maybe_empty_int?a=&b=-1"} {
			wantError(t, p.get(t, target), 400, "INVALID_INPUT")
		}
		if n := len(d.starts(t)) - before; n != 0 {
			t.Errorf("executor ran %d times, want 0", n)
		}
		wantOK(t, p.get(t, "/maybe_empty?a=&b=x"))
		wantArgs(t, d, "x")
	})
	t.Run("enum_starting_with_dash", func(t *testing.T) {
		base := func() M {
			return config(echoOp(d, "head", A{"{{v}}"}, M{"v": M{"type": "string", "enum": A{"a"}}}))
		}
		runBad(t, nil, []badCase{{name: "refused", base: base, break_: set("operations.0.input.properties.v.enum", A{"a", "-x"}), words: []string{"enum"}}})
	})
}

func TestCLI04_ExpansionHappensOnce(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	u := newUpstream(t, nil)
	in := func() M { return M{"a": str("^.+$"), "other": str("^.+$")} }
	h := httpOp("via_http", "/via_http", u.URL, "/{{a}}/{{other}}", in())
	h["http"].(M)["query"] = M{"q": "{{a}}-{{other}}"}
	p := start(t, config(echoOp(d, "run", A{"{{a}}", "x={{a}}{{other}}", "{{other}}"}, in()), h), options{})
	for _, v := range []string{"{{other}}", "{{a}}", "{{nope}}", "{{", "}}"} {
		wantOK(t, p.get(t, "/run?a="+pct(v)+"&other=VALUE"))
		wantArgs(t, d, v, "x="+v+"VALUE", "VALUE")
		wantOK(t, p.get(t, "/via_http?a="+pct(v)+"&other="+pct(v)))
		got, err := url.ParseRequestURI(u.last(t).uri)
		if err != nil || got.Path != "/"+v+"/"+v || got.Query().Get("q") != v+"-"+v {
			t.Errorf("upstream URI = %s (%v), want %q unchanged", u.last(t).uri, err, v)
		}
	}
}

func TestCLI05_LiteralArgument(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(echoOp(d, "run", A{"ps", "--format", M{"literal": "{{.Names}}"}, "v={{v}}"}, M{"v": str("^[a-z]+$")})), options{})
	wantOK(t, p.get(t, "/run?v=a"))
	d.only(t)
	wantArgs(t, d, "ps", "--format", "{{.Names}}", "v=a")
}

// parentEnv holds variables that must never reach a child on their own.
func parentEnv() map[string]string {
	return map[string]string{
		"AWS_ACCESS_KEY_ID": "AKIDEXAMPLE", "AWS_SECRET_ACCESS_KEY": "x", "SSH_AUTH_SOCK": "/tmp/agent",
		"LANG": "C", "TMPDIR": os.TempDir(), "SOURCE_VAR": "from-parent", "HTTP_PROXY": "http://127.0.0.1:9",
	}
}

func wantEnv(t *testing.T, got []string, want map[string]string) {
	t.Helper()
	var list []string
	for k, v := range want {
		list = append(list, k+"="+v)
	}
	got = slices.Clone(got)
	slices.Sort(got)
	slices.Sort(list)
	if !slices.Equal(got, list) {
		t.Errorf("child environment:\n got %q\nwant %q", got, list)
	}
}

func TestCLI06_AmbientEnvironment(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	env := d.env(nil)
	env["FIXED"] = M{"value": "v1"}
	env["COPIED"] = M{"from_env": "SOURCE_VAR"}
	env["BLANK"] = M{"from_env": "BLANK_SOURCE_VAR"} // set but empty (SPEC §7.3)
	op := cliOp("run", "/run", d.exe, A{}, env, nil)
	op["cli"].(M)["credentials"] = "ambient"
	op["cli"].(M)["env"].(M)["DUMMY"] = M{"value": d.behavior(M{"stdout": "{}"})}
	penv := parentEnv()
	penv["HOME"], penv["USER"], penv["PATH"] = t.TempDir(), "someone", "/usr/bin:/bin:/opt/none"
	penv["BLANK_SOURCE_VAR"] = ""
	p := start(t, config(op), options{env: penv})
	wantOK(t, p.get(t, "/run"))
	wantEnv(t, d.only(t).Env, map[string]string{
		"HOME": penv["HOME"], "USER": "someone", "PATH": penv["PATH"],
		"FIXED": "v1", "COPIED": "from-parent", "BLANK": "", "DUMMY": d.behavior(M{"stdout": "{}"}),
	})
}

// Without HOME, USER and PATH the child environment is empty, which must not
// turn into inheriting naya's environment.
func TestCLI06_AmbientWithoutBaseVariables(t *testing.T) {
	t.Parallel()
	for name, fixed := range map[string]M{"no_env": nil, "one_env": {"FIXED": M{"value": "v1"}}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			// The behavior cannot travel in the environment here.
			if err := os.WriteFile(d.exe+".json", []byte(d.behavior(M{"stdout": "{}"})), 0o600); err != nil {
				t.Fatal(err)
			}
			op := cliOp("run", "/run", d.exe, A{}, fixed, nil)
			op["cli"].(M)["credentials"] = "ambient"
			penv := parentEnv()
			penv["HOME"], penv["USER"], penv["PATH"] = unset, unset, unset
			p := start(t, config(op), options{env: penv})
			wantOK(t, p.get(t, "/run"))
			want := map[string]string{}
			if fixed != nil {
				want["FIXED"] = "v1"
			}
			wantEnv(t, d.only(t).Env, want)
		})
	}
}

func TestCLI07_ExplicitEnvironment(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	secret := unique("sec-")
	behavior := d.behavior(M{"stdout": "{}"})
	env := M{"DUMMY": M{"value": behavior}, "FIXED": M{"value": "v1"}, "COPIED": M{"from_env": "SOURCE_VAR"}, "KEY": M{"secret_env": "MY_SECRET"}}
	penv := parentEnv()
	penv["MY_SECRET"] = secret
	p := start(t, config(cliOp("run", "/run", d.exe, A{}, env, nil)), options{env: penv})
	wantOK(t, p.get(t, "/run"))
	got := d.only(t).Env
	home := ""
	for _, e := range got {
		if v, ok := strings.CutPrefix(e, "HOME="); ok {
			home = v
		}
	}
	if home == "" {
		t.Error("HOME is not set")
	} else if _, err := os.Stat(home); !os.IsNotExist(err) {
		t.Errorf("HOME %q exists (%v)", home, err)
	}
	wantEnv(t, got, map[string]string{
		"HOME": home, "PATH": "/usr/bin:/bin", "DUMMY": behavior, "FIXED": "v1", "COPIED": "from-parent", "KEY": secret,
	})
}

func TestCLI08_CommandIsResolvedAtStartup(t *testing.T) {
	t.Parallel()
	first := t.TempDir()
	d := newDummy(t, "naya-dummy-tool")
	p := start(t, config(cliOp("run", "/run", "naya-dummy-tool", A{}, d.env(M{"echo": true}), nil)),
		options{env: map[string]string{"PATH": first + ":" + d.dir}})
	wantOK(t, p.get(t, "/run"))
	planted := filepath.Join(first, "naya-dummy-tool")
	if err := os.Link(dummyBin, planted); err != nil {
		t.Fatal(err)
	}
	wantOK(t, p.get(t, "/run"))
	starts := d.starts(t)
	if len(starts) != 2 || starts[0].Exe != d.exe || starts[1].Exe != d.exe {
		t.Errorf("executed %+v, want %s twice", starts, d.exe)
	}
}

func TestCLI09_StdinIsClosed(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(cliOp("run", "/run", d.exe, A{}, d.env(M{"read_stdin": true, "echo": true}), nil)), options{})
	wantOK(t, p.get(t, "/run"))
	in := d.events(t, "stdin")
	if len(in) != 1 || in[0].Bytes != 0 {
		t.Errorf("stdin events = %+v, want EOF without data", in)
	}
	if cwd := d.only(t).Cwd; cwd != "/" {
		t.Errorf("working directory = %q, want /", cwd)
	}
}

func TestCLI10_NonZeroExit(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	gone := newDummy(t, "gone")
	p := start(t, config(
		cliOp("exit3", "/exit3", d.exe, A{}, d.env(M{"stdout": `{"ok":true}`, "exit": 3}), nil),
		cliOp("exit0", "/exit0", d.exe, A{}, d.env(M{"stdout": `{"ok":true}`, "exit": 0}), nil),
		cliOp("gone", "/gone", gone.exe, A{}, gone.env(nil), nil)), options{})
	wantDetail(t, wantError(t, p.get(t, "/exit3"), 502, "EXECUTION_FAILED"), "exit_code", "3")
	wantBody(t, p.get(t, "/exit0"), `{"ok":true}`)
	if err := os.Remove(gone.exe); err != nil {
		t.Fatal(err)
	}
	wantError(t, p.get(t, "/gone"), 502, "EXECUTION_FAILED")
}

func TestCLI11_GrandchildHoldsStdout(t *testing.T) {
	t.Parallel()
	for name, b := range map[string]M{
		"parent_hangs": {"grandchild": true, "hang": true},
		"parent_exits": {"grandchild": true, "stdout": `{"ok":true}`},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := newDummy(t, "tool")
			op := cliOp("run", "/run", d.exe, A{}, d.env(b), nil)
			op["timeout"] = "1s"
			p := start(t, config(op), options{})
			r := p.get(t, "/run")
			wantError(t, r, 504, "EXECUTION_TIMEOUT")
			if r.took > 2*time.Second {
				t.Errorf("answered after %v, want at most 2s", r.took)
			}
			s := d.only(t)
			if s.Pgid == p.cmd.Process.Pid || s.Pgid != s.Pid {
				t.Errorf("pid %d runs in group %d, want a dedicated group", s.Pid, s.Pgid)
			}
			if len(d.events(t, "grandchild")) != 1 {
				t.Fatal("the grandchild was not started")
			}
			wantGroupGone(t, s.Pgid, time.Second)
		})
	}
}

func TestCLI12_ClientDisconnectStopsGroup(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	op := cliOp("run", "/run", d.exe, A{}, d.env(M{"grandchild": true, "hang": true}), nil)
	op["timeout"] = "60s"
	p := start(t, config(op), options{})
	c, err := net.Dial("tcp", p.addr)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write([]byte(request{method: "GET", target: "/run", host: p.addr}.wire())); err != nil {
		t.Fatal(err)
	}
	waitFor(t, 5*time.Second, "grandchild is running", func() bool { return len(d.events(t, "grandchild")) == 1 })
	pgid := d.only(t).Pgid
	if len(groupMembers(pgid)) < 2 {
		t.Fatal("process group is not running before the disconnect")
	}
	c.Close()
	wantGroupGone(t, pgid, time.Second)
	waitFor(t, 3*time.Second, "CANCELED in the log", func() bool { return strings.Contains(p.stderr.String(), "CANCELED") })
}

func TestCLI13_OversizedStdout(t *testing.T) {
	t.Parallel()
	const limit = 64 << 10
	d := newDummy(t, "tool")
	op := func(id string, b M) M {
		o := cliOp(id, "/"+id, d.exe, A{}, d.env(b), nil)
		o["response"] = M{"format": "text", "extract": "{n: length}", "max_bytes": limit}
		return o
	}
	// It never ends by itself, so only naya can end it. Whether it manages to
	// write everything before that is a matter of scheduling.
	huge := op("huge", M{"stdout_bytes": 100 * limit, "grandchild": true, "linger": true})
	huge["timeout"] = "60s"
	p := start(t, config(
		op("exact", M{"stdout_bytes": limit}),
		op("one_more", M{"stdout_bytes": limit + 1}),
		huge,
	), options{})
	wantBody(t, p.get(t, "/exact"), `{"n":65536}`)
	wantError(t, p.get(t, "/one_more"), 502, "OUTPUT_LIMIT_EXCEEDED")
	r := p.do(t, request{target: "/huge", timeout: 70 * time.Second})
	wantError(t, r, 502, "OUTPUT_LIMIT_EXCEEDED")
	if r.took > 10*time.Second {
		t.Errorf("answered after %v; the process was not cut off", r.took)
	}
	starts := d.starts(t)
	wantGroupGone(t, starts[len(starts)-1].Pgid, time.Second)
}

func TestCLI14_LargeStderrDoesNotBlock(t *testing.T) {
	t.Parallel()
	d := newDummy(t, "tool")
	p := start(t, config(cliOp("run", "/run", d.exe, A{}, d.env(M{"stderr_bytes": 10 << 20, "stdout": `{"ok":true}`}), nil)), options{})
	wantBody(t, p.get(t, "/run"), `{"ok":true}`)
	if len(d.events(t, "finish")) != 1 {
		t.Error("the process did not finish")
	}
}
