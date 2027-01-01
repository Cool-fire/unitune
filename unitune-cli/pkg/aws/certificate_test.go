package aws

import (
	"fmt"
	"strings"
	"testing"
)

func TestDomainCertificate(t *testing.T) {
	summary := func(name, domain, status, kind string) string {
		return fmt.Sprintf(`{"CertificateArn":"arn:aws:acm:us-east-1:1:certificate/%s","DomainName":%q,"Status":%q,"Type":%q}`, name, domain, status, kind)
	}
	const wildcard = "*.apps.example.com"
	const record = `"DomainValidationOptions":[{"DomainName":"*.apps.example.com","ResourceRecord":{"Name":"_a.apps.example.com.","Type":"CNAME","Value":"_b.acm-validations.aws."}}]`
	for name, tc := range map[string]struct {
		pages     []string // of the list of certificates
		details   []string // of the certificate, one per request, "" is not found
		want      string
		requested bool
	}{
		"none": {[]string{summary("other", "*.example.com", "ISSUED", "AMAZON_ISSUED") + "," + summary("own", wildcard, "ISSUED", "IMPORTED")},
			[]string{"", `"Status":"PENDING_VALIDATION"`, `"Status":"PENDING_VALIDATION",` + record}, "new false _a.apps.example.com. _b.acm-validations.aws. ", true},
		"waits for the record": {[]string{summary("old", wildcard, "PENDING_VALIDATION", "AMAZON_ISSUED")},
			[]string{`"Status":"PENDING_VALIDATION",` + record}, "old false _a.apps.example.com. _b.acm-validations.aws. ", false},
		"issued, on the second page": {[]string{summary("failed", wildcard, "FAILED", "AMAZON_ISSUED"), summary("old", wildcard, "ISSUED", "AMAZON_ISSUED")},
			[]string{`"Status":"ISSUED",` + record}, "old true", false},
		"refused before": {[]string{summary("failed", wildcard, "FAILED", "AMAZON_ISSUED")},
			[]string{`"Status":"FAILED","FailureReason":"CAA_ERROR"`, `"Status":"PENDING_VALIDATION",` + record}, "new false _a.apps.example.com. _b.acm-validations.aws. CAA_ERROR. A CAA record", true},
		"for more names": {[]string{`{"CertificateArn":"arn","DomainName":"*.apps.example.com","Status":"ISSUED","Type":"AMAZON_ISSUED","SubjectAlternativeNameSummaries":["*.apps.example.com","example.com"]}`},
			[]string{`"Status":"PENDING_VALIDATION",` + record}, "new false", true},
		"waits for an email": {[]string{summary("old", wildcard, "PENDING_VALIDATION", "AMAZON_ISSUED")},
			[]string{`"Status":"PENDING_VALIDATION","DomainValidationOptions":[{"ValidationMethod":"EMAIL"}]`}, "delete it in the AWS console", false},
		"refused at once": {[]string{""}, []string{`"Status":"FAILED","FailureReason":"DOMAIN_NOT_ALLOWED"`}, "AWS refuses a certificate for *.apps.example.com: DOMAIN_NOT_ALLOWED", true},
		"no permission":   {nil, nil, "AccessDeniedException", false},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			page, detail, requested := 0, 0, false
			cfg := fakeAWS(t, func(body string) (int, string) {
				switch {
				case tc.pages == nil:
					return 400, `{"__type":"AccessDeniedException"}`
				case strings.Contains(body, `"CertificateStatuses"`):
					if !strings.Contains(body, `"SortOrder":"DESCENDING"`) {
						t.Errorf("not the newest first: %s", body)
					}
					next := ""
					if page++; page < len(tc.pages) {
						next = `,"NextToken":"more"`
					}
					return 200, `{"CertificateSummaryList":[` + tc.pages[page-1] + `]` + next + `}`
				case strings.Contains(body, `"DomainName"`):
					if requested = true; body != `{"DomainName":"*.apps.example.com","ValidationMethod":"DNS"}` {
						t.Errorf("requested %s", body)
					}
					return 200, `{"CertificateArn":"arn:aws:acm:us-east-1:1:certificate/new"}`
				}
				detail++
				if tc.details[detail-1] == "" {
					return 400, `{"__type":"ResourceNotFoundException"}`
				}
				return 200, `{"Certificate":{` + tc.details[detail-1] + `}}`
			})
			certificate, err := DomainCertificate(t.Context(), cfg, "apps.example.com")
			got := fmt.Sprint(err)
			if err == nil {
				got = fmt.Sprintf("%s %v %s %s %s", strings.TrimPrefix(certificate.ARN, "arn:aws:acm:us-east-1:1:certificate/"), certificate.Issued,
					certificate.RecordName, certificate.RecordTarget, certificate.Refused)
			}
			if !strings.Contains(got, tc.want) || requested != tc.requested || detail != len(tc.details) {
				t.Errorf("got %q, requested %v, %d looks; want %q, %v, %d", got, requested, detail, tc.want, tc.requested, len(tc.details))
			}
		})
	}
}
