package aws

import (
	"fmt"
	"strings"
	"testing"
)

func TestDomainCertificate(t *testing.T) {
	const arn = "arn:aws:acm:us-east-1:1:certificate/"
	summary := func(name, domain, kind string) string {
		return fmt.Sprintf(`{"CertificateArn":%q,"DomainName":%q,"Type":%q}`, arn+name, domain, kind)
	}
	const wildcard = "*.apps.example.com"
	const record = `"DomainValidationOptions":[{"DomainName":"*.apps.example.com","ResourceRecord":{"Name":"_a.apps.example.com.","Type":"CNAME","Value":"_b.acm-validations.aws."}}]`
	const pending = `"Status":"PENDING_VALIDATION",` + record
	for name, tc := range map[string]struct {
		pages     []string          // of the list of certificates
		existing  map[string]string // the details of these
		details   []string          // of the new one, one per request, "" is not found
		want      string
		requested bool
	}{
		"none": {[]string{summary("other", "*.example.com", "AMAZON_ISSUED") + "," + summary("own", wildcard, "IMPORTED")}, nil,
			[]string{"", `"Status":"PENDING_VALIDATION"`, pending}, "new false _a.apps.example.com. _b.acm-validations.aws. ", true},
		"waits for the record": {[]string{summary("old", wildcard, "AMAZON_ISSUED")}, map[string]string{"old": pending}, nil,
			"old false _a.apps.example.com. _b.acm-validations.aws. ", false},
		"issued, on the second page": {[]string{summary("failed", wildcard, "AMAZON_ISSUED"), summary("old", wildcard, "AMAZON_ISSUED")},
			map[string]string{"failed": `"Status":"FAILED"`, "old": `"Status":"ISSUED",` + record}, nil, "old true", false},
		"refused before, then waits": {[]string{summary("old", wildcard, "AMAZON_ISSUED") + "," + summary("failed", wildcard, "AMAZON_ISSUED")},
			map[string]string{"old": pending, "failed": `"Status":"FAILED"`}, nil, "old false", false},
		"refused before": {[]string{summary("failed", wildcard, "AMAZON_ISSUED")}, map[string]string{"failed": `"Status":"FAILED","FailureReason":"CAA_ERROR"`},
			[]string{pending}, "new false _a.apps.example.com. _b.acm-validations.aws. CAA_ERROR. A CAA record", true},
		"for more names, or by email": {[]string{summary("more", wildcard, "AMAZON_ISSUED") + "," + summary("email", wildcard, "AMAZON_ISSUED")},
			map[string]string{"more": `"Status":"ISSUED","SubjectAlternativeNames":["*.apps.example.com","example.com"]`,
				"email": `"Status":"ISSUED","DomainValidationOptions":[{"ValidationMethod":"EMAIL"}]`}, []string{pending}, "new false", true},
		"refused at once": {[]string{""}, nil, []string{`"Status":"FAILED","FailureReason":"DOMAIN_NOT_ALLOWED"`}, "AWS refuses a certificate for *.apps.example.com: DOMAIN_NOT_ALLOWED", true},
		"no permission":   {nil, nil, nil, "AccessDeniedException", false},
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
					return 200, `{"CertificateArn":"` + arn + `new"}`
				}
				name := strings.TrimSuffix(body[strings.LastIndex(body, "/")+1:], `"}`)
				if name != "new" {
					if tc.existing[name] == "" {
						t.Errorf("looked at %s", name)
					}
					return 200, `{"Certificate":{"CertificateArn":"` + arn + name + `",` + tc.existing[name] + `}}`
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
				got = fmt.Sprintf("%s %v %s %s %s", strings.TrimPrefix(certificate.ARN, arn), certificate.Issued,
					certificate.RecordName, certificate.RecordTarget, certificate.Refused)
			}
			if !strings.Contains(got, tc.want) || requested != tc.requested || detail != len(tc.details) {
				t.Errorf("got %q, requested %v, %d looks; want %q, %v, %d", got, requested, detail, tc.want, tc.requested, len(tc.details))
			}
		})
	}
}
