package aws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/oauth2"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
)

type shortLivedTokens struct{ count int }

func (s *shortLivedTokens) Token() (*oauth2.Token, error) {
	s.count++
	return &oauth2.Token{AccessToken: fmt.Sprintf("token-%d", s.count), Expiry: time.Now()}, nil
}

func TestRestConfigRenewsExpiredToken(t *testing.T) {
	var got []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = append(got, r.Header.Get("Authorization"))
	}))
	defer server.Close()

	config := createEKSRestConfig(&ClusterInfo{Endpoint: server.URL}, transport.NewCachedTokenSource(&shortLivedTokens{}))
	client, err := rest.HTTPClientFor(config)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		resp, err := client.Get(server.URL)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
	}

	if len(got) != 2 || got[0] == got[1] || got[1] == "" {
		t.Errorf("expired token was not renewed: %q", got)
	}
}

func TestConnectToClusterError(t *testing.T) {
	for code, tc := range map[string]struct {
		status int
		want   string
	}{
		"ResourceNotFoundException": {404, "no unitune cluster found in us-east-1: create one with `unitune configure`, or check AWS_REGION"},
		"AccessDeniedException":     {403, "failed to connect to EKS: failed to get cluster info: failed to describe EKS cluster unitune-cluster: "},
	} {
		t.Run(code, func(t *testing.T) {
			cfg := fakeAWS(t, func(string) (int, string) {
				return tc.status, `{"__type":"` + code + `","message":"from AWS"}`
			})
			_, err := ConnectToCluster(cfg, "111111111111")
			if err == nil || !strings.HasPrefix(err.Error(), tc.want) {
				t.Fatalf("got %v, want %q", err, tc.want)
			}
			if tc.status == 403 && !strings.Contains(err.Error(), "AccessDeniedException: from AWS") {
				t.Errorf("hides the AWS error: %v", err)
			}
		})
	}
}
