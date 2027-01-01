package k8s

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"sigs.k8s.io/yaml"
)

const (
	fieldManager     = "unitune"
	knativeNamespace = "knative-serving"

	appCheckInterval   = 2 * time.Second
	addressTimeout     = 10 * time.Minute // a new load balancer takes a few minutes
	appReadyTimeout    = 15 * time.Minute // Knative itself gives up after 10
	gpuAppReadyTimeout = 35 * time.Minute // and after 30, set in app_service.yaml
)

var (
	namespaceGVR      = schema.GroupVersionResource{Version: "v1", Resource: "namespaces"}
	knativeServingGVR = schema.GroupVersionResource{Group: "operator.knative.dev", Version: "v1beta1", Resource: "knativeservings"}
	appGVR            = schema.GroupVersionResource{Group: "serving.knative.dev", Version: "v1", Resource: "services"}
)

// AppParams contains everything needed to run an image as an app
type AppParams struct {
	Name        string
	Namespace   string
	Image       string
	CPU         int // thousandths of a CPU
	Memory      int // MiB
	MinScale    int
	MaxScale    int
	Concurrency int
	GPUs        int
	GPUType     string // as Karpenter names it, e.g. a10g
	Nydus       bool   // start before the whole image is downloaded
	Port        int
	Readiness   *corev1.Probe
	Secrets     []string
	Public      bool // everyone may use it, without a key
}

// ValidateAppName checks a name against the rules of Kubernetes
func ValidateAppName(name string) error {
	if errs := validation.IsDNS1035Label(name); len(errs) > 0 {
		return fmt.Errorf("invalid app name %q: %s", name, strings.Join(errs, "; "))
	}
	return nil
}

// RenderAppYAML renders the Knative Service that runs the app
func RenderAppYAML(params AppParams) (string, error) {
	rendered, err := render("app_service.yaml", params)
	return string(rendered), err
}

// PrepareApp makes the cluster ready to run the app and lets it check the app's settings,
// so problems show up before a long build instead of after it.
func (c *K8sClient) PrepareApp(ctx context.Context, out io.Writer, params AppParams) error {
	if err := c.checkSecrets(ctx, params.Secrets); err != nil {
		return err
	}
	if err := c.CheckGuard(ctx); err != nil {
		return err
	}
	if _, err := c.keySecret(ctx, params.Name); err != nil {
		return err
	}
	if err := c.ensureAppAddress(ctx, out); err != nil {
		return err
	}
	if err := c.ensureNamespace(ctx, params.Namespace); err != nil {
		return err
	}

	if _, err := c.applyApp(ctx, params, metav1.DryRunAll); err != nil {
		// Knative refuses these two by default
		if params.GPUs > 0 && (strings.Contains(err.Error(), "nodeSelector") || strings.Contains(err.Error(), "runtimeClassName")) {
			return fmt.Errorf("this cluster cannot run this GPU app yet: run `unitune configure` to update it (%w)", err)
		}
		return fmt.Errorf("the cluster does not accept these app settings: %w", err)
	}
	return nil
}

func (c *K8sClient) ensureNamespace(ctx context.Context, name string) error {
	namespace := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": name},
	}}
	if _, err := c.dynamic.Resource(namespaceGVR).Apply(ctx, name, namespace, metav1.ApplyOptions{FieldManager: fieldManager, Force: true}); err != nil {
		return fmt.Errorf("failed to create namespace %s: %w", name, err)
	}
	return nil
}

// ensureAppAddress gives apps public addresses under the load balancer's IP, unless that is already set up.
// sslip.io is a public DNS service that turns "anything.1.2.3.4.sslip.io" into 1.2.3.4.
// shortcut: a replaced load balancer keeps the old address, as DNS also leaves out IPs that are only briefly down.
// Update it here once something replaces the load balancer. `unitune domain set` replaces the address as well.
func (c *K8sClient) ensureAppAddress(ctx context.Context, out io.Writer) error {
	serving, err := c.knativeServing(ctx)
	if err != nil {
		return err
	}
	if domain, _, _ := unstructured.NestedMap(serving.Object, "spec", "config", "domain"); len(domain) > 0 {
		return nil
	}

	fmt.Fprintln(out, "🌐 Looking up the load balancer's address (only on the first deploy)...")
	ip, err := c.loadBalancerIP(ctx)
	if err != nil {
		return err
	}
	if err := c.patchServing(ctx, map[string]any{"config": map[string]any{"domain": map[string]any{ip + ".sslip.io": ""}}}); err != nil {
		return fmt.Errorf("failed to save the address for apps: %w", err)
	}
	return nil
}

// knativeServing returns the settings of Knative
func (c *K8sClient) knativeServing(ctx context.Context) (*unstructured.Unstructured, error) {
	serving, err := c.dynamic.Resource(knativeServingGVR).Namespace(knativeNamespace).Get(ctx, knativeNamespace, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, errors.New("this cluster cannot run apps yet: run `unitune configure` to update it")
	}
	if err != nil {
		return nil, fmt.Errorf("failed to read the Knative settings: %w", err)
	}
	return serving, nil
}

// loadBalancerIP waits until the load balancer has an address and returns one of its IPs
func (c *K8sClient) loadBalancerIP(ctx context.Context) (string, error) {
	return c.waitForLoadBalancer(ctx, "kourier", func(ctx context.Context, address corev1.LoadBalancerIngress) (string, error) {
		if address.IP != "" {
			return address.IP, nil
		}
		// AWS gives a name instead. Its IPs stay the same for as long as the load balancer exists.
		ips, err := net.DefaultResolver.LookupHost(ctx, address.Hostname)
		ips = slices.DeleteFunc(ips, func(ip string) bool { return net.ParseIP(ip).To4() == nil })
		if len(ips) > 0 {
			return ips[0], nil
		}
		return "", err
	})
}

// waitForLoadBalancer waits until the load balancer of a Service has an address, from which read gets the result.
// It waits on while that is "".
func (c *K8sClient) waitForLoadBalancer(ctx context.Context, name string, read func(context.Context, corev1.LoadBalancerIngress) (string, error)) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, addressTimeout)
	defer cancel()
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()

	lastErr := errors.New("it has no address yet")
	for {
		service, err := c.clientset.CoreV1().Services(knativeNamespace).Get(ctx, name, metav1.GetOptions{})
		if err == nil && len(service.Status.LoadBalancer.Ingress) > 0 {
			var address string
			if address, err = read(ctx, service.Status.LoadBalancer.Ingress[0]); address != "" {
				return address, nil
			}
		} else if err == nil {
			err = c.loadBalancerProblem(ctx, name)
		}
		if err != nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return "", fmt.Errorf("the load balancer is not ready: %w (%w)", lastErr, ctx.Err())
		case <-ticker.C:
		}
	}
}

// loadBalancerProblem returns why AWS could not create the load balancer of a Service, or nil if that is not known
func (c *K8sClient) loadBalancerProblem(ctx context.Context, name string) error {
	const reason = "SyncLoadBalancerFailed"
	events, err := c.clientset.CoreV1().Events(knativeNamespace).List(ctx, metav1.ListOptions{FieldSelector: "reason=" + reason})
	if err != nil {
		return nil
	}
	var newest corev1.Event
	for _, event := range events.Items {
		if event.Reason == reason && event.InvolvedObject.Name == name && !event.LastTimestamp.Time.Before(newest.LastTimestamp.Time) {
			newest = event
		}
	}
	if newest.Message == "" {
		return nil
	}
	return errors.New(newest.Message)
}

// DeployedApp describes an app that runs
type DeployedApp struct {
	URL             string
	PreviousVersion string // name of the Knative revision that served before, or ""
	Key             string // that requests need, or "" if the app is public
	KeyIsNew        bool   // this deploy made the key
}

// DeployApp creates or updates the app and waits until it runs.
// If the new version fails, the previous one keeps serving.
func (c *K8sClient) DeployApp(ctx context.Context, out io.Writer, params AppParams) (DeployedApp, error) {
	if err := c.checkSecrets(ctx, params.Secrets); err != nil { // they may have changed during the build
		return DeployedApp{}, err
	}
	var deployed DeployedApp
	protect := func() error {
		key, isNew, err := c.protectApp(ctx, params.Name)
		deployed.Key, deployed.KeyIsNew = key, deployed.KeyIsNew || isNew
		return err
	}
	if !params.Public { // before the app changes, so that it is never open
		if err := protect(); err != nil {
			return DeployedApp{}, err
		}
	}
	app, err := c.applyApp(ctx, params)
	if err != nil {
		return DeployedApp{}, fmt.Errorf("failed to deploy app %s: %w", params.Name, err)
	}

	timeout, hint := appReadyTimeout, "a minute or two if it needs a new machine"
	if params.GPUs > 0 {
		timeout, hint = gpuAppReadyTimeout, fmt.Sprintf("up to %.0f minutes with a new GPU machine and a large image", gpuAppReadyTimeout.Minutes())
	}
	generation := app.GetGeneration()
	fmt.Fprintf(out, "⏳ Waiting for the app to start (%s)...\n", hint)
	waitCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	app, deployed.PreviousVersion, err = c.waitForApp(waitCtx, out, params, app)
	if err != nil {
		c.explainFailure(ctx, out, app)
		return DeployedApp{}, fmt.Errorf("app %s did not start: %w", params.Name, err)
	}

	if params.Public { // only now, as a failed deploy must not open the protected version that still serves
		// shortcut: a newer deploy that runs completely between this check and openApp stays open, lock the app if that matters
		current, err := c.dynamic.Resource(appGVR).Namespace(params.Namespace).Get(ctx, params.Name, metav1.GetOptions{})
		if err == nil && current.GetGeneration() != generation { // that one decides who can use the app
			err = errors.New("it was replaced by a newer deploy or change")
		}
		if err == nil {
			err = c.openApp(ctx, params.Name)
		}
		if err != nil {
			return DeployedApp{}, fmt.Errorf("app %s runs, but this deploy did not make it public: %w", params.Name, err)
		}
	} else if err := protect(); err != nil { // again, as an older deploy with --public may have just opened it
		return DeployedApp{}, err
	}

	deployed.URL, _, _ = unstructured.NestedString(app.Object, "status", "url")
	return deployed, nil
}

func (c *K8sClient) applyApp(ctx context.Context, params AppParams, dryRun ...string) (*unstructured.Unstructured, error) {
	rendered, err := render("app_service.yaml", params)
	if err != nil {
		return nil, err
	}
	var app unstructured.Unstructured
	if err := yaml.Unmarshal(rendered, &app); err != nil {
		return nil, fmt.Errorf("failed to unmarshal rendered app yaml: %w", err)
	}
	return c.dynamic.Resource(appGVR).Namespace(params.Namespace).
		Apply(ctx, params.Name, &app, metav1.ApplyOptions{FieldManager: fieldManager, Force: true, DryRun: dryRun})
}
