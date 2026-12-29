package k8s

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/yaml"
)

const (
	fieldManager     = "unitune"
	knativeNamespace = "knative-serving"

	appCheckInterval    = 2 * time.Second
	addressTimeout      = 10 * time.Minute // a new load balancer takes a few minutes
	appReadyTimeout     = 15 * time.Minute // Knative itself gives up after 10
	gpuAppReadyTimeout  = 35 * time.Minute // and after 30, set in app_service.yaml
	appFailureGrace     = 10 * time.Second // an app that recovers this quickly has not failed
	appMaxRestarts      = 3                // reached in about a minute
	appContainer        = "user-container" // the name Knative gives it
	failedLogsTimeout   = 10 * time.Second
	failedLogsTailLines = 20
)

var (
	namespaceGVR      = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	knativeServingGVR = schema.GroupVersionResource{Group: "operator.knative.dev", Version: "v1beta1", Resource: "knativeservings"}
	appGVR            = schema.GroupVersionResource{Group: "serving.knative.dev", Version: "v1", Resource: "services"}
)

// AppParams contains everything needed to run an image as an app
type AppParams struct {
	Name        string
	Namespace   string
	Image       string
	CPU         int // thousandths of a CPU
	Memory      int // MiB
	MinScale    int
	MaxScale    int
	Concurrency int
	GPUs        int
	GPUType     string // as Karpenter names it, e.g. a10g
	Nydus       bool   // start before the whole image is downloaded
	Port        int
	Readiness   *corev1.Probe
	Secrets     []string
}

// RenderAppYAML renders the Knative Service that runs the app
func RenderAppYAML(params AppParams) (string, error) {
	rendered, err := render("app_service.yaml", params)
	return string(rendered), err
}

// PrepareApp makes the cluster ready to run the app and lets it check the app's settings,
// so problems show up before a long build instead of after it.
func (c *K8sClient) PrepareApp(ctx context.Context, out io.Writer, params AppParams) error {
	if err := c.checkSecrets(ctx, params.Secrets); err != nil {
		return err
	}
	if err := c.ensureAppAddress(ctx, out); err != nil {
		return err
	}
	if err := c.ensureNamespace(ctx, params.Namespace); err != nil {
		return err
	}

	if _, err := c.applyApp(ctx, params, metav1.DryRunAll); err != nil {
		// Knative refuses these two by default
		if params.GPUs > 0 && (strings.Contains(err.Error(), "nodeSelector") || strings.Contains(err.Error(), "runtimeClassName")) {
			return fmt.Errorf("this cluster cannot run this GPU app yet: run `unitune configure` to update it (%w)", err)
		}
		return fmt.Errorf("the cluster does not accept these app settings: %w", err)
	}
	return nil
}

func (c *K8sClient) ensureNamespace(ctx context.Context, name string) error {
	namespace := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name},
	}}
	if _, err := c.dynamic.Resource(namespaceGVR).Apply(ctx, name, namespace, metav1.ApplyOptions{FieldManager: fieldManager, Force: true}); err != nil {
		return fmt.Errorf("failed to create namespace %s: %w", name, err)
	}
	return nil
}

// ensureAppAddress gives apps public addresses under the load balancer's IP, unless that is already set up.
// sslip.io is a public DNS service that turns "anything.1.2.3.4.sslip.io" into 1.2.3.4.
// shortcut: a replaced load balancer keeps the old address, as DNS also leaves out IPs that are only briefly down.
// Update it here once something replaces the load balancer.
func (c *K8sClient) ensureAppAddress(ctx context.Context, out io.Writer) error {
	servings := c.dynamic.Resource(knativeServingGVR).Namespace(knativeNamespace)
	serving, err := servings.Get(ctx, knativeNamespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return errors.New("this cluster cannot run apps yet: run `unitune configure` to update it")
	}
	if err != nil {
		return fmt.Errorf("failed to read the Knative settings: %w", err)
	}
	if domain, _, _ := unstructured.NestedMap(serving.Object, "spec", "config", "domain"); len(domain) > 0 {
		return nil
	}

	fmt.Fprintln(out, "🌐 Looking up the load balancer's address (only on the first deploy)...")
	ip, err := c.loadBalancerIP(ctx)
	if err != nil {
		return err
	}
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"config": map[string]any{
		"domain": map[string]string{ip + ".sslip.io": ""},
	}}})
	if err != nil {
		return err
	}
	if _, err := servings.Patch(ctx, knativeNamespace, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager}); err != nil {
		return fmt.Errorf("failed to save the address for apps: %w", err)
	}
	return nil
}

// loadBalancerIP waits until the load balancer has an address and returns one of its IPs
func (c *K8sClient) loadBalancerIP(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, addressTimeout)
	defer cancel()
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	lastErr := errors.New("it has no address yet")
	for {
		service, err := c.clientset.CoreV1().Services(knativeNamespace).Get(ctx, "kourier", metav1.GetOptions{})
		if err != nil {
			lastErr = err
		} else if ingress := service.Status.LoadBalancer.Ingress; len(ingress) > 0 {
			if ingress[0].IP != "" {
				return ingress[0].IP, nil
			}
			// AWS gives a name instead. Its IPs stay the same for as long as the load balancer exists.
			ips, err := net.DefaultResolver.LookupHost(ctx, ingress[0].Hostname)
			ips = slices.DeleteFunc(ips, func(ip string) bool { return net.ParseIP(ip).To4() == nil })
			if len(ips) > 0 {
				return ips[0], nil
			}
			if err != nil {
				lastErr = err
			}
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the load balancer is not ready: %w (%w)", lastErr, ctx.Err())
		case <-ticker.C:
		}
	}
}

// DeployedApp describes an app that runs
type DeployedApp struct {
	URL             string
	PreviousVersion string // name of the Knative revision that served before, or ""
}

// DeployApp creates or updates the app and waits until it runs.
// If the new version fails, the previous one keeps serving.
func (c *K8sClient) DeployApp(ctx context.Context, out io.Writer, params AppParams) (DeployedApp, error) {
	if err := c.checkSecrets(ctx, params.Secrets); err != nil { // they may have changed during the build
		return DeployedApp{}, err
	}
	app, err := c.applyApp(ctx, params)
	if err != nil {
		return DeployedApp{}, fmt.Errorf("failed to deploy app %s: %w", params.Name, err)
	}

	timeout, hint := appReadyTimeout, "a minute or two if it needs a new machine"
	if params.GPUs > 0 {
		timeout, hint = gpuAppReadyTimeout, fmt.Sprintf("up to %.0f minutes with a new GPU machine and a large image", gpuAppReadyTimeout.Minutes())
	}
	fmt.Fprintf(out, "⏳ Waiting for the app to start (%s)...\n", hint)
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	app, previous, err := c.waitForApp(ctx, out, params, app)
	if err != nil {
		c.explainFailure(ctx, out, app)
		return DeployedApp{}, fmt.Errorf("app %s did not start: %w", params.Name, err)
	}

	url, _, _ := unstructured.NestedString(app.Object, "status", "url")
	return DeployedApp{URL: url, PreviousVersion: previous}, nil
}

func (c *K8sClient) applyApp(ctx context.Context, params AppParams, dryRun ...string) (*unstructured.Unstructured, error) {
	rendered, err := render("app_service.yaml", params)
	if err != nil {
		return nil, err
	}
	var app unstructured.Unstructured
	if err := yaml.Unmarshal(rendered, &app); err != nil {
		return nil, fmt.Errorf("failed to unmarshal rendered app yaml: %w", err)
	}
	return c.dynamic.Resource(appGVR).Namespace(params.Namespace).
		Apply(ctx, params.Name, &app, metav1.ApplyOptions{FieldManager: fieldManager, Force: true, DryRun: dryRun})
}

// waitForApp waits until Knative reports the applied app as ready or failed, and prints what it is waiting for.
// It returns the app as last seen, or nil, also with an error, and the version that served before.
func (c *K8sClient) waitForApp(ctx context.Context, out io.Writer, params AppParams, applied *unstructured.Unstructured) (*unstructured.Unstructured, string, error) {
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	generation, oldVersion := applied.GetGeneration(), newestVersion(applied)
	serving, previous := readyVersion(applied), ""
	var app *unstructured.Unstructured
	var failedSince time.Time
	warned, message, waitingFor := false, "no status yet", ""
	failed := func(err error) error {
		if waitingFor == "" {
			return err
		}
		return fmt.Errorf("%s (%w)", waitingFor, err)
	}
	for {
		select {
		case <-ctx.Done():
			return app, "", failed(fmt.Errorf("%w (last status: %s)", ctx.Err(), message))
		case <-ticker.C:
		}

		latest, err := c.dynamic.Resource(appGVR).Namespace(params.Namespace).Get(ctx, params.Name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
			return app, "", err
		}
		if err != nil {
			// A failed check says nothing about the app, so try again
			if !warned && ctx.Err() == nil {
				fmt.Fprintf(os.Stderr, "Warning: could not check the app, will keep trying: %v\n", err)
			}
			warned = true
			continue
		}
		app, warned = latest, false

		var status string
		status, message = readyCondition(app)
		if message == "" {
			message = "still starting"
		}
		observed, _, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration")
		if observed > generation {
			return nil, "", errors.New("it was replaced by a newer deploy or change")
		}
		if now := readyVersion(app); now != serving {
			serving, previous = now, serving
		}
		if observed == generation && status == "True" {
			return app, previous, nil
		}
		if observed == generation && newestVersion(app) != oldVersion { // the new one can show up late
			if pod := c.newestPod(ctx, app); pod != nil {
				if now := c.podProgress(ctx, pod, params); now != "" && now != waitingFor {
					waitingFor = now
					fmt.Fprintf(out, "   %s\n", waitingFor)
				}
				// Knative does not always notice a crashing app
				if keepsStopping(pod) {
					status, message = "False", "it keeps stopping"
				}
			}
		}
		switch {
		case observed != generation: // still the status of the previous version
			failedSince = time.Time{}
		case status != "False":
			failedSince = time.Time{}
		case failedSince.IsZero():
			failedSince = time.Now()
		case time.Since(failedSince) >= appFailureGrace:
			return app, "", failed(errors.New(message))
		}
	}
}

// readyCondition returns the status and message of the app's Ready condition
func readyCondition(app *unstructured.Unstructured) (status, message string) {
	conditions, _, _ := unstructured.NestedSlice(app.Object, "status", "conditions")
	for _, c := range conditions {
		if condition, ok := c.(map[string]any); ok && condition["type"] == "Ready" {
			status, _ = condition["status"].(string)
			message, _ = condition["message"].(string)
		}
	}
	return status, message
}

// newestVersion returns the name of the newest version of the app, also if it does not work, or ""
func newestVersion(app *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(app.Object, "status", "latestCreatedRevisionName")
	return name
}

// readyVersion returns the name of the newest version of the app that works, or ""
func readyVersion(app *unstructured.Unstructured) string {
	name, _, _ := unstructured.NestedString(app.Object, "status", "latestReadyRevisionName")
	return name
}

// newestPod returns a pod of the app's newest version, or nil if it has none or already works
func (c *K8sClient) newestPod(ctx context.Context, app *unstructured.Unstructured) *corev1.Pod {
	newest := newestVersion(app)
	if newest == "" || newest == readyVersion(app) {
		return nil
	}
	pods, err := c.clientset.CoreV1().Pods(app.GetNamespace()).List(ctx, metav1.ListOptions{LabelSelector: "serving.knative.dev/revision=" + newest})
	if err != nil || len(pods.Items) == 0 {
		return nil
	}
	return &pods.Items[0]
}

// keepsStopping reports whether the app in this pod stopped several times
func keepsStopping(pod *corev1.Pod) bool {
	status := findContainerStatus(pod.Status.ContainerStatuses, appContainer)
	return status != nil && status.RestartCount >= appMaxRestarts && status.LastTerminationState.Terminated != nil
}

// podProgress describes what keeps the app in this pod from running, or returns "" if that is not known yet
func (c *K8sClient) podProgress(ctx context.Context, pod *corev1.Pod, params AppParams) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type != corev1.PodScheduled || condition.Status != corev1.ConditionFalse {
			continue
		}
		if params.GPUs == 0 {
			return "no machine is available yet: " + condition.Message
		}
		return fmt.Sprintf("no GPU machine with %d %s is available yet: %s", params.GPUs, strings.ToUpper(params.GPUType), c.karpenterReason(ctx, pod, condition.Message))
	}

	status := findContainerStatus(pod.Status.ContainerStatuses, appContainer)
	if status == nil {
		return ""
	}
	stopped := status.State.Terminated
	if stopped == nil {
		stopped = status.LastTerminationState.Terminated
	}
	waiting := status.State.Waiting
	switch {
	case stopped != nil && stopped.Reason == "OOMKilled":
		return fmt.Sprintf("the app used more than its %d MiB of memory and was stopped (OOMKilled): raise --memory", params.Memory)
	case stopped != nil:
		return fmt.Sprintf("the app stopped (%s, exit code %d)", stopped.Reason, stopped.ExitCode)
	case waiting != nil && waiting.Reason == "ContainerCreating":
		return "downloading the image"
	case waiting != nil:
		return strings.TrimSuffix(fmt.Sprintf("the app cannot start yet: %s: %s", waiting.Reason, waiting.Message), ": ")
	case status.State.Running != nil:
		return fmt.Sprintf("the app runs, waiting until it answers on port %d", params.Port)
	}
	return ""
}

// karpenterReason returns why Karpenter, which starts the machines, has none for the pod, or other if it does not say.
func (c *K8sClient) karpenterReason(ctx context.Context, pod *corev1.Pod, other string) string {
	newest := func(namespace, reason string, matches func(corev1.ObjectReference) bool) (found corev1.Event) {
		events, err := c.clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "reason=" + reason})
		if err != nil {
			return found
		}
		for _, event := range events.Items {
			if event.Reason == reason && event.Source.Component == "karpenter" && matches(event.InvolvedObject) &&
				!event.LastTimestamp.Time.Before(pod.CreationTimestamp.Time) && !event.LastTimestamp.Time.Before(found.LastTimestamp.Time) {
				found = event
			}
		}
		return found
	}
	isPod := func(object corev1.ObjectReference) bool { return object.UID == pod.UID }
	planned, unschedulable := newest(pod.Namespace, "Nominated", isPod), newest(pod.Namespace, "FailedScheduling", isPod)
	// AWS can refuse the planned machine. Karpenter then deletes its NodeClaim right away, so only the event is left.
	// It says more than the scheduling failures that follow from it
	refused := newest(metav1.NamespaceDefault, "InsufficientCapacityError", func(object corev1.ObjectReference) bool {
		return slices.Contains(strings.Fields(strings.ReplaceAll(planned.Message, ",", " ")), "nodeclaim/"+object.Name)
	})
	switch {
	case refused.Message != "":
		return refused.Message
	case planned.Message != "" && !planned.LastTimestamp.Time.Before(unschedulable.LastTimestamp.Time):
		return "one is starting"
	case unschedulable.Message != "":
		return unschedulable.Message
	}
	return other
}

// explainFailure prints the last logs of the version that failed, and whether an older one still serves
func (c *K8sClient) explainFailure(ctx context.Context, out io.Writer, app *unstructured.Unstructured) {
	if app == nil {
		return
	}
	// ctx may have ended, which can be why the app is reported as failed
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failedLogsTimeout)
	defer cancel()

	if pod := c.newestPod(ctx, app); pod != nil {
		tail := int64(failedLogsTailLines)
		logs, err := c.clientset.CoreV1().Pods(app.GetNamespace()).
			GetLogs(pod.Name, &corev1.PodLogOptions{Container: appContainer, TailLines: &tail}).DoRaw(ctx)
		if err == nil && len(logs) > 0 {
			fmt.Fprintf(out, "--- Last app logs ---\n%s\n---------------------\n", logs)
		}
	}
	if serving := readyVersion(app); serving != "" && serving != newestVersion(app) {
		fmt.Fprintln(out, "ℹ️  The previous version is still serving requests.")
	}
}
