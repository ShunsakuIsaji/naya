package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/windows"
)

// noCurrentDir names the variable that keeps cmd.exe from looking for programs
// in the working directory, whatever its value is.
const noCurrentDir = "NoDefaultCurrentDirectoryInExePath"

// reservedEnv lists what cli.env cannot set (SPEC §7.4).
var reservedEnv = []string{"HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", noCurrentDir}

func sameEnvName(a, b string) bool { return strings.EqualFold(a, b) }

// baseEnv returns what a command gets in addition to cli.env. On Windows
// lookup ignores the case of names, like the OS.
func baseEnv(ambient bool, lookup func(string) (string, bool)) ([]EnvVar, error) {
	env := present(lookup, "SystemRoot", "SystemDrive", "windir", "ComSpec", "PATHEXT", "TEMP", "TMP", "ProgramData", "ProgramFiles", "ProgramFiles(x86)")
	env = append(env, EnvVar{Name: noCurrentDir, Value: "1"}) // never naya's own value
	if ambient {
		return append(env, present(lookup, "HOME", "USERPROFILE", "HOMEDRIVE", "HOMEPATH", "APPDATA", "LOCALAPPDATA", "USERNAME", "PATH")...), nil
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	root, err := windows.GetSystemWindowsDirectory()
	if err != nil {
		return nil, err
	}
	// Must never exist, so that tools cannot find stored credentials. Nothing
	// can be created below a file, and ntdll.dll always is one. All characters
	// are valid, as some libraries fail on a path with others.
	noHome := filepath.Join(system, "ntdll.dll", "nonexistent")
	for _, k := range []string{"HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA"} {
		env = append(env, EnvVar{Name: k, Value: noHome})
	}
	return append(env, EnvVar{Name: "PATH", Value: system + ";" + root}), nil
}

// resolveCommand returns the absolute path of the executable, or a problem to
// report after the command (SPEC §7.4).
func resolveCommand(c *CLI) (path, problem string) {
	// Each candidate is absolute, so that LookPath applies PATHEXT but never
	// looks at the current directory.
	var candidates []string
	switch {
	case filepath.IsAbs(c.Command):
		candidates = []string{c.Command}
	case strings.ContainsAny(c.Command, `\/:`):
		return "", "must be a command name or an absolute path"
	default:
		for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
			if filepath.IsAbs(dir) {
				candidates = append(candidates, filepath.Join(dir, c.Command))
			}
		}
	}
	for _, full := range candidates {
		p, err := exec.LookPath(full)
		if err != nil {
			continue
		}
		const incomplete = "was found only with an extension other than .exe and .com; write the file name with its extension"
		if added := p[len(full):]; added != "" && !strings.EqualFold(added, ".exe") && !strings.EqualFold(added, ".com") {
			return "", incomplete
		}
		// This removes trailing dots and spaces like CreateProcess does, which
		// would otherwise run "x.cmd." as a batch file by itself.
		if p, err = filepath.Abs(p); err != nil {
			continue
		}
		if scriptOf(p) != c.Script {
			return "", incomplete
		}
		if c.Script == Batch && strings.ContainsAny(p, batchSpecial) {
			return "", "is a batch file whose path contains one of " + batchSpecial
		}
		return p, ""
	}
	return "", "was not found as an executable on an absolute path"
}
