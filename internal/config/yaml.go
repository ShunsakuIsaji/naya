package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Errors is every problem found in a configuration.
type Errors []error

func (e Errors) Error() string {
	lines := make([]string, len(e))
	for i, err := range e {
		lines[i] = err.Error()
	}
	return strings.Join(lines, "\n")
}

// decoder walks YAML nodes strictly and collects errors with positions.
type decoder struct {
	file string
	errs Errors
}

func (d *decoder) errorf(n *yaml.Node, path, format string, args ...any) {
	where := path
	if where == "" {
		where = "(root)"
	}
	line := 0
	if n != nil {
		line = n.Line
	}
	d.errs = append(d.errs, fmt.Errorf("%s:%d: %s: %s", d.file, line, where, fmt.Sprintf(format, args...)))
}

// parse returns the single root node of the document.
func (d *decoder) parse(data []byte) *yaml.Node {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	var doc, extra yaml.Node
	if err := dec.Decode(&doc); err != nil {
		if errors.Is(err, io.EOF) {
			err = errors.New("the file is empty")
		}
		d.errs = append(d.errs, fmt.Errorf("%s: %w", d.file, err))
		return nil
	}
	if err := dec.Decode(&extra); err == nil {
		d.errorf(&extra, "", "only one YAML document is allowed")
	} else if !errors.Is(err, io.EOF) {
		d.errs = append(d.errs, fmt.Errorf("%s: %w", d.file, err))
	}
	d.checkTree(&doc, "")
	if len(d.errs) > 0 || len(doc.Content) == 0 {
		return nil
	}
	return doc.Content[0]
}

// expanded matches the places where {{name}} is replaced or, for literal, any
// {{ is deliberately kept (SPEC §7.1). Malformed ones are reported later.
var expanded = regexp.MustCompile(`(?s)^operations\[[0-9]+\]\.(cli\.args\[[0-9]+\](\.literal)?|http\.path|http\.query\..*)$`)

// checkTree rejects duplicate keys, non-string keys, anchors, aliases and
// any {{ where placeholders are not expanded.
func (d *decoder) checkTree(n *yaml.Node, path string) {
	tagNumber(n)
	if n.Kind == yaml.AliasNode || n.Anchor != "" {
		d.errorf(n, path, "anchors and aliases are not supported")
		return
	}
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "{{") && !expanded.MatchString(path) {
		d.errorf(n, path, "{{ is not allowed here")
	}
	if n.Kind != yaml.MappingNode {
		for i, c := range n.Content {
			p := path
			if n.Kind == yaml.SequenceNode {
				p = fmt.Sprintf("%s[%d]", path, i)
			}
			d.checkTree(c, p)
		}
		return
	}
	seen := map[string]bool{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		tagNumber(k)
		if k.Kind == yaml.AliasNode || k.Anchor != "" {
			d.errorf(k, path, "anchors and aliases are not supported")
			continue
		}
		if k.Kind != yaml.ScalarNode || k.Tag != "!!str" {
			d.errorf(k, path, "keys must be strings")
			continue
		}
		if seen[k.Value] {
			d.errorf(k, path, "duplicate key %q", k.Value)
		}
		seen[k.Value] = true
		if strings.Contains(k.Value, "{{") {
			d.errorf(k, path, "keys must not contain {{")
		}
		d.checkTree(n.Content[i+1], child(path, k.Value))
	}
}

// tooLarge reports whether v is a number that the YAML library took for a
// string only because it is out of range. It parses v like the library does.
func tooLarge(v string) bool {
	if v == "" || !strings.ContainsRune("+-.0123456789", rune(v[0])) || strings.ContainsAny(v, "pP") {
		return false
	}
	if v[0] != '.' {
		v = strings.ReplaceAll(v, "_", "")
	}
	_, ie := strconv.ParseInt(v, 0, 64)
	_, fe := strconv.ParseFloat(v, 64)
	return errors.Is(ie, strconv.ErrRange) || errors.Is(fe, strconv.ErrRange)
}

// tagNumber corrects the tag of unquoted, untagged (Style 0) numbers that are
// out of range for the YAML library.
func tagNumber(n *yaml.Node) {
	if n.Kind == yaml.ScalarNode && n.Style == 0 && n.Tag == "!!str" && tooLarge(n.Value) {
		n.Tag = "!!float"
	}
}

func child(path, name string) string {
	if path == "" {
		return name
	}
	return path + "." + name
}

type fields map[string]*yaml.Node

// fields returns the members of a mapping, rejecting names not listed.
func (d *decoder) fields(n *yaml.Node, path string, allowed ...string) fields {
	if n.Kind != yaml.MappingNode {
		d.errorf(n, path, "must be a mapping")
		return nil
	}
	m := fields{}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k := n.Content[i]
		if !slices.Contains(allowed, k.Value) {
			d.errorf(k, path, "unknown field %q", k.Value)
			continue
		}
		m[k.Value] = n.Content[i+1]
	}
	return m
}

// require reports missing members of a mapping.
func (d *decoder) require(n *yaml.Node, path string, m fields, names ...string) bool {
	if m == nil {
		return false
	}
	ok := true
	for _, name := range names {
		if m[name] == nil {
			d.errorf(n, path, "missing required field %q", name)
			ok = false
		}
	}
	return ok
}

func (d *decoder) str(n *yaml.Node, path string) (string, bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!str" {
		d.errorf(n, path, "must be a string (quote the value)")
		return "", false
	}
	return n.Value, true
}

func (d *decoder) integer(n *yaml.Node, path string, min, max int) (int, bool) {
	var v int
	if n.Kind != yaml.ScalarNode || n.Tag != "!!int" || n.Decode(&v) != nil || v < min || v > max {
		d.errorf(n, path, "must be an integer from %d to %d", min, max)
		return 0, false
	}
	return v, true
}

func (d *decoder) boolean(n *yaml.Node, path string) (value, ok bool) {
	if n.Kind != yaml.ScalarNode || n.Tag != "!!bool" || n.Decode(&value) != nil {
		d.errorf(n, path, "must be true or false")
		return false, false
	}
	return value, true
}

func (d *decoder) match(n *yaml.Node, path string, re *regexp.Regexp) (string, bool) {
	s, ok := d.str(n, path)
	if ok && !re.MatchString(s) {
		d.errorf(n, path, "must match %s", re)
		return "", false
	}
	return s, ok
}
