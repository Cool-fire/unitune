package k8s

import (
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func TestPodProgress(t *testing.T) {
	created := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	event := func(second int, namespace, reason, message string, object corev1.ObjectReference) runtime.Object {
		return &corev1.Event{
			ObjectMeta: metav1.ObjectMeta{Name: reason + message, Namespace: namespace}, Reason: reason, Message: message, InvolvedObject: object,
			Source: corev1.EventSource{Component: "karpenter"}, LastTimestamp: metav1.NewTime(created.Add(time.Duration(second) * time.Second)),
		}
	}
	pod, gpuClaim := corev1.ObjectReference{UID: "pod"}, corev1.ObjectReference{Kind: "NodeClaim", Name: "gpu-abc"}
	refused := event(5, "default", "InsufficientCapacityError", "VcpuLimitExceeded", gpuClaim)
	planned := event(4, "apps", "Nominated", "Pod should schedule on: nodeclaim/gpu-abc", pod)
	unschedulable := corev1.PodStatus{Conditions: []corev1.PodCondition{{Type: corev1.PodScheduled, Status: corev1.ConditionFalse, Message: "0/3 nodes"}}}
	container := func(state, last corev1.ContainerState) corev1.PodStatus {
		return corev1.PodStatus{ContainerStatuses: []corev1.ContainerStatus{{Name: "queue-proxy"}, {Name: appContainer, State: state, LastTerminationState: last}}}
	}
	waiting := func(reason, message string) corev1.ContainerState {
		return corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: reason, Message: message}}
	}
	running := corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}

	for name, tc := range map[string]struct {
		status corev1.PodStatus
		events []runtime.Object
		cpu    bool
		want   string
	}{
		"nothing known":          {want: ""},
		"cpu app, no place":      {status: unschedulable, cpu: true, want: "no machine is available yet: 0/3 nodes"},
		"no word from it":        {status: unschedulable, want: "no GPU machine with 2 A10G is available yet: 0/3 nodes"},
		"aws refuses":            {status: unschedulable, events: []runtime.Object{planned, refused}, want: "available yet: VcpuLimitExceeded"},
		"refused, new try":       {status: unschedulable, events: []runtime.Object{refused, planned, event(9, "apps", "Nominated", "Pod should schedule on: nodeclaim/gpu-def", pod)}, want: "available yet: one is starting"},
		"planned, then given up": {status: unschedulable, events: []runtime.Object{planned, event(9, "apps", "FailedScheduling", "no instance type", pod)}, want: "available yet: no instance type"},
		"refusal explains more":  {status: unschedulable, events: []runtime.Object{planned, refused, event(9, "apps", "FailedScheduling", "no instance type", pod)}, want: "available yet: VcpuLimitExceeded"},
		"karpenter gives up":     {status: unschedulable, events: []runtime.Object{event(1, "apps", "FailedScheduling", "no instance type", pod)}, want: "available yet: no instance type"},
		"events of others": {status: unschedulable, want: "0/3 nodes", events: []runtime.Object{
			refused, event(5, "apps", "FailedScheduling", "other", corev1.ObjectReference{UID: "other"}),
		}},
		"aws refuses another app": {status: unschedulable, want: "one is starting", events: []runtime.Object{
			planned, event(6, "default", "InsufficientCapacityError", "other", corev1.ObjectReference{Kind: "NodeClaim", Name: "gpu-ab"}),
		}},
		"downloading":   {status: container(waiting("ContainerCreating", ""), corev1.ContainerState{}), want: "downloading the image"},
		"bad image":     {status: container(waiting("ErrImagePull", "not found"), corev1.ContainerState{}), want: "ErrImagePull: not found"},
		"starting":      {status: container(running, corev1.ContainerState{}), want: "answers on port 8080"},
		"out of memory": {status: container(running, corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}), want: "200 MiB of memory and was stopped (OOMKilled): raise --memory"},
		"crashed":       {status: container(waiting("CrashLoopBackOff", ""), corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "Error", ExitCode: 3}}), want: "stopped (Error, exit code 3)"},
	} {
		t.Run(name, func(t *testing.T) {
			params := testApp
			if !tc.cpu {
				params.GPUs, params.GPUType = 2, "a10g"
			}
			client := &K8sClient{clientset: fake.NewSimpleClientset(tc.events...)}
			pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "apps", UID: "pod", CreationTimestamp: metav1.NewTime(created)}, Status: tc.status}
			if got := client.podProgress(t.Context(), pod, params); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}
