package deployment

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"

	"github.com/Cool-fire/unitune/pkg/aws"
	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"
)

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "Show all apps, what they are doing and their URLs",
		Long: `Show all apps, what they are doing and their URLs.

STATUS  Running, Idle (no copy, as nobody uses it), Starting, Updating (an older version still serves), Failed or
        Crashing (its copies keep stopping). "Update failed" means that the version before keeps serving.
COPIES  Copies that start, run or crash, of all versions. Not those that are stopping.
GPU     What each running copy has. Without a copy, what the newest version asks for.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			apps, err := cluster.Client.ListApps(c.Context())
			if err != nil {
				return err
			}
			return printList(os.Stdout, apps)
		},
	}
}

func printList(out io.Writer, apps []k8s.AppInfo) error {
	if len(apps) == 0 {
		_, err := fmt.Fprintln(out, "No apps yet. Create one with `unitune deploy`.")
		return err
	}
	table := newTable(out)
	fmt.Fprintln(table, "NAME\tSTATUS\tCOPIES\tGPU\tURL")
	for _, app := range apps {
		fmt.Fprintf(table, "%s\t%s\t%d\t%s\t%s\n", app.Settings.Name, app.Status, app.Copies, gpu(app.Running), cmp.Or(app.URL, "-"))
	}
	return table.Flush()
}

func newTable(out io.Writer) *tabwriter.Writer {
	return tabwriter.NewWriter(out, 0, 0, 2, ' ', 0)
}

func gpu(app k8s.AppParams) string {
	if app.GPUs == 0 {
		return "-"
	}
	return fmt.Sprintf("%d %s", app.GPUs, strings.ToUpper(app.GPUType))
}

func newDescribeCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "describe NAME",
		Short: "Show the status, the settings and the problem of one app",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateAppName(args[0]); err != nil {
				return err
			}
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			app, err := cluster.Client.DescribeApp(c.Context(), args[0])
			if err != nil {
				return err
			}
			return printApp(os.Stdout, app)
		},
	}
}

func printApp(out io.Writer, app k8s.AppInfo) error {
	table, settings := newTable(out), app.Settings
	row := func(name, value string) { fmt.Fprintf(table, "  %s:\t%s\n", name, value) }

	fmt.Fprintln(out, settings.Name)
	row("Status", app.Status)
	row("URL", cmp.Or(app.URL, "none yet"))
	row("Access", app.Access)
	row("Serving", cmp.Or(app.Serving, "none"))
	row("Newest", cmp.Or(app.Newest, "none yet"))
	if app.Problem != "" {
		// While an app starts, this can be normal
		if app.Status == k8s.StatusStarting || app.Status == k8s.StatusUpdating {
			row("Progress", app.Problem)
		} else {
			row("Problem", app.Problem)
		}
	}
	row("Copies", fmt.Sprintf("%d (min %d, max %d)", app.Copies, settings.MinScale, settings.MaxScale))
	row("GPU", gpuDetails(app))
	row("CPU", fmt.Sprintf("%dm", settings.CPU))
	row("Memory", fmt.Sprintf("%d MiB", settings.Memory))
	row("Port", fmt.Sprint(settings.Port))
	row("Secrets", cmp.Or(strings.Join(settings.Secrets, ", "), "-"))
	if err := table.Flush(); err != nil {
		return err
	}
	if app.Serving != "" && app.Serving != app.Newest {
		fmt.Fprintln(out, "The settings are those of the newest version.")
	}
	return nil
}

// gpuDetails says what the running copies have, and what the newest version asks for if that differs
func gpuDetails(app k8s.AppInfo) string {
	running := gpu(app.Running)
	details := running
	if app.Running.GPUs > 0 {
		details += ", Nydus " + map[bool]string{true: "on", false: "off"}[app.Running.Nydus]
	}
	if newest := gpu(app.Settings); newest != running {
		details += fmt.Sprintf(" (newest version: %s)", newest)
	}
	return details
}

func newLogsCommand() *cobra.Command {
	var follow bool
	c := &cobra.Command{
		Use:   "logs NAME",
		Short: "Show the last 100 log lines of each copy of an app",
		Long: `Show the last 100 log lines of each copy of an app.

With more than one copy, each line starts with the name of its copy: its version and a random end, such as [00002-x7k9q].
With -f, that starts once a second copy appears, and stays until the command ends.

Only the log lines go to standard output, so they can be saved with > file.
The logs of a copy are gone once it stops. An idle app has none, and this command does not start it.`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateAppName(args[0]); err != nil {
				return err
			}
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			return cluster.Client.AppLogs(ctx, args[0], follow, os.Stdout, os.Stderr)
		},
	}
	c.Flags().BoolVarP(&follow, "follow", "f", false, "Keep showing new lines, also of new copies, until Ctrl+C")
	return c
}

func newKeyCommand() *cobra.Command {
	var replace bool
	c := &cobra.Command{
		Use:   "key NAME",
		Short: "Show the key that requests to an app need, or replace it",
		Long: `Show the key that requests to an app need, or replace it.

Only the key goes to standard output, so it can be used in a script.`,
		Example: `  KEY=$(unitune deployment key my-app)
  curl -H "Authorization: Bearer $KEY" https://my-app.apps.example.com`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateAppName(args[0]); err != nil {
				return err
			}
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			return printKey(c.Context(), cluster.Client, args[0], replace, os.Stdout, os.Stderr)
		},
	}
	c.Flags().BoolVar(&replace, "new", false, "Replace the key. The old one stops working within seconds")
	return c
}

func printKey(ctx context.Context, client *k8s.K8sClient, name string, replace bool, out, messages io.Writer) error {
	key, err := client.AppKey(ctx, name, replace)
	if err != nil {
		return err
	}
	if replace {
		fmt.Fprintf(messages, "🔑 New key of app %s. An old one stops working within seconds.\n", name)
	}
	_, err = fmt.Fprintln(out, key)
	return err
}

func newDeleteCommand() *cobra.Command {
	var skipConfirm bool
	c := &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete an app, its key and its images",
		Long: `Delete an app, its key and its images. This cannot be undone, and its URL stops working at once.

Images that another app uses or that unitune did not build stay, and so do secrets.
The images are deleted once all copies have stopped, which can take up to 6 minutes.`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateAppName(args[0]); err != nil {
				return err
			}
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			confirm := askToDelete
			if skipConfirm {
				confirm = func(string) (bool, error) { return true, nil }
			}
			ctx, stop := signal.NotifyContext(c.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			registry := aws.ECRRegistry(cluster.AccountID, cluster.Config.Region)
			return deleteApp(ctx, cluster.Client, cluster.Config, registry, args[0], confirm)
		},
	}
	c.Flags().BoolVarP(&skipConfirm, "yes", "y", false, "Skip confirmation prompt")
	return c
}

func askToDelete(name string) (bool, error) {
	var confirm bool
	err := huh.NewConfirm().
		Title(fmt.Sprintf("Are you sure you want to delete %s?", name)).
		Affirmative("Yes, delete it").
		Negative("No, cancel").
		Value(&confirm).
		Run()
	if err != nil {
		return false, fmt.Errorf("could not ask for confirmation (use --yes to skip it): %w", err)
	}
	return confirm, nil
}

func deleteApp(ctx context.Context, client *k8s.K8sClient, cfg awssdk.Config, registry, name string, confirm func(name string) (bool, error)) error {
	d, err := client.PrepareDelete(ctx, name, registry)
	if err != nil {
		return err
	}
	printDeletion(d)
	if ok, err := confirm(name); err != nil {
		return err
	} else if !ok {
		fmt.Println("Cancelled.")
		return nil
	}

	if err := client.DeleteApp(ctx, d); err != nil {
		return err
	}
	if err := client.DeleteKey(ctx, d); err != nil {
		fmt.Fprintf(os.Stderr, "Warning: the key is left, and a new app with this name would get it again: %v\n", err)
	}
	fmt.Printf("🗑️  App %s is deleted. Waiting until its copies have stopped (up to 6 minutes)...\n", name)
	if err := client.WaitUntilStopped(ctx, d); err != nil {
		return imagesLeft(fmt.Errorf("app %s is deleted, but its copies may still be stopping: %w", name, err), d.Images)
	}
	images, err := stillUnused(ctx, client, d)
	if err != nil {
		return err
	}
	if err := deleteImages(ctx, cfg, images); err != nil {
		return err
	}
	fmt.Printf("✅ App %s is gone\n", name)
	if d.App.Running.GPUs > 0 {
		fmt.Println("   A GPU machine without other apps goes away about a minute later.")
	}
	return nil
}

// printDeletion shows what goes and what stays
func printDeletion(d k8s.AppDeletion) {
	fmt.Printf("\n⚠️  This deletes app %s, which cannot be undone:\n", d.App.Settings.Name)
	fmt.Printf("   %s stops working, copies that stop: %d\n", cmp.Or(d.App.URL, "its URL"), d.App.Copies)
	fmt.Println("   Its key, if it has one")
	for _, image := range d.Images {
		fmt.Printf("   Image %s\n", image)
	}
	if len(d.App.Settings.Secrets)+len(d.KeptImages) > 0 {
		fmt.Println("What stays:")
	}
	for _, secret := range d.App.Settings.Secrets {
		fmt.Printf("   Secret %s\n", secret)
	}
	reason := "another app uses it, or unitune did not build it here"
	if d.KeepReason != nil {
		reason = d.KeepReason.Error()
	}
	for _, image := range d.KeptImages {
		fmt.Printf("   Image %s (%s)\n", image, reason)
	}
	fmt.Println()
}

// stillUnused returns the images of a deleted app that no other app uses by now
func stillUnused(ctx context.Context, client *k8s.K8sClient, d k8s.AppDeletion) ([]k8s.Image, error) {
	if len(d.Images) == 0 {
		return nil, nil
	}
	images, err := client.StillUnused(ctx, d)
	if err != nil {
		return nil, imagesLeft(fmt.Errorf("could not check that no other app uses the images: %w", err), d.Images)
	}
	if kept := len(d.Images) - len(images); kept > 0 {
		fmt.Printf("ℹ️  Images that another app uses by now, so they stay: %d\n", kept)
	}
	return images, nil
}

// deleteImages deletes the images, and names those that are left if it fails
func deleteImages(ctx context.Context, cfg awssdk.Config, images []k8s.Image) error {
	tags := map[string][]string{} // by repository
	for _, image := range images {
		tags[image.Repository] = append(tags[image.Repository], image.Tag)
	}
	deleted := 0
	var left []k8s.Image
	var errs []error
	for repository, tags := range tags {
		n, tagsLeft, err := aws.DeleteImages(ctx, cfg, repository, tags)
		deleted += n
		if err != nil {
			errs = append(errs, err)
		}
		for _, tag := range tagsLeft {
			left = append(left, k8s.Image{Repository: repository, Tag: tag})
		}
	}
	if deleted > 0 {
		fmt.Printf("🧹 Deleted images: %d\n", deleted)
	}
	if len(errs) > 0 {
		return imagesLeft(fmt.Errorf("could not delete all images: %w", errors.Join(errs...)), left)
	}
	return nil
}

// imagesLeft adds the images to the error, as nothing else knows them once the app is gone
func imagesLeft(err error, images []k8s.Image) error {
	if len(images) == 0 {
		return err
	}
	list := ""
	for _, image := range images {
		list += "\n  " + image.String()
	}
	return fmt.Errorf("%w\nNo later command finds these images, so delete those that are left yourself, in AWS under ECR:%s", err, list)
}

func NewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "deployment",
		Short: "Show, protect and delete the apps that `unitune deploy` made",
	}
	c.AddCommand(newListCommand(), newDescribeCommand(), newLogsCommand(), newKeyCommand(), newDeleteCommand())
	return c
}
