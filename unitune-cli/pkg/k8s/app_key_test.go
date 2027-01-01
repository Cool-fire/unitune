package k8s

import (
	"io"
	"maps"
	"regexp"
	"slices"
	"strings"
	"testing"
	"testing/synctest"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	ktesting "k8s.io/client-go/testing"

	dynamicfake "k8s.io/client-go/dynamic/fake"
)

func keySecretOf(app string, data map[string][]byte) *corev1.Secret {
	return &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "app-key-" + app, Namespace: AppNamespace, Labels: map[string]string{"unitune/app-key": app}}, Data: data}
}

// servingWith returns the settings of a cluster whose apps have an address and, if guard is true, a guard
func servingWith(guard bool) *unstructured.Unstructured {
	config := map[string]any{"domain": map[string]any{"example.com": ""}}
	if guard {
		config["kourier"] = map[string]any{"extauthz-host": "app-guard:80"}
	}
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operator.knative.dev/v1beta1", "kind": "KnativeServing",
		"metadata": map[string]any{"name": knativeNamespace, "namespace": knativeNamespace},
		"spec":     map[string]any{"config": config},
	}}
}

// access reads back the secret of an app: its key, and whether it is public
func access(t *testing.T, client *K8sClient, app string) (string, bool) {
	t.Helper()
	secret, err := client.keySecret(t.Context(), app)
	if err != nil {
		t.Fatal(err)
	}
	if secret == nil {
		return "", false
	}
	return string(secret.Data["key"]), string(secret.Data["public"]) == "true"
}

func TestDeployAppProtectsApp(t *testing.T) {
	old, public := map[string][]byte{"key": []byte("ut_old")}, map[string][]byte{"public": []byte("true")}
	both := maps.Clone(old)
	maps.Copy(both, public)
	for name, tc := range map[string]struct {
		before     map[string][]byte // nil is no secret
		public     bool
		fails      bool // the new version does not start
		wantNew    bool // a new key
		wantOpen   bool // afterwards
		openDuring bool // when the cluster gets the new version
		overlap    bool // an older deploy with --public opens the app in the meantime
	}{
		"new app":                           {wantNew: true},
		"new app, fails":                    {wantNew: true, fails: true},
		"new public app":                    {public: true, wantOpen: true},
		"protected":                         {before: old},
		"public to protected":               {before: public, wantNew: true},
		"older public deploy gets ready":    {before: old, overlap: true},
		"public to protected, had a key":    {before: both},
		"public to protected, fails":        {before: both, fails: true},
		"protected to public":               {before: old, public: true, wantOpen: true},
		"protected to public, but it fails": {before: old, public: true, fails: true},
		"public":                            {before: public, public: true, openDuring: true, wantOpen: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var secrets []runtime.Object
				if tc.before != nil {
					secrets = append(secrets, keySecretOf("shop", maps.Clone(tc.before)))
				}
				client, _ := newSecretClient(secrets)
				app := &unstructured.Unstructured{Object: map[string]any{
					"apiVersion": "serving.knative.dev/v1", "kind": "Service", "metadata": map[string]any{"name": "shop"},
					"status": map[string]any{"url": "http://shop", "conditions": []any{map[string]any{"type": "Ready", "status": "True"}}},
				}}
				fakeApps := client.dynamic.(*dynamicfake.FakeDynamicClient)
				fakeApps.PrependReactor("patch", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					if key, open := access(t, client, "shop"); open != tc.openDuring || !tc.public && key == "" {
						t.Errorf("when the app changes: key %q, public %v", key, open)
					}
					if tc.overlap {
						client.openApp(t.Context(), "shop")
					}
					return true, app, nil
				})
				fakeApps.PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					if tc.fails {
						return true, nil, apierrors.NewNotFound(appGVR.GroupResource(), "shop")
					}
					return true, app, nil
				})

				params := testApp
				params.Name, params.Public = "shop", tc.public
				deployed, err := client.DeployApp(t.Context(), io.Discard, params)
				if (err != nil) != tc.fails {
					t.Fatalf("got error %v", err)
				}
				key, open := access(t, client, "shop")
				if open != tc.wantOpen {
					t.Errorf("public: %v, want %v", open, tc.wantOpen)
				}
				if oldKey := string(tc.before["key"]); oldKey != "" && key != oldKey || (key != "" && oldKey == "") != tc.wantNew {
					t.Errorf("key was %q and is %q", oldKey, key)
				}
				if err == nil && (deployed.KeyIsNew != tc.wantNew || tc.public && deployed.Key != "" || !tc.public && deployed.Key != key) {
					t.Errorf("got %+v, with the key %q", deployed, key)
				}
			})
		})
	}
}

func TestAppKey(t *testing.T) {
	for name, tc := range map[string]struct {
		app, secret, old bool
		empty, public    bool
		replace          bool
		wantErr          string
	}{
		"show":                 {app: true, secret: true},
		"replace":              {app: true, secret: true, replace: true},
		"first key":            {app: true, replace: true},
		"secret without a key": {app: true, secret: true, empty: true, wantErr: "--new"},
		"its first key":        {app: true, secret: true, empty: true, replace: true},
		"no key":               {app: true, wantErr: "unitune deployment key shop --new"},
		"public":               {app: true, secret: true, public: true, wantErr: "is public"},
		"public, replace":      {app: true, secret: true, public: true, replace: true, wantErr: "is public"},
		"no app":               {secret: true, replace: true, wantErr: "app shop does not exist"},
		"cluster without keys": {app: true, old: true, replace: true, wantErr: "unitune configure"},
	} {
		t.Run(name, func(t *testing.T) {
			var secrets []runtime.Object
			if tc.secret {
				data := map[string][]byte{"key": []byte("ut_old")}
				if tc.empty {
					data = nil
				}
				if tc.public {
					data["public"] = []byte("true")
				}
				secrets = append(secrets, keySecretOf("shop", data))
			}
			objects := []runtime.Object{servingWith(!tc.old)}
			if tc.app {
				objects = append(objects, appWith("shop"))
			}
			client, _ := newSecretClient(secrets, objects...)
			got, err := client.AppKey(t.Context(), "shop", tc.replace)
			saved, _ := access(t, client, "shop")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || strings.Contains(err.Error(), "ut_") {
					t.Errorf("got error %v, want %q", err, tc.wantErr)
				}
				if saved != "" && saved != "ut_old" {
					t.Errorf("the key changed")
				}
				return
			}
			if err != nil || got != saved || (got == "ut_old") == tc.replace {
				t.Errorf("got %q, %v; saved is %q", got, err, saved)
			}
		})
	}
}

func TestNewKey(t *testing.T) {
	a, b := string(newKey()), string(newKey())
	if a == b || !regexp.MustCompile(`^ut_[A-Za-z0-9_-]{43}$`).MatchString(a) { // 43 characters hold 32 bytes
		t.Errorf("got %q and %q", a, b)
	}
}

func TestAppAccess(t *testing.T) {
	client, _ := newSecretClient([]runtime.Object{
		keySecretOf("shop", map[string][]byte{"key": []byte("ut_old")}),
		keySecretOf("site", map[string][]byte{"public": []byte("true")}),
	}, servingWith(true), appWith("shop"), appWith("site"), appWith("before"))
	oldCluster, _ := newSecretClient(nil, servingWith(false), appWith("shop"))
	for _, tc := range []struct {
		client    *K8sClient
		app, want string
	}{
		{client, "shop", "key"}, {client, "site", "public"}, {client, "before", "nobody, as it has no key yet"}, {oldCluster, "shop", "public, as this cluster does not check keys"},
	} {
		if app, err := tc.client.DescribeApp(t.Context(), tc.app); err != nil || !strings.HasPrefix(app.Access, tc.want) || tc.want == "public" && app.Access != tc.want {
			t.Errorf("%s: got %q, %v; want %q", tc.app, app.Access, err, tc.want)
		}
	}
}

// Keys and the secrets of `unitune secret` are in the same namespace, and must not mix
func TestKeysAndUserSecretsDoNotMix(t *testing.T) {
	client, _ := newSecretClient([]runtime.Object{
		secretIn(AppNamespace, "app-key-site", map[string][]byte{"A": []byte("mine")}),
	}, servingWith(true), appWith("site"))
	shopKey, _, err := client.protectApp(t.Context(), "shop")
	if err != nil {
		t.Fatal(err)
	}

	secrets, err := client.ListSecrets(t.Context())
	if err != nil || slices.ContainsFunc(secrets, func(s SecretInfo) bool { return s.Name == "app-key-shop" }) {
		t.Errorf("list: got %v, %v", secrets, err)
	}
	if _, err := client.SaveSecret(t.Context(), "app-key-shop", map[string][]byte{"public": []byte("true")}); err == nil {
		t.Error("`unitune secret create` replaced a key")
	}
	if err := client.DeleteSecret(t.Context(), "app-key-shop"); err == nil {
		t.Error("`unitune secret delete` deleted a key")
	}
	if err := client.checkSecrets(t.Context(), []string{"app-key-shop"}); err == nil {
		t.Error("an app can get the key of another one with --secret")
	}
	if key, open := access(t, client, "shop"); key != shopKey || open {
		t.Errorf("the key is now %q, public %v", key, open)
	}

	params := testApp
	params.Name = "site"
	if err := client.PrepareApp(t.Context(), io.Discard, params); err == nil || !strings.Contains(err.Error(), "secret app-key-site") {
		t.Errorf("before the build: got error %v", err)
	}
	if _, _, err := client.protectApp(t.Context(), "site"); err == nil {
		t.Error("a deploy took over a secret of the user")
	}
}

func TestPrepareAppOnClusterWithoutGuard(t *testing.T) {
	client, _ := newSecretClient(nil, servingWith(false))
	if err := client.PrepareApp(t.Context(), io.Discard, testApp); err == nil || !strings.Contains(err.Error(), "unitune configure") {
		t.Errorf("got error %v", err)
	}
}

func TestDeleteKey(t *testing.T) {
	for name, tc := range map[string]struct {
		apps []runtime.Object
		uid  types.UID // of the deleted app
		want string
	}{
		"app is gone":         {nil, "1", ""},
		"still being deleted": {[]runtime.Object{appWith("shop")}, "", ""},
		"app is back":         {[]runtime.Object{appWith("shop")}, "1", "ut_old"},
	} {
		client, _ := newSecretClient([]runtime.Object{keySecretOf("shop", map[string][]byte{"key": []byte("ut_old")})}, tc.apps...)
		err := client.DeleteKey(t.Context(), AppDeletion{App: AppInfo{Settings: AppParams{Name: "shop"}}, uid: tc.uid})
		if key, _ := access(t, client, "shop"); key != tc.want || err != nil {
			t.Errorf("%s: the key is %q, %v; want %q", name, key, err, tc.want)
		}
	}
	client, _ := newSecretClient(nil)
	if err := client.DeleteKey(t.Context(), AppDeletion{App: AppInfo{Settings: AppParams{Name: "shop"}}}); err != nil {
		t.Errorf("no key: %v", err)
	}
}

// Two commands that save a key at the same time must both work
func TestSaveKeyAtTheSameTime(t *testing.T) {
	client, clientset := newSecretClient(nil)
	raced := false
	clientset.PrependReactor("create", "secrets", func(ktesting.Action) (bool, runtime.Object, error) {
		if raced {
			return false, nil, nil
		}
		raced = true
		return false, nil, clientset.Tracker().Add(keySecretOf("shop", map[string][]byte{"key": []byte("ut_other")}))
	})
	if key, isNew, err := client.protectApp(t.Context(), "shop"); key != "ut_other" || isNew || err != nil {
		t.Errorf("got %q, new %v, %v; want the key of the other command", key, isNew, err)
	}
}

// An older deploy with --public must not open an app that a newer deploy has changed
func TestOlderPublicDeployDoesNotOpenApp(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := newSecretClient([]runtime.Object{keySecretOf("true", map[string][]byte{"key": []byte("ut_old")})})
		fakeApps := client.dynamic.(*dynamicfake.FakeDynamicClient)
		fakeApps.PrependReactor("patch", "services", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, appStatus(2, "True", "", "app-2"), nil
		})
		checks := 0
		fakeApps.PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
			app := appStatus(2, "True", "", "app-2")
			if checks++; checks > 1 {
				app.SetGeneration(3)
			}
			return true, app, nil
		})
		params := testApp
		params.Public = true
		if _, err := client.DeployApp(t.Context(), io.Discard, params); err == nil || !strings.Contains(err.Error(), "newer deploy") {
			t.Errorf("got error %v", err)
		}
		if _, open := access(t, client, "true"); open {
			t.Error("the app is open")
		}
	})
}
