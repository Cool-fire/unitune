package k8s

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/apimachinery/pkg/util/validation"
)

const (
	domainLabel     = "unitune/domain" // on the load balancers that answer over HTTPS, with their domain
	maxDomainLength = 62               // a certificate names at most 64 characters, and it is for *.domain
	switchTimeout   = 5 * time.Minute  // for the apps, and for the old load balancers. Each takes seconds
)

// ValidateDomain checks a domain that apps get their addresses under
func ValidateDomain(domain string) error {
	if len(validation.IsDNS1123Subdomain(domain)) > 0 || !strings.Contains(domain, ".") {
		return fmt.Errorf("invalid domain %q: it must be a name such as apps.example.com, in lowercase, without https://, *. or a dot at the end", domain)
	}
	if len(domain) > maxDomainLength {
		return fmt.Errorf("domain %s is too long: it has %d characters, and a certificate allows %d", domain, len(domain), maxDomainLength)
	}
	return nil
}

// DomainLoadBalancer returns the name of the load balancer that answers for a domain over HTTPS only, and creates it if needed.
// Each domain has its own, so the addresses in use keep working until UseDomain.
func (c *K8sClient) DomainLoadBalancer(ctx context.Context, domain, certificateARN string) (string, error) {
	// AWS creates and deletes the load balancer with this object, also when `unitune destroy` deletes the namespace.
	// The annotations are those of Kubernetes' own AWS controller: cloud-provider-aws, docs/service_controller.md
	const annotation = "service.beta.kubernetes.io/aws-load-balancer-"
	service := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:   fmt.Sprintf("unitune-domain-%x", sha256.Sum256([]byte(domain)))[:24],
			Labels: map[string]string{domainLabel: domain},
			Annotations: map[string]string{
				annotation + "type":     "nlb",
				annotation + "ssl-cert": certificateARN,
				// The default still allows TLS 1.0
				annotation + "ssl-negotiation-policy":            "ELBSecurityPolicy-TLS13-1-2-Res-PQ-2025-09",
				annotation + "cross-zone-load-balancing-enabled": "true", // as in knative.ts
			},
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeLoadBalancer,
			Selector: map[string]string{"app": "3scale-kourier-gateway"},
			// Kourier's port for plain HTTP, as HTTPS ends at the load balancer
			Ports: []corev1.ServicePort{{Name: "https", Port: 443, TargetPort: intstr.FromInt32(8080)}},
		},
	}
	services := c.clientset.CoreV1().Services(knativeNamespace)
	created, err := services.Create(ctx, service, metav1.CreateOptions{FieldManager: fieldManager})
	if apierrors.IsAlreadyExists(err) {
		var patch []byte
		if patch, err = json.Marshal(map[string]any{"metadata": map[string]any{"annotations": service.Annotations}}); err != nil {
			return "", err
		}
		created, err = services.Patch(ctx, service.Name, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	}
	if err != nil {
		return "", fmt.Errorf("failed to create the load balancer for %s: %w", domain, err)
	}
	if created.DeletionTimestamp != nil {
		return "", fmt.Errorf("an older load balancer for %s is still being deleted: run this command again in a few minutes", domain)
	}
	return c.waitForLoadBalancer(ctx, service.Name, func(_ context.Context, address corev1.LoadBalancerIngress) (string, error) {
		return address.Hostname, nil
	})
}

// UseDomain moves all apps to addresses under the domain. Then it removes the load balancers of other addresses,
// and with the first one plain HTTP. It can run again at any time.
func (c *K8sClient) UseDomain(ctx context.Context, domain string) error {
	serving, err := c.knativeServing(ctx)
	if err != nil {
		return err
	}
	before, _, _ := unstructured.NestedMap(serving.Object, "spec", "config", "domain")
	domains := map[string]any{}
	for other := range before {
		domains[other] = nil // removes it
	}
	domains[domain] = ""
	if err := c.patchServing(ctx, map[string]any{"config": map[string]any{
		"domain": domains,
		"network": map[string]any{
			"domain-template":         "{{.Name}}.{{.Domain}}", // without the namespace, as the certificate covers one level of names
			"default-external-scheme": "https",
		},
	}}); err != nil {
		return fmt.Errorf("failed to save the new address for apps: %w", err)
	}
	if err := c.waitForAddresses(ctx, domain); err != nil {
		return err
	}

	if err := c.patchServing(ctx, map[string]any{"ingress": map[string]any{"kourier": map[string]any{"service-type": "ClusterIP"}}}); err != nil {
		return fmt.Errorf("the apps have their new addresses, but the load balancer for plain HTTP is left: run this command again (%w)", err)
	}
	// Another `domain set` may have taken over in the meantime, and needs the load balancers that are deleted below
	if serving, err = c.knativeServing(ctx); err != nil {
		return err
	}
	if now, _, _ := unstructured.NestedMap(serving.Object, "spec", "config", "domain"); len(now) != 1 || now[domain] == nil {
		return errors.New("another command changed the domain at the same time: run this command again")
	}
	services := c.clientset.CoreV1().Services(knativeNamespace)
	otherDomains := metav1.ListOptions{LabelSelector: domainLabel + "," + domainLabel + "!=" + domain}
	old, err := services.List(ctx, otherDomains)
	for i := 0; err == nil && i < len(old.Items); i++ {
		if err = services.Delete(ctx, old.Items[i].Name, metav1.DeleteOptions{}); apierrors.IsNotFound(err) {
			err = nil
		}
	}
	if err == nil {
		err = waitUntil(ctx, switchTimeout, func(ctx context.Context) error {
			kourier, err := services.Get(ctx, "kourier", metav1.GetOptions{})
			if err != nil {
				return err
			}
			// Kubernetes removes the finalizer once AWS has deleted the load balancer
			if kourier.Spec.Type == corev1.ServiceTypeLoadBalancer || slices.Contains(kourier.Finalizers, "service.kubernetes.io/load-balancer-cleanup") {
				return errors.New("the one for plain HTTP is still there")
			}
			if old, err = services.List(ctx, otherDomains); err == nil && len(old.Items) > 0 {
				err = fmt.Errorf("the one for %s is still there", old.Items[0].Labels[domainLabel])
			}
			return err
		})
	}
	if err != nil {
		return fmt.Errorf("the apps have their new addresses, but an old load balancer is left: run this command again (%w)", err)
	}
	return nil
}

// patchServing changes the settings of Knative. `unitune configure` keeps them, as it only applies its own.
func (c *K8sClient) patchServing(ctx context.Context, spec map[string]any) error {
	patch, err := json.Marshal(map[string]any{"spec": spec})
	if err != nil {
		return err
	}
	_, err = c.dynamic.Resource(knativeServingGVR).Namespace(knativeNamespace).
		Patch(ctx, knativeNamespace, types.MergePatchType, patch, metav1.PatchOptions{FieldManager: fieldManager})
	return err
}

// waitForAddresses waits until each app has its address under the domain
func (c *K8sClient) waitForAddresses(ctx context.Context, domain string) error {
	err := waitUntil(ctx, switchTimeout, func(ctx context.Context) error {
		apps, err := c.dynamic.Resource(appGVR).Namespace(AppNamespace).List(ctx, metav1.ListOptions{})
		if err != nil {
			return err
		}
		var left []string
		for _, app := range apps.Items {
			// A new app has no address yet, and gets the right one
			url, _, _ := unstructured.NestedString(app.Object, "status", "url")
			if url != "" && url != "https://"+app.GetName()+"."+domain && app.GetDeletionTimestamp() == nil {
				left = append(left, app.GetName())
			}
		}
		if len(left) > 0 {
			return fmt.Errorf("still at their old address: %s", strings.Join(left, ", "))
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("not all apps have their new address, so the old load balancer stays for now: run this command again (%w)", err)
	}
	return nil
}

// waitUntil calls check until it returns nil. Once the time is over, it returns the last error.
func waitUntil(ctx context.Context, timeout time.Duration, check func(context.Context) error) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	ticker := time.NewTicker(appCheckInterval)
	defer ticker.Stop()
	for {
		err := check(ctx)
		if err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return err
		case <-ticker.C:
		}
	}
}
