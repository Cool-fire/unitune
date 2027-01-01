package k8s

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

// deployedApp is what the cluster holds after a deploy with these settings
func deployedApp(t *testing.T, params AppParams, newest, serving, ready, message string) *unstructured.Unstructured {
	t.Helper()
	params.Namespace = AppNamespace
	rendered, err := RenderAppYAML(params)
	if err != nil {
		t.Fatal(err)
	}
	app := &unstructured.Unstructured{}
	if err := yaml.Unmarshal([]byte(rendered), app); err != nil {
		t.Fatal(err)
	}
	app.SetUID(types.UID(params.Name + "-uid"))
	app.SetGeneration(2)
	app.Object["status"] = map[string]any{
		"observedGeneration": int64(2), "url": "http://" + params.Name,
		"latestCreatedRevisionName": newest, "latestReadyRevisionName": serving,
		"conditions": []any{map[string]any{"type": "Ready", "status": ready, "message": message}},
	}
	return app
}

// copyOf returns a pod of a version, in one of the states below
func copyOf(app, version, state string) corev1.Pod {
	pod := corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: version + "-deployment-abc-" + state, Namespace: AppNamespace, UID: types.UID(version + state),
		Labels: map[string]string{appLabel: app, appUIDLabel: app + "-uid", revisionLabel: version}}}
	status := corev1.ContainerStatus{Name: appContainer, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}}}
	ready := corev1.ConditionFalse
	stopped := func(ago time.Duration) {
		status.RestartCount = appMaxRestarts
		status.LastTerminationState.Terminated = &corev1.ContainerStateTerminated{Reason: "OOMKilled", FinishedAt: metav1.NewTime(time.Now().Add(-ago))}
	}
	switch state {
	case "ready":
		ready = corev1.ConditionTrue
	case "pulling":
		status.State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "ContainerCreating"}}
	case "crashing":
		stopped(time.Minute)
	case "flapping": // ready again for a moment
		ready = corev1.ConditionTrue
		stopped(time.Minute)
	case "recovered":
		ready = corev1.ConditionTrue
		stopped(time.Hour)
	case "stopped once":
		stopped(time.Second)
		status.RestartCount = 1
	case "stopping":
		ready = corev1.ConditionTrue
		pod.DeletionTimestamp = new(metav1.Now())
	case "evicted":
		pod.Status.Phase = corev1.PodFailed
	}
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{status}
	pod.Status.Conditions = []corev1.PodCondition{{Type: corev1.PodReady, Status: ready}}
	return pod
}

func TestAppState(t *testing.T) {
	v1 := func(state string) corev1.Pod { return copyOf("true", "v1", state) }
	v2 := func(state string) corev1.Pod { return copyOf("true", "v2", state) }
	for name, tc := range map[string]struct {
		newest, serving, ready string
		unseen                 bool // Knative has not seen the last change yet
		pods                   []corev1.Pod
		want                   string
		copies                 int
	}{
		"running":                          {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("ready")}, want: "Running", copies: 1},
		"idle":                             {newest: "v1", serving: "v1", ready: "True", want: "Idle"},
		"last copy is stopping":            {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("stopping"), v1("evicted")}, want: "Idle"},
		"idle app is opened":               {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("pulling")}, want: "Starting", copies: 1},
		"one more copy starts":             {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("ready"), v1("pulling")}, want: "Running", copies: 2},
		"nothing known":                    {want: "Starting", ready: "Unknown"},
		"first version starts":             {newest: "v1", ready: "Unknown", pods: []corev1.Pod{v1("pulling")}, want: "Starting", copies: 1},
		"has no URL yet":                   {newest: "v1", serving: "v1", ready: "Unknown", pods: []corev1.Pod{v1("ready")}, want: "Starting", copies: 1},
		"update starts":                    {newest: "v2", serving: "v1", ready: "Unknown", pods: []corev1.Pod{v1("ready"), v2("pulling")}, want: "Updating", copies: 2},
		"update not seen yet":              {newest: "v1", serving: "v1", ready: "True", unseen: true, pods: []corev1.Pod{v1("ready")}, want: "Updating", copies: 1},
		"next update after a failed one":   {newest: "v2", serving: "v1", ready: "False", unseen: true, want: "Updating"},
		"next try after a failed first":    {newest: "v1", ready: "False", unseen: true, want: "Starting"},
		"no version works":                 {newest: "v1", ready: "False", want: "Failed"},
		"no version works, still unknown":  {newest: "v1", ready: "Unknown", pods: []corev1.Pod{v1("crashing")}, want: "Failed", copies: 1},
		"worked once, now fails":           {newest: "v1", serving: "v1", ready: "False", want: "Failed"},
		"update failed":                    {newest: "v2", serving: "v1", ready: "False", pods: []corev1.Pod{v1("ready")}, want: "Running, update failed", copies: 1},
		"update failed, idle":              {newest: "v2", serving: "v1", ready: "False", want: "Idle, update failed"},
		"update crashes, still unknown":    {newest: "v2", serving: "v1", ready: "Unknown", pods: []corev1.Pod{v1("ready"), v2("crashing")}, want: "Running, update failed", copies: 2},
		"crashing":                         {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("crashing")}, want: "Crashing", copies: 1},
		"crashing, Knative knows":          {newest: "v1", serving: "v1", ready: "False", pods: []corev1.Pod{v1("crashing")}, want: "Crashing", copies: 1},
		"crashed once, Knative knows":      {newest: "v1", serving: "v1", ready: "False", pods: []corev1.Pod{v1("stopped once")}, want: "Crashing", copies: 1},
		"cannot start again":               {newest: "v1", serving: "v1", ready: "False", pods: []corev1.Pod{v1("pulling")}, want: "Failed", copies: 1},
		"crashing between short good runs": {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("flapping")}, want: "Crashing", copies: 1},
		"crashed an hour ago":              {newest: "v1", serving: "v1", ready: "True", pods: []corev1.Pod{v1("recovered")}, want: "Running", copies: 1},
		"crashing, and update failed":      {newest: "v2", serving: "v1", ready: "False", pods: []corev1.Pod{v1("crashing")}, want: "Crashing, update failed", copies: 1},
	} {
		t.Run(name, func(t *testing.T) {
			app := deployedApp(t, testApp, tc.newest, tc.serving, tc.ready, "")
			if tc.unseen {
				app.SetGeneration(3)
			}
			if got := newAppInfo(app, tc.pods); got.Status != tc.want || got.Copies != tc.copies {
				t.Errorf("got %s with %d copies, want %s with %d", got.Status, got.Copies, tc.want, tc.copies)
			}
		})
	}
}

func gpuApp() AppParams {
	params := testApp
	params.Name, params.Image, params.CPU, params.Memory, params.MinScale = "gpu", "reg/unitune:gpu"+buildID, 3000, 12000, 1
	params.GPUs, params.GPUType, params.Nydus, params.Secrets = 1, "t4", true, []string{"hugging-face"}
	return params
}

func TestListApps(t *testing.T) {
	client, clientset := newSecretClient(nil,
		deployedApp(t, testApp, "true-1", "true-1", "True", ""), deployedApp(t, gpuApp(), "gpu-1", "gpu-1", "True", ""))
	for _, pod := range []corev1.Pod{copyOf("true", "true-1", "ready"), copyOf("true", "true-1", "pulling")} {
		clientset.Tracker().Add(&pod)
	}
	namesake := copyOf("true", "true-1", "crashing") // of a deleted app
	namesake.Labels[appUIDLabel] = "older"
	clientset.Tracker().Add(&namesake)
	apps, err := client.ListApps(t.Context())
	if err != nil || len(apps) != 2 {
		t.Fatalf("got %+v, %v", apps, err)
	}
	if gpu, cpu := apps[0], apps[1]; gpu.Settings.Name != "gpu" || gpu.Status != "Idle" || gpu.Running.GPUs != 1 || gpu.URL != "http://gpu" ||
		cpu.Settings.Name != "true" || cpu.Status != "Running" || cpu.Copies != 2 {
		t.Errorf("got %+v", apps)
	}
	if requests := len(clientset.Actions()); requests != 1 {
		t.Errorf("sent %d requests for pods, want one for all apps", requests)
	}

	client.dynamic.(*dynamicfake.FakeDynamicClient).PrependReactor("list", "services", func(ktesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewNotFound(appGVR.GroupResource(), "")
	})
	if apps, err := client.ListApps(t.Context()); err != nil || len(apps) != 0 {
		t.Errorf("without Knative: got %+v, %v", apps, err)
	}
}

func TestDescribeApp(t *testing.T) {
	small := gpuApp()
	small.GPUs, small.GPUType, small.Nydus = 0, "", false
	served := copyOf("gpu", "gpu-1", "ready")
	served.Spec.NodeSelector = map[string]string{"karpenter.k8s.aws/instance-gpu-name": "t4"}
	served.Spec.Containers = []corev1.Container{{Name: "queue-proxy"}, {Name: appContainer, Resources: corev1.ResourceRequirements{Limits: gpuLimits(1, 9000)}}}
	outOfMemory := copyOf("gpu", "gpu-2", "crashing")
	outOfMemory.Spec.Containers = []corev1.Container{{Name: appContainer, Resources: corev1.ResourceRequirements{Limits: gpuLimits(0, 12000)}}}

	for name, tc := range map[string]struct {
		app         *unstructured.Unstructured
		pods        []corev1.Pod
		settings    AppParams
		runningGPUs int
		problem     string
	}{
		"cpu app": {app: deployedApp(t, testApp, "true-1", "true-1", "True", ""), settings: testApp},
		"gpu app": {app: deployedApp(t, gpuApp(), "gpu-1", "gpu-1", "True", ""), settings: gpuApp(), runningGPUs: 1},
		"failed update, the old version keeps its gpu": {app: deployedApp(t, small, "gpu-2", "gpu-1", "False", "it crashed"),
			pods: []corev1.Pod{served, outOfMemory}, settings: small, runningGPUs: 1,
			problem: "the app used more than its 12000 MiB of memory and was stopped (OOMKilled): raise --memory"},
		"failed copy is gone": {app: deployedApp(t, small, "gpu-2", "gpu-1", "False", "Revision failed:\n it crashed\n"),
			pods: []corev1.Pod{served}, settings: small, runningGPUs: 1, problem: "Revision failed: it crashed"},
		"opened again": {app: deployedApp(t, testApp, "true-1", "true-1", "True", ""), pods: []corev1.Pod{copyOf("true", "true-1", "pulling")},
			settings: testApp, problem: "downloading the image"},
	} {
		t.Run(name, func(t *testing.T) {
			client, clientset := newSecretClient(nil, tc.app, servingWith(true))
			for _, pod := range tc.pods {
				clientset.Tracker().Add(&pod)
			}
			got, err := client.DescribeApp(t.Context(), tc.settings.Name)
			want := tc.settings
			want.Namespace, want.Concurrency = AppNamespace, 0 // not shown
			if err != nil || fmt.Sprint(got.Settings) != fmt.Sprint(want) {
				t.Errorf("got  %+v, %v\nwant %+v", got.Settings, err, want)
			}
			if got.Problem != tc.problem || got.Running.GPUs != tc.runningGPUs {
				t.Errorf("got problem %q and %d GPUs", got.Problem, got.Running.GPUs)
			}
		})
	}
	client, _ := newSecretClient(nil)
	if _, err := client.DescribeApp(t.Context(), "nope"); err == nil || !strings.Contains(err.Error(), "app nope does not exist") {
		t.Errorf("got %v", err)
	}
}

func revisionOf(app, name, image string) *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "serving.knative.dev/v1", "kind": "Revision",
		"metadata": map[string]any{"name": name, "namespace": AppNamespace, "labels": map[string]any{appLabel: app, appUIDLabel: app + "-uid"}},
		"spec":     map[string]any{"containers": []any{map[string]any{"image": image}}},
	}}
}

func TestPrepareDelete(t *testing.T) {
	const registry = "1.dkr.ecr.us-east-1.amazonaws.com"
	image := func(name string) string { return registry + "/unitune:" + name + buildID }
	params := testApp
	params.Image = image("v3")
	elsewhere := revisionOf("other", "other-1", image("v1"))
	elsewhere.SetNamespace("other")
	notYet := testApp
	notYet.Name, notYet.Image = "other", image("v1")
	namesake := revisionOf("true", "true-9", image("v1")) // the same name, but not the same app
	namesake.SetLabels(map[string]string{appLabel: "true", appUIDLabel: "newer"})

	for name, tc := range map[string]struct {
		others []runtime.Object
		want   []string
		kept   []string
		reason string
	}{
		"all versions":            {want: []string{"team/app:v2", "unitune:v1", "unitune:v3"}, kept: []string{"unitune:stable", "2.dkr.ecr.us-east-1.amazonaws.com/unitune:v1"}},
		"shared, any namespace":   {others: []runtime.Object{elsewhere}, want: []string{"team/app:v2", "unitune:v3"}},
		"shared with namesake":    {others: []runtime.Object{namesake}, want: []string{"team/app:v2", "unitune:v3"}},
		"shared, version to come": {others: []runtime.Object{deployedApp(t, notYet, "", "", "Unknown", "")}, want: []string{"team/app:v2", "unitune:v3"}},
		"another uses a digest":   {others: []runtime.Object{revisionOf("other", "other-1", registry+"/unitune@sha256:12")}, reason: "other-1 uses an image by its digest"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newSecretClient(nil, append(tc.others, deployedApp(t, params, "true-1", "true-1", "True", ""), // version 3 does not exist yet
				revisionOf("true", "true-1", image("v1")), revisionOf("true", "true-2", registry+"/team/app:v2"+buildID),
				revisionOf("true", "true-3", registry+"/unitune:stable"), revisionOf("true", "true-4", "2.dkr.ecr.us-east-1.amazonaws.com/unitune:v1"+buildID))...)
			d, err := client.PrepareDelete(t.Context(), "true", registry)
			if err != nil {
				t.Fatal(err)
			}
			var got []string
			for _, image := range d.Images {
				got = append(got, strings.TrimSuffix(image.String(), buildID))
			}
			slices.Sort(got)
			if !slices.Equal(got, tc.want) || len(d.Images)+len(d.KeptImages) != 5 {
				t.Errorf("deletes %v and keeps %v, want %v", got, d.KeptImages, tc.want)
			}
			if fmt.Sprint(d.KeepReason) != "<nil>" && tc.reason == "" || tc.reason != "" && !strings.Contains(fmt.Sprint(d.KeepReason), tc.reason) {
				t.Errorf("keeps them because %v, want %q", d.KeepReason, tc.reason)
			}
		})
	}
}

func TestDeleteAppOnlyDeletesWhatWasShown(t *testing.T) {
	shown := deployedApp(t, testApp, "true-1", "true-1", "True", "")
	recreated, updated := shown.DeepCopy(), shown.DeepCopy()
	recreated.SetUID("newer")
	updated.SetGeneration(3)
	conflict := apierrors.NewConflict(appGVR.GroupResource(), "true", errors.New("changed"))
	for name, tc := range map[string]struct {
		found   *unstructured.Unstructured // nil if it is gone
		answers []error                    // to the delete requests
		wantErr string
	}{
		"same":                    {found: shown, answers: []error{nil}},
		"only the status changed": {found: shown, answers: []error{conflict, nil}},
		"gone":                    {},
		"refused":                 {found: shown, answers: []error{errors.New("no access")}, wantErr: "no access"},
		"created again":           {found: recreated, wantErr: "nothing was deleted"},
		"deployed again":          {found: updated, wantErr: "nothing was deleted"},
	} {
		t.Run(name, func(t *testing.T) {
			client, _ := newSecretClient(nil, shown)
			d, err := client.PrepareDelete(t.Context(), "true", "reg")
			if err != nil {
				t.Fatal(err)
			}
			deletes := 0
			dynamicClient := client.dynamic.(*dynamicfake.FakeDynamicClient)
			dynamicClient.PrependReactor("get", "services", func(ktesting.Action) (bool, runtime.Object, error) {
				if tc.found == nil {
					return true, nil, apierrors.NewNotFound(appGVR.GroupResource(), "true")
				}
				return true, tc.found, nil
			})
			dynamicClient.PrependReactor("delete", "services", func(ktesting.Action) (bool, runtime.Object, error) {
				deletes++
				return true, nil, tc.answers[deletes-1]
			})
			err = client.DeleteApp(t.Context(), d)
			if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("got %v, want %q", err, tc.wantErr)
			}
			if deletes != len(tc.answers) {
				t.Errorf("sent %d delete requests, want %d", deletes, len(tc.answers))
			}
		})
	}
}

func TestWaitUntilStopped(t *testing.T) {
	d := AppDeletion{uid: "true-uid"}
	stopping, namesake := copyOf("true", "true-1", "stopping"), copyOf("true", "true-1", "ready")
	namesake.Labels[appUIDLabel] = "newer"
	for name, tc := range map[string]struct {
		stopsAfter time.Duration
		badCheck   bool
		want       time.Duration
		wantErr    string
	}{
		"stops":            {stopsAfter: 5 * time.Minute, want: 5 * time.Minute},
		"after a bad try":  {stopsAfter: time.Second, badCheck: true, want: 2 * time.Second},
		"does not stop":    {stopsAfter: time.Hour, want: 6 * time.Minute, wantErr: "still stopping: 1"},
		"stops right away": {},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client, start := &K8sClient{clientset: fake.NewSimpleClientset(&stopping, &namesake)}, time.Now()
				withRevisions, _ := newSecretClient(nil, revisionOf("other", "other-1", "reg/unitune:v1"))
				client.dynamic = withRevisions.dynamic
				client.clientset.(*fake.Clientset).PrependReactor("list", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
					if selector := action.(ktesting.ListAction).GetListRestrictions().Labels.String(); selector != appUIDLabel+"=true-uid" {
						t.Errorf("waits for %s", selector)
					}
					switch {
					case tc.badCheck && time.Since(start) == 0:
						return true, nil, errors.New("connection reset")
					case time.Since(start) >= tc.stopsAfter:
						return true, &corev1.PodList{}, nil
					}
					return true, &corev1.PodList{Items: []corev1.Pod{stopping}}, nil
				})
				err := client.WaitUntilStopped(t.Context(), d)
				if (tc.wantErr == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.wantErr) {
					t.Errorf("got %v, want %q", err, tc.wantErr)
				}
				if took := time.Since(start); took != tc.want {
					t.Errorf("took %s, want %s", took, tc.want)
				}
			})
		})
	}
}

func gpuLimits(gpus, memory int64) corev1.ResourceList {
	return corev1.ResourceList{"nvidia.com/gpu": *resource.NewQuantity(gpus, resource.DecimalSI), corev1.ResourceMemory: *resource.NewQuantity(memory<<20, resource.BinarySI)}
}
