package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
)

// A copy may first finish a request, which can take 5 minutes
const copiesStopTimeout = 6 * time.Minute

// AppDeletion is what deleting an app removes. Knative forgets the images together with the app, so note them before.
type AppDeletion struct {
	App        AppInfo
	Images     []Image
	KeptImages []string // of this app, that another app uses or that unitune did not build
	KeepReason error    // why all images are kept, or nil

	registry   string
	uid        types.UID
	generation int64
}

// Image is an image that unitune built
type Image struct {
	Repository, Tag string
}

func (i Image) String() string { return i.Repository + ":" + i.Tag }

// address is how an app refers to the image
func (i Image) address(registry string) string { return registry + "/" + i.String() }

// PrepareDelete returns what DeleteApp will delete, with the images in this registry that only this app uses
func (c *K8sClient) PrepareDelete(ctx context.Context, name, registry string) (AppDeletion, error) {
	app, pods, err := c.getApp(ctx, name)
	if err != nil {
		return AppDeletion{}, err
	}
	d := AppDeletion{App: newAppInfo(app, pods), registry: registry, uid: app.GetUID(), generation: app.GetGeneration()}

	revisions, err := c.revisions(ctx)
	if err != nil {
		return AppDeletion{}, err
	}
	addresses := []string{d.App.Settings.Image} // its version may not exist yet
	for _, revision := range revisions {
		if d.owns(revision) {
			addresses = append(addresses, revisionImages(revision)...)
		}
	}
	others, err := c.otherImageUsers(ctx, d)
	if err != nil {
		return AppDeletion{}, err
	}
	slices.Sort(addresses)
	addresses = slices.Compact(addresses)

	d.Images, d.KeepReason = unusedImages(registry, addresses, others)
	for _, address := range addresses {
		if !slices.ContainsFunc(d.Images, func(image Image) bool { return image.address(registry) == address }) {
			d.KeptImages = append(d.KeptImages, address)
		}
	}
	return d, nil
}

// owns reports whether the revision belongs to the app, and not to another one with the same name
func (d AppDeletion) owns(revision unstructured.Unstructured) bool {
	return revision.GetLabels()[appUIDLabel] == string(d.uid)
}

// unusedImages returns the images in the registry that unitune built and that none of the revisions uses
func unusedImages(registry string, addresses []string, revisions []unstructured.Unstructured) ([]Image, error) {
	var images []Image
	for _, address := range addresses {
		path, _ := strings.CutPrefix(address, registry+"/")
		repository, _, ok := strings.Cut(path, ":")
		if !ok || path == address { // elsewhere
			continue
		}
		tags, err := unusedTags(registry+"/"+repository, []string{address}, revisions)
		if err != nil {
			return nil, err
		}
		for _, tag := range tags {
			images = append(images, Image{repository, tag})
		}
	}
	return images, nil
}

// DeleteApp deletes the app if it is still as PrepareDelete found it. The copies stop later, see WaitUntilStopped.
func (c *K8sClient) DeleteApp(ctx context.Context, d AppDeletion) error {
	name := d.App.Settings.Name
	apps := c.dynamic.Resource(appGVR).Namespace(AppNamespace)
	for {
		app, err := apps.Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) { // someone else was faster, but may have left the images
			return nil
		}
		if err != nil {
			return fmt.Errorf("failed to read app %s: %w", name, err)
		}
		if app.GetUID() != d.uid || app.GetGeneration() != d.generation {
			return fmt.Errorf("app %s was deployed again while this command ran, so nothing was deleted: run it again if you still want to", name)
		}
		// Only delete what was checked: another version would leave behind an image that nobody knows of
		uid, resourceVersion := app.GetUID(), app.GetResourceVersion()
		err = apps.Delete(ctx, name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}})
		if apierrors.IsConflict(err) { // often only its status changed, so look again
			continue
		}
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("failed to delete app %s: %w", name, err)
		}
		return nil
	}
}

// WaitUntilStopped waits until no copy of a deleted app is left, not even one that is stopping
func (c *K8sClient) WaitUntilStopped(ctx context.Context, d AppDeletion) error {
	ctx, cancel := context.WithTimeout(ctx, copiesStopTimeout)
	defer cancel()
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	last := errors.New("no answer from the cluster")
	for {
		left, err := c.appRemains(ctx, d)
		switch {
		case err == nil && left == "":
			return nil
		case err == nil:
			last = errors.New(left)
		case ctx.Err() == nil: // a failed check says nothing about the app, so try again
			last = err
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", ctx.Err(), last)
		case <-ticker.C:
		}
	}
}

// appRemains says what is left of a deleted app, or returns ""
func (c *K8sClient) appRemains(ctx context.Context, d AppDeletion) (string, error) {
	// First the versions, as those can still start a copy
	revisions, err := c.revisions(ctx)
	if err != nil {
		return "", err
	}
	if slices.ContainsFunc(revisions, d.owns) {
		return "a version still exists", nil
	}
	pods, err := c.pods(ctx, appUIDLabel+"="+string(d.uid))
	if err != nil || len(pods) == 0 {
		return "", err
	}
	return fmt.Sprintf("copies that are still stopping: %d", len(pods)), nil
}

// otherImageUsers returns the versions of all other apps, and those that Knative has yet to create, in the same form
func (c *K8sClient) otherImageUsers(ctx context.Context, d AppDeletion) ([]unstructured.Unstructured, error) {
	// First the apps, as a version that is created in between is then in the second list
	apps, err := c.dynamic.Resource(appGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list the apps of all namespaces: %w", err)
	}
	users, err := c.revisions(ctx)
	if err != nil {
		return nil, err
	}
	users = slices.DeleteFunc(users, d.owns)
	for _, app := range apps.Items {
		if app.GetUID() != d.uid {
			spec, _, _ := unstructured.NestedFieldNoCopy(app.Object, "spec", "template", "spec")
			users = append(users, unstructured.Unstructured{Object: map[string]any{"metadata": app.Object["metadata"], "spec": spec}})
		}
	}
	return users, nil
}

// StillUnused returns those of the images that no app uses by now. It is for after the app is gone.
func (c *K8sClient) StillUnused(ctx context.Context, d AppDeletion) ([]Image, error) {
	others, err := c.otherImageUsers(ctx, d)
	if err != nil {
		return nil, err
	}
	var addresses []string
	for _, image := range d.Images {
		addresses = append(addresses, image.address(d.registry))
	}
	return unusedImages(d.registry, addresses, others)
}
