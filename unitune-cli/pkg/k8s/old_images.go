package k8s

import (
	"context"
	"fmt"
	"maps"
	"regexp"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// builtTag matches the tags that `unitune deploy` makes, which end in a build ID
var builtTag = regexp.MustCompile(`-\d{14}-[a-z0-9]{8}$`)

// OldImages returns the tags of the images that only older versions of a deployed app use.
// It leaves out images that unitune did not build, the version that served before and all versions that a route still sends traffic to.
// Newer versions belong to another deploy that runs at the same time, so it leaves them out as well.
func (c *K8sClient) OldImages(ctx context.Context, params AppParams, deployed DeployedApp) ([]string, error) {
	revisions, err := c.revisions(ctx)
	if err != nil {
		return nil, err
	}

	// Every deploy has its own image
	i := slices.IndexFunc(revisions, func(r unstructured.Unstructured) bool {
		return r.GetNamespace() == params.Namespace && slices.Contains(revisionImages(r), params.Image)
	})
	if i < 0 {
		return nil, fmt.Errorf("the new version of app %s is gone", params.Name)
	}
	current, err := revisionNumber(revisions[i])
	if err != nil {
		return nil, err
	}

	var old []string
	var others []unstructured.Unstructured
	for _, revision := range revisions {
		labels, isOld := revision.GetLabels(), false
		if revision.GetNamespace() == params.Namespace && labels["serving.knative.dev/service"] == params.Name &&
			labels["serving.knative.dev/routingState"] != "active" && revision.GetName() != deployed.PreviousVersion {
			number, err := revisionNumber(revision)
			if err != nil {
				return nil, err
			}
			isOld = number < current
		}
		if isOld {
			old = append(old, revisionImages(revision)...)
		} else {
			others = append(others, revision)
		}
	}
	return unusedTags(params.Image[:strings.LastIndex(params.Image, ":")], old, others)
}

// unusedTags returns the tags of the images that unitune built in this repository and that none of the revisions uses.
// Every image that a command deletes has passed this check.
func unusedTags(repository string, images []string, revisions []unstructured.Unstructured) ([]string, error) {
	unused := map[string]bool{}
	for _, image := range images {
		if tag, ok := strings.CutPrefix(image, repository+":"); ok && builtTag.MatchString(tag) {
			unused[tag] = true
		}
	}
	for _, revision := range revisions {
		for _, image := range revisionImages(revision) {
			name, _, byDigest := strings.Cut(image, "@")
			tag, tagged := strings.CutPrefix(name, repository+":")
			if name != repository && !tagged { // in another repository
				continue
			}
			if byDigest { // it may be the same image as one of the tags, and would go with the last tag
				return nil, fmt.Errorf("%s uses an image by its digest, so none are deleted", revision.GetName())
			}
			delete(unused, tag)
		}
	}
	return slices.Sorted(maps.Keys(unused)), nil
}

// revisions returns the versions of all apps in all namespaces, as they share the image registry
func (c *K8sClient) revisions(ctx context.Context) ([]unstructured.Unstructured, error) {
	list, err := c.dynamic.Resource(revisionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list the versions of all apps: %w", err)
	}
	return list.Items, nil
}

func revisionImages(revision unstructured.Unstructured) []string {
	var images []string
	containers, _, _ := unstructured.NestedSlice(revision.Object, "spec", "containers")
	for _, container := range containers {
		container, _ := container.(map[string]any)
		image, _ := container["image"].(string)
		images = append(images, image)
	}
	return images
}

// revisionNumber returns a number that goes up with every change of the app
func revisionNumber(revision unstructured.Unstructured) (int, error) {
	number, err := strconv.Atoi(revision.GetLabels()["serving.knative.dev/configurationGeneration"])
	if err != nil {
		return 0, fmt.Errorf("version %s has no number: %w", revision.GetName(), err)
	}
	return number, nil
}
