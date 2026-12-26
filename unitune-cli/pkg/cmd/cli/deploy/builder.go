package deploy

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/Cool-fire/unitune/pkg/aws"
	"github.com/Cool-fire/unitune/pkg/k8s"
	awsclient "github.com/aws/aws-sdk-go-v2/aws"
)

const (
	defaultClusterName       = "unitune-cluster"
	defaultNamespace         = "unitune-build"
	defaultServiceAccount    = "unitune-builder"
	defaultInitContainerName = "aws-setup"
	defaultMainContainerName = "buildkit"
	defaultBuildTimeout      = time.Hour
	maxImageTagLength        = 128
)

// BuilderConfig holds configuration for the container build process
type BuilderConfig struct {
	AWSConfig  awsclient.Config
	AccountID  string
	BuildID    string
	S3Bucket   string
	S3Key      string
	ContextDir string
	ImageName  string
	Timeout    time.Duration
	DryRun     bool
}

var invalidTagChars = regexp.MustCompile(`[^A-Za-z0-9_.-]+`)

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

// BuildContainer orchestrates the container build process using BuildKit on EKS
func BuildContainer(cfg BuilderConfig) error {
	tag, err := imageTag(cfg.ContextDir, cfg.BuildID)
	if err != nil {
		return err
	}

	// Prepare job parameters
	// Use the configured ECR repository (default: unitune) with the directory name and build ID as tag
	params := k8s.BuildKitJobParams{
		JobName:            fmt.Sprintf("unitune-build-%s", cfg.BuildID),
		Namespace:          defaultNamespace,
		BuildID:            cfg.BuildID,
		ServiceAccountName: defaultServiceAccount,
		S3Bucket:           cfg.S3Bucket,
		S3Key:              cfg.S3Key,
		ECRRegistry:        fmt.Sprintf("%s.dkr.ecr.%s.amazonaws.com", cfg.AccountID, cfg.AWSConfig.Region),
		ImageName:          cfg.ImageName,
		ImageTag:           tag,
		AWSRegion:          cfg.AWSConfig.Region,
		TimeoutSeconds:     int64(cfg.Timeout.Seconds()),
	}

	// Dry run mode - just print the rendered YAML
	if cfg.DryRun {
		return printJobYAML(params)
	}

	// Create the BuildJob on EKS
	buildJob, err := createBuildJob(cfg.AWSConfig, cfg.AccountID, params)
	if err != nil {
		return err
	}

	// Ctrl+C or the timeout stops the build in the cluster as well
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	fmt.Printf("🚀 Creating build job: %s\n", params.JobName)
	if err := buildJob.Run(ctx, os.Stdout); err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return fmt.Errorf("build did not finish within %s (raise it with --timeout): %w", cfg.Timeout, err)
		}
		return fmt.Errorf("build failed: %w", err)
	}

	fmt.Printf("✅ Image pushed: %s/%s:%s\n", params.ECRRegistry, params.ImageName, params.ImageTag)
	return nil
}

// printJobYAML renders and prints the job YAML for dry-run mode
func printJobYAML(params k8s.BuildKitJobParams) error {
	yamlContent, err := k8s.RenderBuildKitJobYAML(params)
	if err != nil {
		return fmt.Errorf("failed to render job YAML: %w", err)
	}

	fmt.Println("---")
	fmt.Println("# Dry run - BuildKit Job YAML:")
	fmt.Println(yamlContent)
	return nil
}

// createBuildJob connects to EKS and creates a BuildJob ready for submission
func createBuildJob(awsCfg awsclient.Config, accountID string, params k8s.BuildKitJobParams) (*k8s.BuildJob, error) {
	// Render job from template
	job, err := k8s.RenderBuildKitJob(params)
	if err != nil {
		return nil, fmt.Errorf("failed to render build job: %w", err)
	}

	// Prepare job configuration
	buildJobConfig := k8s.BuildJobConfig{
		JobName:           params.JobName,
		InitContainerName: defaultInitContainerName,
		MainContainerName: defaultMainContainerName,
		JobSpec:           job,
	}

	// Connect to EKS cluster
	fmt.Println("🔌 Connecting to EKS cluster...")
	clusterAdminRoleArn := fmt.Sprintf("arn:aws:iam::%s:role/%s-admin", accountID, defaultClusterName)

	eksService := aws.NewEksService(awsCfg)
	if eksService == nil {
		return nil, fmt.Errorf("failed to create EKS service")
	}

	k8sClient, err := eksService.NewK8sClientForEKS(defaultClusterName, clusterAdminRoleArn, defaultNamespace)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to EKS: %w", err)
	}

	return k8s.NewBuildJob(buildJobConfig, k8sClient), nil
}
