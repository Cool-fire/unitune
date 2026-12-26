package deploy

import (
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/util/validation"
)

func TestNewBuildID(t *testing.T) {
	a, b := newBuildID(), newBuildID()
	if a == b {
		t.Errorf("two builds got the same ID %q", a)
	}
	if errs := validation.IsDNS1123Label("unitune-build-" + a); len(errs) > 0 {
		t.Errorf("ID %q does not fit in a job name: %v", a, errs)
	}
}

func TestImageTag(t *testing.T) {
	const id = "20261226154251"
	for dir, want := range map[string]string{
		"/src/my-app":                      "my-app-" + id,
		"/src/My App (v2)":                 "My-App-v2-" + id,
		"/src/.hidden":                     "hidden-" + id,
		"/src/" + strings.Repeat("a", 200): strings.Repeat("a", 113) + "-" + id,
		"/":                                "",
		"/src/日本":                          "",
	} {
		got, err := imageTag(dir, id)
		if got != want || (err != nil) != (want == "") {
			t.Errorf("imageTag(%q) = %q, %v; want %q", dir, got, err, want)
		}
	}
}
