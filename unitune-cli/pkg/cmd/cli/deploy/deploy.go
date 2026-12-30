package deploy

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"syscall"
	"time"

	"github.com/Cool-fire/unitune/pkg/aws"
	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

const (
	urlTimeout       = 3 * time.Minute // a new load balancer needs a while before it passes requests on
	urlCheckInterval = 2 * time.Second
)

type DeployOptions struct {
	DryRun     bool
	ImageName  string
	Timeout    time.Duration
	ConfigFile string
	App        AppSettings
}

func (o *DeployOptions) BindFlags(fs *pflag.FlagSet) {
	fs.BoolVar(&o.DryRun, "dry-run", false, "Print the YAML of the build job and the app without submitting to the cluster")
	fs.StringVar(&o.ImageName, "image-name", "unitune", "ECR repository name for the image")
	fs.DurationVar(&o.Timeout, "timeout", defaultBuildTimeout, "Stop the build if it takes longer than this")
	fs.StringVar(&o.ConfigFile, "config-file", "", "YAML file with the app settings, which wins over flags")
	o.App.bindFlags(fs)
}

func (o *DeployOptions) Run(cmd *cobra.Command, args []string) error {
	if o.Timeout < time.Second {
		return fmt.Errorf("--timeout must be at least 1s")
	}
	if err := o.App.resolve(o.ConfigFile); err != nil {
		return err
	}

	cfg, err := aws.GetAwsConfig()
	if err != nil {
		return fmt.Errorf("failed to get AWS config: %w", err)
	}

	accountID, err := aws.GetAccountID(cfg)
	if err != nil {
		return fmt.Errorf("failed to get AWS account ID: %w", err)
	}

	bucketName, err := getS3BucketName(accountID, cfg.Region)
	if err != nil {
		return fmt.Errorf("failed to get S3 bucket name: %w", err)
	}

	buildID := newBuildID()
	build, err := buildJobParams(BuilderConfig{
		AccountID:  accountID,
		Region:     cfg.Region,
		BuildID:    buildID,
		S3Bucket:   bucketName,
		S3Key:      fmt.Sprintf("contexts/%s.tar", buildID),
		ContextDir: o.App.BuildContext,
		Dockerfile: o.App.Dockerfile,
		ImageName:  o.ImageName,
		Timeout:    o.Timeout,
		Secrets:    o.App.Secrets,
		Nydus:      *o.App.Nydus,
	})
	if err != nil {
		return err
	}
	app := k8s.AppParams{
		Name:        o.App.Name,
		Namespace:   k8s.AppNamespace,
		Image:       build.ImageURI(),
		CPU:         o.App.CPU,
		Memory:      o.App.Memory,
		MinScale:    o.App.MinScale,
		MaxScale:    o.App.MaxScale,
		Concurrency: o.App.Concurrency,
		GPUs:        o.App.GPUs,
		GPUType:     o.App.GPUType,
		Nydus:       *o.App.Nydus,
		Port:        o.App.Port,
		Readiness:   o.App.Readiness,
		Secrets:     o.App.Secrets,
	}

	if o.DryRun {
		return printYAML(build, app)
	}

	// Ctrl+C stops the work in the cluster as well
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	fmt.Printf("🏷️  App: %s (port %d)\n", app.Name, app.Port)
	if app.GPUs > 0 {
		if err := aws.CheckGPUQuota(ctx, cfg, app.GPUType, app.GPUs); err != nil {
			return err
		}
	}
	client, err := aws.ConnectToCluster(cfg, accountID)
	if err != nil {
		return err
	}
	if err := client.PrepareApp(ctx, os.Stdout, app); err != nil {
		return err
	}
	if err := uploadBuildContext(ctx, aws.NewS3Service(cfg), o.App.BuildContext, build); err != nil {
		return fmt.Errorf("failed to upload build context: %w", err)
	}
	if err := buildContainer(ctx, client, build, o.Timeout); err != nil {
		return fmt.Errorf("failed to build container: %w", err)
	}

	return startApp(ctx, client, cfg, app, o.ImageName)
}

// startApp runs the image that was built. Once that works, it deletes the app's old images from the ECR repository.
func startApp(ctx context.Context, client *k8s.K8sClient, cfg awssdk.Config, app k8s.AppParams, repository string) error {
	fmt.Printf("🚀 Deploying app: %s\n", app.Name)
	deployed, err := client.DeployApp(ctx, os.Stdout, app)
	if err != nil {
		return err
	}
	if err := waitForURL(ctx, deployed.URL); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Printf("⚠️  The app is running, but its URL does not answer yet (%v). Try it again in a few minutes.\n", err)
	}
	fmt.Printf("✅ App deployed: %s\n", deployed.URL)
	fmt.Println("   Anyone with this URL can use the app, over plain HTTP.")

	tags, err := client.OldImages(ctx, app, deployed)
	tags = slices.DeleteFunc(tags, func(tag string) bool { return !builtTag.MatchString(tag) }) // someone else's
	deleted := 0
	if err == nil {
		deleted, err = aws.DeleteImages(ctx, cfg, repository, tags)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "Warning: could not delete the app's old images, the next deploy tries again: %v\n", err)
	} else if deleted > 0 {
		fmt.Printf("🧹 Deleted old images of the app: %d\n", deleted)
	}
	return nil
}

// printYAML prints what a deploy would create, for dry-run mode
func printYAML(build k8s.BuildKitJobParams, app k8s.AppParams) error {
	jobYAML, err := k8s.RenderBuildKitJobYAML(build)
	if err != nil {
		return fmt.Errorf("failed to render job YAML: %w", err)
	}
	appYAML, err := k8s.RenderAppYAML(app)
	if err != nil {
		return fmt.Errorf("failed to render app YAML: %w", err)
	}

	fmt.Printf("---\n# Dry run - BuildKit Job YAML:\n%s\n", jobYAML)
	fmt.Printf("---\n# Dry run - App YAML:\n%s\n", appYAML)
	return nil
}

// waitForURL requests url until something other than a gateway error comes back
func waitForURL(ctx context.Context, url string) error {
	ctx, cancel := context.WithTimeout(ctx, urlTimeout)
	defer cancel()
	ticker := time.NewTicker(urlCheckInterval)
	defer ticker.Stop()

	client := &http.Client{
		Timeout: 30 * time.Second,
		// A redirect is an answer, and may lead away from the app
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	var lastErr error
	for {
		err := requestURL(ctx, client, url)
		if err == nil {
			return nil
		}
		if lastErr == nil || ctx.Err() == nil { // running out of time says less than the error before it
			lastErr = err
		}
		select {
		case <-ctx.Done():
			return lastErr
		case <-ticker.C:
		}
	}
}

func requestURL(ctx context.Context, client *http.Client, url string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return fmt.Errorf("got %s", resp.Status)
	}
	return nil
}

func getS3BucketName(accountID, region string) (string, error) {
	if region == "" {
		return "", fmt.Errorf("AWS region not configured")
	}

	return fmt.Sprintf("unitune-buildctx-%s-%s", accountID, region), nil
}

func uploadBuildContext(ctx context.Context, s3Service *aws.S3Service, contextDir string, build k8s.BuildKitJobParams) error {
	fmt.Println("📦 Creating build context archive...")

	tarReader, err := CreateBuildContext(contextDir, build.Dockerfile)
	if err != nil {
		return fmt.Errorf("failed to create build context: %w", err)
	}
	defer tarReader.Close()

	fmt.Printf("📤 Uploading to s3://%s/%s\n", build.S3Bucket, build.S3Key)
	if err := s3Service.UploadToS3(ctx, build.S3Bucket, build.S3Key, tarReader); err != nil {
		return err
	}

	fmt.Println("✅ Build context uploaded")
	return nil
}

func AddCommand() *cobra.Command {
	o := &DeployOptions{}

	c := &cobra.Command{
		Use:   "deploy",
		Short: "Build a container image and run it as an app with a public URL",
		Long:  "Build a container image with BuildKit on EKS, run it with Knative and print its public URL.\nThe app gets more copies as traffic grows and stops when it is idle.",
		RunE: func(cmd *cobra.Command, args []string) error {
			return o.Run(cmd, args)
		},
	}

	o.BindFlags(c.Flags())
	return c
}
