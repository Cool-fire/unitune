package k8s

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

var testApp = AppParams{Name: "true", Namespace: "apps", Image: "repo/app:1", CPU: 100, Memory: 200, MaxScale: 3, Concurrency: 100, Port: 8080}

func TestRenderAppYAML(t *testing.T) {
	params := testApp
	params.Readiness = &corev1.Probe{ProbeHandler: corev1.ProbeHandler{HTTPGet: &corev1.HTTPGetAction{Path: `/a"b: c`}}}
	rendered, err := RenderAppYAML(params)
	if err != nil {
		t.Fatal(err)
	}
	var app struct {
		Metadata metav1.ObjectMeta
		Spec     struct {
			Template struct {
				Metadata metav1.ObjectMeta
				Spec     struct {
					corev1.PodSpec
					ContainerConcurrency int
				}
			}
		}
	}
	if err := yaml.Unmarshal([]byte(rendered), &app); err != nil {
		t.Fatalf("%v in:\n%s", err, rendered)
	}
	spec := app.Spec.Template.Spec
	container := spec.Containers[0]
	if app.Metadata.Name != "true" || app.Metadata.Namespace != "apps" || container.Image != "repo/app:1" ||
		app.Spec.Template.Metadata.Annotations["autoscaling.knative.dev/min-scale"] != "0" ||
		app.Spec.Template.Metadata.Annotations["autoscaling.knative.dev/max-scale"] != "3" ||
		spec.ContainerConcurrency != 100 || container.Ports[0].ContainerPort != 8080 ||
		container.Resources.Requests.Cpu().MilliValue() != 100 || container.Resources.Limits.Memory().Value() != 200<<20 ||
		container.ReadinessProbe.HTTPGet.Path != `/a"b: c` {
		t.Errorf("unexpected app:\n%s", rendered)
	}
}

func TestBuildJobUsesDockerfile(t *testing.T) {
	const dockerfile = `docker/my "file": 1`
	job, err := RenderBuildKitJob(BuildKitJobParams{Dockerfile: dockerfile})
	if err != nil {
		t.Fatal(err)
	}
	for _, env := range job.Spec.Template.Spec.Containers[0].Env {
		if env.Name == "DOCKERFILE" && env.Value == dockerfile {
			return
		}
	}
	t.Error("the job does not get the Dockerfile path")
}

func appStatus(observed int64, ready, message, latestReady string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.knative.dev/v1", "kind": "Service",
		"metadata": map[string]any{"name": "true", "namespace": "apps", "generation": int64(2)},
		"status": map[string]any{
			"observedGeneration": observed, "url": "http://app",
			"latestCreatedRevisionName": "app-2", "latestReadyRevisionName": latestReady,
			"conditions": []any{map[string]any{"type": "Ready", "status": ready, "message": message}},
		},
	}}
}

func TestDeployApp(t *testing.T) {
	ready := appStatus(2, "True", "", "app-2")
	failed := appStatus(2, "False", "it crashed", "app-1")
	oldReady := appStatus(1, "True", "", "app-1")
	unstructured.SetNestedField(oldReady.Object, "app-1", "status", "latestCreatedRevisionName")
	starting := appStatus(2, "Unknown", "still pulling", "app-1")

	for name, tc := range map[string]struct {
		statuses []any // one per check, the last one repeats
		restarts int32
		wantErr  string
		wantOut  string
	}{
		"ready":                        {statuses: []any{starting, ready}},
		"waits for the new version":    {statuses: []any{oldReady, oldReady, failed}, wantErr: "it crashed", wantOut: "previous version is still serving"},
		"failed, prints logs":          {statuses: []any{failed}, wantErr: "it crashed", wantOut: "fake logs"},
		"recovers from a short crash":  {statuses: []any{failed, failed, starting, ready}},
		"a bad check is not a failure": {statuses: []any{errors.New("connection reset"), ready}},
		"deleted":                      {statuses: []any{apierrors.NewNotFound(appGVR.GroupResource(), "true")}, wantErr: "not found"},
		"keeps crashing":               {statuses: []any{starting}, restarts: 3, wantErr: "raise --memory", wantOut: "fake logs"},
		"out of memory":                {statuses: []any{failed}, restarts: 1, wantErr: "raise --memory", wantOut: "OOMKilled"},
		"restarted once":               {statuses: []any{starting, ready}, restarts: 1},
		"crashes, then works":          {statuses: []any{starting, ready}, restarts: 3},
		"a newer deploy took over":     {statuses: []any{starting, appStatus(3, "True", "", "app-2")}, wantErr: "replaced by a newer"},
		"never ready":                  {statuses: []any{starting}, wantErr: "still pulling"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "apps", Labels: map[string]string{"serving.knative.dev/revision": "app-2"}}}
				pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: appContainer, RestartCount: tc.restarts,
					LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled", ExitCode: 137}}}}
				if tc.restarts == 0 {
					pod.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{}
				}
				dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				dynamicClient.PrependReactor("patch", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, oldReady, nil
				})
				checks := 0
				dynamicClient.PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					status := tc.statuses[min(checks, len(tc.statuses)-1)]
					checks++
					if err, ok := status.(error); ok {
						return true, nil, err
					}
					return true, status.(*unstructured.Unstructured), nil
				})
				client := &K8sClient{clientset: fake.NewSimpleClientset(pod), dynamic: dynamicClient}

				var out bytes.Buffer
				got, err := client.DeployApp(t.Context(), &out, testApp)
				if want := (DeployedApp{URL: "http://app", PreviousVersion: "app-1"}); tc.wantErr == "" && (err != nil || got != want) {
					t.Errorf("got %+v, %v", got, err)
				}
				if tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)) {
					t.Errorf("got error %v, want %q", err, tc.wantErr)
				}
				if !strings.Contains(out.String(), tc.wantOut) {
					t.Errorf("output does not contain %q:\n%s", tc.wantOut, out.String())
				}
			})
		})
	}
}

func TestDeployAppCancelled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
		dynamicClient.PrependReactor("*", "services", func(ktesting.Action) (bool, runtime.Object, error) {
			return true, appStatus(2, "Unknown", "", ""), nil
		})
		ctx, cancel := context.WithCancel(t.Context())
		time.AfterFunc(time.Minute, cancel)
		client := &K8sClient{clientset: fake.NewSimpleClientset(), dynamic: dynamicClient}
		if _, err := client.DeployApp(ctx, io.Discard, testApp); !errors.Is(err, context.Canceled) {
			t.Errorf("got %v, want %v", err, context.Canceled)
		}
	})
}

func TestEnsureAppAddress(t *testing.T) {
	serving := func(config map[string]any) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{
			"apiVersion": "operator.knative.dev/v1beta1", "kind": "KnativeServing",
			"metadata": map[string]any{"name": knativeNamespace, "namespace": knativeNamespace},
			"spec":     map[string]any{"config": config},
		}}
	}
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{Name: "kourier", Namespace: knativeNamespace},
		Status:     corev1.ServiceStatus{LoadBalancer: corev1.LoadBalancerStatus{Ingress: []corev1.LoadBalancerIngress{{IP: "1.2.3.4"}}}},
	}

	for name, tc := range map[string]struct {
		objects []runtime.Object
		want    string // the domain afterwards
		wantErr string
	}{
		"knative missing":    {wantErr: "unitune configure"},
		"first deploy":       {objects: []runtime.Object{serving(map[string]any{"network": map[string]any{"a": "b"}})}, want: "1.2.3.4.sslip.io"},
		"domain already set": {objects: []runtime.Object{serving(map[string]any{"domain": map[string]any{"example.com": ""}})}, want: "example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			client := &K8sClient{clientset: fake.NewSimpleClientset(service), dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), tc.objects...)}
			err := client.ensureAppAddress(t.Context(), io.Discard)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got error %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			got, err := client.dynamic.Resource(knativeServingGVR).Namespace(knativeNamespace).Get(t.Context(), knativeNamespace, metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			domain, _, _ := unstructured.NestedMap(got.Object, "spec", "config", "domain")
			if _, ok := domain[tc.want]; !ok || len(domain) != 1 {
				t.Errorf("domain = %v, want only %q", domain, tc.want)
			}
		})
	}
}

func TestDeployAppRemembersPreviousVersion(t *testing.T) {
	ready := appStatus(2, "True", "", "app-2")
	for name, tc := range map[string]struct {
		applied string // the version that works when the deploy starts
		checks  []any
		want    string
	}{
		"first deploy":                    {"", []any{appStatus(2, "Unknown", "", ""), ready}, ""},
		"update":                          {"app-0", []any{appStatus(2, "Unknown", "", "app-0"), ready}, "app-0"},
		"ready before its URL is":         {"app-0", []any{appStatus(2, "Unknown", "", "app-2"), ready}, "app-0"},
		"ready at the first check":        {"app-0", []any{ready}, "app-0"},
		"another deploy got ready before": {"app-0", []any{appStatus(1, "True", "", "app-1"), ready}, "app-1"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &K8sClient{clientset: fake.NewSimpleClientset(), dynamic: dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())}
				checks := 0
				client.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("*", "services", func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetVerb() == "patch" {
						return true, appStatus(1, "True", "", tc.applied), nil
					}
					checks++
					return true, tc.checks[min(checks, len(tc.checks))-1].(*unstructured.Unstructured), nil
				})
				if got, err := client.DeployApp(t.Context(), io.Discard, testApp); err != nil || got.PreviousVersion != tc.want {
					t.Errorf("got %+v, %v; want %q", got, err, tc.want)
				}
			})
		})
	}
}

func TestDeployGPUAppGivesUp(t *testing.T) {
	gpuApp := testApp
	gpuApp.GPUs, gpuApp.GPUType = 1, "t4"
	for name, tc := range map[string]struct {
		params AppParams
		want   time.Duration
	}{"cpu": {testApp, 15 * time.Minute}, "gpu": {gpuApp, 35 * time.Minute}} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				dynamicClient.PrependReactor("*", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					return true, appStatus(2, "Unknown", "", ""), nil
				})
				client, start := &K8sClient{clientset: fake.NewSimpleClientset(), dynamic: dynamicClient}, time.Now()
				if _, err := client.DeployApp(t.Context(), io.Discard, tc.params); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) != tc.want {
					t.Errorf("gave up after %s, want %s: %v", time.Since(start), tc.want, err)
				}
			})
		})
	}
}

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

func TestRenderGPUApp(t *testing.T) {
	params := testApp
	params.GPUs, params.GPUType = 2, "a10g"
	got, err := RenderAppYAML(params)
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile("testdata/gpu_app.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("got:\n%s", got)
	}
}

// Without Nydus, the YAML is what the testdata files hold
func TestYAMLWithNydus(t *testing.T) {
	params := testApp
	params.GPUs, params.GPUType, params.Nydus = 2, "a10g", true
	app, appErr := RenderAppYAML(params)
	job, jobErr := RenderBuildKitJobYAML(BuildKitJobParams{JobName: "job", Namespace: "ns", BuildID: "1", Dockerfile: "Dockerfile", TimeoutSeconds: 3600, Nydus: true})
	if err := errors.Join(appErr, jobErr); err != nil {
		t.Fatal(err)
	}
	for file, got := range map[string]string{"gpu_nydus_app.yaml": app, "nydus_job.yaml": job} {
		want, err := os.ReadFile("testdata/" + file)
		if err != nil {
			t.Fatal(err)
		}
		if got != string(want) {
			t.Errorf("%s changed:\n%s", file, got)
		}
	}
}

func TestPrepareGPUAppOnOldCluster(t *testing.T) {
	for _, field := range []string{"nodeSelector", "runtimeClassName"} {
		testPrepareGPUAppOnOldCluster(t, field)
	}
}

func testPrepareGPUAppOnOldCluster(t *testing.T, field string) {
	serving := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "operator.knative.dev/v1beta1", "kind": "KnativeServing",
		"metadata": map[string]any{"name": knativeNamespace, "namespace": knativeNamespace},
		"spec":     map[string]any{"config": map[string]any{"domain": map[string]any{"example.com": ""}}},
	}}
	dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme(), serving)
	dynamicClient.PrependReactor("patch", "namespaces", func(ktesting.Action) (bool, runtime.Object, error) { return true, serving, nil })
	dynamicClient.PrependReactor("patch", "services", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, errors.New("validation failed: must not set the field(s): spec.template.spec." + field)
	})
	params := testApp
	params.GPUs, params.GPUType = 1, "t4"
	if err := (&K8sClient{dynamic: dynamicClient}).PrepareApp(t.Context(), io.Discard, params); err == nil || !strings.Contains(err.Error(), "unitune configure") {
		t.Errorf("%s: got %v", field, err)
	}
}
