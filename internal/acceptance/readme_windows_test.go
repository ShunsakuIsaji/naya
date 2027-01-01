package acceptance

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

// This file is the counterpart of readme_unix_test.go and has the examples that
// only Windows can run.

// readmeShell is the name in the markers of the commands for this system.
const readmeShell = "powershell"

// typeCommands runs the statements of a file one after the other, as if they
// were typed, and ends at the first one that fails. It writes one line of JSON
// for each, because the objects would otherwise be formatted together.
const typeCommands = `param([string]$Path)
$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'
[Console]::OutputEncoding = New-Object System.Text.UTF8Encoding $false
$tokens = $null
$errors = $null
$text = [IO.File]::ReadAllText($Path, [Text.Encoding]::UTF8)
$tree = [Management.Automation.Language.Parser]::ParseInput($text, [ref]$tokens, [ref]$errors)
if ($errors.Count -gt 0) { [Console]::Error.WriteLine("syntax: $($errors[0].Message)"); exit 1 }
foreach ($statement in $tree.EndBlock.Statements) {
    $command = $statement.Extent.Text
    $global:LASTEXITCODE = 0
    try {
        $value = . ([ScriptBlock]::Create($command))
    } catch {
        [Console]::Error.WriteLine("failed: $command")
        [Console]::Error.WriteLine("$_")
        if ($_.Exception.Response) {
            $reader = [IO.StreamReader]::new($_.Exception.Response.GetResponseStream())
            [Console]::Error.WriteLine($reader.ReadToEnd())
        }
        exit 1
    }
    if ($global:LASTEXITCODE -ne 0) {
        [Console]::Error.WriteLine("exit code $($global:LASTEXITCODE): $command")
        $value | ForEach-Object { [Console]::Error.WriteLine("$_") }
        exit 1
    }
    # New-Item returns an object that ConvertTo-Json would follow without end.
    if ($value -is [IO.FileSystemInfo]) { $value = $value.FullName }
    if ($value -is [string]) { $value = [string]$value }
    [Console]::Out.WriteLine((ConvertTo-Json -Compress -Depth 20 -InputObject @{ command = $command; value = $value }))
}
exit 0
`

// readerCommand runs the commands in Windows PowerShell 5.1. The execution
// policy is set only for the script of the test; naya does not pass the variable
// by which PowerShell hands it down to its children (SPEC §7.4).
func readerCommand(t *testing.T, commands string, background bool) []string {
	t.Helper()
	dir := t.TempDir()
	write := func(name, text string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	line := []string{systemDir("WindowsPowerShell", "v1.0", "powershell.exe"), "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File"}
	if background {
		// naya writes directly to the streams of the shell here. The mark makes
		// PowerShell 5.1 read the file as UTF-8.
		return append(line, write("serve.ps1", "\ufeff"+commands))
	}
	return append(line, write("type.ps1", typeCommands), write("commands.txt", commands))
}

// setReaderTerminal gives the shell and naya a console of their own, so that
// Ctrl+C reaches only them.
func setReaderTerminal(cmd *exec.Cmd) { setProcessAttributes(cmd, options{ownConsole: true}) }

func pressCtrlC(t *testing.T, shell *proc) {
	t.Helper()
	cmd := exec.Command(dummyBin, "send-ctrl-c", strconv.Itoa(shell.cmd.Process.Pid))
	const detachedProcess = 0x8
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: detachedProcess}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("Ctrl+C: %v: %s", err, out)
	}
}

// checkReaderExit only records the exit code. It is the one of PowerShell, which
// Ctrl+C reaches as well; TestWIN03_CtrlC checks the one of naya.
func checkReaderExit(t *testing.T, shell *proc) {
	t.Logf("PowerShell ended with %v", shell.cmd.ProcessState)
}

func readerResults(t *testing.T, out string) []any {
	t.Helper()
	var all []any
	for _, line := range strings.Split(strings.TrimSpace(out), "\n") {
		var r struct{ Value any }
		d := json.NewDecoder(strings.NewReader(line))
		d.UseNumber()
		if err := d.Decode(&r); err != nil {
			t.Fatalf("the output is not JSON: %v\n%s", err, out)
		}
		if text, ok := r.Value.(string); ok { // of ConvertTo-Json in the example
			r.Value = decodeJSON(t, []byte(text))
		}
		all = append(all, r.Value)
	}
	return all
}

func runningCopies(exe string) []int { return processesOf(exe) }

// withScripts saves the scripts of the README as they are in a temporary
// directory and replaces C:\naya by it.
func withScripts(t *testing.T, name string, places int) string {
	t.Helper()
	dir := t.TempDir()
	for _, script := range []string{"device.cmd", "service.ps1"} {
		if err := os.WriteFile(filepath.Join(dir, script), []byte(readmeBlock(t, "file: "+script)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	text := readmeBlock(t, "file: "+name)
	if n := strings.Count(text, `C:\naya\`); n != places {
		t.Fatalf("%s contains C:\\naya\\ %d times, want %d:\n%s", name, n, places, text)
	}
	return strings.ReplaceAll(text, `C:\naya\`, dir+`\`)
}

func TestREADME_WindowsScripts(t *testing.T) {
	w := newWorkshop(t)
	eventLog := M{"name": "EventLog", "status": "Running"} // a service that always runs

	t.Run("scripts", func(t *testing.T) {
		s := w.serve(t, "scripts.yaml", withScripts(t, "scripts.yaml", 2), "serve-scripts")
		wantResults(t, s.call(t, "call-scripts"), M{"id": "dev-1", "status": "online"}, eventLog)
		wantBody(t, slowGet(t, s.naya, "/devices/Dev_2-b"), `{"id":"Dev_2-b","status":"online"}`)
		wantDetail(t, wantError(t, slowGet(t, s.naya, "/devices/dev-0"), 502, "EXECUTION_FAILED"), "exit_code", "3")
		// The value of the warning does not get past this pattern.
		value := readmeText(t, "値が `([^`]+)` なら、比較ではなく")[0]
		wantDetail(t, wantError(t, s.naya.get(t, "/devices/"+pct(value)), 400, "INVALID_INPUT"), "field", "id")
		// Without ErrorActionPreference the script would end with 0.
		wantDetail(t, wantError(t, slowGet(t, s.naya, "/services/naya_no_such_service"), 502, "EXECUTION_FAILED"), "exit_code", "1")
		s.stop(t)
	})

	t.Run("pwsh", func(t *testing.T) {
		path, err := exec.LookPath("pwsh")
		if err != nil {
			if os.Getenv("CI") != "" {
				t.Fatalf("CI must have PowerShell 7: %v", err)
			}
			t.Logf("NOT CHECKED: pwsh.yaml needs PowerShell 7, which this machine lacks: %v", err)
			return
		}
		t.Logf("PowerShell 7: %s", path)
		s := w.serve(t, "pwsh.yaml", withScripts(t, "pwsh.yaml", 1), "serve-pwsh")
		wantResults(t, s.call(t, "call-pwsh"), eventLog)
		s.stop(t)
	})
}

// device.cmd with values that the pattern of the README would refuse, but that
// naya allows. An editor on Windows may save either line ending.
func TestREADME_DeviceValues(t *testing.T) {
	dir := t.TempDir()
	var ops []M
	for id, end := range map[string]string{"lf": "\n", "crlf": "\r\n"} {
		path := filepath.Join(dir, id+".cmd")
		if err := os.WriteFile(path, []byte(strings.ReplaceAll(readmeBlock(t, "file: device.cmd"), "\n", end)), 0o600); err != nil {
			t.Fatal(err)
		}
		op := scriptOp(id, path, A{"{{v}}"}, nil, anyText())
		op["response"] = M{"format": "json", "extract": "{id, status}"}
		ops = append(ops, op)
	}
	p := start(t, config(ops...), options{debug: true})
	for _, id := range []string{"lf", "crlf"} {
		for _, v := range []string{"dev-1", "a b", " a  b ", "a;b,c=d", "(a) b", ") else (", "$(x) 'y' `z`", "a*?~#@+[]{}", "1==1 x", "日本 語"} {
			t.Run(id+"_"+v, func(t *testing.T) {
				wantBody(t, slowGet(t, p, "/"+id+"?v="+pct(v)), mustJSON(M{"id": v, "status": "online"}))
			})
		}
		wantDetail(t, wantError(t, slowGet(t, p, "/"+id+"?v=dev-0"), 502, "EXECUTION_FAILED"), "exit_code", "3")
	}
}

// The warning is true: with the value of the README the bad example runs
// another program, and the good one does not. That program is the dummy, in the
// place of calc.
func TestREADME_BadBatchFile(t *testing.T) {
	said := readmeText(t, "値が `([^`]+)` なら、比較ではなく `([^`]+)` の実行になる")
	if strings.Count(said[0], said[1]) != 1 {
		t.Fatalf("the value %q does not contain the program %q once", said[0], said[1])
	}
	value := strings.Replace(said[0], said[1], otherProgram, 1)

	d := newDummy(t, "tool")
	placeDummy(t, d.path(otherProgram+".exe"))
	var ops []M
	for id, marker := range map[string]string{"good": "file: device.cmd", "bad": "bad: device-bad.cmd"} {
		if err := os.WriteFile(d.path(id+".cmd"), []byte(readmeBlock(t, marker)), 0o600); err != nil {
			t.Fatal(err)
		}
		env := d.env(M{"stdout": "{}"})
		env["PATH"] = M{"value": pathList(d.dir, systemDir())}
		op := scriptOp(id, d.path(id+".cmd"), A{"{{v}}"}, env, anyText())
		op["response"] = M{"format": "text", "extract": "{text: .}"}
		ops = append(ops, op)
	}
	p := start(t, config(ops...), options{debug: true})

	r := slowGet(t, p, "/good?v="+pct(value))
	if got, _ := wantOK(t, r).(M)["text"].(string); strings.TrimSpace(got) != deviceLine(value) {
		t.Errorf("device.cmd printed %q, want %q", got, deviceLine(value))
	}
	if s := d.starts(t); len(s) != 0 {
		t.Fatalf("device.cmd ran another program: %+v", s)
	}
	r = slowGet(t, p, "/bad?v="+pct(value))
	t.Logf("device-bad.cmd: %d %s", r.status, r.body)
	s := d.starts(t)
	if len(s) != 1 || !sameText(s[0].Exe, d.path(otherProgram+".exe")) {
		t.Errorf("device-bad.cmd with %q ran %+v, want %s once as the README warns", value, s, otherProgram)
	}
}

// deviceLine is the line that device.cmd prints.
func deviceLine(id string) string { return `{"id":` + mustJSON(id) + `,"status":"online"}` }

// ---- the folder of the scripts ----

const (
	sidAuthenticatedUsers = "S-1-5-11"
	sidUsers              = "S-1-5-32-545"
	sidAdministrators     = "S-1-5-32-544"
	sidSystem             = "S-1-5-18"

	// writeRights are FILE_WRITE_DATA and FILE_APPEND_DATA. On a folder they
	// create files and folders.
	writeRights = 0x2 | 0x4
	fullControl = 0x1f01ff // FILE_ALL_ACCESS
)

// fileAccess is the access list of a file or folder. It has SIDs, because the
// names of the groups depend on the language of Windows.
type fileAccess struct {
	allowed   map[string]uint32 // the rights of all entries together
	protected bool              // inherits nothing
	text      string            // SDDL, for messages
}

func accessOf(t *testing.T, path string) fileAccess {
	t.Helper()
	sd, err := windows.GetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
	if err != nil {
		t.Fatalf("access list of %s: %v", path, err)
	}
	control, _, err := sd.Control()
	if err != nil {
		t.Fatalf("access list of %s: %v", path, err)
	}
	a := fileAccess{allowed: map[string]uint32{}, protected: control&windows.SE_DACL_PROTECTED != 0, text: sd.String()}
	list, _, err := sd.DACL()
	if err != nil || list == nil {
		t.Fatalf("%s has no access list, so everyone has access: %v, %s", path, err, a.text)
	}
	for i := range uint32(list.AceCount) {
		var ace *windows.ACCESS_ALLOWED_ACE
		if err := windows.GetAce(list, i, &ace); err != nil {
			t.Fatalf("entry %d of %s: %v, %s", i, path, err, a.text)
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			t.Fatalf("entry %d of %s has the type %d, want only entries that allow: %s", i, path, ace.Header.AceType, a.text)
		}
		a.allowed[(*windows.SID)(unsafe.Pointer(&ace.SidStart)).String()] |= uint32(ace.Mask)
	}
	return a
}

func (a fileAccess) String() string {
	var b strings.Builder
	for _, sid := range slices.Sorted(maps.Keys(a.allowed)) {
		fmt.Fprintf(&b, "%s: %#x, ", sid, a.allowed[sid])
	}
	return b.String() + a.text
}

// The commands of the README leave a folder that only the reader, the
// administrators and the system can use, also where the folder above lets other
// users write as C:\ does.
func TestREADME_ProtectedFolder(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	owners := []string{user.User.Sid.String(), sidAdministrators, sidSystem}
	slices.Sort(owners)
	owners = slices.Compact(owners)

	// The test fails if this directory cannot be removed at its end.
	parent := t.TempDir()
	for _, grant := range []string{
		"*" + sidAuthenticatedUsers + ":(OI)(CI)M",
		"*" + sidUsers + ":(CI)(AD)",
		"*" + sidUsers + ":(CI)(IO)(WD)",
	} {
		if out, err := exec.Command(systemDir("icacls.exe"), parent, "/grant", grant).CombinedOutput(); err != nil {
			t.Fatalf("icacls %s /grant %s: %v\n%s", parent, grant, err, out)
		}
	}
	t.Logf("folder above: %s", accessOf(t, parent))

	// Without the commands, other users can write.
	plain := filepath.Join(parent, "plain")
	if err := os.Mkdir(plain, 0o700); err != nil {
		t.Fatal(err)
	}
	plainFile := filepath.Join(plain, "device.cmd")
	if err := os.WriteFile(plainFile, []byte("@exit /b 0\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ path, sid string }{
		{plain, sidAuthenticatedUsers}, {plain, sidUsers}, {plainFile, sidAuthenticatedUsers},
	} {
		if a := accessOf(t, c.path); a.allowed[c.sid]&writeRights != writeRights {
			t.Fatalf("%s cannot write to %s, so this test would prove nothing: %s", c.sid, c.path, a)
		}
	}

	folder := filepath.Join(parent, "protected")
	commands := readmeBlock(t, "run: powershell protect")
	if n := strings.Count(commands, `C:\naya`); n != 3 {
		t.Fatalf("the commands contain C:\\naya %d times, want 3:\n%s", n, commands)
	}
	typed := folder
	if !regexp.MustCompile(`^[A-Za-z0-9:\\._~-]+$`).MatchString(typed) {
		typed = "'" + strings.ReplaceAll(typed, "'", "''") + "'" // a user name with a space, for example
	}
	w := &workshop{dir: parent}
	t.Logf("output:\n%s", w.run(t, "protect", strings.ReplaceAll(commands, `C:\naya`, typed)))

	script := filepath.Join(folder, "device.cmd")
	if err := os.WriteFile(script, []byte(readmeBlock(t, "file: device.cmd")), 0o600); err != nil {
		t.Fatalf("the reader cannot save a script: %v; folder: %s", err, accessOf(t, folder))
	}
	for _, path := range []string{folder, script} {
		a := accessOf(t, path)
		t.Logf("%s: %s", path, a)
		if got := slices.Sorted(maps.Keys(a.allowed)); !slices.Equal(got, owners) {
			t.Errorf("%s: access for %q, want %q: %s", path, got, owners, a)
		}
		for _, sid := range owners {
			if a.allowed[sid]&fullControl != fullControl {
				t.Errorf("%s: %s has the rights %#x, want full control: %s", path, sid, a.allowed[sid], a)
			}
		}
	}
	if a := accessOf(t, folder); !a.protected {
		t.Errorf("%s still inherits from the folder above: %s", folder, a)
	}

	op := scriptOp("device", script, A{"{{v}}"}, nil, anyText())
	op["response"] = M{"format": "json", "extract": "{id, status}"}
	p := start(t, config(op), options{debug: true})
	wantBody(t, slowGet(t, p, "/device?v=dev-1"), deviceLine("dev-1"))
}

// The expression for secrets returns what was typed. Nobody types here, so
// another command makes the SecureString; Read-Host itself is not checked.
func TestREADME_SecretInputValue(t *testing.T) {
	const typed = "Read-Host -AsSecureString"
	if n := strings.Count(readmeSecretInput, typed); n != 1 {
		t.Fatalf("%s contains %q %d times, want 1", readmeSecretInput, typed, n)
	}
	w := &workshop{dir: t.TempDir()}
	values := []string{"token-123", ` a "b" 'c' $d %e% \f` + "`g ", "日本語"}
	var commands strings.Builder
	for _, v := range values {
		secure := "ConvertTo-SecureString '" + strings.ReplaceAll(v, "'", "''") + "' -AsPlainText -Force"
		commands.WriteString(strings.Replace(readmeSecretInput, typed, secure, 1) + "\n")
	}
	out := w.run(t, "secret input", commands.String())
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != len(values) {
		t.Fatalf("%d results, want %d:\n%s", len(lines), len(values), out)
	}
	for i, line := range lines {
		var r struct{ Value any }
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("the output is not JSON: %v\n%s", err, out)
		}
		if r.Value != values[i] {
			t.Errorf("the expression returned %#v, want %q", r.Value, values[i])
		}
	}
}
