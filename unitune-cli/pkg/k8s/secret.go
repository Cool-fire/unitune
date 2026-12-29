package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	BuildNamespace = "unitune-build"
	AppNamespace   = "unitune-apps"

	// Marks the secrets this CLI made. It never touches others.
	managedByLabel = "app.kubernetes.io/managed-by"
	managedByValue = "unitune"
)

var (
	// A pod can only read secrets from its own namespace, so every secret is saved in both
	secretNamespaces = []string{AppNamespace, BuildNamespace}

	revisionGVR = schema.GroupVersionResource{Group: "serving.knative.dev", Version: "v1", Resource: "revisions"}
)

// SecretInfo describes a secret without its values
type SecretInfo struct {
	Name     string
	Keys     []string
	Complete bool // false if a save or delete stopped halfway
}

// ValidateSecretName checks a name against the rules of Kubernetes
func ValidateSecretName(name string) error {
	if errs := validation.IsDNS1123Subdomain(name); len(errs) > 0 {
		return fmt.Errorf("invalid secret name %q: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// SaveSecret creates the secret or replaces all of its keys, and returns whether it replaced one
func (c *K8sClient) SaveSecret(ctx context.Context, name string, data map[string][]byte) (bool, error) {
	if err := c.ensureNamespace(ctx, AppNamespace); err != nil {
		return false, err
	}

	var secrets []*corev1.Secret
	exists := map[string]bool{} // by namespace
	for _, namespace := range secretNamespaces {
		secret, err := c.clientset.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
		switch {
		case apierrors.IsNotFound(err):
			secret = &corev1.Secret{ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: namespace, Labels: map[string]string{managedByLabel: managedByValue},
			}}
		case err != nil:
			return false, fmt.Errorf("failed to read secret %s in %s: %w", name, namespace, err)
		case secret.Labels[managedByLabel] != managedByValue:
			return false, fmt.Errorf("secret %s in %s was not created by unitune: choose another name", name, namespace)
		default:
			exists[namespace] = true
		}
		secret.Data = data
		secrets = append(secrets, secret)
	}

	for i, secret := range secrets {
		client := c.clientset.CoreV1().Secrets(secret.Namespace)
		var err error
		if exists[secret.Namespace] {
			_, err = client.Update(ctx, secret, metav1.UpdateOptions{})
		} else {
			_, err = client.Create(ctx, secret, metav1.CreateOptions{})
		}
		if err != nil {
			err = fmt.Errorf("failed to save secret %s in %s: %w", name, secret.Namespace, err)
			if i > 0 {
				err = fmt.Errorf("%w\nIt is only saved in %s: run the same command again to repair it", err, secrets[0].Namespace)
			}
			return false, err
		}
	}
	return len(exists) > 0, nil
}

// ownSecrets returns the secrets made by unitune by name, each with its copy from every namespace that has one
func (c *K8sClient) ownSecrets(ctx context.Context) (map[string][]corev1.Secret, error) {
	secrets := map[string][]corev1.Secret{}
	for _, namespace := range secretNamespaces {
		list, err := c.clientset.CoreV1().Secrets(namespace).List(ctx, metav1.ListOptions{LabelSelector: managedByLabel + "=" + managedByValue})
		if err != nil {
			return nil, fmt.Errorf("failed to list the secrets in %s: %w", namespace, err)
		}
		for _, secret := range list.Items {
			secrets[secret.Name] = append(secrets[secret.Name], secret)
		}
	}
	return secrets, nil
}

// ListSecrets returns all secrets made by unitune, sorted by name
func (c *K8sClient) ListSecrets(ctx context.Context) ([]SecretInfo, error) {
	secrets, err := c.ownSecrets(ctx)
	if err != nil {
		return nil, err
	}
	var infos []SecretInfo
	for _, name := range slices.Sorted(maps.Keys(secrets)) {
		copies := secrets[name]
		infos = append(infos, SecretInfo{
			Name:     name,
			Keys:     slices.Sorted(maps.Keys(copies[0].Data)),
			Complete: len(copies) == len(secretNamespaces) && maps.EqualFunc(copies[0].Data, copies[1].Data, bytes.Equal),
		})
	}
	return infos, nil
}

// DeleteSecret deletes a secret that no app uses
func (c *K8sClient) DeleteSecret(ctx context.Context, name string) error {
	secrets, err := c.ownSecrets(ctx)
	if err != nil {
		return err
	}
	if len(secrets[name]) == 0 {
		return fmt.Errorf("there is no secret %s made by unitune", name)
	}
	apps, err := c.appsUsingSecret(ctx, name)
	if err != nil {
		return err
	}
	if len(apps) > 0 {
		return fmt.Errorf("secret %s is still used by: %s", name, strings.Join(apps, ", "))
	}
	for _, secret := range secrets[name] {
		// The UID makes sure this is still the secret that was checked
		err := c.clientset.CoreV1().Secrets(secret.Namespace).Delete(ctx, name, *metav1.NewPreconditionDeleteOptions(string(secret.UID)))
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secret %s in %s, run the command again: %w", name, secret.Namespace, err)
		}
	}
	return nil
}

// appsUsingSecret returns the apps that use the secret, in their settings or in an older version that still serves
func (c *K8sClient) appsUsingSecret(ctx context.Context, name string) ([]string, error) {
	var apps []string
	for _, source := range []struct {
		gvr      schema.GroupVersionResource
		selector string
		podSpec  []string
	}{
		{appGVR, "", []string{"spec", "template", "spec"}},
		{revisionGVR, "serving.knative.dev/routingState=active", []string{"spec"}},
	} {
		list, err := c.dynamic.Resource(source.gvr).Namespace(AppNamespace).List(ctx, metav1.ListOptions{LabelSelector: source.selector})
		if apierrors.IsNotFound(err) { // a cluster without Knative has no apps
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("failed to check which apps use the secret: %w", err)
		}
		for _, item := range list.Items {
			if !usesSecret(item.Object, name, source.podSpec...) {
				continue
			}
			app := item.GetName()
			if source.gvr == revisionGVR {
				app = item.GetLabels()["serving.knative.dev/service"]
			}
			apps = append(apps, app)
		}
	}
	slices.Sort(apps)
	return slices.Compact(apps), nil
}

func usesSecret(object map[string]any, name string, podSpec ...string) bool {
	containers, _, _ := unstructured.NestedSlice(object, append(podSpec, "containers")...)
	for _, container := range containers {
		container, _ := container.(map[string]any)
		sources, _, _ := unstructured.NestedSlice(container, "envFrom")
		for _, source := range sources {
			source, _ := source.(map[string]any)
			if used, _, _ := unstructured.NestedString(source, "secretRef", "name"); used == name {
				return true
			}
		}
	}
	return false
}

// checkSecrets returns an error unless all named secrets can be used together
func (c *K8sClient) checkSecrets(ctx context.Context, names []string) error {
	if len(names) == 0 {
		return nil
	}
	secrets, err := c.ListSecrets(ctx)
	if err != nil {
		return err
	}
	var errs []error
	usedBy := map[string]string{} // secret name by key
	for _, name := range names {
		i := slices.IndexFunc(secrets, func(s SecretInfo) bool { return s.Name == name })
		if i < 0 {
			errs = append(errs, fmt.Errorf("secret %s does not exist: create it with `unitune secret create %s KEY`", name, name))
			continue
		}
		if !secrets[i].Complete {
			errs = append(errs, fmt.Errorf("secret %s is only partly saved: run `unitune secret create %s %s` again", name, name, strings.Join(secrets[i].Keys, " ")))
		}
		for _, key := range secrets[i].Keys {
			if other, ok := usedBy[key]; ok {
				errs = append(errs, fmt.Errorf("secrets %s and %s both have the key %s: use only one of them", other, name, key))
			}
			usedBy[key] = name
		}
	}
	return errors.Join(errs...)
}
