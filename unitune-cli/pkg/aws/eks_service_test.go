package aws

import (
	"fmt"
	"net/http"
	"net/http/httptest"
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
