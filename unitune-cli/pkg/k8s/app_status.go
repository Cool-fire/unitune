package k8s

import (
	"context"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

const crashMemory = 10 * time.Minute // Kubernetes also forgets the restarts of a container that ran this long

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

// appState sums up in a few words what the app is doing. pods are those of all its versions.
func appState(app *unstructured.Unstructured, pods []corev1.Pod, now time.Time) string {
	newest, serving := newestVersion(app), readyVersion(app)
	ready, _ := readyCondition(app)
	copies := liveCopies(pods, serving)
	working := copiesState(copies, now)
	// Until Knative has seen the last change, its status is about the version before
	seen := statusIsCurrent(app)
	// Knative does not always notice a crashing app
	failed := seen && (ready == "False" || newest != serving && copiesState(liveCopies(pods, newest), now) == statusCrashing)
	stopped := slices.ContainsFunc(copies, func(pod corev1.Pod) bool { return !isReady(pod) && hasStopped(pod) })

	switch {
	case serving == "" && failed:
		return statusFailed
	case serving == "":
		return StatusStarting
	case newest != serving && failed:
		return working + updateFailed
	case newest != serving || !seen:
		return StatusUpdating
	case working == statusCrashing || failed && stopped: // Knative can notice a crash before it is one by our own count
		return statusCrashing
	case failed:
		return statusFailed
	case ready != "True": // it works, but has no URL yet
		return StatusStarting
	}
	return working
}

func liveCopies(pods []corev1.Pod, version string) []corev1.Pod {
	return podsWhere(pods, func(pod corev1.Pod) bool { return pod.Labels[revisionLabel] == version && isLive(pod) })
}

// copiesState sums up what the live copies of one version are doing
func copiesState(copies []corev1.Pod, now time.Time) string {
	switch {
	case slices.ContainsFunc(copies, func(pod corev1.Pod) bool { return isCrashing(pod, now) }):
		return statusCrashing
	case slices.ContainsFunc(copies, isReady):
		return statusRunning
	case len(copies) > 0: // it was idle, and is wanted again
		return StatusStarting
	}
	return statusIdle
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
	pods = podsWhere(liveCopies(pods, newestVersion(app)), func(pod corev1.Pod) bool {
		return !isReady(pod) || isCrashing(pod, time.Now())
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
