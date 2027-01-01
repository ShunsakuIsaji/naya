//go:build unix

package main

import (
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// environ returns the environment as the kernel holds it, before anything in
// this process could have changed it.
func environ() []string {
	b, err := os.ReadFile("/proc/self/environ")
	check(err)
	if s := strings.TrimSuffix(string(b), "\x00"); s != "" {
		return strings.Split(s, "\x00")
	}
	return nil
}

func describe(start map[string]any) { start["pgid"] = syscall.Getpgrp() }

func escape(c *exec.Cmd) { c.SysProcAttr = &syscall.SysProcAttr{Setsid: true} }

func systemRole() bool { return false }
