package k8s

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"maps"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// Each app has a secret that says who can use it. app-guard/main.go has the same names, as it reads these secrets.
// They lack the label of the secrets that `unitune secret` manages.
const (
	keyLabel      = "unitune/app-key"
	keySecretName = "app-key-" // followed by the name of the app
	keyField      = "key"
	publicField   = "public"
)

// checkGuard returns an error if this cluster does not check keys, so that anyone could use its apps
func (c *K8sClient) checkGuard(ctx context.Context) error {
	serving, err := c.knativeServing(ctx)
	if err != nil {
		return err
	}
	if host, _, _ := unstructured.NestedString(serving.Object, "spec", "config", "kourier", "extauthz-host"); host == "" {
		return errNoGuard
	}
	return nil
}

var errNoGuard = errors.New("this cluster cannot protect apps with a key yet: run `unitune configure` to update it")

// keySecret returns the secret that says who can use the app, or nil if there is none
func (c *K8sClient) keySecret(ctx context.Context, app string) (*corev1.Secret, error) {
	secret, err := c.clientset.CoreV1().Secrets(AppNamespace).Get(ctx, keySecretName+app, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the key of app %s: %w", app, err)
	}
	if secret.Labels[keyLabel] != app {
		return nil, fmt.Errorf("secret %s in %s has the name that the key of app %s needs: delete that secret, or give the app another name", secret.Name, AppNamespace, app)
	}
	return secret, nil
}

// changeKeySecret applies change to the app's secret, which it creates if there is none
func (c *K8sClient) changeKeySecret(ctx context.Context, app string, change func(data map[string][]byte)) error {
	secrets := c.clientset.CoreV1().Secrets(AppNamespace)
	for {
		secret, err := c.keySecret(ctx, app)
		if err != nil {
			return err
		}
		exists := secret != nil
		if !exists {
			secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: keySecretName + app, Labels: map[string]string{keyLabel: app}}}
		}
		before := secret.Data
		secret.Data = map[string][]byte{}
		maps.Copy(secret.Data, before)
		change(secret.Data)
		if exists && maps.EqualFunc(before, secret.Data, bytes.Equal) {
			return nil
		}
		if exists {
			_, err = secrets.Update(ctx, secret, metav1.UpdateOptions{})
		} else {
			_, err = secrets.Create(ctx, secret, metav1.CreateOptions{})
		}
		if apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err) { // another command was faster, so look again
			continue
		}
		if err != nil {
			return fmt.Errorf("failed to save the key of app %s: %w", app, err)
		}
		return nil
	}
}

// protectApp lets only requests with the app's key through. It returns the key, and whether it is a new one.
func (c *K8sClient) protectApp(ctx context.Context, app string) (key string, isNew bool, err error) {
	err = c.changeKeySecret(ctx, app, func(data map[string][]byte) {
		delete(data, publicField)
		if isNew = len(data[keyField]) == 0; isNew {
			data[keyField] = newKey()
		}
		key = string(data[keyField])
	})
	return key, isNew, err
}

// openApp lets everyone use the app. Its key stays, for when it is protected again.
func (c *K8sClient) openApp(ctx context.Context, app string) error {
	return c.changeKeySecret(ctx, app, func(data map[string][]byte) { data[publicField] = []byte("true") })
}

func newKey() []byte {
	random := make([]byte, 32)
	rand.Read(random) // never fails
	return []byte("ut_" + base64.RawURLEncoding.EncodeToString(random))
}

// AppKey returns the key of an app, or replaces it and returns the new one
func (c *K8sClient) AppKey(ctx context.Context, app string, replace bool) (string, error) {
	if _, _, err := c.getApp(ctx, app); err != nil {
		return "", err
	}
	if err := c.checkGuard(ctx); err != nil {
		return "", err
	}
	secret, err := c.keySecret(ctx, app)
	switch {
	case err != nil:
		return "", err
	case secret != nil && string(secret.Data[publicField]) == "true":
		return "", fmt.Errorf("app %s is public and needs no key: to protect it, deploy it without --public", app)
	case replace:
		key := newKey()
		return string(key), c.changeKeySecret(ctx, app, func(data map[string][]byte) { data[keyField] = key })
	case secret == nil || len(secret.Data[keyField]) == 0:
		return "", fmt.Errorf("app %s has no key yet, so nobody can use it: make one with `unitune deployment key %s --new`", app, app)
	}
	return string(secret.Data[keyField]), nil
}

// appAccess says in a few words who can use the app
func (c *K8sClient) appAccess(ctx context.Context, app string) (string, error) {
	if err := c.checkGuard(ctx); errors.Is(err, errNoGuard) {
		return "public, as this cluster does not check keys yet (run `unitune configure`, then deploy the app again)", nil
	} else if err != nil {
		return "", err
	}
	secret, err := c.keySecret(ctx, app)
	switch {
	case err != nil:
		return "", err
	case secret != nil && string(secret.Data[publicField]) == "true":
		return "public", nil
	case secret == nil || len(secret.Data[keyField]) == 0:
		return fmt.Sprintf("nobody, as it has no key yet (make one with `unitune deployment key %s --new`)", app), nil
	}
	return "key", nil
}

// DeleteKey deletes the key of a deleted app, unless a new app has its name by now
func (c *K8sClient) DeleteKey(ctx context.Context, d AppDeletion) error {
	app := d.App.Settings.Name
	current, err := c.dynamic.Resource(appGVR).Namespace(AppNamespace).Get(ctx, app, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	if err == nil && current.GetUID() != d.uid { // the same one is still being deleted
		return nil
	}
	secret, err := c.keySecret(ctx, app)
	if secret == nil {
		return err
	}
	err = c.clientset.CoreV1().Secrets(AppNamespace).Delete(ctx, secret.Name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion},
	})
	if apierrors.IsNotFound(err) || apierrors.IsConflict(err) { // a conflict means that a new deploy just changed it
		return nil
	}
	return err
}
