package main

import (
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func keySecret(app string, data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: keySecretName + app, Namespace: appNamespace, Labels: map[string]string{keyLabel: app}}, Data: map[string][]byte{}}
	for field, value := range data {
		secret.Data[field] = []byte(value)
	}
	return secret
}

func TestGuard(t *testing.T) {
	foreign := keySecret("foreign", map[string]string{"public": "true"}) // not made by `unitune deploy`
	foreign.Labels = nil
	client := fake.NewClientset(
		keySecret("shop", map[string]string{"key": "ut_right"}),
		keySecret("blog", map[string]string{"key": "ut_blog", "public": "true"}),
		keySecret("empty", nil),
		foreign,
	)
	handler := guard(watchSecrets(t.Context(), client))
	answer := func(host, authorization string) int {
		r := httptest.NewRequest("POST", "/any/path", strings.NewReader("body"))
		r.Host = host
		if authorization != "" {
			r.Header.Set("Authorization", authorization)
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if refused := strings.Contains(w.Body.String(), "Authorization: Bearer"); refused != (w.Code == 401) ||
			refused != (w.Header().Get("WWW-Authenticate") == `Bearer realm="unitune"`) {
			t.Errorf("%s: got %d %v %s", host, w.Code, w.Header(), w.Body)
		}
		return w.Code
	}

	const host = "shop.unitune-apps.1.2.3.4.sslip.io"
	for _, tc := range []struct {
		name, host, authorization string
		want                      int
	}{
		{"right key", host, "Bearer ut_right", 200},
		{"scheme in lower case", host, "bearer ut_right", 200},
		{"no key", host, "", 401},
		{"wrong key", host, "Bearer ut_wrong", 401},
		{"part of the key", host, "Bearer ut_r", 401},
		{"longer than the key", host, "Bearer ut_right2", 401},
		{"no scheme", host, "ut_right", 401},
		{"other scheme", host, "Basic ut_right", 401},
		{"key of another app", host, "Bearer ut_blog", 401},
		{"capitals, port and trailing dot", "SHOP.Unitune-Apps.1.2.3.4.sslip.io.:80", "Bearer ut_right", 200},
		{"inside the cluster", "shop.unitune-apps.svc.cluster.local", "Bearer ut_right", 200},
		{"inside the cluster, no key", "shop.unitune-apps", "", 401},
		{"own domain", "shop.apps.example.com", "Bearer ut_right", 200},
		{"public", "blog.unitune-apps.1.2.3.4.sslip.io", "", 200},
		{"public, as part of another name", "x-blog.unitune-apps.1.2.3.4.sslip.io", "", 401},
		{"unknown app", "other.unitune-apps.1.2.3.4.sslip.io", "Bearer ut_right", 401},
		{"app without a key", "empty.unitune-apps.1.2.3.4.sslip.io", "Bearer ", 401},
		{"secret of someone else", "foreign.unitune-apps.1.2.3.4.sslip.io", "", 401},
		{"no host", "", "Bearer ut_right", 401},
	} {
		if got := answer(tc.host, tc.authorization); got != tc.want {
			t.Errorf("%s: got %d, want %d", tc.name, got, tc.want)
		}
	}

	// A new key works within moments, and the old one does not any more
	if _, err := client.CoreV1().Secrets(appNamespace).Update(t.Context(), keySecret("shop", map[string]string{"key": "ut_new"}), metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(10 * time.Second); answer(host, "Bearer ut_new") != 200; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the new key does not work")
		}
	}
	if answer(host, "Bearer ut_right") != 401 {
		t.Error("the old key still works")
	}
}
