package config_test

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// TestScriptConstraintsAgreeWithReference is WIN-06 and SPEC §4.3: for scripts,
// naya's own verdict, the published schema as an independent validator reads
// it, and the table of the specification agree, on every system.
func TestScriptConstraintsAgreeWithReference(t *testing.T) {
	alphabet := []rune("\"%!^&|<>\\-–—―ab ;=,()'`$*.\u2010\u2212\uff02\uff05\uff06\uff3c日\x00\n\u0085")
	values := []string{"", `\`, `a\`, `a\\`, `\a`, "–", "—x", "―x", "-", "a–", "%PATH%", `"`, "a\n", "a\\\n"}
	r := rand.New(rand.NewPCG(5, 6))
	for range 2000 {
		var b strings.Builder
		for range r.IntN(5) {
			b.WriteRune(alphabet[r.IntN(len(alphabet))])
		}
		values = append(values, b.String())
	}
	for command, kind := range map[string]string{
		"tool.cmd": "batch", "tool.BAT": "batch", "tool.ps1": "powershell", "tool.Ps1": "powershell",
		"tool": "", "tool.exe": "", "tool.ps1.exe": "",
	} {
		for arg, head := range map[string]bool{"{{v}}": true, "v={{v}}": false} {
			t.Run(command+" "+arg, func(t *testing.T) {
				d := cliDoc(l{arg}, m{"v": strSchema("^(?s:.*)$")})
				holder, key := at(d, "cli.command")
				holder[key] = command
				in := mustParse(t, d).Operations[0].Input
				ref := reference(t, toJSON(t, in.JSON()))
				accepted := 0
				for _, v := range values {
					dashes, banned := []string{"-"}, ""
					switch kind {
					case "batch":
						banned = `"%!^&|<>`
					case "powershell":
						dashes, banned = []string{"-", "–", "—", "―"}, `"`
					}
					want := !control(v) && !(head && slices.ContainsFunc(dashes, func(d string) bool { return strings.HasPrefix(v, d) }))
					if banned != "" {
						want = want && !strings.ContainsAny(v, banned) && !strings.HasSuffix(v, `\`)
					}
					got, published := in.Validate(m{"v": v}) == nil, ref.Validate(m{"v": v}) == nil
					if got != want || published != want {
						t.Errorf("%q: naya accepts = %v, the published schema = %v, want %v", v, got, published, want)
					}
					if want {
						accepted++
					}
				}
				if accepted < 100 || accepted > len(values)-100 {
					t.Errorf("one-sided sample: %d of %d accepted", accepted, len(values))
				}
			})
		}
	}
}
