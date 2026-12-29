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
// It leaves out the version that served before and all versions that still get traffic. Newer versions
// belong to another deploy that runs at the same time, so it leaves them out as well.
func (c *K8sClient) OldImages(ctx context.Context, params AppParams, deployed DeployedApp) ([]string, error) {
	list, err := c.dynamic.Resource(revisionGVR).Namespace(params.Namespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to list the versions of app %s: %w", params.Name, err)
	}
	revisions := list.Items
	app, err := c.dynamic.Resource(appGVR).Namespace(params.Namespace).Get(ctx, params.Name, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to read app %s: %w", params.Name, err)
	}
	keep := []string{deployed.PreviousVersion}
	for _, field := range []string{"spec", "status"} {
		traffic, _, _ := unstructured.NestedSlice(app.Object, field, "traffic")
		for _, target := range traffic {
			target, _ := target.(map[string]any)
			name, _ := target["revisionName"].(string)
			keep = append(keep, name)
		}
	}

	// Every deploy has its own image
	i := slices.IndexFunc(revisions, func(r unstructured.Unstructured) bool { return slices.Contains(revisionImages(r), params.Image) })
	if i < 0 {
		return nil, fmt.Errorf("the new version of app %s is gone", params.Name)
	}
	current, err := revisionNumber(revisions[i])
	if err != nil {
		return nil, err
	}

	repository := params.Image[:strings.LastIndex(params.Image, ":")+1]
	old, used := map[string]bool{}, map[string]bool{} // by tag
	for _, revision := range revisions {
		tags := used
		if revision.GetLabels()["serving.knative.dev/service"] == params.Name && !slices.Contains(keep, revision.GetName()) {
			number, err := revisionNumber(revision)
			if err != nil {
				return nil, err
			}
			if number < current {
				tags = old
			}
		}
		for _, image := range revisionImages(revision) {
			// Leaves out digests, which several tags can share
			if tag, ok := strings.CutPrefix(image, repository); ok && !strings.Contains(tag, "@") {
				tags[tag] = true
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
