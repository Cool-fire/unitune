package k8s

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// OldImages returns the tags of the images that only older versions of a deployed app use.
// It leaves out the version that served before and all versions that a route still sends traffic to.
// Newer versions belong to another deploy that runs at the same time, so it leaves them out as well.
func (c *K8sClient) OldImages(ctx context.Context, params AppParams, deployed DeployedApp) ([]string, error) {
	// Of all namespaces, as they share the repository
	list, err := c.dynamic.Resource(revisionGVR).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list the versions of app %s: %w", params.Name, err)
	}
	revisions := list.Items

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

	repository := params.Image[:strings.LastIndex(params.Image, ":")]
	old, used := map[string]bool{}, map[string]bool{} // by tag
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
		for _, image := range revisionImages(revision) {
			name, _, byDigest := strings.Cut(image, "@")
			tag, tagged := strings.CutPrefix(name, repository+":")
			switch {
			case name != repository && !tagged: // in another repository
			case byDigest && isOld:
			case byDigest: // it may be the same image as one of the tags, and would go with the last tag
				return nil, fmt.Errorf("%s uses an image by its digest, so none are deleted", revision.GetName())
			case isOld:
				old[tag] = true
			default:
				used[tag] = true
			}
		}
	}
	maps.DeleteFunc(old, func(tag string, _ bool) bool { return used[tag] })
	return slices.Sorted(maps.Keys(old)), nil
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
