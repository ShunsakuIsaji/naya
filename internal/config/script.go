package config

import (
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/ShunsakuIsaji/naya/internal/schema"
)

// Script says which interpreter a command needs (SPEC §7.4). It follows from
// the extension alone, so that every OS derives the same effective schema.
type Script int

const (
	NoScript   Script = iota
	Batch             // cmd.exe
	PowerShell        // Windows PowerShell 5.1
)

// batchSpecial lists the characters that cmd.exe or a batch file can
// interpret even between quotation marks or after removing them.
const batchSpecial = `"%!^&|<>`

func scriptOf(command string) Script {
	if len(command) < 4 {
		return NoScript
	}
	switch strings.ToLower(command[len(command)-4:]) {
	case ".cmd", ".bat":
		return Batch
	case ".ps1":
		return PowerShell
	}
	return NoScript
}

// forbidFor adds the constraints on a string expanded in a script argument.
func forbidFor(script Script, s *schema.Schema, leading bool) {
	switch script {
	case Batch:
		s.Forbid("[" + batchSpecial + "]")
	case PowerShell:
		s.Forbid(`"`)
		if leading {
			// PowerShell takes these dashes (U+2013 to U+2015) for "-". They are
			// written as they are because RE2 and ECMA-262 escape them differently.
			s.Forbid("^[\u2013\u2014\u2015]")
		}
	default:
		return
	}
	s.Forbid(`\\$`)
}

// scriptArgs checks the fixed parts of script arguments. It runs after all
// arguments were read, when the effective schema is complete.
func (d *decoder) scriptArgs(n *yaml.Node, path string, c *CLI, input *schema.Schema) {
	if c.Script == NoScript {
		return
	}
	special := batchSpecial
	if c.Script == PowerShell {
		special = `"`
	}
	for i, t := range c.Args { // one per element of n
		n, path := n.Content[i], path+"["+strconv.Itoa(i)+"]"
		for _, part := range t {
			if part.Var == "" && strings.ContainsAny(part.Literal, special) {
				d.errorf(n, path, "fixed text passed to this kind of script must not contain any of %s", special)
			}
		}
		if endsWithBackslash(t, input) {
			d.errorf(n, path, `an argument of a script must not end with \, also when placeholders after it are empty`)
		}
		if c.Script == PowerShell && canBe(t, "--%", input) {
			d.errorf(n, path, "an argument of a PowerShell script must not be --%%")
		}
	}
}

// endsWithBackslash reports whether fixed text that ends with \ can end the
// expanded argument. Values that end with \ are refused by the schema.
func endsWithBackslash(t Template, input *schema.Schema) bool {
	for i := len(t) - 1; i >= 0; i-- {
		if t[i].Var == "" {
			return strings.HasSuffix(t[i].Literal, `\`)
		}
		if !canBe(t[i:i+1], "", input) {
			return false
		}
	}
	return false
}

// canBe reports whether t can expand to text, which must not be something an
// integer or boolean expands to. Repeated placeholders count as independent.
func canBe(t Template, text string, input *schema.Schema) bool {
	if len(t) == 0 {
		return text == ""
	}
	if t[0].Var == "" {
		rest, ok := strings.CutPrefix(text, t[0].Literal)
		return ok && canBe(t[1:], rest, input)
	}
	s := input.Property(t[0].Var)
	if !s.HasType("string") {
		return false
	}
	for i := range len(text) + 1 {
		if s.Validate(text[:i]) == nil && canBe(t[1:], text[i:], input) {
			return true
		}
	}
	return false
}
