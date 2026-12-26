package k8s

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	ktesting "k8s.io/client-go/testing"
)

func newTestJob(t *testing.T) (*BuildJob, *fake.Clientset) {
	t.Helper()
	job, err := RenderBuildKitJob(BuildKitJobParams{JobName: "job", Namespace: "ns", TimeoutSeconds: 3600})
	if err != nil {
		t.Fatal(err)
	}
	if got := job.Spec.ActiveDeadlineSeconds; got == nil || *got != 3600 {
		t.Fatalf("activeDeadlineSeconds = %v, want 3600", got)
	}
	client := fake.NewSimpleClientset()
	return NewBuildJob(BuildJobConfig{JobName: "job", JobSpec: job}, &K8sClient{clientset: client, namespace: "ns"}), client
}

func jobExists(t *testing.T, client *fake.Clientset) bool {
	t.Helper()
	_, err := client.BatchV1().Jobs("ns").Get(context.Background(), "job", metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		t.Fatal(err)
	}
	return err == nil
}

func TestRunDeletesJobWhenStopped(t *testing.T) {
	for name, tc := range map[string]struct {
		stop func(context.Context) (context.Context, context.CancelFunc)
		want error
	}{
		"timeout": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, time.Minute)
		}, context.DeadlineExceeded},
		"cancelled": {func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(time.Minute, cancel)
			return ctx, cancel
		}, context.Canceled},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				job, client := newTestJob(t)
				ctx, cancel := tc.stop(t.Context())
				defer cancel()

				if err := job.Run(ctx, io.Discard); !errors.Is(err, tc.want) {
					t.Errorf("got error %v, want %v", err, tc.want)
				}
				if jobExists(t, client) {
					t.Error("the job was left running")
				}
			})
		})
	}
}

func TestWaitForCompletion(t *testing.T) {
	complete := &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobComplete, Status: corev1.ConditionTrue}}}}
	failed := &batchv1.Job{Status: batchv1.JobStatus{Conditions: []batchv1.JobCondition{{Type: batchv1.JobFailed, Status: corev1.ConditionTrue}}}}

	for name, tc := range map[string]struct {
		firstErr error
		job      *batchv1.Job
		wantErr  bool
	}{
		"complete":                   {job: complete},
		"failed":                     {job: failed, wantErr: true},
		"complete after a bad check": {firstErr: errors.New("connection reset"), job: complete},
		"complete after a bad login": {firstErr: apierrors.NewUnauthorized("expired"), job: complete},
		"access denied":              {firstErr: apierrors.NewForbidden(batchv1.Resource("jobs"), "job", nil), job: complete, wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				job, client := newTestJob(t)
				checks := 0
				client.PrependReactor("get", "jobs", func(ktesting.Action) (bool, runtime.Object, error) {
					if checks++; checks == 1 && tc.firstErr != nil {
						return true, nil, tc.firstErr
					}
					return true, tc.job, nil
				})

				if err := job.WaitForCompletion(t.Context()); (err != nil) != tc.wantErr {
					t.Errorf("got error %v, want error: %v", err, tc.wantErr)
				}
			})
		})
	}
}
