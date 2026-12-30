package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const (
	appFailureGrace     = 10 * time.Second // an app that recovers this quickly has not failed
	appMaxRestarts      = 3                // reached in about a minute
	appContainer        = "user-container" // the name Knative gives it
	failedLogsTimeout   = 10 * time.Second
	failedLogsTailLines = 20
)

// appWait waits for an applied app, and remembers what the checks have seen so far
type appWait struct {
	client     *K8sClient
	out        io.Writer
	params     AppParams
	generation int64  // number of the applied change; Knative reports which one its status is about
	oldVersion string // newest version when the wait began, also if it does not work

	app      *unstructured.Unstructured // as last seen, or nil
	message  string                     // why the app is not ready, as last seen
	progress string                     // what the app was waiting for, as last printed
	warned   bool                       // about checks that fail, since the last one that worked

	serving     string    // newest version that works, as last seen
	previous    string    // the one that served before it, or ""
	failedSince time.Time // zero if the app is not failing
}

// waitForApp waits until Knative reports the applied app as ready or failed, and prints what it is waiting for.
// It returns the app as last seen, or nil, also with an error, and the version that served before.
func (c *K8sClient) waitForApp(ctx context.Context, out io.Writer, params AppParams, applied *unstructured.Unstructured) (*unstructured.Unstructured, string, error) {
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	w := &appWait{
		client: c, out: out, params: params,
		generation: applied.GetGeneration(), oldVersion: newestVersion(applied),
		serving: readyVersion(applied), message: "no status yet",
	}
	for {
		select {
		case <-ctx.Done():
			return w.app, "", w.withProgress(fmt.Errorf("%w (last status: %s)", ctx.Err(), w.message))
		case <-ticker.C:
		}

		ready, err := w.check(ctx)
		if err != nil {
			return w.app, "", err
		}
		if ready {
			return w.app, w.previous, nil
		}
	}
}

// check looks at the app once and reports whether the new version is ready.
// An error means that waiting longer does not help.
func (w *appWait) check(ctx context.Context) (ready bool, err error) {
	app, err := w.fetchApp(ctx)
	if app == nil {
		return false, err
	}
	w.app = app

	status, message := readyCondition(app)
	if message == "" {
		message = "still starting"
	}
	w.message = message

	observed, _, _ := unstructured.NestedInt64(app.Object, "status", "observedGeneration")
	if observed > w.generation {
		w.app = nil // it belongs to the newer deploy, so its logs would not explain anything here
		return false, errors.New("it was replaced by a newer deploy or change")
	}
	if now := readyVersion(app); now != w.serving {
		w.serving, w.previous = now, w.serving
	}
	if observed < w.generation { // still the status of the previous version
		w.failedSince = time.Time{}
		return false, nil
	}
	if status == "True" {
		return true, nil
	}

	failing := status == "False"
	if newestVersion(app) != w.oldVersion { // the new one can show up late
		if pod := w.client.newestPod(ctx, app); pod != nil {
			w.printProgress(ctx, pod)
			// Knative does not always notice a crashing app
			if keepsStopping(pod) {
				failing, w.message = true, "it keeps stopping"
			}
		}
	}
	if w.failedTooLong(failing) {
		return false, w.withProgress(errors.New(w.message))
	}
	return false, nil
}

// fetchApp gets the app from the cluster. It returns nil without an error if the next check should try again.
func (w *appWait) fetchApp(ctx context.Context) (*unstructured.Unstructured, error) {
	app, err := w.client.dynamic.Resource(appGVR).Namespace(w.params.Namespace).Get(ctx, w.params.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil, err
	}
	if err != nil {
		// A failed check says nothing about the app, so try again
		if !w.warned && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "Warning: could not check the app, will keep trying: %v\n", err)
		}
		w.warned = true
		return nil, nil
	}
	w.warned = false
	return app, nil
}

// printProgress prints what the app in this pod is waiting for, if that changed
func (w *appWait) printProgress(ctx context.Context, pod *corev1.Pod) {
	if now := w.client.podProgress(ctx, pod, w.params); now != "" && now != w.progress {
		w.progress = now
		fmt.Fprintf(w.out, "   %s\n", w.progress)
	}
}

// failedTooLong reports whether the app has been failing for the whole grace period
func (w *appWait) failedTooLong(failing bool) bool {
	if !failing {
		w.failedSince = time.Time{}
		return false
	}
	if w.failedSince.IsZero() {
		w.failedSince = time.Now()
		return false
	}
	return time.Since(w.failedSince) >= appFailureGrace
}

// withProgress puts what the app was last waiting for in front of the error
func (w *appWait) withProgress(err error) error {
	if w.progress == "" {
		return err
	}
	return fmt.Errorf("%s (%w)", w.progress, err)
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
