package domain

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/rest"
)

func TestSetDomain(t *testing.T) {
	const pending = `"Status":"PENDING_VALIDATION","DomainValidationOptions":[{"ResourceRecord":{"Name":"_a.apps.example.com.","Value":"_b.acm-validations.aws."}}]`
	const settings, service = "PATCH knative-serving", "POST services"
	for name, tc := range map[string]struct {
		noGuard     bool
		certificate string
		missing     error // from the check
		want        string
		changes     []string // in the cluster
	}{
		"old cluster":    {noGuard: true, want: "run `unitune configure`"},
		"no proof yet":   {certificate: pending, want: "Name:    _a.apps.example.com\n   Target:  _b.acm-validations.aws.\n"},
		"no record yet":  {certificate: `"Status":"ISSUED"`, missing: errors.New("nothing there"), want: "nothing there\n   This record must be at your DNS provider:\n\n   Type:    CNAME\n   Name:    *.apps.example.com\n   Target:  lb.example.net.\n", changes: []string{service}},
		"all is there":   {certificate: `"Status":"ISSUED"`, want: "https://my-app.apps.example.com", changes: []string{service, settings, settings}},
		"AWS refuses it": {certificate: `"Status":"FAILED","FailureReason":"CAA_ERROR"`, want: "CAA record"},
	} {
		t.Run(name, func(t *testing.T) {
			var changes []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				last := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
				target := r.Header.Get("X-Amz-Target")
				if target == "" && r.Method != http.MethodGet {
					changes = append(changes, r.Method+" "+last)
				}
				switch {
				case strings.HasSuffix(target, "ListCertificates"):
					io.WriteString(w, `{}`)
				case strings.HasSuffix(target, "RequestCertificate"):
					io.WriteString(w, `{"CertificateArn":"arn"}`)
				case target != "":
					fmt.Fprintf(w, `{"Certificate":{%s}}`, tc.certificate)
				case last == "knative-serving":
					guard := "app-guard:80"
					if tc.noGuard {
						guard = ""
					}
					fmt.Fprintf(w, `{"apiVersion":"operator.knative.dev/v1beta1","kind":"KnativeServing","spec":{"config":{"domain":{"apps.example.com":""},"kourier":{"extauthz-host":%q}}}}`, guard)
				case last == "kourier":
					io.WriteString(w, `{"apiVersion":"v1","kind":"Service","spec":{"type":"ClusterIP"}}`)
				case strings.HasPrefix(r.URL.Path, "/apis/serving.knative.dev/"):
					io.WriteString(w, `{"apiVersion":"serving.knative.dev/v1","kind":"ServiceList","items":[{"metadata":{"name":"shop"},"status":{"url":"https://shop.apps.example.com"}}]}`)
				case last == "pods":
					io.WriteString(w, `{"apiVersion":"v1","kind":"PodList","items":[]}`)
				case last == "services" && r.Method == http.MethodGet:
					io.WriteString(w, `{"apiVersion":"v1","kind":"ServiceList","items":[]}`)
				default:
					io.WriteString(w, `{"apiVersion":"v1","kind":"Service","metadata":{"name":"s"},"status":{"loadBalancer":{"ingress":[{"hostname":"lb.example.net"}]}}}`)
				}
			}))
			defer server.Close()
			client, err := k8s.NewK8sClient(&rest.Config{Host: server.URL}, "")
			if err != nil {
				t.Fatal(err)
			}
			cfg := awssdk.Config{Region: "us-east-1", BaseEndpoint: &server.URL, Credentials: awssdk.AnonymousCredentials{}}

			var out strings.Builder
			err = setDomain(t.Context(), &out, client, cfg, "apps.example.com", func(_ context.Context, domain string, apps []string, loadBalancer string) error {
				if domain != "apps.example.com" || !slices.Equal(apps, []string{"shop"}) || loadBalancer != "lb.example.net" {
					t.Errorf("checks %s, %s, %s", domain, apps, loadBalancer)
				}
				return tc.missing
			})
			if got := out.String() + fmt.Sprint(err); !strings.Contains(got, tc.want) || !slices.Equal(changes, tc.changes) {
				t.Errorf("got %s\nchanges %q, want %q, %q", got, changes, tc.want, tc.changes)
			}
		})
	}
}

func TestCheckDomain(t *testing.T) {
	server := httptest.NewTLSServer(http.NotFoundHandler()) // its certificate is for *.example.com, and its client sends these names to it
	defer server.Close()
	broken := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer broken.Close()
	for name, tc := range map[string]struct {
		ips    []string // of the domain
		shop   string   // the IP of an app's own record
		client *http.Client
		want   string
	}{
		"works":             {[]string{"192.0.2.1"}, "", server.Client(), ""},
		"app elsewhere":     {[]string{"192.0.2.1"}, "192.0.2.9", server.Client(), "shop.example.com has a DNS record of its own"},
		"no record":         {nil, "", server.Client(), "the domain does not lead to the load balancer yet"},
		"another server":    {[]string{"192.0.2.1", "192.0.2.9"}, "", server.Client(), "another server, 192.0.2.9"},
		"cluster is down":   {[]string{"192.0.2.1"}, "", broken.Client(), "got 503"},
		"wrong certificate": {[]string{"192.0.2.1"}, "", &http.Client{Transport: &http.Transport{DialContext: server.Client().Transport.(*http.Transport).DialContext}}, "certificate"},
	} {
		lookup := func(_ context.Context, host string) ([]string, error) {
			if host == "lb.example.net" {
				return []string{"192.0.2.1", "192.0.2.2"}, nil
			}
			if host == "shop.example.com" && tc.shop != "" {
				return []string{tc.shop}, nil
			}
			if tc.ips == nil || host != "0-unitune-check.example.com" && host != "shop.example.com" {
				return nil, errors.New("no such host " + host)
			}
			return tc.ips, nil
		}
		err := checkDomain(t.Context(), lookup, tc.client, "example.com", []string{"shop"}, "lb.example.net")
		if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want %q", name, err, tc.want)
		}
	}
}
