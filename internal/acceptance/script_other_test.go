//go:build !windows

package acceptance

import (
	"path/filepath"
	"testing"
)

// The last sentence of ACCEPTANCE.md §10a and SPEC §7.4: scripts of Windows
// are refused when the command is resolved, although a file that the system
// could execute is there. What does not resolve it still works.
func TestWIN06_ScriptsNeedWindows(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	env := map[string]string{"PATH": dir}
	for _, name := range []string{"tool", "tool.cmd", "tool.bat", "tool.ps1", "tool.CMD", "tool.Ps1"} {
		placeDummy(t, filepath.Join(dir, name))
		for form, command := range map[string]string{"name": name, "path": filepath.Join(dir, name)} {
			t.Run(form+"_"+name, func(t *testing.T) {
				cfg := config(cliOp("run_script", "/run", command, A{"x"}, nil, nil))
				text, port := prepare(t, cfg)
				file := writeConfig(t, text)
				for _, sub := range []string{"validate", "openapi"} {
					if code, _, errOut := runCLI(t, env, sub, "-c", file); code != 0 {
						t.Errorf("naya %s: exit code = %d, want 0\n%s", sub, code, errOut)
					}
				}
				code, out, errOut := runCLI(t, env, "validate", "-c", file, "--check-env")
				if name == "tool" {
					if code != 0 {
						t.Errorf("without an extension: exit code = %d, want 0\n%s", code, errOut)
					}
					return
				}
				if code != 1 {
					t.Errorf("naya validate --check-env: exit code = %d, want 1\n%s%s", code, out, errOut)
				}
				wantLocated(t, cfg, out+errOut, 0, []string{"command"})
				wantLocated(t, cfg, refused(t, text, port, env), 0, []string{"command"})
			})
		}
	}
}
