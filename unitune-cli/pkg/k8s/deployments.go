package k8s

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
)

const (
	appLabel      = "serving.knative.dev/service"
	appUIDLabel   = "serving.knative.dev/serviceUID" // differs if an app is created again under the same name
	revisionLabel = "serving.knative.dev/revision"

	crashMemory = 10 * time.Minute // Kubernetes also forgets the restarts of a container that ran this long

	// A copy may first finish a request, which can take 5 minutes
	copiesStopTimeout = 6 * time.Minute
)

// What an app can be doing. A failed update adds updateFailed.
const (
	statusRunning  = "Running"
	statusIdle     = "Idle"
	StatusStarting = "Starting"
	StatusUpdating = "Updating"
	statusFailed   = "Failed"
	statusCrashing = "Crashing"
	updateFailed   = ", update failed"
)

var errNoApp = errors.New("does not exist, see `unitune deployment list`")

// AppInfo describes an app in the cluster
type AppInfo struct {
	Status  string
	URL     string
	Copies  int    // that start, run or crash, of all versions. Not those that are stopping.
	Serving string // newest version that works, or ""
	Newest  string // newest version, also if it does not work
	Problem string // what keeps the app from running, or "". Only DescribeApp fills it in.

	Settings AppParams // of the newest version
	Running  AppParams // of a copy, one that serves if possible. The same as Settings if there is no copy.
}

// ListApps returns all apps, sorted by name
func (c *K8sClient) ListApps(ctx context.Context) ([]AppInfo, error) {
	list, err := c.dynamic.Resource(appGVR).Namespace(AppNamespace).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) { // a cluster without Knative has no apps
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to list the apps: %w", err)
	}
	// All at once, instead of a request per app
	pods, err := c.pods(ctx, appUIDLabel)
	if err != nil {
		return nil, err
	}
	var apps []AppInfo
	for _, app := range list.Items {
		apps = append(apps, newAppInfo(&app, slices.DeleteFunc(slices.Clone(pods), func(pod corev1.Pod) bool {
			return pod.Labels[appUIDLabel] != string(app.GetUID())
		})))
	}
	slices.SortFunc(apps, func(a, b AppInfo) int { return strings.Compare(a.Settings.Name, b.Settings.Name) })
	return apps, nil
}

// DescribeApp returns one app, with the problem it has
func (c *K8sClient) DescribeApp(ctx context.Context, name string) (AppInfo, error) {
	info, _, err := c.describeApp(ctx, name)
	return info, err
}

func (c *K8sClient) describeApp(ctx context.Context, name string) (AppInfo, []corev1.Pod, error) {
	app, pods, err := c.getApp(ctx, name)
	if err != nil {
		return AppInfo{}, nil, err
	}
	info := newAppInfo(app, pods)
	info.Problem = c.appProblem(ctx, app, pods, info.Status)
	return info, pods, nil
}

// getApp returns the Knative Service of an app and its pods
func (c *K8sClient) getApp(ctx context.Context, name string) (*unstructured.Unstructured, []corev1.Pod, error) {
	app, err := c.dynamic.Resource(appGVR).Namespace(AppNamespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil, fmt.Errorf("app %s %w", name, errNoApp)
	}
	if err != nil {
		return nil, nil, fmt.Errorf("failed to read app %s: %w", name, err)
	}
	pods, err := c.pods(ctx, appUIDLabel+"="+string(app.GetUID())) // not those of a deleted app with the same name
	return app, pods, err
}

func (c *K8sClient) pods(ctx context.Context, selector string) ([]corev1.Pod, error) {
	pods, err := c.clientset.CoreV1().Pods(AppNamespace).List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf("failed to list the copies: %w", err)
	}
	return pods.Items, nil
}

func newAppInfo(app *unstructured.Unstructured, pods []corev1.Pod) AppInfo {
	var template corev1.PodTemplateSpec
	object, _, _ := unstructured.NestedMap(app.Object, "spec", "template")
	_ = runtime.DefaultUnstructuredConverter.FromUnstructured(object, &template) // Knative has checked it

	info := AppInfo{
		Status:   appState(app, pods, time.Now()),
		Serving:  readyVersion(app),
		Newest:   newestVersion(app),
		Settings: appSettings(template.Annotations, template.Spec),
	}
	info.URL, _, _ = unstructured.NestedString(app.Object, "status", "url")
	info.Settings.Name, info.Settings.Namespace = app.GetName(), app.GetNamespace()
	info.Settings.Secrets = envSecrets(app.Object, "spec", "template", "spec")

	live := slices.DeleteFunc(slices.Clone(pods), func(pod corev1.Pod) bool { return !isLive(pod) })
	info.Copies, info.Running = len(live), info.Settings
	if len(live) > 0 {
		serving := max(0, slices.IndexFunc(live, func(pod corev1.Pod) bool { return pod.Labels[revisionLabel] == info.Serving }))
		info.Running = appSettings(live[serving].Annotations, live[serving].Spec)
	}
	return info
}

// appSettings reads back what app_service.yaml sets, from the app or from one of its pods
func appSettings(annotations map[string]string, spec corev1.PodSpec) AppParams {
	number := func(annotation string) int {
		n, _ := strconv.Atoi(annotations["autoscaling.knative.dev/"+annotation])
		return n
	}
	params := AppParams{
		MinScale: number("min-scale"),
		MaxScale: number("max-scale"),
		GPUType:  spec.NodeSelector["karpenter.k8s.aws/instance-gpu-name"],
		Nydus:    spec.RuntimeClassName != nil && *spec.RuntimeClassName == "nydus",
	}
	for _, container := range spec.Containers {
		if container.Name != appContainer && len(spec.Containers) > 1 { // Knative's own, in a pod
			continue
		}
		params.Image = container.Image
		params.CPU = int(container.Resources.Requests.Cpu().MilliValue())
		params.Memory = int(container.Resources.Limits.Memory().Value() >> 20)
		gpus := container.Resources.Limits["nvidia.com/gpu"]
		params.GPUs = int(gpus.Value())
		if len(container.Ports) > 0 {
			params.Port = int(container.Ports[0].ContainerPort)
		}
	}
	return params
}

// appState sums up in a few words what the app is doing. pods are those of all its versions.
func appState(app *unstructured.Unstructured, pods []corev1.Pod, now time.Time) string {
	newest, serving := newestVersion(app), readyVersion(app)
	ready, _ := readyCondition(app)
	crashes := func(version string) bool {
		return slices.ContainsFunc(pods, func(pod corev1.Pod) bool {
			return pod.Labels[revisionLabel] == version && isLive(pod) && isCrashing(pod, now)
		})
	}
	// Until Knative has seen the last change, its status is about the version before
	seen := statusIsCurrent(app)
	// Knative does not always notice a crashing app
	failed := seen && (ready == "False" || newest != serving && crashes(newest))

	if serving == "" {
		if failed {
			return statusFailed
		}
		return StatusStarting
	}

	working, stopped := statusIdle, false
	for _, pod := range pods {
		if pod.Labels[revisionLabel] != serving || !isLive(pod) {
			continue
		}
		if working == statusIdle {
			working = StatusStarting // it was idle, and is wanted again
		}
		if isReady(pod) {
			working = statusRunning
		}
		// Knative can notice a crash before it is one by our own count
		stopped = stopped || !isReady(pod) && hasStopped(pod)
	}
	if crashes(serving) || failed && newest == serving && stopped {
		working = statusCrashing
	}

	switch {
	case failed && newest != serving:
		return working + updateFailed
	case failed && working != statusCrashing:
		return statusFailed
	case !seen || newest != serving:
		return StatusUpdating
	case ready != "True" && working != statusCrashing: // it works, but has no URL yet
		return StatusStarting
	}
	return working
}

// statusIsCurrent reports whether the status is about the last change of the app
func statusIsCurrent(app *unstructured.Unstructured) bool {
	observed, _, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration")
	return observed == app.GetGeneration()
}

// isLive reports whether the pod is a copy of the app that is neither stopping nor finished
func isLive(pod corev1.Pod) bool {
	return pod.DeletionTimestamp == nil && pod.Status.Phase != corev1.PodSucceeded && pod.Status.Phase != corev1.PodFailed
}

func isReady(pod corev1.Pod) bool {
	return slices.ContainsFunc(pod.Status.Conditions, func(c corev1.PodCondition) bool {
		return c.Type == corev1.PodReady && c.Status == corev1.ConditionTrue
	})
}

// hasStopped reports whether the app in this pod stopped at least once
func hasStopped(pod corev1.Pod) bool {
	status := findContainerStatus(pod.Status.ContainerStatuses, appContainer)
	return status != nil && (status.State.Terminated != nil || status.LastTerminationState.Terminated != nil)
}

// isCrashing leaves out an app that stopped several times, but has been working since
func isCrashing(pod corev1.Pod, now time.Time) bool {
	if !keepsStopping(&pod) {
		return false
	}
	stopped := findContainerStatus(pod.Status.ContainerStatuses, appContainer).LastTerminationState.Terminated
	return !isReady(pod) || now.Sub(stopped.FinishedAt.Time) < crashMemory
}

// appProblem returns what the newest version of the app waits for or why it does not work, in the words of `deploy`
func (c *K8sClient) appProblem(ctx context.Context, app *unstructured.Unstructured, pods []corev1.Pod, state string) string {
	if state == statusRunning || state == statusIdle || !statusIsCurrent(app) {
		return ""
	}
	pods = slices.DeleteFunc(slices.Clone(pods), func(pod corev1.Pod) bool {
		return pod.Labels[revisionLabel] != newestVersion(app) || !isLive(pod) || isReady(pod) && !isCrashing(pod, time.Now())
	})
	// The one that stopped most often says most
	slices.SortStableFunc(pods, func(a, b corev1.Pod) int { return restarts(b) - restarts(a) })
	for _, pod := range pods {
		if progress := c.podProgress(ctx, &pod, appSettings(pod.Annotations, pod.Spec)); progress != "" {
			return progress
		}
	}
	_, message := readyCondition(app)
	return strings.Join(strings.Fields(message), " ") // on one line
}

func restarts(pod corev1.Pod) int {
	if status := findContainerStatus(pod.Status.ContainerStatuses, appContainer); status != nil {
		return int(status.RestartCount)
	}
	return 0
}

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
		if !slices.ContainsFunc(d.Images, func(image Image) bool { return registry+"/"+image.String() == address }) {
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
		addresses = append(addresses, d.registry+"/"+image.String())
	}
	return unusedImages(d.registry, addresses, others)
}
