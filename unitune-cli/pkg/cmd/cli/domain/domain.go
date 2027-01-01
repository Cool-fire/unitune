package domain

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/Cool-fire/unitune/pkg/aws"
	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"github.com/spf13/cobra"
)

func newSetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "set NAME",
		Short: "Give all apps addresses under your domain, with HTTPS",
		Long: `Give all apps addresses under your domain, with HTTPS, such as https://my-app.apps.example.com.

Use a part of your domain that nothing else uses, such as apps.example.com. You add two DNS records at your DNS provider,
and run this command again after each. Each run does what is possible by then, and says what is missing:

  1. It requests a free certificate from AWS. Your first record proves to AWS that the domain is yours.
  2. It creates a load balancer that only answers over HTTPS. Your second record leads to it.
  3. It moves all apps to their new addresses, and removes the old load balancer.

Until the last step, the old addresses keep working. After it, they and plain HTTP are off.`,
		Example: "  unitune domain set apps.example.com",
		Args:    cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateDomain(args[0]); err != nil {
				return err
			}
			cluster, err := aws.Connect()
			if err != nil {
				return err
			}
			return setDomain(c.Context(), os.Stdout, cluster.Client, cluster.Config, args[0], leadsTo)
		},
	}
}

// setDomain takes the steps that are possible by now. check is leadsTo.
func setDomain(ctx context.Context, out io.Writer, client *k8s.K8sClient, cfg awssdk.Config, domain string,
	check func(ctx context.Context, domain string, apps []string, loadBalancer string) error) error {
	if err := client.CheckGuard(ctx); err != nil {
		return err
	}
	certificate, err := aws.DomainCertificate(ctx, cfg, domain)
	if err != nil {
		return err
	}
	if !certificate.Issued {
		if certificate.Refused != "" {
			fmt.Fprintf(out, "⚠️  AWS refused the last certificate for this domain: %s\n   It is requested again now. Solve this first, or AWS refuses it again.\n\n", certificate.Refused)
		}
		fmt.Fprintln(out, "📜 Step 1 of 3: AWS waits for proof that the domain is yours. Add this record at your DNS provider:")
		printRecord(out, certificate.RecordName, certificate.RecordTarget)
		fmt.Fprintln(out, "Then run this command again. AWS can need half an hour to see the record, sometimes longer.")
		fmt.Fprintln(out, "Keep the record for good, as AWS renews the certificate with it.")
		return nil
	}

	fmt.Fprintln(out, "✅ Step 1 of 3: the certificate is ready")
	fmt.Fprintln(out, "🌐 Looking up the load balancer for HTTPS. A new one takes a moment...")
	loadBalancer, err := client.DomainLoadBalancer(ctx, domain, certificate.ARN)
	if err != nil {
		return err
	}
	apps, err := client.ListApps(ctx)
	if err != nil {
		return err
	}
	var names []string
	for _, app := range apps {
		names = append(names, app.Settings.Name)
	}
	if missing := check(ctx, domain, names, loadBalancer); missing != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		fmt.Fprintf(out, "⏳ Step 2 of 3: %v\n   This record must be at your DNS provider:\n", missing)
		printRecord(out, "*."+domain, loadBalancer)
		fmt.Fprintln(out, "Then run this command again. A new load balancer needs a few minutes, and a new record can need longer.")
		fmt.Fprintln(out, "Until then, the apps keep their current addresses. The new load balancer already costs money, so finish this soon.")
		return nil
	}

	fmt.Fprintln(out, "✅ Step 2 of 3: the domain leads to the load balancer")
	fmt.Fprintln(out, "🔀 Moving the apps to their new addresses, then removing the old load balancer...")
	if err := client.UseDomain(ctx, domain); err != nil {
		return err
	}
	fmt.Fprintf(out, "✅ Step 3 of 3: apps have addresses such as https://my-app.%s\n", domain)
	fmt.Fprintln(out, "   `unitune deployment list` shows them. Other addresses and plain HTTP are off, so change the programs that still use them.")
	fmt.Fprintln(out, "   Keys that were used over plain HTTP may have been read: replace them with `unitune deployment key NAME --new`.")
	return nil
}

func printRecord(out io.Writer, name, target string) {
	fmt.Fprintf(out, "\n   Type:    CNAME\n   Name:    %s\n   Target:  %s.\n\n", strings.TrimSuffix(name, "."), strings.TrimSuffix(target, "."))
	fmt.Fprintln(out, "Some providers, such as OVHcloud, add your domain to the name by themselves: type the name without it there.")
}

// leadsTo returns nil if requests to the domain and its apps reach the load balancer over HTTPS, else what is missing
func leadsTo(ctx context.Context, domain string, apps []string, loadBalancer string) error {
	return checkDomain(ctx, net.DefaultResolver.LookupHost, &http.Client{Timeout: 15 * time.Second}, domain, apps, loadBalancer)
}

func checkDomain(ctx context.Context, lookup func(context.Context, string) ([]string, error), client *http.Client,
	domain string, apps []string, loadBalancer string) error {
	ours, err := lookup(ctx, loadBalancer)
	if err != nil {
		return fmt.Errorf("the new load balancer is not in DNS yet (%w)", err)
	}
	const probe = "0-unitune-check"                         // no app can have this name
	for _, name := range append([]string{probe}, apps...) { // an app can have a DNS record of its own, which wins
		host := name + "." + domain
		ips, err := lookup(ctx, host)
		if err != nil {
			return fmt.Errorf("the domain does not lead to the load balancer yet (%w)", err)
		}
		for _, ip := range ips {
			if !slices.Contains(ours, ip) && name != probe {
				return fmt.Errorf("%s has a DNS record of its own, which leads to another server, %s: delete that record", host, ip)
			} else if !slices.Contains(ours, ip) {
				return fmt.Errorf("the domain leads to another server, %s, and not to the load balancer", ip)
			}
		}
	}
	// Any answer from Kourier will do: it shows that the certificate fits and that the cluster is behind the load balancer
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "https://"+probe+"."+domain, nil)
	if err != nil {
		return err
	}
	resp, err := client.Do(req)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode >= http.StatusInternalServerError {
			err = fmt.Errorf("got %s", resp.Status)
		}
	}
	if err != nil {
		return fmt.Errorf("the record is right, but the load balancer does not answer over HTTPS yet (%w)", err)
	}
	return nil
}

func NewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "domain",
		Short: "Give apps addresses under your own domain, with HTTPS",
	}
	c.AddCommand(newSetCommand())
	return c
}
