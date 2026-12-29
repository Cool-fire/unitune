package aws

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// fakeAWS returns a config whose requests all go to answer, which gets the body and returns status and body
func fakeAWS(t *testing.T, answer func(body string) (int, string)) aws.Config {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		status, response := answer(string(body))
		w.Header().Set("Content-Type", "application/x-amz-json-1.1")
		w.WriteHeader(status)
		io.WriteString(w, response)
	}))
	t.Cleanup(server.Close)
	return aws.Config{
		Region: "us-east-1", BaseEndpoint: &server.URL,
		Credentials: aws.CredentialsProviderFunc(func(_ context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}, nil
		}),
	}
}

func TestSmallestGPUMachine(t *testing.T) {
	for gpus, want := range map[int][2]int{1: {4, 4}, 2: {48, 48}, 3: {48, 48}, 4: {48, 48}, 5: {96, 192}, 8: {96, 192}} {
		if got := [2]int{smallestGPUMachine("t4", gpus), smallestGPUMachine("l40s", gpus)}; got != want {
			t.Errorf("%d GPUs: got %v vCPUs, want %v", gpus, got, want)
		}
	}
}

func TestCheckGPUQuota(t *testing.T) {
	for name, tc := range map[string]struct {
		status   int
		response string
		gpus     int
		want     string // in the error
	}{
		"enough":        {200, `{"Quota":{"Value":4}}`, 1, ""},
		"none":          {200, `{"Quota":{"Value":0}}`, 1, "0 vCPUs in us-east-1, but the smallest one with 1 T4 needs 4"},
		"not enough":    {200, `{"Quota":{"Value":8}}`, 2, "quotas/L-DB2E81BA"},
		"no permission": {400, `{"__type":"AccessDeniedException"}`, 1, ""},
		"no value":      {200, `{}`, 1, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := fakeAWS(t, func(body string) (int, string) {
				if !strings.Contains(body, `"L-DB2E81BA"`) || !strings.Contains(body, `"ec2"`) {
					t.Errorf("asked for %s", body)
				}
				return tc.status, tc.response
			})
			err := CheckGPUQuota(t.Context(), cfg, "t4", tc.gpus)
			if (tc.want == "") != (err == nil) || err != nil && !strings.Contains(err.Error(), tc.want) {
				t.Errorf("got %v, want %q", err, tc.want)
			}
		})
	}
}
