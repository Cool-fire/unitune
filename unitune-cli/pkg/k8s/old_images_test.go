package k8s

import (
	"slices"
	"strings"
	"testing"

	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

const buildID = "-20260101000000-abcdefgh" // every image that unitune builds has one

func TestOldImages(t *testing.T) {
	revision := func(app, name, number, image string) runtime.Object {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "serving.knative.dev/v1", "kind": "Revision",
			"metadata": map[string]any{"name": name, "namespace": "apps", "labels": map[string]any{
				"serving.knative.dev/service": app, "serving.knative.dev/configurationGeneration": number,
			}},
			"spec": map[string]any{"containers": []any{map[string]any{"image": image}}},
		}}
	}
	v := func(number string) runtime.Object {
		return revision("app", "app-"+number, number, "reg/unitune:v"+number+buildID)
	}

	active := v("1").(*unstructured.Unstructured)
	unstructured.SetNestedField(active.Object, "active", "metadata", "labels", "serving.knative.dev/routingState")

	elsewhere := v("1").(*unstructured.Unstructured).DeepCopy()
	elsewhere.SetNamespace("other")

	for name, tc := range map[string]struct {
		revisions []runtime.Object
		image     string // "" is the last revision's
		previous  string
		want      []string
		wantErr   string
	}{
		"first deploy":            {revisions: []runtime.Object{v("1")}},
		"second":                  {revisions: []runtime.Object{v("1"), v("2")}, previous: "app-1"},
		"third":                   {revisions: []runtime.Object{v("1"), v("2"), v("3")}, previous: "app-2", want: []string{"v1"}},
		"tenth is newer than 9th": {revisions: []runtime.Object{v("8"), v("9"), v("10")}, previous: "app-9", want: []string{"v8"}},
		"failed one in between":   {revisions: []runtime.Object{v("1"), v("2"), v("3")}, previous: "app-1", want: []string{"v2"}},
		"old one gets traffic":    {revisions: []runtime.Object{active, v("2"), v("3"), v("4")}, previous: "app-3", want: []string{"v2"}},
		"newer deploy started":    {revisions: []runtime.Object{v("1"), v("2"), v("3"), v("4")}, image: "reg/unitune:v3" + buildID, previous: "app-2", want: []string{"v1"}},
		"other apps":              {revisions: []runtime.Object{revision("other", "other-1", "1", "reg/unitune:other"), v("2"), v("3")}, previous: "app-2"},
		"image shared with other app": {revisions: []runtime.Object{revision("other", "other-1", "1", "reg/unitune:v1"+buildID), v("1"), v("2"), v("3")},
			previous: "app-2"},
		"image used in another namespace": {revisions: []runtime.Object{elsewhere, v("1"), v("2"), v("3")}, previous: "app-2"},
		"other repositories and digests": {revisions: []runtime.Object{
			revision("app", "app-1", "1", "reg/unitune-old:v1"+buildID), revision("app", "app-2", "2", "reg/unitune@sha256:12"),
			revision("app", "app-3", "3", "reg/unitune:v3@sha256:12"), v("4"), v("5"),
		}, previous: "app-4"},
		"not built by unitune":         {revisions: []runtime.Object{revision("app", "app-1", "1", "reg/unitune:stable"), v("2"), v("3")}, previous: "app-2"},
		"digest in another repository": {revisions: []runtime.Object{revision("other", "other-1", "1", "reg/unitune-old@sha256:12"), v("1"), v("2")}, want: []string{"v1"}},
		"digest still in use":          {revisions: []runtime.Object{revision("other", "other-1", "1", "reg/unitune@sha256:12"), v("1"), v("2")}, wantErr: "by its digest"},
		"own version is gone":          {revisions: []runtime.Object{v("1"), v("2")}, image: "reg/unitune:v3", wantErr: "is gone"},
		"no number":                    {revisions: []runtime.Object{revision("app", "app-1", "", "reg/unitune:v1"), v("2")}, wantErr: "no number"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newSecretClient(nil, tc.revisions...)
			params := testApp
			params.Name, params.Image = "app", tc.image
			if tc.image == "" {
				params.Image = revisionImages(*tc.revisions[len(tc.revisions)-1].(*unstructured.Unstructured))[0]
			}
			got, err := client.OldImages(t.Context(), params, DeployedApp{PreviousVersion: tc.previous})
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("got error %v, want %q", err, tc.wantErr)
			}
			for i := range got {
				got[i] = strings.TrimSuffix(got[i], buildID)
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("got %v, want %v", got, tc.want)
			}
		})
	}
}
