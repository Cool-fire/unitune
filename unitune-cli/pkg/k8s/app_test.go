package k8s

import (
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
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
