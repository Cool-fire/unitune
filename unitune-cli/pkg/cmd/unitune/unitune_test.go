package unitune

import (
	"bytes"
	"strings"
	"testing"
)

func TestErrorOutput(t *testing.T) {
	for name, tc := range map[string]struct {
		args      []string
		wantUsage bool
	}{
		"runtime error":   {[]string{"deployment", "describe", "Bad_Name"}, false}, // fails before it calls AWS
		"unknown flag":    {[]string{"deployment", "list", "--nope"}, true},
		"wrong arguments": {[]string{"deployment", "describe"}, true},
	} {
		t.Run(name, func(t *testing.T) {
			var out bytes.Buffer
			c := NewCommand()
			c.SetArgs(tc.args)
			c.SetOut(&out)
			c.SetErr(&out)
			err := c.Execute()
			if err == nil {
				t.Fatal("got no error")
			}
			if strings.Contains(out.String(), "Usage:") != tc.wantUsage {
				t.Errorf("want usage %v, got %q", tc.wantUsage, out.String())
			}
			if strings.Contains(out.String(), err.Error()) { // main prints it
				t.Errorf("cobra prints the error: %q", out.String())
			}
		})
	}
}
