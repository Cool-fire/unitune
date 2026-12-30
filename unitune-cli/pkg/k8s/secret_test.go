package k8s

import (
	"errors"
	"io"
	"os"
	"slices"
	"strings"
	"testing"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

func secretIn(namespace, name string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace, Labels: map[string]string{managedByLabel: managedByValue}},
		Data:       data,
	}
}

func newSecretClient(secrets []runtime.Object, apps ...runtime.Object) (*K8sClient, *fake.Clientset) {
	clientset := fake.NewSimpleClientset(secrets...)
	dynamicClient := dynamicfake.NewSimpleDynamicClientWithCustomListKinds(runtime.NewScheme(),
		map[schema.GroupVersionResource]string{appGVR: "ServiceList", revisionGVR: "RevisionList"}, apps...)
	dynamicClient.PrependReactor("patch", "namespaces", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace"}}, nil
	})
	return &K8sClient{clientset: clientset, dynamic: dynamicClient, namespace: BuildNamespace}, clientset
}

// checkSaved fails the test unless both namespaces hold exactly this one key
func checkSaved(t *testing.T, client *K8sClient, name, key, value string) {
	t.Helper()
	for _, namespace := range []string{"unitune-apps", "unitune-build"} {
		secret, err := client.clientset.CoreV1().Secrets(namespace).Get(t.Context(), name, metav1.GetOptions{})
		if err != nil || len(secret.Data) != 1 || string(secret.Data[key]) != value || secret.Labels[managedByLabel] != managedByValue {
			t.Errorf("in %s: got %+v, %v; want %s", namespace, secret, err, key)
		}
	}
}

func TestSaveSecret(t *testing.T) {
	client, _ := newSecretClient(nil)
	if replaced, err := client.SaveSecret(t.Context(), "hf", map[string][]byte{"OLD": []byte("a")}); replaced || err != nil {
		t.Fatalf("create: got %v, %v", replaced, err)
	}
	checkSaved(t, client, "hf", "OLD", "a")
	if replaced, err := client.SaveSecret(t.Context(), "hf", map[string][]byte{"NEW": []byte("b")}); !replaced || err != nil {
		t.Fatalf("replace: got %v, %v", replaced, err)
	}
	checkSaved(t, client, "hf", "NEW", "b")
}

func TestSaveSecretRepairsHalfWritten(t *testing.T) {
	old := map[string][]byte{"KEY": []byte("old")}
	for name, existing := range map[string][]runtime.Object{
		"create":  nil,
		"replace": {secretIn(AppNamespace, "hf", old), secretIn(BuildNamespace, "hf", old)},
	} {
		t.Run(name, func(t *testing.T) {
			client, clientset := newSecretClient(existing)
			failed := false
			clientset.PrependReactor("*", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
				if verb := action.GetVerb(); !failed && (verb == "create" || verb == "update") && action.GetNamespace() == BuildNamespace {
					failed = true
					return true, nil, errors.New("connection reset")
				}
				return false, nil, nil
			})

			data := map[string][]byte{"KEY": []byte("new")}
			if _, err := client.SaveSecret(t.Context(), "hf", data); err == nil || !strings.Contains(err.Error(), "only saved in unitune-apps") {
				t.Errorf("got error %v", err)
			}
			if err := client.checkSecrets(t.Context(), []string{"hf"}); err == nil || !strings.Contains(err.Error(), "only partly saved") {
				t.Errorf("a half-written secret was accepted: %v", err)
			}
			if _, err := client.SaveSecret(t.Context(), "hf", data); err != nil {
				t.Fatal(err)
			}
			checkSaved(t, client, "hf", "KEY", "new")
			if err := client.checkSecrets(t.Context(), []string{"hf"}); err != nil {
				t.Error(err)
			}
		})
	}
}

func TestForeignSecretIsLeftAlone(t *testing.T) {
	foreign := secretIn(BuildNamespace, "hf", map[string][]byte{"KEY": []byte("theirs")})
	foreign.Labels = nil
	client, clientset := newSecretClient([]runtime.Object{foreign})

	if _, err := client.SaveSecret(t.Context(), "hf", map[string][]byte{"KEY": []byte("ours")}); err == nil || !strings.Contains(err.Error(), "not created by unitune") {
		t.Errorf("save: got error %v", err)
	}
	if err := client.DeleteSecret(t.Context(), "hf"); err == nil {
		t.Error("it was deleted")
	}
	if secrets, err := client.ListSecrets(t.Context()); len(secrets) != 0 || err != nil {
		t.Errorf("list: got %v, %v", secrets, err)
	}
	for _, action := range clientset.Actions() {
		if verb := action.GetVerb(); verb != "get" && verb != "list" {
			t.Errorf("unexpected %s in %s", verb, action.GetNamespace())
		}
	}
}

func envFrom(secrets ...string) []any {
	var sources []any
	for _, secret := range secrets {
		sources = append(sources, map[string]any{"secretRef": map[string]any{"name": secret}})
	}
	return []any{map[string]any{"envFrom": sources}}
}

func appWith(name string, secrets ...string) runtime.Object {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.knative.dev/v1", "kind": "Service", "metadata": map[string]any{"name": name, "namespace": AppNamespace},
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{"containers": envFrom(secrets...)}}},
	}}
}

func revisionWith(app, state, secret string) runtime.Object {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.knative.dev/v1", "kind": "Revision", "metadata": map[string]any{"name": app + "-1", "namespace": AppNamespace,
			"labels": map[string]any{"serving.knative.dev/service": app, "serving.knative.dev/routingState": state}},
		"spec": map[string]any{"containers": envFrom(secret)},
	}}
}

func TestDeleteSecret(t *testing.T) {
	for name, tc := range map[string]struct {
		apps    []runtime.Object
		build   batchv1.JobConditionType // status of a build with the secret
		wantErr string
	}{
		"building":        {build: batchv1.JobSuspended, wantErr: "used by: running build job"},
		"built":           {build: batchv1.JobComplete},
		"failed to build": {build: batchv1.JobFailed},
		"unused":          {apps: []runtime.Object{appWith("a", "other"), revisionWith("a", "reserve", "hf")}},
		"used":            {apps: []runtime.Object{appWith("b", "hf"), revisionWith("b", "active", "hf"), appWith("a", "hf")}, wantErr: "used by: a, b"},
		"serving":         {apps: []runtime.Object{appWith("a", "other"), revisionWith("a", "active", "hf")}, wantErr: "used by: a"},
	} {
		t.Run(name, func(t *testing.T) {
			data := map[string][]byte{"KEY": []byte("a")}
			objects := []runtime.Object{secretIn(AppNamespace, "hf", data), secretIn(BuildNamespace, "hf", data)}
			if tc.build != "" {
				job, err := RenderBuildKitJob(BuildKitJobParams{JobName: "job", Namespace: BuildNamespace, Secrets: []string{"other", "hf"}})
				if err != nil {
					t.Fatal(err)
				}
				job.Status.Conditions = []batchv1.JobCondition{{Type: tc.build, Status: corev1.ConditionTrue}}
				objects = append(objects, job)
			}
			client, _ := newSecretClient(objects, tc.apps...)
			err := client.DeleteSecret(t.Context(), "hf")
			if (err != nil) != (tc.wantErr != "") || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got error %v, want %q", err, tc.wantErr)
			}
			secrets, err := client.ownSecrets(t.Context())
			if want := map[bool]int{true: 2, false: 0}[tc.wantErr != ""]; len(secrets["hf"]) != want || err != nil {
				t.Errorf("%d copies left, %v; want %d", len(secrets["hf"]), err, want)
			}
		})
	}
}

func TestDeleteSecretKeepsReplacedSecret(t *testing.T) {
	secret := secretIn(AppNamespace, "hf", nil)
	secret.UID, secret.ResourceVersion = "uid", "1"
	client, clientset := newSecretClient([]runtime.Object{secret})
	// The fake client ignores preconditions, so check them and answer like a cluster where the secret was replaced
	clientset.PrependReactor("delete", "secrets", func(action ktesting.Action) (bool, runtime.Object, error) {
		p := action.(ktesting.DeleteActionImpl).GetDeleteOptions().Preconditions
		if p == nil || p.UID == nil || *p.UID != "uid" || p.ResourceVersion == nil || *p.ResourceVersion != "1" {
			t.Errorf("got preconditions %v, want the UID and ResourceVersion that were checked", p)
		}
		return true, nil, apierrors.NewConflict(corev1.Resource("secrets"), "hf", errors.New("precondition failed"))
	})
	if err := client.DeleteSecret(t.Context(), "hf"); err == nil || !strings.Contains(err.Error(), "secret hf in unitune-apps was changed") {
		t.Errorf("got error %v", err)
	}
}

func TestHalfReplacedSecretHasKeysOfAllCopies(t *testing.T) {
	client, _ := newSecretClient([]runtime.Object{
		secretIn(AppNamespace, "half", map[string][]byte{"NEW": []byte("a"), "BOTH": []byte("a")}),
		secretIn(BuildNamespace, "half", map[string][]byte{"OLD": []byte("a"), "BOTH": []byte("a")}),
		secretIn(AppNamespace, "two", nil),
	}, appWith("shop", "half", "two"))
	secrets, err := client.ListSecrets(t.Context())
	if err != nil || len(secrets) != 2 || secrets[0].Complete || !slices.Equal(secrets[0].Keys, []string{"BOTH", "NEW", "OLD"}) {
		t.Errorf("got %+v, %v", secrets, err)
	}
	_, err = client.SaveSecret(t.Context(), "two", map[string][]byte{"OLD": []byte("b")})
	if err == nil || !strings.Contains(err.Error(), "secret half, which already has the key OLD") {
		t.Errorf("got error %v", err)
	}
}

func TestReplaceRefusesKeyOfSecretUsedWithIt(t *testing.T) {
	var secrets []runtime.Object
	for _, namespace := range secretNamespaces {
		for _, name := range []string{"one", "two", "three"} {
			secrets = append(secrets, secretIn(namespace, name, map[string][]byte{"KEY_" + name: []byte("a")}))
		}
	}
	client, _ := newSecretClient(secrets, appWith("shop", "one", "two"))
	_, err := client.SaveSecret(t.Context(), "two", map[string][]byte{"KEY_one": []byte("b")})
	if err == nil || !strings.Contains(err.Error(), "shop also uses secret one, which already has the key KEY_one") {
		t.Errorf("got error %v", err)
	}
	checkSaved(t, client, "two", "KEY_two", "a")
	if _, err := client.SaveSecret(t.Context(), "two", map[string][]byte{"KEY_three": []byte("b")}); err != nil {
		t.Errorf("a key of an unrelated secret: %v", err)
	}
	checkSaved(t, client, "two", "KEY_three", "b")
}

func TestDeployAppChecksSecretsAgain(t *testing.T) {
	client, _ := newSecretClient(nil)
	params := testApp
	params.Secrets = []string{"hf"}
	if _, err := client.DeployApp(t.Context(), io.Discard, params); err == nil || !strings.Contains(err.Error(), "secret hf does not exist") {
		t.Errorf("got error %v", err)
	}
}

func TestPrepareAppChecksSecretsFirst(t *testing.T) {
	var secrets []runtime.Object
	for _, namespace := range secretNamespaces {
		secrets = append(secrets,
			secretIn(namespace, "one", map[string][]byte{"A": []byte("value1"), "KEY": []byte("value2")}),
			secretIn(namespace, "two", map[string][]byte{"KEY": []byte("value2")}))
	}
	for name, tc := range map[string]struct {
		names   []string
		wantErr string
	}{
		"missing":   {[]string{"one", "hf"}, "unitune secret create hf KEY"},
		"same key":  {[]string{"one", "two"}, "secrets one and two both have the key KEY"},
		"all there": {[]string{"one"}, "unitune configure"}, // the next check, as this cluster has no Knative
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newSecretClient(secrets)
			params := testApp
			params.Secrets = tc.names
			err := client.PrepareApp(t.Context(), io.Discard, params)
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "value") {
				t.Errorf("got error %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidateSecretName(t *testing.T) {
	for name, valid := range map[string]bool{"hugging-face": true, "a.b": true, "": false, "Hugging_Face": false, "a\"\nb": false, "a/b": false, strings.Repeat("a", 254): false} {
		if err := ValidateSecretName(name); (err == nil) != valid {
			t.Errorf("%q: got %v, want valid: %v", name, err, valid)
		}
	}
}

// The testdata files hold what was deployed before secrets existed
func TestYAMLWithoutSecretsIsUnchanged(t *testing.T) {
	appYAML, appErr := RenderAppYAML(testApp)
	jobYAML, jobErr := RenderBuildKitJobYAML(BuildKitJobParams{JobName: "job", Namespace: "ns", BuildID: "1", Dockerfile: "Dockerfile", TimeoutSeconds: 3600})
	if err := errors.Join(appErr, jobErr); err != nil {
		t.Fatal(err)
	}
	for file, got := range map[string]string{"app.yaml": appYAML, "job.yaml": jobYAML} {
		want, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s changed:\n%s", file, got)
		}
	}
}

func TestYAMLWithSecrets(t *testing.T) {
	params := testApp
	params.Secrets = []string{"one", "true"}
	rendered, err := RenderAppYAML(params)
	if err != nil {
		t.Fatal(err)
	}
	var app struct {
		Spec struct{ Template struct{ Spec corev1.PodSpec } }
	}
	if err := yaml.Unmarshal([]byte(rendered), &app); err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, source := range app.Spec.Template.Spec.Containers[0].EnvFrom {
		got = append(got, source.SecretRef.Name)
	}
	if !slices.Equal(got, params.Secrets) {
		t.Errorf("the app gets %v, want %v", got, params.Secrets)
	}

	job, err := RenderBuildKitJob(BuildKitJobParams{Secrets: params.Secrets})
	if err != nil {
		t.Fatal(err)
	}
	pod := job.Spec.Template.Spec
	got = nil
	for _, source := range pod.Volumes[len(pod.Volumes)-1].Projected.Sources {
		got = append(got, source.Secret.Name)
	}
	mounts := pod.Containers[0].VolumeMounts
	if !slices.Equal(got, params.Secrets) || mounts[len(mounts)-1].Name != "build-secrets" || !strings.Contains(pod.Containers[0].Args[0], `--secret "id=${file##*/},src=${file}"`) {
		t.Errorf("the build gets %v, want %v:\n%+v", got, params.Secrets, pod.Containers[0])
	}
}
