package aws

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/acm"
	"github.com/aws/aws-sdk-go-v2/service/acm/types"
)

// AWS knows the DNS record of a new certificate a few seconds after the request
const (
	recordTimeout       = 2 * time.Minute
	recordCheckInterval = time.Second
)

// Certificate lets a load balancer answer over HTTPS for all names directly under a domain
type Certificate struct {
	ARN    string
	Issued bool
	// Until it is issued, the CNAME record that proves to AWS who owns the domain
	RecordName, RecordTarget string
	// Why AWS refused the certificate before this one, if it did
	Refused string
}

// DomainCertificate returns the certificate for *.domain. If there is none, it requests one, which is free.
func DomainCertificate(ctx context.Context, cfg aws.Config, domain string) (Certificate, error) {
	client, name := acm.NewFromConfig(cfg), "*."+domain
	found, err := findCertificate(ctx, client, name)
	if err != nil {
		return Certificate{}, fmt.Errorf("failed to look for a certificate for %s: %w", name, err)
	}

	refused := ""
	if found != nil && found.Status == types.CertificateStatusFailed {
		refused, found = refusal(found), nil
	}
	var arn *string
	if found != nil {
		arn = found.CertificateArn
	} else {
		requested, err := client.RequestCertificate(ctx, &acm.RequestCertificateInput{DomainName: &name, ValidationMethod: types.ValidationMethodDns})
		if err != nil {
			return Certificate{}, fmt.Errorf("failed to request a certificate for %s: %w", name, err)
		}
		arn = requested.CertificateArn
	}

	ctx, cancel := context.WithTimeout(ctx, recordTimeout)
	defer cancel()
	for {
		described, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: arn})
		var notFound *types.ResourceNotFoundException // it is too new
		if err != nil && !errors.As(err, &notFound) {
			return Certificate{}, fmt.Errorf("failed to read the certificate for %s: %w", name, err)
		}
		if err == nil {
			certificate := described.Certificate
			switch certificate.Status {
			case types.CertificateStatusIssued:
				return Certificate{ARN: *arn, Issued: true}, nil
			case types.CertificateStatusFailed:
				return Certificate{}, fmt.Errorf("AWS refuses a certificate for %s: %s", name, refusal(certificate))
			}
			for _, validation := range certificate.DomainValidationOptions {
				if record := validation.ResourceRecord; record != nil {
					return Certificate{ARN: *arn, RecordName: *record.Name, RecordTarget: *record.Value, Refused: refused}, nil
				}
			}
		}
		select {
		case <-ctx.Done():
			return Certificate{}, fmt.Errorf("AWS has no DNS record for the new certificate for %s yet: run this command again in a few minutes (%w)", name, ctx.Err())
		case <-time.After(recordCheckInterval):
		}
	}
}

// findCertificate returns the certificate for only name that is issued, else the newest, or nil if there is none.
// It leaves out those that need an email, as AWS does not renew them by itself.
func findCertificate(ctx context.Context, client *acm.Client, name string) (*types.CertificateDetail, error) {
	var newest *types.CertificateDetail
	pages := acm.NewListCertificatesPaginator(client, &acm.ListCertificatesInput{
		CertificateStatuses: []types.CertificateStatus{types.CertificateStatusIssued, types.CertificateStatusPendingValidation, types.CertificateStatusFailed},
		SortBy:              types.SortByCreatedAt,
		SortOrder:           types.SortOrderDescending,
	})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return nil, err
		}
		for _, summary := range page.CertificateSummaryList {
			if aws.ToString(summary.DomainName) != name || summary.Type != types.CertificateTypeAmazonIssued {
				continue
			}
			described, err := client.DescribeCertificate(ctx, &acm.DescribeCertificateInput{CertificateArn: summary.CertificateArn})
			if err != nil {
				return nil, err
			}
			certificate := described.Certificate
			proofs := certificate.DomainValidationOptions
			if len(certificate.SubjectAlternativeNames) > 1 || len(proofs) > 0 && proofs[0].ValidationMethod == types.ValidationMethodEmail {
				continue
			}
			if certificate.Status == types.CertificateStatusIssued {
				return certificate, nil
			}
			if newest == nil {
				newest = certificate
			}
		}
	}
	return newest, nil
}

// refusal says why AWS did not issue a certificate
func refusal(certificate *types.CertificateDetail) string {
	if certificate.FailureReason == types.FailureReasonCaaError {
		return `CAA_ERROR. A CAA record of your domain does not allow AWS to issue certificates. Add one with the tag "issuewild" and the value "amazon.com"`
	}
	return string(certificate.FailureReason)
}
