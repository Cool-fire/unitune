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
	Access  string // who can use the app. Only DescribeApp fills it in.

	Settings AppParams // of the newest version
	Running  AppParams // of a copy, one that serves if possible. The same as Settings if there is no copy.

	uid types.UID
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
	podsOf := map[string][]corev1.Pod{} // by the UID of their app
	for _, pod := range pods {
		uid := pod.Labels[appUIDLabel]
		podsOf[uid] = append(podsOf[uid], pod)
	}
	var apps []AppInfo
	for _, app := range list.Items {
		apps = append(apps, newAppInfo(&app, podsOf[string(app.GetUID())]))
	}
	slices.SortFunc(apps, func(a, b AppInfo) int { return strings.Compare(a.Settings.Name, b.Settings.Name) })
	return apps, nil
}

// DescribeApp returns one app, with the problem it has
func (c *K8sClient) DescribeApp(ctx context.Context, name string) (AppInfo, error) {
	info, _, err := c.describeApp(ctx, name)
	if err != nil {
		return AppInfo{}, err
	}
	info.Access, err = c.appAccess(ctx, name)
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

// podsWhere returns the pods for which keep is true
func podsWhere(pods []corev1.Pod, keep func(corev1.Pod) bool) []corev1.Pod {
	var kept []corev1.Pod
	for _, pod := range pods {
		if keep(pod) {
			kept = append(kept, pod)
		}
	}
	return kept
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
		uid:      app.GetUID(),
	}
	info.URL, _, _ = unstructured.NestedString(app.Object, "status", "url")
	info.Settings.Name, info.Settings.Namespace = app.GetName(), app.GetNamespace()
	info.Settings.Secrets = envSecrets(app.Object, "spec", "template", "spec")

	live := podsWhere(pods, isLive)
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
