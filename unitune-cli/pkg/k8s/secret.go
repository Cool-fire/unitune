package k8s

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	batchv1 "k8s.io/api/batch/v1"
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
	Keys     []string // of all copies together
	Complete bool     // false if a save or delete stopped halfway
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

	if len(exists) > 0 {
		if err := c.checkNewKeys(ctx, name, data); err != nil {
			return false, err
		}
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
		data := map[string][]byte{}
		for _, secret := range copies {
			maps.Copy(data, secret.Data)
		}
		infos = append(infos, SecretInfo{
			Name:     name,
			Keys:     slices.Sorted(maps.Keys(data)),
			Complete: len(copies) == len(secretNamespaces) && maps.EqualFunc(copies[0].Data, copies[1].Data, bytes.Equal),
		})
	}
	return infos, nil
}

// DeleteSecret deletes a secret that no app or running build uses
func (c *K8sClient) DeleteSecret(ctx context.Context, name string) error {
	secrets, err := c.ownSecrets(ctx)
	if err != nil {
		return err
	}
	if len(secrets[name]) == 0 {
		return fmt.Errorf("there is no secret %s made by unitune", name)
	}
	uses, err := c.secretUses(ctx)
	if err != nil {
		return err
	}
	var users []string
	for _, use := range uses {
		if slices.Contains(use.secrets, name) {
			users = append(users, use.user)
		}
	}
	if len(users) > 0 {
		slices.Sort(users)
		return fmt.Errorf("secret %s is still used by: %s", name, strings.Join(slices.Compact(users), ", "))
	}
	for _, secret := range secrets[name] {
		// Only delete what was checked: a recreated secret has another UID, a replaced one another ResourceVersion
		err := c.clientset.CoreV1().Secrets(secret.Namespace).Delete(ctx, name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion},
		})
		if apierrors.IsConflict(err) {
			return fmt.Errorf("secret %s in %s was changed while this command ran, so it was kept there: delete it again if you still want to: %w", name, secret.Namespace, err)
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete secret %s in %s, run the command again: %w", name, secret.Namespace, err)
		}
	}
	return nil
}

// secretUse is an app or a running build, with the secrets it uses together
type secretUse struct {
	user    string
	secrets []string
}

// secretUses returns the secrets of all apps, of older versions that still serve and of running builds
func (c *K8sClient) secretUses(ctx context.Context) ([]secretUse, error) {
	var uses []secretUse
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
			return nil, fmt.Errorf("failed to check which apps use secrets: %w", err)
		}
		for _, item := range list.Items {
			app := item.GetName()
			if source.gvr == revisionGVR {
				app = item.GetLabels()["serving.knative.dev/service"]
			}
			uses = append(uses, secretUse{app, envSecrets(item.Object, source.podSpec...)})
		}
	}

	jobs, err := c.clientset.BatchV1().Jobs(BuildNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to check which builds use secrets: %w", err)
	}
	for _, job := range jobs.Items {
		if slices.ContainsFunc(job.Status.Conditions, func(c batchv1.JobCondition) bool {
			return c.Status == corev1.ConditionTrue && (c.Type == batchv1.JobComplete || c.Type == batchv1.JobFailed)
		}) {
			continue
		}
		use := secretUse{user: "running build " + job.Name}
		for _, volume := range job.Spec.Template.Spec.Volumes {
			if volume.Projected == nil {
				continue
			}
			for _, source := range volume.Projected.Sources {
				if source.Secret != nil {
					use.secrets = append(use.secrets, source.Secret.Name)
				}
			}
		}
		uses = append(uses, use)
	}
	return uses, nil
}

// envSecrets returns the secrets that the containers get as environment variables
func envSecrets(object map[string]any, podSpec ...string) []string {
	var names []string
	containers, _, _ := unstructured.NestedSlice(object, append(podSpec, "containers")...)
	for _, container := range containers {
		container, _ := container.(map[string]any)
		sources, _, _ := unstructured.NestedSlice(container, "envFrom")
		for _, source := range sources {
			source, _ := source.(map[string]any)
			if name, _, _ := unstructured.NestedString(source, "secretRef", "name"); name != "" {
				names = append(names, name)
			}
		}
	}
	return names
}

// checkNewKeys returns an error if an app uses the secret together with another one that has one of the keys
func (c *K8sClient) checkNewKeys(ctx context.Context, name string, data map[string][]byte) error {
	uses, err := c.secretUses(ctx)
	if err != nil {
		return err
	}
	secrets, err := c.ListSecrets(ctx)
	if err != nil {
		return err
	}
	for _, use := range uses {
		if !slices.Contains(use.secrets, name) {
			continue
		}
		for _, other := range secrets {
			if other.Name == name || !slices.Contains(use.secrets, other.Name) {
				continue
			}
			for _, key := range other.Keys {
				if _, ok := data[key]; ok {
					return fmt.Errorf("%s also uses secret %s, which already has the key %s", use.user, other.Name, key)
				}
			}
		}
	}
	return nil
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
			errs = append(errs, fmt.Errorf("secret %s is only partly saved, with the keys %s: run `unitune secret create %s KEY...` again with all keys it should have", name, strings.Join(secrets[i].Keys, ", "), name))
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
