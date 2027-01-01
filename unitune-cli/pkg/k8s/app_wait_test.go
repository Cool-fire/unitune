package k8s

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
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
)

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
				got.Key, got.KeyIsNew = "", false // has its own test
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

// Checks every word the wait prints and returns, and how long it takes
func TestDeployAppMessages(t *testing.T) {
	const (
		start      = "⏳ Waiting for the app to start (a minute or two if it needs a new machine)...\n"
		outOfMem   = "the app used more than its 200 MiB of memory and was stopped (OOMKilled): raise --memory"
		logs       = "--- Last app logs ---\nfake logs\n---------------------\n"
		oldServes  = "ℹ️  The previous version is still serving requests.\n"
		checkError = "Warning: could not check the app, will keep trying: connection reset\n"
	)
	working := appStatus(1, "True", "", "app-1") // what the deploy finds
	unstructured.SetNestedField(working.Object, "app-1", "status", "latestCreatedRevisionName")
	broken := appStatus(1, "False", "old crash", "app-1")
	pending, failed, ready := appStatus(2, "Unknown", "", "app-1"), appStatus(2, "False", "it crashed", "app-1"), appStatus(2, "True", "", "app-2")
	replaced := appStatus(3, "False", "other", "app-1")
	badCheck := errors.New("connection reset")
	forbidden := apierrors.NewForbidden(appGVR.GroupResource(), "true", errors.New("no access"))

	for name, tc := range map[string]struct {
		applied  *unstructured.Unstructured
		checks   []any // one per check, the last one repeats
		restarts int32 // of the pod of app-2
		wantOut  string
		wantWarn string
		wantErr  string
		wantTime time.Duration
	}{
		"keeps crashing": {applied: working, checks: []any{pending}, restarts: 3, wantTime: 12 * time.Second,
			wantOut: start + "   " + outOfMem + "\n" + logs + oldServes, wantErr: "app true did not start: " + outOfMem + " (it keeps stopping)"},
		"fails without a reason": {applied: working, checks: []any{failed}, wantTime: 12 * time.Second,
			wantOut: start + logs + oldServes, wantErr: "app true did not start: it crashed"},
		"a pause restarts the grace period": {applied: working, checks: []any{failed, failed, failed, failed, failed, pending, failed}, wantTime: 24 * time.Second,
			wantOut: start + logs + oldServes, wantErr: "app true did not start: it crashed"},
		"times out": {applied: working, checks: []any{pending}, restarts: 1, wantTime: 15 * time.Minute,
			wantOut: start + "   " + outOfMem + "\n" + logs + oldServes, wantErr: "app true did not start: " + outOfMem + " (context deadline exceeded (last status: still starting))"},
		"the old version keeps crashing": {applied: broken, checks: []any{broken, broken, broken, broken, broken, broken, broken, pending, pending, pending, pending, pending, pending, pending, ready}, restarts: 3, wantTime: 30 * time.Second,
			wantOut: start},
		"replaced by a newer deploy": {applied: working, checks: []any{pending, replaced}, wantTime: 4 * time.Second,
			wantOut: start, wantErr: "app true did not start: it was replaced by a newer deploy or change"},
		"warns once per outage": {applied: working, checks: []any{badCheck, badCheck, pending, badCheck, badCheck, ready}, wantTime: 12 * time.Second,
			wantOut: start, wantWarn: checkError + checkError},
		"access lost": {applied: working, checks: []any{pending, forbidden}, wantTime: 4 * time.Second,
			wantOut: start + logs + oldServes, wantErr: "app true did not start: " + forbidden.Error()},
	} {
		t.Run(name, func(t *testing.T) {
			stderr, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
			if err != nil {
				t.Fatal(err)
			}
			defer stderr.Close()
			realStderr := os.Stderr
			os.Stderr = stderr
			defer func() { os.Stderr = realStderr }()

			synctest.Test(t, func(t *testing.T) {
				pod := &corev1.Pod{ObjectMeta: metav1.ObjectMeta{Name: "pod", Namespace: "apps", Labels: map[string]string{"serving.knative.dev/revision": "app-2"}}}
				if tc.restarts > 0 {
					pod.Status.ContainerStatuses = []corev1.ContainerStatus{{Name: appContainer, RestartCount: tc.restarts,
						LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Reason: "OOMKilled"}}}}
				}
				dynamicClient := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				checks := 0
				dynamicClient.PrependReactor("*", "services", func(action ktesting.Action) (bool, runtime.Object, error) {
					if action.GetVerb() == "patch" {
						return true, tc.applied, nil
					}
					checks++
					check := tc.checks[min(checks, len(tc.checks))-1]
					if err, ok := check.(error); ok {
						return true, nil, err
					}
					return true, check.(*unstructured.Unstructured), nil
				})
				client := &K8sClient{clientset: fake.NewSimpleClientset(pod), dynamic: dynamicClient}

				var out bytes.Buffer
				began, gotErr := time.Now(), ""
				if _, err := client.DeployApp(t.Context(), &out, testApp); err != nil {
					gotErr = err.Error()
				}
				if gotErr != tc.wantErr {
					t.Errorf("got error %q\nwant      %q", gotErr, tc.wantErr)
				}
				if out.String() != tc.wantOut {
					t.Errorf("got output %q\nwant       %q", out.String(), tc.wantOut)
				}
				if took := time.Since(began); took != tc.wantTime {
					t.Errorf("took %s, want %s", took, tc.wantTime)
				}
			})

			warnings, err := os.ReadFile(stderr.Name())
			if err != nil {
				t.Fatal(err)
			}
			if string(warnings) != tc.wantWarn {
				t.Errorf("got warnings %q\nwant         %q", warnings, tc.wantWarn)
			}
		})
	}
}
