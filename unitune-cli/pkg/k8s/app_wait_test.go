package k8s

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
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
