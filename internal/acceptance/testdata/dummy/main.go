// Command dummy is a controllable executable used by the acceptance tests.
//
// Its behavior is a JSON object taken from the DUMMY environment variable, or
// from "<executable>.json" when the variable is absent. It never relies on
// any other part of its environment.
package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

type behavior struct {
	Log         string `json:"log"`          // JSON Lines file for invocation records
	Stdout      string `json:"stdout"`       // text written to stdout
	StdoutB64   string `json:"stdout_b64"`   // raw bytes written to stdout
	StdoutBytes int    `json:"stdout_bytes"` // number of filler bytes written to stdout
	StdoutEnv   string `json:"stdout_env"`   // print {"v": <value of this variable>}
	Stderr      string `json:"stderr"`       // text written to stderr
	StderrBytes int    `json:"stderr_bytes"` // number of filler bytes written to stderr
	StderrEnv   string `json:"stderr_env"`   // print the value of this variable to stderr
	Echo        bool   `json:"echo"`         // print {"args": [...]}
	ReadStdin   bool   `json:"read_stdin"`   // read stdin until EOF first
	WaitFile    string `json:"wait_file"`    // block until this file exists
	Hang        bool   `json:"hang"`         // never finish, without any output
	Linger      bool   `json:"linger"`       // never finish after writing the output
	Grandchild  bool   `json:"grandchild"`   // leave a sleeping child that holds stdout
	Leftover    bool   `json:"leftover"`     // leave a sleeping child without any inherited stream
	Escaped     bool   `json:"escaped"`      // like Grandchild, but in a session of its own
	Stubborn    bool   `json:"stubborn"`     // ignore every signal that can be ignored, as do its children
	CloseStdout bool   `json:"close_stdout"` // close stdout after the output
	LateStdout  string `json:"late_stdout"`  // leave a child that writes this to stdout once LateFile exists
	LateFile    string `json:"late_file"`    // awaited by the late child, or before the end if there is none
	Exit        int    `json:"exit"`
}

func main() {
	// A safety net so that a failing test cannot leave processes forever.
	time.AfterFunc(90*time.Second, func() { os.Exit(99) })

	if len(os.Args) == 2 && os.Args[1] == "grandchild-sleep" {
		select {}
	}
	if len(os.Args) == 4 && os.Args[1] == "grandchild-late" {
		await(os.Args[2])
		io.WriteString(os.Stdout, os.Args[3])
		return
	}

	exe, err := os.Executable()
	check(err)
	raw := []byte(os.Getenv("DUMMY"))
	if len(raw) == 0 {
		raw, err = os.ReadFile(exe + ".json")
		check(err)
	}
	var b behavior
	check(json.Unmarshal(raw, &b))

	environ, err := os.ReadFile("/proc/self/environ")
	check(err)
	var env []string
	if s := strings.TrimSuffix(string(environ), "\x00"); s != "" {
		env = strings.Split(s, "\x00")
	}
	cwd, _ := os.Getwd()
	record(b.Log, map[string]any{
		"event": "start", "pid": os.Getpid(), "pgid": syscall.Getpgrp(),
		"argv": os.Args, "env": env, "exe": exe, "cwd": cwd,
	})

	if b.Stubborn {
		signal.Ignore() // inherited by the children
	}
	if b.ReadStdin {
		in, err := io.ReadAll(os.Stdin)
		record(b.Log, map[string]any{"event": "stdin", "bytes": len(in), "ok": err == nil})
	}
	if b.Grandchild || b.Leftover || b.Escaped || b.LateStdout != "" {
		c := exec.Command(exe, "grandchild-sleep")
		if b.LateStdout != "" {
			c = exec.Command(exe, "grandchild-late", b.LateFile, b.LateStdout)
		}
		if !b.Leftover {
			c.Stdout = os.Stdout
			c.Stderr = os.Stderr
		}
		c.SysProcAttr = &syscall.SysProcAttr{Setsid: b.Escaped}
		check(c.Start())
		record(b.Log, map[string]any{"event": "grandchild", "pid": c.Process.Pid})
	}
	if b.WaitFile != "" {
		await(b.WaitFile)
	}
	if b.Hang {
		select {}
	}

	filler(os.Stderr, b.StderrBytes)
	io.WriteString(os.Stderr, b.Stderr)
	if b.StderrEnv != "" {
		io.WriteString(os.Stderr, os.Getenv(b.StderrEnv))
	}

	filler(os.Stdout, b.StdoutBytes)
	io.WriteString(os.Stdout, b.Stdout)
	if b.StdoutB64 != "" {
		d, err := base64.StdEncoding.DecodeString(b.StdoutB64)
		check(err)
		os.Stdout.Write(d)
	}
	if b.StdoutEnv != "" {
		json.NewEncoder(os.Stdout).Encode(map[string]string{"v": os.Getenv(b.StdoutEnv)})
	}
	if b.Echo {
		json.NewEncoder(os.Stdout).Encode(map[string]any{"args": os.Args[1:]})
	}
	if b.CloseStdout {
		check(os.Stdout.Close())
		record(b.Log, map[string]any{"event": "closed"})
	}
	if b.LateFile != "" && b.LateStdout == "" {
		await(b.LateFile)
	}
	if b.Linger {
		select {}
	}
	record(b.Log, map[string]any{"event": "finish"})
	os.Exit(b.Exit)
}

func await(path string) {
	for {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func filler(w io.Writer, n int) {
	chunk := bytes.Repeat([]byte("x"), 32<<10)
	for n > 0 {
		k := min(n, len(chunk))
		if _, err := w.Write(chunk[:k]); err != nil {
			return
		}
		n -= k
	}
}

func record(path string, v any) {
	if path == "" {
		return
	}
	line, err := json.Marshal(v)
	check(err)
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	check(err)
	_, err = f.Write(append(line, '\n'))
	check(err)
	check(f.Close())
}

func check(err error) {
	if err != nil {
		io.WriteString(os.Stderr, "dummy: "+err.Error()+"\n")
		os.Exit(98)
	}
}
