package deploy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/Cool-fire/unitune/pkg/k8s"
)

const (
	defaultServiceAccount    = "unitune-builder"
	defaultInitContainerName = "aws-setup"
	defaultMainContainerName = "buildkit"
	defaultBuildTimeout      = time.Hour
	maxImageTagLength        = 128
)

// BuilderConfig holds configuration for the container build process
type BuilderConfig struct {
	AccountID  string
	Region     string
	BuildID    string
	S3Bucket   string
	S3Key      string
	ContextDir string
	Dockerfile string
	ImageName  string
	Timeout    time.Duration
	Secrets    []string
	Nydus      bool
}

var (
	invalidTagChars = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)
	builtTag        = regexp.MustCompile(`-\d{14}-[a-z0-9]{8}$`) // ends in a build ID, so imageTag made it
)

// newBuildID returns the current time plus random characters, so builds started in the same second differ
func newBuildID() string {
	return time.Now().Format("20060102150405") + "-" + strings.ToLower(rand.Text()[:8])
}

// imageTag names an image after its directory and build, so every build keeps its own tag
func imageTag(contextDir, buildID string) (string, error) {
	name := strings.Trim(invalidTagChars.ReplaceAllString(filepath.Base(contextDir), "-"), ".-")
	if name == "" {
		return "", fmt.Errorf("could not infer image tag from directory %s", contextDir)
	}
	if limit := maxImageTagLength - len("-"+buildID); len(name) > limit {
		name = name[:limit]
	}
	return name + "-" + buildID, nil
}

// buildJobParams returns the settings of the Kubernetes job that builds and pushes the image
func buildJobParams(cfg BuilderConfig) (k8s.BuildKitJobParams, error) {
	tag, err := imageTag(cfg.ContextDir, cfg.BuildID)
	if err != nil {
		return k8s.BuildKitJobParams{}, err
	}

	// Use the configured ECR repository (default: unitune) with the directory name and build ID as tag
	return k8s.BuildKitJobParams{
		JobName:            fmt.Sprintf("unitune-build-%s", cfg.BuildID),
		Namespace:          k8s.BuildNamespace,
		BuildID:            cfg.BuildID,
		ServiceAccountName: defaultServiceAccount,
		S3Bucket:           cfg.S3Bucket,
		S3Key:              cfg.S3Key,
		ECRRegistry:        fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", cfg.AccountID, cfg.Region),
		ImageName:          cfg.ImageName,
		ImageTag:           tag,
		Dockerfile:         cfg.Dockerfile,
		AWSRegion:          cfg.Region,
		TimeoutSeconds:     int64(cfg.Timeout.Seconds()),
		Secrets:            cfg.Secrets,
		Nydus:              cfg.Nydus,
	}, nil
}

// buildContainer builds and pushes the image with BuildKit on EKS.
// If ctx ends or the build takes longer than timeout, the build in the cluster stops as well.
func buildContainer(ctx context.Context, client *k8s.K8sClient, params k8s.BuildKitJobParams, timeout time.Duration) error {
	job, err := k8s.RenderBuildKitJob(params)
	if err != nil {
		return fmt.Errorf("failed to render build job: %w", err)
	}
	buildJob := k8s.NewBuildJob(k8s.BuildJobConfig{
		JobName:           params.JobName,
		InitContainerName: defaultInitContainerName,
		MainContainerName: defaultMainContainerName,
		JobSpec:           job,
	}, client)

	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	fmt.Printf("🚀 Creating build job: %s\n", params.JobName)
	if err := buildJob.Run(ctx, os.Stdout); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("build did not finish within %s (raise it with --timeout): %w", timeout, err)
		}
		return fmt.Errorf("build failed: %w", err)
	}

	fmt.Printf("✅ Image pushed: %s\n", params.ImageURI())
	return nil
}
