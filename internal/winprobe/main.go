//go:build windows

// Command winprobe is a temporary experiment: which argument values reach a
// program unchanged through .cmd and .ps1 wrappers.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "dump" {
		b, _ := json.Marshal(os.Args[2:])
		os.Stdout.Write(b)
		return
	}
	dir, _ := os.MkdirTemp("", "probe dir")
	self, _ := os.Executable()
	write := func(name, body string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			panic(err)
		}
		return p
	}
	canary := filepath.Join(dir, "canary")
	type target struct {
		name string
		run  func(ctx context.Context, v string) *exec.Cmd
	}
	var ts []target
	cmdexe := filepath.Join(os.Getenv("SystemRoot"), "System32", "cmd.exe")
	batch := func(name, body string, trail bool) {
		p := write(name+".cmd", "@echo off\r\n"+strings.ReplaceAll(body, "SELF", `"`+self+`"`)+"\r\n")
		ts = append(ts, target{"cmd-" + name, func(ctx context.Context, v string) *exec.Cmd {
			c := exec.CommandContext(ctx, cmdexe)
			if trail {
				n := len(v) - len(strings.TrimRight(v, `\`))
				v += strings.Repeat(`\`, n)
			}
			c.SysProcAttr = &syscall.SysProcAttr{CmdLine: `"` + cmdexe + `" /d /e:on /v:off /s /c ""` + p + `" "fixed" "` + v + `" "last""`}
			return c
		}})
	}
	batch("star", "SELF dump %*", false)
	batch("star-doubled", "SELF dump %*", true)
	batch("tilde-quoted", `SELF dump "%~1" "%~2" "%~3"`, false)
	batch("bare-unquoted", `SELF dump %~1 %~2 %~3`, false)
	batch("set", "set \"X=%~2\"\r\nSELF dump fixed \"%X%\" last", false)
	batch("call", "call SELF dump %*", false)
	batch("delayed", "setlocal enabledelayedexpansion\r\nSELF dump %*", false)
	// The direct way, which os/exec uses for a .cmd file.
	gp := write("go.cmd", "@echo off\r\n\""+self+"\" dump %*\r\n")
	ts = append(ts, target{"go-os-exec", func(ctx context.Context, v string) *exec.Cmd {
		return exec.CommandContext(ctx, gp, "fixed", v, "last")
	}})
	for _, sh := range []string{"powershell.exe", "pwsh.exe"} {
		ps := func(name, body string) {
			p := write(name+".ps1", strings.ReplaceAll(body, "SELF", `& "`+self+`"`))
			ts = append(ts, target{sh + "-" + name, func(ctx context.Context, v string) *exec.Cmd {
				return exec.CommandContext(ctx, sh, "-NoLogo", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", p, "fixed", v, "last")
			}})
		}
		ps("json", "[Console]::OutputEncoding=[Text.Encoding]::UTF8; [Console]::Out.Write((ConvertTo-Json -Compress -InputObject @($args)))")
		ps("param", "param([string]$A,[string]$B,[string]$C) [Console]::OutputEncoding=[Text.Encoding]::UTF8; [Console]::Out.Write((ConvertTo-Json -Compress -InputObject @($A,$B,$C)))")
		ps("native", "SELF dump @args")
	}
	var vs []string
	for c := ' '; c <= '~'; c++ {
		vs = append(vs, "x"+string(c)+"y")
	}
	vs = append(vs, "", `a\`, `a\\`, `a b\`, "a b", "%PATH%", "%OS", "!OS!", "x&echo INJECTED>"+canary, `x"&echo INJECTED>`+canary+`&"`, "x|more", "-x", "-A", "-Command", "/?", "a,b;c=d", "$env:OS", "$(1+1)", "`n", "é", "日本語", "x＂&echo INJECTED", "@{a=1}", "-x:y", "--%", "*", "010", "$true", "a\u00a0b", "–x", "“x”")
	for _, t := range ts {
		start, bad := time.Now(), 0
		for _, v := range vs {
			if strings.Contains(t.name, "json") || strings.Contains(t.name, "param") || strings.Contains(t.name, "native") {
				if len(v) == 3 && v[0] == 'x' && (v[1] >= 'a' && v[1] <= 'z' || v[1] >= 'A' && v[1] <= 'Z' || v[1] >= '0' && v[1] <= '9') {
					continue // slow to start; letters are of no interest
				}
			}
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			c := t.run(ctx, v)
			out, err := c.Output()
			cancel()
			want, _ := json.Marshal([]string{"fixed", v, "last"})
			var got []string
			json.Unmarshal(out, &got)
			g, _ := json.Marshal(got)
			_, cerr := os.Stat(canary)
			inj := cerr == nil
			os.Remove(canary)
			if string(g) != string(want) || inj {
				bad++
				s := strings.TrimSpace(string(out))
				if len(s) > 160 {
					s = s[:160]
				}
				fmt.Printf("%s: %q injected=%v err=%v got=%q\n", t.name, v, inj, err, s)
			}
		}
		fmt.Printf("== %s: %d of %d changed, %v\n", t.name, bad, len(vs), time.Since(start).Round(time.Second))
	}
}
