package secret

import (
	"errors"
	"strings"
	"testing"
)

func TestParseValues(t *testing.T) {
	t.Setenv("FROM_ENV", "env")
	t.Setenv("ASKED", "")
	ask := func(key string) (string, error) { return "typed " + key, nil }
	got, err := parseValues([]string{"GIVEN=a=b=", "FROM_ENV", "ASKED"}, ask)
	if err != nil || len(got) != 3 || string(got["GIVEN"]) != "a=b=" || string(got["FROM_ENV"]) != "env" || string(got["ASKED"]) != "typed ASKED" {
		t.Errorf("got %q, %v", got, err)
	}

	for name, args := range map[string][]string{
		"not a variable name": {"my-topsecret=topsecret"},
		"starts with a digit": {"1A=topsecret"},
		"only a value":        {"topsecret/=="},
		"no key":              {"=topsecret"},
		"same key twice":      {"A=topsecret", "A=topsecret"},
		"set by Knative":      {"PORT=topsecret"},
		"empty":               {"A="},
		"no terminal":         {"ASKED"},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := parseValues(args, func(string) (string, error) { return "", errors.New("no terminal") })
			if err == nil || strings.Contains(err.Error(), "topsecret") {
				t.Errorf("got error %v", err)
			}
		})
	}
	// Some terminals return nothing instead of an error
	if _, err := parseValues([]string{"ASKED"}, func(string) (string, error) { return "", nil }); err == nil {
		t.Error("an empty value was accepted")
	}
}

func TestCreateDoesNotPrintMisplacedValue(t *testing.T) {
	c := newCreateCommand()
	c.SetArgs([]string{"A=topsecret", "B=topsecret"})
	var out strings.Builder
	c.SetOut(&out)
	c.SetErr(&out)
	if err := c.Execute(); err == nil || strings.Contains(err.Error()+out.String(), "topsecret") {
		t.Errorf("got error %v and output:\n%s", err, out.String())
	}
}
