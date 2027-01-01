//go:build !windows

package config

import (
	"os/exec"
	"path/filepath"
)

const (
	// noHome must never exist, so that tools cannot find stored credentials.
	// Not even root can create entries in /proc, so a tool cannot make it.
	noHome      = "/proc/nonexistent"
	defaultPath = "/usr/bin:/bin"
)

// reservedEnv lists what cli.env cannot set, besides HOME, which is refused
// without looking at the environment.
var reservedEnv []string

func sameEnvName(a, b string) bool { return a == b }

// baseEnv returns what a command gets in addition to cli.env.
func baseEnv(ambient bool, lookup func(string) (string, bool)) ([]EnvVar, error) {
	if ambient {
		return present(lookup, "HOME", "USER", "PATH"), nil
	}
	return []EnvVar{{Name: "HOME", Value: noHome}, {Name: "PATH", Value: defaultPath}}, nil
}

// resolveCommand returns the absolute path of the executable, or a problem to
// report after the command.
func resolveCommand(c *CLI) (path, problem string) {
	if c.Script != NoScript {
		return "", "is a script for Windows and cannot run on this OS"
	}
	p, err := exec.LookPath(c.Command)
	if err != nil || !filepath.IsAbs(p) {
		return "", "was not found as an executable on an absolute path"
	}
	return p, ""
}
