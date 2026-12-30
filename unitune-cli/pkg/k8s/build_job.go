package k8s

import (
	"context"
	"fmt"
	"io"
	"os"
	"sync"
	"time"

	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Polling intervals for job and container status checks
const (
	jobStatusCheckInterval = 5 * time.Second
	podDiscoveryInterval   = 2 * time.Second
	containerReadyInterval = 2 * time.Second
	jobDeleteTimeout       = 30 * time.Second
)

// BuildJobConfig holds configuration for a build job
type BuildJobConfig struct {
	JobName           string
	InitContainerName string
	MainContainerName string
	JobSpec           *batchv1.Job
}

// BuildJob represents a Kubernetes build job with its configuration
type BuildJob struct {
	config    BuildJobConfig
	k8sClient *K8sClient
}

// NewBuildJob creates a new BuildJob with the given configuration and Kubernetes client
func NewBuildJob(config BuildJobConfig, k8sClient *K8sClient) *BuildJob {
	return &BuildJob{
		config:    config,
		k8sClient: k8sClient,
	}
}

// Run creates the job, streams its logs to out and waits for it to finish.
// If ctx ends first, the job is deleted so it does not keep a node running.
func (b *BuildJob) Run(ctx context.Context, out io.Writer) error {
	err := b.createAndWait(ctx, out)
	if err == nil || ctx.Err() == nil {
		return err
	}

	fmt.Fprintf(out, "🛑 Stopping build job %s...\n", b.config.JobName)
	deleteCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), jobDeleteTimeout)
	defer cancel()
	if deleteErr := b.delete(deleteCtx); deleteErr != nil {
		return fmt.Errorf("%w; job %s may still be running: %v", ctx.Err(), b.config.JobName, deleteErr)
	}
	return ctx.Err()
}

func (b *BuildJob) createAndWait(ctx context.Context, out io.Writer) error {
	if err := b.Create(ctx); err != nil {
		return err
	}

	fmt.Fprintln(out, "📋 Streaming build logs...")
	var logs sync.WaitGroup
	logs.Go(func() {
		if err := b.StreamLogs(ctx, out); err != nil && ctx.Err() == nil {
			fmt.Fprintf(os.Stderr, "Warning: failed to stream logs: %v\n", err)
		}
	})

	if err := b.WaitForCompletion(ctx); err != nil {
		return err
	}
	logs.Wait()
	return nil
}

func (b *BuildJob) delete(ctx context.Context) error {
	// Background also deletes the job's pods
	policy := metav1.DeletePropagationBackground
	err := b.k8sClient.clientset.BatchV1().Jobs(b.k8sClient.namespace).Delete(ctx, b.config.JobName, metav1.DeleteOptions{PropagationPolicy: &policy})
	if apierrors.IsNotFound(err) {
		return nil
	}
	return err
}

// Create creates the Kubernetes Job
func (b *BuildJob) Create(ctx context.Context) error {
	_, err := b.k8sClient.clientset.BatchV1().Jobs(b.k8sClient.namespace).Create(ctx, b.config.JobSpec, metav1.CreateOptions{})
	if err != nil {
		return fmt.Errorf("failed to create job %s: %w", b.config.JobName, err)
	}
	return nil
}

// WaitForCompletion waits for the job to complete or fail, or for ctx to end
func (b *BuildJob) WaitForCompletion(ctx context.Context) error {
	ticker := time.NewTicker(jobStatusCheckInterval)
	defer ticker.Stop()

	warned := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			job, err := b.k8sClient.clientset.BatchV1().Jobs(b.k8sClient.namespace).Get(ctx, b.config.JobName, metav1.GetOptions{})
			if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
				return fmt.Errorf("failed to get job status: %w", err)
			}
			if err != nil {
				// A failed check says nothing about the build, so try again.
				// That includes an expired login, which the next check renews.
				if !warned && ctx.Err() == nil {
					fmt.Fprintf(os.Stderr, "Warning: could not check the build, will keep trying: %v\n", err)
				}
				warned = true
				continue
			}
			warned = false

			// Check for completion
			for _, condition := range job.Status.Conditions {
				if condition.Type == batchv1.JobComplete && condition.Status == corev1.ConditionTrue {
					return nil
				}
				if condition.Type == batchv1.JobFailed && condition.Status == corev1.ConditionTrue {
					return fmt.Errorf("job %s failed: %s", b.config.JobName, condition.Message)
				}
			}
		}
	}
}

// StreamLogs streams the logs from the job's pod to the provided writer
func (b *BuildJob) StreamLogs(ctx context.Context, out io.Writer) error {
	// 1. Get the pod associated with the job
	fmt.Fprintln(out, "Waiting for pod to be scheduled...")
	pod, err := b.getJobPod(ctx)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Pod scheduled: %s\n", pod.Name)

	// 2. Handle Init Container
	if b.config.InitContainerName != "" {
		fmt.Fprintf(out, "Waiting for init container %s to start...\n", b.config.InitContainerName)
		if err := b.waitForInitContainer(ctx, pod.Name, b.config.InitContainerName); err != nil {
			return err
		}
		fmt.Fprintf(out, "--- Init Container Logs (%s) ---\n", b.config.InitContainerName)
		if err := b.streamContainerLogs(ctx, pod.Name, b.config.InitContainerName, out); err != nil {
			fmt.Fprintf(out, "Warning: failed to stream init logs: %v\n", err)
		}
	}

	// 3. Handle Main Container
	fmt.Fprintf(out, "Waiting for main container %s to start...\n", b.config.MainContainerName)
	if err := b.waitForMainContainer(ctx, pod.Name, b.config.MainContainerName); err != nil {
		return err
	}
	fmt.Fprintf(out, "--- Main Container Logs (%s) ---\n", b.config.MainContainerName)
	return b.streamContainerLogs(ctx, pod.Name, b.config.MainContainerName, out)
}

// getJobPod retrieves the pod associated with the build job, polling until it exists
func (b *BuildJob) getJobPod(ctx context.Context) (*corev1.Pod, error) {
	ticker := time.NewTicker(podDiscoveryInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-ticker.C:
			pods, err := b.k8sClient.clientset.CoreV1().Pods(b.k8sClient.namespace).List(ctx, metav1.ListOptions{
				LabelSelector: fmt.Sprintf("job-name=%s", b.config.JobName),
			})
			if err != nil {
				return nil, fmt.Errorf("failed to list pods: %w", err)
			}

			if len(pods.Items) > 0 {
				return &pods.Items[0], nil
			}
		}
	}
}

// waitForInitContainer waits until the init container is ready for log streaming
func (b *BuildJob) waitForInitContainer(ctx context.Context, podName, containerName string) error {
	return b.waitForContainerReady(ctx, podName, containerName, true)
}

// waitForMainContainer waits until the main container is ready for log streaming
func (b *BuildJob) waitForMainContainer(ctx context.Context, podName, containerName string) error {
	return b.waitForContainerReady(ctx, podName, containerName, false)
}

// waitForContainerReady polls until the container is running or terminated
func (b *BuildJob) waitForContainerReady(ctx context.Context, podName, containerName string, isInit bool) error {
	ticker := time.NewTicker(containerReadyInterval)
	defer ticker.Stop()

	warned := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			pod, err := b.k8sClient.clientset.CoreV1().Pods(b.k8sClient.namespace).Get(ctx, podName, metav1.GetOptions{})
			if err != nil {
				return fmt.Errorf("failed to get pod: %w", err)
			}

			// Select the appropriate status list
			statuses := pod.Status.ContainerStatuses
			if isInit {
				statuses = pod.Status.InitContainerStatuses
			}

			// Find the container status
			if status := findContainerStatus(statuses, containerName); status != nil {
				if status.State.Running != nil || status.State.Terminated != nil {
					return nil
				}
				if waiting := status.State.Waiting; waiting != nil && waiting.Reason == "ImagePullBackOff" && !warned {
					fmt.Fprintf(os.Stderr, "Warning: cannot download the image for building, will keep trying: %s\n", waiting.Message)
					warned = true
				}
			}

			// Fail if pod itself failed
			if pod.Status.Phase == corev1.PodFailed {
				return fmt.Errorf("pod %s failed while waiting for container %s", podName, containerName)
			}
		}
	}
}

// findContainerStatus finds a container's status by name
func findContainerStatus(statuses []corev1.ContainerStatus, name string) *corev1.ContainerStatus {
	for i := range statuses {
		if statuses[i].Name == name {
			return &statuses[i]
		}
	}
	return nil
}

// streamContainerLogs streams the logs of a specific container to the writer
func (b *BuildJob) streamContainerLogs(ctx context.Context, podName, containerName string, out io.Writer) error {
	req := b.k8sClient.clientset.CoreV1().Pods(b.k8sClient.namespace).GetLogs(podName, &corev1.PodLogOptions{
		Follow:    true,
		Container: containerName,
	})

	stream, err := req.Stream(ctx)
	if err != nil {
		return fmt.Errorf("failed to open log stream for %s: %w", containerName, err)
	}
	defer stream.Close()

	if _, err := io.Copy(out, stream); err != nil && err != io.EOF {
		return fmt.Errorf("error copying logs for %s: %w", containerName, err)
	}

	return nil
}
