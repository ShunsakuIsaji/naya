package acceptance

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

// These tests run the examples of README.md as they are written there. A
// comment in front of a code block tells what it is:
//
//	<!-- file: NAME -->       a file that the reader saves
//	<!-- run: SHELL NAME -->  commands that the reader types
//	<!-- bad: NAME -->        a warning example, used by TestREADME_BadBatchFile only
//
// Only these parts of an example are replaced, each by a function that fails
// if it does not find what it replaces:
//
//   - the address 127.0.0.1:8080, in the file and in the commands alike, by
//     one with a free port (serve and withPort);
//   - base_url of http.yaml by a local server, together with
//     allow_insecure_http (TestREADME_Commands);
//   - the directory C:\naya by a temporary one (Windows only, withScripts
//     and TestREADME_ProtectedFolder);
//   - calc, which the bad example runs, by a harmless program (Windows only).
//
// They are not parallel, so that the slow start of PowerShell does not compete
// with the other tests.

// readmeExamples lists every example with the language of its block. An example
// that is not listed fails TestREADME_Markers: it needs a test first.
var readmeExamples = map[string]string{
	"file: hello.yaml": "yaml", "file: cli.yaml": "yaml", "file: http.yaml": "yaml",
	"file: scripts.yaml": "yaml", "file: pwsh.yaml": "yaml",
	"file: device.cmd": "bat", "file: service.ps1": "powershell",
	"bad: device-bad.cmd": "bat",

	"run: sh build": "bash", "run: sh validate": "bash",
	"run: sh serve": "bash", "run: sh call": "bash",
	"run: sh serve-cli": "bash", "run: sh call-cli": "bash",
	"run: sh serve-http": "bash", "run: sh call-http": "bash",

	"run: powershell build": "powershell", "run: powershell validate": "powershell",
	"run: powershell serve": "powershell", "run: powershell call": "powershell",
	"run: powershell serve-cli": "powershell", "run: powershell call-cli": "powershell",
	"run: powershell serve-http": "powershell", "run: powershell call-http": "powershell",
	"run: powershell serve-scripts": "powershell", "run: powershell call-scripts": "powershell",
	"run: powershell serve-pwsh": "powershell", "run: powershell call-pwsh": "powershell",
	"run: powershell protect": "powershell",
}

const readmeAddress = "127.0.0.1:8080"

type codeBlock struct {
	line           int // of the opening fence
	marker         string
	language, body string
}

func readRepoFile(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "..", filepath.FromSlash(name)))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

var (
	fenceLine  = regexp.MustCompile("^([\\s>]*(?:[-*+]\\s+|[0-9]+[.)]\\s+)?)(```+|~~~+)\\s*(\\S*)")
	markerLine = regexp.MustCompile(`^<!-- ((?:file|run|bad): \S(?:.*\S)?) -->$`)
)

var (
	quoteMark = regexp.MustCompile(`^ {0,3}> ?`)
	itemMark  = regexp.MustCompile(`^ *(?:[-*+]|[0-9]{1,9}[.)])( +|$)`)
	ruleLine  = regexp.MustCompile(`^ *(?:#{1,6}(?: |$)|=+ *$|(?:- *){3,}$|(?:\* *){3,}$|(?:_ *){3,}$)`)
)

// indentedCode finds code blocks that only their indentation of four columns
// marks. Such lines continue the text when they follow a paragraph directly,
// and in a list the four columns count from the text of the item.
type indentedCode struct {
	items     []int // columns at which the text of the open list items starts
	paragraph bool  // the line before belongs to a paragraph
	quoted    bool
	inside    bool // the block is already reported
}

// startsAt takes the next line outside of fenced blocks and reports whether an
// indented code block starts there.
func (c *indentedCode) startsAt(line string) bool {
	// A tab reaches to the next multiple of four columns.
	for i := strings.IndexByte(line, '\t'); i >= 0; i = strings.IndexByte(line, '\t') {
		line = line[:i] + strings.Repeat(" ", 4-i%4) + line[i+1:]
	}
	if len(c.items) == 0 || c.quoted {
		quoted := quoteMark.MatchString(line)
		if quoted != c.quoted && (quoted || !c.paragraph) {
			*c = indentedCode{quoted: quoted}
		}
		for quoteMark.MatchString(line) {
			line = quoteMark.ReplaceAllString(line, "")
		}
	}
	text := strings.TrimLeft(line, " ")
	if strings.TrimSpace(text) == "" {
		c.paragraph = false
		return false
	}
	indent := len(line) - len(text)
	item := itemMark.FindStringSubmatch(line)
	rule := ruleLine.MatchString(line)
	if c.paragraph && item == nil && !rule {
		return false
	}
	for len(c.items) > 0 && indent < c.items[len(c.items)-1] {
		c.items = c.items[:len(c.items)-1]
	}
	base := 0
	if len(c.items) > 0 {
		base = c.items[len(c.items)-1]
	}
	if indent-base >= 4 {
		first := !c.paragraph && !c.inside
		c.inside = !c.paragraph
		return first
	}
	c.inside = false
	if item != nil && !rule {
		column, code := len(item[0]), false
		if spaces := len(item[1]); spaces > 4 || column == len(line) {
			code = column < len(line)
			column += 1 - spaces
		}
		c.items = append(c.items, column)
		c.paragraph = !code && len(item[0]) < len(line)
		c.inside = code
		return code
	}
	c.paragraph = !rule && !(strings.HasPrefix(text, "<!--") && strings.Contains(text, "-->"))
	return false
}

// parseREADME returns all code blocks and what is wrong with their markers.
func parseREADME(text string) (blocks []codeBlock, problems []string) {
	lines := strings.Split(text, "\n")
	marker, markerAt := "", 0
	var indented indentedCode
	for i := 0; i < len(lines); i++ {
		report := func(format string, a ...any) {
			problems = append(problems, fmt.Sprintf("README.md:%d: ", i+1)+fmt.Sprintf(format, a...))
		}
		fence := fenceLine.FindStringSubmatch(lines[i])
		if marker != "" && fence == nil {
			report("no code block follows the marker %q of line %d directly", marker, markerAt)
			marker = ""
		}
		if fence == nil {
			if indented.startsAt(lines[i]) {
				report("a code block marked by indentation only is not checked; use a fence at the beginning of the line")
			}
			if m := markerLine.FindStringSubmatch(lines[i]); m != nil {
				marker, markerAt = m[1], i+1
			} else if strings.Contains(lines[i], "<!--") {
				report("unknown marker %q", lines[i])
			}
			continue
		}
		indented = indentedCode{}
		if fence[1] != "" {
			report("an indented or quoted code block is not checked; start it at the beginning of the line")
		}
		b := codeBlock{line: i + 1, marker: marker, language: fence[3]}
		marker = ""
		var body strings.Builder
		for i++; i < len(lines) && strings.TrimSpace(lines[i]) != strings.TrimSpace(fence[1])+fence[2]; i++ {
			body.WriteString(lines[i] + "\n")
		}
		if i == len(lines) {
			problems = append(problems, fmt.Sprintf("README.md:%d: the code block has no end", b.line))
		}
		b.body = body.String()
		blocks = append(blocks, b)
	}
	if marker != "" {
		problems = append(problems, fmt.Sprintf("README.md:%d: no code block follows the marker %q", markerAt, marker))
	}
	return blocks, problems
}

// readmeBlock returns the body of the only block with this marker. The kind is
// part of the marker, so a bad example cannot be taken for one that works.
func readmeBlock(t *testing.T, marker string) string {
	t.Helper()
	blocks, _ := parseREADME(readRepoFile(t, "README.md"))
	var found []string
	for _, b := range blocks {
		if b.marker == marker {
			found = append(found, b.body)
		}
	}
	if len(found) != 1 {
		t.Fatalf("README.md has %d blocks with the marker %q, want 1", len(found), marker)
	}
	return found[0]
}

// readmeText returns the groups of the only match in README.md, which is how
// these tests get at values that the text states.
func readmeText(t *testing.T, pattern string) []string {
	t.Helper()
	all := regexp.MustCompile(pattern).FindAllStringSubmatch(readRepoFile(t, "README.md"), -1)
	if len(all) != 1 {
		t.Fatalf("README.md has %d places like %s, want 1", len(all), pattern)
	}
	return all[0][1:]
}

// readmeSecretInput is the expression of README.md that reads a secret without
// leaving it in the history.
const readmeSecretInput = `[Net.NetworkCredential]::new('', (Read-Host -AsSecureString)).Password`

// TestREADME_SecretInputValue evaluates the expression on Windows.
func TestREADME_SecretInputIsStated(t *testing.T) {
	if !strings.Contains(readRepoFile(t, "README.md"), readmeSecretInput) {
		t.Errorf("README.md does not contain %s", readmeSecretInput)
	}
}

func TestREADME_Markers(t *testing.T) {
	blocks, problems := parseREADME(readRepoFile(t, "README.md"))
	for _, p := range problems {
		t.Error(p)
	}
	seen := map[string]int{}
	for _, b := range blocks {
		if b.marker == "" {
			// Diagrams are the only blocks without anything to check.
			if b.language != "text" {
				t.Errorf("README.md:%d: this %q block has no marker, so nothing checks it", b.line, b.language)
			}
			continue
		}
		language, known := readmeExamples[b.marker]
		if !known {
			t.Errorf("README.md:%d: no test for the example %q; add one and list it in readmeExamples", b.line, b.marker)
		} else if b.language != language {
			t.Errorf("README.md:%d: the language of %q is %q, want %q", b.line, b.marker, b.language, language)
		}
		if first := seen[b.marker]; first != 0 {
			t.Errorf("README.md:%d: the marker %q is already used in line %d", b.line, b.marker, first)
		}
		seen[b.marker] = b.line
		// PowerShell 5.1 and cmd.exe do not read scripts as UTF-8.
		if b.language == "bat" || b.marker == "file: service.ps1" {
			if i := strings.IndexFunc(b.body, func(r rune) bool { return r > 0x7e || r < ' ' && r != '\n' }); i >= 0 {
				t.Errorf("README.md:%d: the script %q is not plain ASCII: %q", b.line, b.marker, b.body[i:])
			}
		}
	}
	for _, marker := range slices.Sorted(maps.Keys(readmeExamples)) {
		if seen[marker] == 0 {
			t.Errorf("README.md has no example %q", marker)
		}
	}
}

// The parser must notice what TestREADME_Markers relies on.
func TestREADME_MarkerProblems(t *testing.T) {
	const good = "<!-- file: a.yaml -->\n```yaml\na: 1\n```\n"
	if blocks, problems := parseREADME(good); len(problems) != 0 || !reflect.DeepEqual(blocks, []codeBlock{{2, "file: a.yaml", "yaml", "a: 1\n"}}) {
		t.Fatalf("a correct example gives %+v and %q", blocks, problems)
	}
	for name, text := range map[string]string{
		"unknown_kind":    strings.Replace(good, "file:", "fiel:", 1),
		"other_comment":   "<!-- note -->\n",
		"blank_between":   strings.Replace(good, "-->\n", "-->\n\n", 1),
		"marker_at_end":   "<!-- file: a.yaml -->",
		"two_markers":     "<!-- file: b.yaml -->\n" + good,
		"indented_block":  "- item\n  ```yaml\n  a: 1\n  ```\n",
		"block_in_item":   "- ```yaml\n  a: 1\n  ```\n",
		"block_not_ended": "```yaml\na: 1\n",

		"indentation_only":          "text\n\n    naya validate\n",
		"indentation_by_tab":        "text\n\n\tnaya validate\n",
		"indentation_at_start":      "    naya validate\n",
		"indentation_after_heading": "# Title\n    naya validate\n",
		"indentation_after_fence":   "```text\na\n```\n    naya validate\n",
		"indentation_after_list":    "- item\n\ntext\n\n    naya validate\n",
		"indentation_in_item":       "- item\n\n      naya validate\n",
		"indentation_in_quote":      "> text\n>\n>     naya validate\n",
	} {
		if _, problems := parseREADME(text); len(problems) == 0 {
			t.Errorf("%s: no problem was found in %q", name, text)
		}
	}
	for name, text := range map[string]string{
		"paragraph":         "text\n    more text\n",
		"three_spaces":      "text\n\n   more text\n",
		"item":              "- item\n    more text\n",
		"paragraph_of_item": "- item\n\n    more text\n",
		"numbered_item":     "10. item\n\n    more text\n\n    and more\n",
		"nested_items":      "- a\n    - b\n        - c\n\n          more text\n\n    more text\n",
		"loose_items":       "1. a\n\n    - b\n\n        more text\n\n2. c\n",
		"quote_in_item":     "- a\n\n  > quote\n\n    more text\n",
		"quote":             "> text\n    more text\n",
		"fenced":            "```text\n\n    a\n```\n",
		"blank_line":        "text\n\n        \ntext\n",
	} {
		if _, problems := parseREADME(text); len(problems) != 0 {
			t.Errorf("%s: %q gives %q", name, text, problems)
		}
	}
	if blocks, _ := parseREADME("```yaml\na: 1\n```\n"); len(blocks) != 1 || blocks[0].marker != "" {
		t.Errorf("a block without a marker gives %+v", blocks)
	}
}

// Every configuration passes on every system, exactly as it is written.
func TestREADME_ConfigurationsValidate(t *testing.T) {
	check := func(name, text string) {
		t.Run(name, func(t *testing.T) {
			code, out, errOut := runCLI(t, nil, "validate", "-c", writeConfig(t, text))
			if code != 0 {
				t.Errorf("naya validate: exit code = %d, want 0\nstdout:\n%s\nstderr:\n%s", code, out, errOut)
			}
		})
	}
	blocks, _ := parseREADME(readRepoFile(t, "README.md"))
	n := 0
	for _, b := range blocks {
		if b.language == "yaml" {
			n++
			check(strings.TrimPrefix(b.marker, "file: "), b.body)
		}
	}
	if n == 0 {
		t.Error("README.md has no YAML block")
	}
	check("examples_naya.yaml", readRepoFile(t, "examples/naya.yaml"))
}

// ---- running the examples ----

// workshop is the directory in which the reader works.
type workshop struct {
	dir, naya string
}

// newWorkshop copies the sources into a temporary directory and runs the build
// example there.
func newWorkshop(t *testing.T) *workshop {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "naya")
	for _, name := range []string{"cmd", "internal"} {
		if err := os.CopyFS(filepath.Join(dir, name), os.DirFS(filepath.Join("..", "..", name))); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"go.mod", "go.sum"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(readRepoFile(t, name)), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	w := &workshop{dir: dir, naya: filepath.Join(dir, "naya"+exeSuffix)}
	w.run(t, "build", readmeBlock(t, "run: "+readmeShell+" build"))
	if _, err := os.Stat(w.naya); err != nil {
		t.Fatalf("the build example left no program: %v", err)
	}
	return w
}

func (w *workshop) save(t *testing.T, name, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(w.dir, name), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

// readerEnviron is the environment of the tests, because the reader has a home
// directory and Go as well, without what would change the examples.
func readerEnviron() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(strings.ToUpper(kv), "=")
		// PSModulePath of PowerShell 7, which runs the steps in CI, makes
		// PowerShell 5.1 load modules that it cannot use.
		return strings.HasSuffix(name, "_PROXY") || name == "DEVICE_API_TOKEN" || name == "PSMODULEPATH" || name == "BASH_ENV"
	})
}

// run executes the commands of an example to the end and returns their output.
// Each of them must succeed.
func (w *workshop) run(t *testing.T, what, commands string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Minute)
	defer cancel()
	line := readerCommand(t, commands, false)
	cmd := exec.CommandContext(ctx, line[0], line[1:]...)
	cmd.Dir, cmd.Env, cmd.WaitDelay = w.dir, readerEnviron(), 5*time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	setReaderTerminal(cmd) // on Windows the commands would change the console of the tests
	began := time.Now()
	err := cmd.Run()
	t.Logf("%s: %v", what, time.Since(began).Round(time.Millisecond))
	if err != nil {
		t.Fatalf("%s failed: %v (%v)\ncommands:\n%s\nstdout:\n%s\nstderr:\n%s", what, err, ctx.Err(), commands, stdout.String(), stderr.String())
	}
	return stdout.String()
}

// withPort replaces the address in the commands by one with this port. Any other
// port would reach a program that does not belong to the test.
func withPort(t *testing.T, what, text string, port int) string {
	t.Helper()
	if !strings.Contains(text, readmeAddress) {
		t.Fatalf("%s does not contain %s:\n%s", what, readmeAddress, text)
	}
	rest := strings.ReplaceAll(text, readmeAddress, "")
	if other := regexp.MustCompile(`(?:127\.0\.0\.1|localhost|\[::1\])(?::\d+)?`).FindString(rest); other != "" {
		t.Fatalf("%s uses %s besides %s:\n%s", what, other, readmeAddress, text)
	}
	return strings.ReplaceAll(text, readmeAddress, fmt.Sprintf("127.0.0.1:%d", port))
}

// service is a running serve example.
type service struct {
	w     *workshop
	shell *proc // the shell that runs the example
	naya  *proc // naya itself, a child of the shell or in its place
}

// serve saves the configuration, runs the serve example in the background and
// waits until naya listens. It is stopped at the end of the test at the latest.
func (w *workshop) serve(t *testing.T, file, text, example string) *service {
	t.Helper()
	commands := readmeBlock(t, "run: "+readmeShell+" "+example)
	if strings.Count(text, readmeAddress) != 1 {
		t.Fatalf("%s does not contain %s once:\n%s", file, readmeAddress, text)
	}
	for attempt := 1; ; attempt++ {
		port := freePort(t)
		w.save(t, file, strings.Replace(text, readmeAddress, fmt.Sprintf("127.0.0.1:%d", port), 1))
		s := w.launch(t, example, commands, port)
		deadline := time.Now().Add(time.Minute)
		for s.shell.running() && time.Now().Before(deadline) {
			for _, pid := range runningCopies(w.naya) {
				s.naya = &proc{
					cmd: &exec.Cmd{Process: &os.Process{Pid: pid}}, port: port, addr: fmt.Sprintf("127.0.0.1:%d", port),
					stdout: s.shell.stdout, stderr: s.shell.stderr, exited: s.shell.exited,
				}
				if s.naya.accepts() {
					return s
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		if s.shell.running() || attempt == 5 || !portTaken(s.shell.stderr.String()) {
			t.Fatalf("%s: naya does not listen on port %d (shell still running: %v)\n%s", example, port, s.shell.running(), s.output())
		}
	}
}

func (w *workshop) launch(t *testing.T, example, commands string, port int) *service {
	t.Helper()
	line := readerCommand(t, commands, true)
	shell := &proc{cmd: exec.Command(line[0], line[1:]...), port: port, stdout: &lockedBuffer{}, stderr: &lockedBuffer{}, exited: make(chan struct{})}
	shell.cmd.Dir, shell.cmd.Env = w.dir, readerEnviron()
	shell.cmd.Stdout, shell.cmd.Stderr = shell.stdout, shell.stderr
	setReaderTerminal(shell.cmd)
	if err := shell.cmd.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { shell.cmd.Wait(); close(shell.exited) }()
	s := &service{w: w, shell: shell}
	t.Cleanup(func() {
		// Only what a failed test left behind: this shell and this copy of naya.
		shell.cmd.Process.Kill()
		for _, pid := range runningCopies(w.naya) {
			if p, err := os.FindProcess(pid); err == nil {
				p.Kill()
			}
		}
		select {
		case <-shell.exited:
		case <-time.After(10 * time.Second):
			t.Errorf("%s: the shell could not be stopped", example)
		}
		if t.Failed() {
			t.Logf("%s:\n%s", example, s.output())
		}
	})
	return s
}

func (s *service) output() string {
	return fmt.Sprintf("stdout:\n%s\nstderr (log of naya):\n%s", clip(s.shell.stdout.String()), clip(s.shell.stderr.String()))
}

// call runs a call example against the service and returns one JSON value for
// each command.
func (s *service) call(t *testing.T, example string) []any {
	t.Helper()
	out := s.w.run(t, example, withPort(t, example, readmeBlock(t, "run: "+readmeShell+" "+example), s.naya.port))
	return readerResults(t, out)
}

// stop presses Ctrl+C, as the README says, and waits until nothing is left.
func (s *service) stop(t *testing.T) {
	t.Helper()
	pressCtrlC(t, s.shell)
	deadline := time.Now().Add(20 * time.Second)
	for s.shell.running() || len(runningCopies(s.w.naya)) > 0 {
		if time.Now().After(deadline) {
			t.Fatalf("20s after Ctrl+C: shell running = %v, naya = %v\n%s", s.shell.running(), runningCopies(s.w.naya), s.output())
		}
		time.Sleep(10 * time.Millisecond)
	}
	checkReaderExit(t, s.shell)
}

func wantResults(t *testing.T, got []any, want ...any) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("the commands gave %d results, want %d: %s", len(got), len(want), clip(mustJSON(got)))
	}
	for i := range want {
		if g, w := mustJSON(got[i]), mustJSON(want[i]); g != w {
			t.Errorf("result of command %d = %s, want %s", i+1, clip(g), clip(w))
		}
	}
}

// goOutput asks the go command directly for what the examples ask it through naya.
func goOutput(t *testing.T, args ...string) map[string]string {
	t.Helper()
	cmd := exec.Command("go", args...)
	cmd.Env = readerEnviron()
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("go %v: %v", args, err)
	}
	var m map[string]string
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("go %v: %v: %s", args, err, out)
	}
	return m
}

func TestREADME_Commands(t *testing.T) {
	w := newWorkshop(t)

	t.Run("validate", func(t *testing.T) {
		w.save(t, "hello.yaml", readmeBlock(t, "file: hello.yaml"))
		w.run(t, "validate", readmeBlock(t, "run: "+readmeShell+" validate"))
	})

	t.Run("hello", func(t *testing.T) {
		shown := readmeText(t, "`curl` では `([^`]+)` のような結果が返る")[0]
		want, ok := decodeJSON(t, []byte(shown)).(M)
		if !ok || mustJSON(want) != shown {
			t.Errorf("the README shows %s, which is not how naya writes an object: %s", shown, mustJSON(want))
		}
		if v, _ := want["version"].(string); !regexp.MustCompile(`^go1\.\d+(\.\d+)?$`).MatchString(v) {
			t.Errorf("the README shows the version %q", v)
		}
		// The README shows a machine with Linux on amd64. What depends on the
		// machine comes from the go command instead; the names stay.
		env := goOutput(t, "env", "-json", "GOVERSION", "GOOS", "GOARCH")
		machine := M{"version": env["GOVERSION"]}
		if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" {
			machine["os"], machine["arch"] = env["GOOS"], env["GOARCH"]
		}
		for k, v := range machine {
			if _, ok := want[k]; !ok {
				t.Errorf("the result in the README has no %q: %s", k, shown)
			}
			want[k] = v
		}

		s := w.serve(t, "hello.yaml", readmeBlock(t, "file: hello.yaml"), "serve")
		doc := jsonDoc(t, s.naya.get(t, "/openapi.json").body)
		if v, _ := doc["openapi"].(string); !strings.HasPrefix(v, "3.1.") {
			t.Errorf("openapi = %q, but the README says 3.1", v)
		}
		if paths, _ := doc["paths"].(M); paths["/go/version"] == nil {
			t.Errorf("the definition lacks /go/version: %s", clip(mustJSON(doc)))
		}
		wantResults(t, s.call(t, "call"), want, doc)
		s.stop(t)

		// "起動せずに `naya openapi -c hello.yaml` でも出力できる"
		args := strings.Fields(readmeText(t, "起動せずに `naya ([^`]+)` でも出力できる")[0])
		cmd := exec.Command(w.naya, args...)
		cmd.Dir, cmd.Env = w.dir, readerEnviron()
		var errOut bytes.Buffer
		cmd.Stderr = &errOut
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("naya %v: %v\n%s", args, err, errOut.String())
		}
		wantResults(t, []any{decodeJSON(t, out)}, doc)
	})

	t.Run("cli", func(t *testing.T) {
		s := w.serve(t, "cli.yaml", readmeBlock(t, "file: cli.yaml"), "serve-cli")
		direct := goOutput(t, "list", "-json=ImportPath,Doc", "net/http")
		if direct["ImportPath"] != "net/http" || direct["Doc"] == "" {
			t.Fatalf("go list gives %v", direct)
		}
		wantResults(t, s.call(t, "call-cli"), M{"package": direct["ImportPath"], "summary": direct["Doc"]})
		query := readmeText(t, "`(name=[^`]+)` は `pattern` に合わないので、`go` を実行せずに400を返す")[0]
		e := wantError(t, s.naya.get(t, "/go/package?"+query), 400, "INVALID_INPUT")
		wantDetail(t, e, "field", "name")
		s.stop(t)
	})

	t.Run("http", func(t *testing.T) {
		said := readmeText(t, "`(https://[^`/]+)(/[^`]*)` が `([^`]+)` を返すとする。.*、`id` と `status` だけを返す")
		base, target, answer := said[0], said[1], said[2]
		data, _ := decodeJSON(t, []byte(answer)).(M)["data"].(M)
		if data["id"] == nil || data["status"] == nil || len(data) < 3 {
			t.Fatalf("the answer in the README must have id, status and more in data: %s", answer)
		}
		token := regexp.MustCompile(`DEVICE_API_TOKEN\s*=\s*"([^"]+)"`).FindStringSubmatch(readmeBlock(t, "run: "+readmeShell+" serve-http"))
		if token == nil {
			t.Fatal("the serve-http example does not set DEVICE_API_TOKEN")
		}
		u := newUpstream(t, func(rw http.ResponseWriter, r *http.Request) {
			if r.RequestURI != target {
				http.Error(rw, "unexpected request", http.StatusNotFound)
				return
			}
			rw.Header().Set("Content-Type", "application/json")
			io.WriteString(rw, answer)
		})
		// Replaced: base_url, with the option that permits http:// for it.
		text := readmeBlock(t, "file: http.yaml")
		line := "      base_url: " + base + "\n"
		if strings.Count(text, line) != 1 {
			t.Fatalf("http.yaml does not contain %q once:\n%s", line, text)
		}
		text = strings.Replace(text, line, "      base_url: "+u.URL+"\n      allow_insecure_http: true\n", 1)

		s := w.serve(t, "http.yaml", text, "serve-http")
		wantResults(t, s.call(t, "call-http"), M{"id": data["id"], "status": data["status"]})
		if n := u.count(); n != 1 {
			t.Errorf("the API received %d requests, want 1: %+v", n, u.seen())
		}
		if r := u.last(t); r.method != "GET" || r.uri != target || !slices.Equal(r.header["Authorization"], []string{"Bearer " + token[1]}) {
			t.Errorf("the API received %s %s with Authorization %q, want GET %s with %q", r.method, r.uri, r.header["Authorization"], target, "Bearer "+token[1])
		}
		s.stop(t)
	})
}

// ---- tables ----

// tableRows returns the cells of all table rows in a Markdown text.
func tableRows(text string) [][]string {
	var rows [][]string
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(line, "|") {
			continue
		}
		cells := strings.Split(strings.ReplaceAll(line, `\|`, "\x00"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(strings.ReplaceAll(cells[i], "\x00", "|"))
		}
		rows = append(rows, cells[1:len(cells)-1])
	}
	return rows
}

// section returns the text from a heading to the next one.
func section(t *testing.T, text, heading string) string {
	t.Helper()
	_, rest, ok := strings.Cut(text, "\n"+heading+"\n")
	if !ok {
		t.Fatalf("there is no section %q", heading)
	}
	rest, _, _ = strings.Cut(rest, "\n#")
	return rest
}

func TestREADME_RefusedCharacters(t *testing.T) {
	// The characters that a value may not contain, end with or start with.
	rule := regexp.MustCompile("((?:`[^`]+`\\s*)+)(?:（U\\+2013〜U\\+2015）)?(?:を|で|から)(含む|終わる|始まる)")
	parse := func(cell string) map[string][]string {
		out := map[string][]string{}
		for _, m := range rule.FindAllStringSubmatch(cell, -1) {
			out[m[2]] = append(out[m[2]], strings.Fields(strings.ReplaceAll(m[1], "`", " "))...)
			slices.Sort(out[m[2]])
		}
		return out
	}
	find := func(doc string, rows [][]string, first string) string {
		t.Helper()
		for _, r := range rows {
			if strings.HasPrefix(r[0], first) {
				return r[1]
			}
		}
		t.Fatalf("%s has no row %q", doc, first)
		return ""
	}
	readme := tableRows(section(t, readRepoFile(t, "README.md"), "### スクリプトを書くときの規則"))
	spec := tableRows(section(t, readRepoFile(t, "SPEC.md"), "### 4.3 Effective schema"))
	for _, c := range []struct {
		readme, spec string
		kinds        []string
	}{
		{"`.cmd`、`.bat`", "バッチファイルの引数", []string{"含む", "終わる"}},
		{"`.ps1`", "PowerShellスクリプトの引数", []string{"含む", "終わる", "始まる"}},
		{"共通", "CLI引数の先頭", []string{"始まる"}},
	} {
		got, want := parse(find("README.md", readme, c.readme)), parse(find("SPEC.md", spec, c.spec))
		if len(want) != len(c.kinds) {
			t.Fatalf("SPEC.md %s: read %v, want rules for %v", c.spec, want, c.kinds)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("README.md refuses %q for %s, SPEC.md §4.3 refuses %q", got, c.readme, want)
		}
	}
	for doc, cell := range map[string]string{"README.md": find("README.md", readme, "共通"), "SPEC.md": find("SPEC.md", spec, "すべての `string`")} {
		if !strings.Contains(cell, "制御文字") {
			t.Errorf("%s does not refuse control characters: %s", doc, cell)
		}
	}
}

func TestREADME_ErrorTable(t *testing.T) {
	type rule struct{ status, details string }
	spec := map[string]rule{}
	for _, r := range tableRows(section(t, readRepoFile(t, "SPEC.md"), "## 9. Error model")) {
		if len(r) == 4 && strings.HasPrefix(r[0], "`") {
			spec[strings.Trim(r[0], "`")] = rule{r[1], r[3]}
		}
	}
	if len(spec) == 0 {
		t.Fatal("SPEC.md §9 has no table of errors")
	}
	code := regexp.MustCompile("^(\\d{3}) `([A-Z_]+)`$")
	n := 0
	for _, r := range tableRows(section(t, readRepoFile(t, "README.md"), "## Troubleshooting")) {
		if r[0] == "症状" || strings.HasPrefix(r[0], "---") || strings.HasPrefix(r[0], "起動エラー") {
			continue
		}
		m := code.FindStringSubmatch(r[0])
		if m == nil {
			t.Errorf("the row %q has no status and code", r[0])
			continue
		}
		n++
		want, ok := spec[m[2]]
		if !ok || want.status != m[1] {
			t.Errorf("README.md has %s with %s, SPEC.md §9 has %q", m[2], m[1], want.status)
		}
		for _, d := range regexp.MustCompile("`details\\.(\\w+)`").FindAllStringSubmatch(strings.Join(r, " "), -1) {
			if !strings.Contains(want.details, "`"+d[1]+"`") {
				t.Errorf("README.md names details.%s for %s, SPEC.md §9 has %q", d[1], m[2], want.details)
			}
		}
	}
	if n == 0 {
		t.Error("README.md has no errors in its table")
	}
}

// The required version of Go is the one of go.mod.
func TestREADME_GoVersion(t *testing.T) {
	got := readmeText(t, `Go (\d[\d.]*\d)以降が必要`)[0]
	m := regexp.MustCompile(`(?m)^go (\S+)$`).FindStringSubmatch(readRepoFile(t, "go.mod"))
	if m == nil || got != m[1] {
		t.Errorf("README.md requires Go %s, go.mod %q", got, m)
	}
}
