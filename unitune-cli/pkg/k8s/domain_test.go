package k8s

import (
	"reflect"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

func TestValidateDomain(t *testing.T) {
	label := strings.Repeat("a", 50)
	for domain, want := range map[string]string{
		"apps.example.com":         "",
		"example.com":              "",
		label + ".example.com":     "", // 62 characters
		label + "a.example.com":    "63 characters",
		"Apps.example.com":         "lowercase",
		"apps.example.com.":        "a dot at the end",
		"*.apps.example.com":       "*.",
		"https://apps.example.com": "https://",
		"apps.example.com/x":       "invalid domain",
		"apps":                     "invalid domain",
		"apps..example.com":        "invalid domain",
		"-apps.example.com":        "invalid domain",
		"":                         "invalid domain",
	} {
		if err := ValidateDomain(domain); (want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %q", domain, err, want)
		}
	}
}

func loadBalancers(t *testing.T, client *K8sClient) map[string]corev1.Service {
	t.Helper()
	services, err := client.clientset.CoreV1().Services(knativeNamespace).List(t.Context(), metav1.ListOptions{})
	if err != nil {
		t.Fatal(err)
	}
	byDomain := map[string]corev1.Service{}
	for _, service := range services.Items {
		byDomain[service.Labels["unitune/domain"]] = service
	}
	return byDomain
}

func TestDomainLoadBalancer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := newSecretClient(nil)
		go func() { // AWS
			time.Sleep(20 * time.Second)
			for domain, service := range loadBalancers(t, client) {
				service.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{Hostname: domain + ".elb"}}
				client.clientset.CoreV1().Services(knativeNamespace).Update(t.Context(), &service, metav1.UpdateOptions{})
			}
		}()
		for _, arn := range []string{"arn:old", "arn:new"} {
			if name, err := client.DomainLoadBalancer(t.Context(), "apps.example.com", arn); name != "apps.example.com.elb" || err != nil {
				t.Fatalf("got %q, %v", name, err)
			}
			all := loadBalancers(t, client)
			service := all["apps.example.com"]
			if len(all) != 1 || service.Spec.Type != corev1.ServiceTypeLoadBalancer || service.Spec.Selector["app"] != "3scale-kourier-gateway" ||
				len(service.Spec.Ports) != 1 || service.Spec.Ports[0].Port != 443 || service.Spec.Ports[0].TargetPort.IntValue() != 8080 {
				t.Errorf("want one load balancer, only for HTTPS, got %+v", all)
			}
			const annotation = "service.beta.kubernetes.io/aws-load-balancer-"
			if want := map[string]string{annotation + "type": "nlb", annotation + "ssl-cert": arn, annotation + "cross-zone-load-balancing-enabled": "true",
				annotation + "ssl-negotiation-policy": "ELBSecurityPolicy-TLS13-1-2-Res-PQ-2025-09"}; !reflect.DeepEqual(service.Annotations, want) {
				t.Errorf("got %v, want %v", service.Annotations, want)
			}
		}
	})
}

func TestDomainLoadBalancerSaysWhyItFails(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client, _ := newSecretClient(nil)
		for i, message := range []string{"old reason", "TooManyLoadBalancers"} {
			client.clientset.CoreV1().Events(knativeNamespace).Create(t.Context(), &corev1.Event{
				ObjectMeta: metav1.ObjectMeta{Name: message}, Reason: "SyncLoadBalancerFailed", Message: message,
				InvolvedObject: corev1.ObjectReference{Name: "unitune-domain-d42059e7a"}, LastTimestamp: metav1.NewTime(time.Now().Add(time.Duration(i) * time.Second)),
			}, metav1.CreateOptions{})
		}
		if _, err := client.DomainLoadBalancer(t.Context(), "new.example.com", "arn"); err == nil || !strings.Contains(err.Error(), "TooManyLoadBalancers") {
			t.Errorf("got %v, want the newest reason", err)
		}
	})
}

func TestUseDomain(t *testing.T) {
	for name, tc := range map[string]struct {
		before  string // the domain
		stuck   bool   // an app that does not move
		taken   bool   // another command sets another domain at the same time
		kept    bool   // AWS does not delete the old load balancer
		missing string // in the error
	}{
		"first domain":      {before: "1.2.3.4.sslip.io"},
		"another domain":    {before: "old.example.com"},
		"again":             {before: "apps.example.com"},
		"taken over":        {before: "old.example.com", taken: true, missing: "another command changed the domain"},
		"old one is left":   {before: "1.2.3.4.sslip.io", kept: true, missing: "the one for plain HTTP is still there"},
		"an app stays back": {before: "1.2.3.4.sslip.io", stuck: true, missing: "still at their old address: shop"},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				serving := servingWith(true)
				unstructured.SetNestedStringMap(serving.Object, map[string]string{tc.before: ""}, "spec", "config", "domain")
				unstructured.SetNestedField(serving.Object, "kourier", "spec", "config", "network", "ingress-class")
				unstructured.SetNestedField(serving.Object, true, "spec", "ingress", "kourier", "enabled")
				service := func(name, domain string) *corev1.Service {
					service := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: knativeNamespace}}
					if domain != "" {
						service.Labels = map[string]string{"unitune/domain": domain}
					}
					return service
				}
				kourier := service("kourier", "")
				kourier.Spec.Type, kourier.Finalizers = corev1.ServiceTypeLoadBalancer, []string{"service.kubernetes.io/load-balancer-cleanup"}
				client, _ := newSecretClient([]runtime.Object{kourier, service("one", "old.example.com"), service("two", "apps.example.com")}, serving)
				fakeCluster := client.dynamic.(*dynamicfake.FakeDynamicClient)
				settings := func(fields ...string) any {
					current, err := fakeCluster.Tracker().Get(knativeServingGVR, knativeNamespace, knativeNamespace) // also works while it answers a request
					if err != nil {
						t.Fatal(err)
					}
					value, _, _ := unstructured.NestedFieldNoCopy(current.(*unstructured.Unstructured).Object, append([]string{"spec"}, fields...)...)
					return value
				}
				start := time.Now()
				fakeCluster.PrependReactor("list", "services", func(ktesting.Action) (bool, runtime.Object, error) {
					if settings("ingress", "kourier", "service-type") != nil || len(loadBalancers(t, client)) != 3 {
						t.Error("a load balancer goes before all apps have moved")
					}
					if tc.taken {
						current, _ := fakeCluster.Tracker().Get(knativeServingGVR, knativeNamespace, knativeNamespace)
						unstructured.SetNestedStringMap(current.(*unstructured.Unstructured).Object, map[string]string{"old.example.com": ""}, "spec", "config", "domain")
						fakeCluster.Tracker().Update(knativeServingGVR, current, knativeNamespace)
					}
					url := "http://shop.unitune-apps.1.2.3.4.sslip.io"
					if !tc.stuck && time.Since(start) > 10*time.Second {
						url = "https://shop.apps.example.com"
					}
					app := func(name, url string) unstructured.Unstructured {
						return unstructured.Unstructured{Object: map[string]any{"metadata": map[string]any{"name": name}, "status": map[string]any{"url": url}}}
					}
					return true, &unstructured.UnstructuredList{Object: map[string]any{}, Items: []unstructured.Unstructured{app("shop", url), app("new", "")}}, nil
				})

				go func() { // the operator, then AWS
					time.Sleep(20 * time.Second)
					kourier.Spec.Type = corev1.ServiceTypeClusterIP
					client.clientset.CoreV1().Services(knativeNamespace).Update(t.Context(), kourier, metav1.UpdateOptions{})
					if time.Sleep(20 * time.Second); !tc.kept {
						kourier.Finalizers = nil
						client.clientset.CoreV1().Services(knativeNamespace).Update(t.Context(), kourier, metav1.UpdateOptions{})
					}
				}()
				err := client.UseDomain(t.Context(), "apps.example.com")
				if took := time.Since(start); err == nil && took < 40*time.Second {
					t.Errorf("done after %s, before the old load balancer is gone", took)
				}
				if tc.taken && len(loadBalancers(t, client)) != 3 {
					t.Error("deleted a load balancer that the other command needs")
				}
				if tc.kept || tc.taken {
					time.Sleep(time.Minute) // until the goroutine above is done
					if err == nil || !strings.Contains(err.Error(), tc.missing) {
						t.Errorf("got %v, want %q", err, tc.missing)
					}
					return
				}
				if tc.missing != "" {
					if err == nil || !strings.Contains(err.Error(), tc.missing) || settings("ingress", "kourier", "service-type") != nil || len(loadBalancers(t, client)) != 3 {
						t.Errorf("got %v, want %q and no load balancer gone", err, tc.missing)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				want := map[string]any{"ingress-class": "kourier", "domain-template": "{{.Name}}.{{.Domain}}", "default-external-scheme": "https"}
				if got := settings("config", "network"); !reflect.DeepEqual(got, want) {
					t.Errorf("network = %v, want %v", got, want)
				}
				if got := settings("config", "domain"); !reflect.DeepEqual(got, map[string]any{"apps.example.com": ""}) {
					t.Errorf("domain = %v", got)
				}
				if got := settings("ingress", "kourier"); !reflect.DeepEqual(got, map[string]any{"enabled": true, "service-type": "ClusterIP"}) {
					t.Errorf("kourier = %v", got)
				}
				var left []string
				for _, service := range loadBalancers(t, client) {
					left = append(left, service.Name)
				}
				if slices.Sort(left); !slices.Equal(left, []string{"kourier", "two"}) {
					t.Errorf("services left: %v", left)
				}
			})
		})
	}
}
