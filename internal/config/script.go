package config

import (
	"maps"
	"regexp/syntax"
	"slices"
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

// lineBreaks end the command line of a batch file (LF) or vanish from it (CR).
const lineBreaks = "\r\n"

// dashes lists what PowerShell takes for "-" at the start of a parameter name:
// "-" itself and U+2013 to U+2015.
const dashes = "-\u2013\u2014\u2015"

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
			if c.Script == Batch && strings.ContainsAny(part.Literal, lineBreaks) {
				d.errorf(n, path, "fixed text passed to a batch file must not contain line breaks")
			}
		}
		if endsWithBackslash(t, input) {
			d.errorf(n, path, `an argument of a script must not end with \, also when placeholders after it are empty`)
		}
		if c.Script == PowerShell && canBe(t, "--%", input, nil) {
			d.errorf(n, path, "an argument of a PowerShell script must not be --%%")
		}
		if c.Script == PowerShell && takesNext(t, input) {
			d.errorf(n, path, "PowerShell would take the next argument as the value if this one is, or expands to, a name that ends with its first colon, such as -Name:; pass the name without the colon and the value as separate arguments, or make sure that a value always follows the colon (minLength: 1 or a stricter pattern)")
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
		if !canBe(t[i:i+1], "", input, nil) {
			return false
		}
	}
	return false
}

// canBe reports whether t can expand to text, which must not be something an
// integer or boolean expands to. values holds what the placeholders before t
// stand for, so that a repeated one has the same value everywhere.
func canBe(t Template, text string, input *schema.Schema, values map[string]string) bool {
	if len(t) == 0 {
		return text == ""
	}
	if t[0].Var == "" {
		rest, ok := strings.CutPrefix(text, t[0].Literal)
		return ok && canBe(t[1:], rest, input, values)
	}
	if value, ok := values[t[0].Var]; ok {
		rest, ok := strings.CutPrefix(text, value)
		return ok && canBe(t[1:], rest, input, values)
	}
	s := input.Property(t[0].Var)
	if !s.HasType("string") {
		return false
	}
	for i := range len(text) + 1 {
		if s.Validate(text[:i]) != nil {
			continue
		}
		bound := map[string]string{t[0].Var: text[:i]}
		maps.Copy(bound, values)
		if canBe(t[1:], text[i:], input, bound) {
			return true
		}
	}
	return false
}

// takesNext reports whether t is, or can expand to, a dash, a name and a final
// colon, the first one in t. PowerShell then binds the next argument to that
// name. Where a pattern is hard to judge, the answer is true. Repeated
// placeholders count as independent.
func takesNext(t Template, input *schema.Schema) bool {
	// What the text so far can be: empty, a dash and no colon, or complete.
	empty, open, complete := true, false, false
	for _, part := range t {
		if part.Var == "" {
			if part.Literal == "" {
				continue
			}
			open = open || empty && strings.ContainsRune(dashes, []rune(part.Literal)[0])
			free, ends := colonIn(part.Literal)
			empty, open, complete = false, open && free, open && ends
			continue
		}
		s := input.Property(part.Var)
		if !s.HasType("string") {
			empty, complete = false, false // never empty, and without a colon
			continue
		}
		// A value at the start of an argument cannot begin with a dash, so
		// only an empty one leaves a way to go on from there.
		blank := s.Validate("") == nil
		free, ends := colonInValues(s)
		empty, open, complete = empty && blank, open && free, complete && blank || open && ends
	}
	return complete
}

// colonIn reports whether text has no colon, and whether its first one is its
// last character.
func colonIn(text string) (free, ends bool) {
	i := strings.IndexByte(text, ':')
	return i < 0, i >= 0 && i == len(text)-1
}

// colonInValues reports which results of colonIn the strings that s accepts can
// have. It is exact for enum and const. For a pattern it ignores assertions and
// the other keywords, which can only add results.
func colonInValues(s *schema.Schema) (free, ends bool) {
	if s.Enum != nil || s.HasConst {
		for _, v := range append(slices.Clone(s.Enum), s.Const) {
			if text, ok := v.(string); ok && s.Validate(text) == nil {
				f, e := colonIn(text)
				free, ends = free || f, ends || e
			}
		}
		return free, ends
	}
	if s.Pattern == nil {
		return true, true
	}
	re, err := syntax.Parse(s.Pattern.String(), syntax.Perl)
	if err != nil {
		return true, true
	}
	prog, err := syntax.Compile(re.Simplify())
	if err != nil {
		return true, true
	}
	// Walk the program without a colon, and after one that was the last
	// character. The pattern is anchored, so a match covers the whole value.
	type state struct {
		pc    uint32
		colon bool
	}
	seen := map[state]bool{}
	todo := []state{{pc: uint32(prog.Start)}}
	for len(todo) > 0 {
		at := todo[len(todo)-1]
		todo = todo[:len(todo)-1]
		if seen[at] {
			continue
		}
		seen[at] = true
		inst := &prog.Inst[at.pc]
		switch inst.Op {
		case syntax.InstMatch:
			free, ends = free || !at.colon, ends || at.colon
		case syntax.InstAlt, syntax.InstAltMatch:
			todo = append(todo, state{inst.Out, at.colon}, state{inst.Arg, at.colon})
		case syntax.InstCapture, syntax.InstNop, syntax.InstEmptyWidth:
			todo = append(todo, state{inst.Out, at.colon})
		case syntax.InstRune, syntax.InstRune1, syntax.InstRuneAny, syntax.InstRuneAnyNotNL:
			if at.colon {
				continue
			}
			if inst.MatchRune(':') {
				todo = append(todo, state{inst.Out, true})
			}
			if slices.ContainsFunc(inst.Rune, func(r rune) bool { return r != ':' }) {
				todo = append(todo, state{inst.Out, false})
			}
		}
	}
	return free, ends
}
