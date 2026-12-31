package config

import (
	"os"
	"regexp"
	"testing"
)

// CFG-01: the example in the specification must stay valid.
func TestSpecExample(t *testing.T) {
	spec, err := os.ReadFile("../../SPEC.md")
	if err != nil {
		t.Fatal(err)
	}
	m := regexp.MustCompile("(?s)```yaml\n(.*?)```").FindSubmatch(spec)
	c, err := Parse("SPEC.md", m[1])
	if err != nil {
		t.Fatal(err)
	}
	if got := c.AmbientOperations(); len(got) != 1 || got[0] != "list_device_logs" {
		t.Errorf("ambient operations = %v", got)
	}
}
