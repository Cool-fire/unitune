package k8s

import (
	"context"
	"fmt"
	"slices"
	"strings"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// podProgress describes what keeps the app in this pod from running, or returns "" if that is not known yet
func (c *K8sClient) podProgress(ctx context.Context, pod *corev1.Pod, params AppParams) string {
	for _, condition := range pod.Status.Conditions {
		if condition.Type == corev1.PodScheduled && condition.Status == corev1.ConditionFalse {
			return c.machineProgress(ctx, pod, condition.Message, params)
		}
	}
	if status := findContainerStatus(pod.Status.ContainerStatuses, appContainer); status != nil {
		return containerProgress(status, params)
	}
	return ""
}

// machineProgress describes why the pod has no machine to run on. message is what Kubernetes says about it.
func (c *K8sClient) machineProgress(ctx context.Context, pod *corev1.Pod, message string, params AppParams) string {
	if params.GPUs == 0 {
		return "no machine is available yet: " + message
	}
	return fmt.Sprintf("no GPU machine with %d %s is available yet: %s", params.GPUs, strings.ToUpper(params.GPUType), c.karpenterReason(ctx, pod, message))
}

// containerProgress describes the state of the app's container, or returns "" if that is not known yet
func containerProgress(status *corev1.ContainerStatus, params AppParams) string {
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
	isPod := func(object corev1.ObjectReference) bool { return object.UID == pod.UID }
	planned := c.newestKarpenterEvent(ctx, pod, pod.Namespace, "Nominated", isPod)
	unschedulable := c.newestKarpenterEvent(ctx, pod, pod.Namespace, "FailedScheduling", isPod)

	// AWS can refuse the planned machine. Karpenter then deletes its NodeClaim right away, so only the event is left.
	// It says more than the scheduling failures that follow from it
	plannedWords := strings.Fields(strings.ReplaceAll(planned.Message, ",", " "))
	isPlanned := func(object corev1.ObjectReference) bool {
		return slices.Contains(plannedWords, "nodeclaim/"+object.Name)
	}
	refused := c.newestKarpenterEvent(ctx, pod, metav1.NamespaceDefault, "InsufficientCapacityError", isPlanned)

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

// newestKarpenterEvent returns Karpenter's newest event with this reason about a matching object, or an empty one.
// Events from before the pod was created do not count.
func (c *K8sClient) newestKarpenterEvent(ctx context.Context, pod *corev1.Pod, namespace, reason string, matches func(corev1.ObjectReference) bool) corev1.Event {
	var newest corev1.Event
	events, err := c.clientset.CoreV1().Events(namespace).List(ctx, metav1.ListOptions{FieldSelector: "reason=" + reason})
	if err != nil {
		return newest
	}
	for _, event := range events.Items {
		if event.Reason == reason && event.Source.Component == "karpenter" && matches(event.InvolvedObject) &&
			!event.LastTimestamp.Time.Before(pod.CreationTimestamp.Time) && !event.LastTimestamp.Time.Before(newest.LastTimestamp.Time) {
			newest = event
		}
	}
	return newest
}
