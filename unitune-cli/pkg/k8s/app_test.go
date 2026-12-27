package k8s

import (
	"bytes"
	"context"
	"errors"
	"io"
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
		"keeps crashing":               {statuses: []any{starting}, restarts: 3, wantErr: "exit code 137", wantOut: "fake logs"},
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
				url, err := client.DeployApp(t.Context(), &out, testApp)
				if tc.wantErr == "" && (err != nil || url != "http://app") {
					t.Errorf("got %q, %v", url, err)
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
