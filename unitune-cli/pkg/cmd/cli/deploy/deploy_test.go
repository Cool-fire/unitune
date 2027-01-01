package deploy

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/rest"
)

func TestWaitForURL(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests++; requests == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Header.Get("Authorization") != "Bearer ut_key" || requests == 3 { // the checker learns of the key a moment later
			w.Header().Set("WWW-Authenticate", `Bearer realm="unitune"`)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		http.Redirect(w, r, "http://127.0.0.1:1/elsewhere", http.StatusFound)
	}))
	defer server.Close()

	if err := waitForURL(t.Context(), server.URL, "ut_key"); err != nil || requests != 5 {
		t.Errorf("got %v after %d requests, want an answer after 5", err, requests)
	}
}

func TestWaitForURLKeepsTheKeyFromOtherServers(t *testing.T) {
	for name, answer := range map[string]http.HandlerFunc{
		"a website":            func(w http.ResponseWriter, r *http.Request) {},
		"another server's 401": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"broken":               func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) },
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("%s got the key", name)
			}
			answer(w, r)
		}))
		ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
		if err := waitForURL(ctx, server.URL, "ut_key"); err == nil {
			t.Errorf("%s passes for the app", name)
		}
		cancel()
		server.Close()
	}
}

func TestWaitForURLNoticesAnOpenApp(t *testing.T) {
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if requests++; requests > 2 { // a later problem must not hide it
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := waitForURL(ctx, server.URL, "ut_key"); !errors.Is(err, errOpen) {
		t.Errorf("got %v, want %v", err, errOpen)
	}
}

func TestWaitForURLAcceptsTheAppsOwn401(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("WWW-Authenticate", "Basic")
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer server.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	if err := waitForURL(ctx, server.URL, ""); err != nil {
		t.Error(err)
	}
}

func TestPrintAccess(t *testing.T) {
	const http, https = "http://shop.1.2.3.4.sslip.io", "https://shop.apps.example.com"
	for name, tc := range map[string]struct {
		deployed k8s.DeployedApp
		showsKey bool
		want     string
		warns    bool // that there is no HTTPS
	}{
		"new key":       {k8s.DeployedApp{URL: http, Key: "ut_key", KeyIsNew: true}, true, "unitune deployment key shop", true},
		"old key":       {k8s.DeployedApp{URL: http, Key: "ut_key"}, false, "unitune deployment key shop", true},
		"public":        {k8s.DeployedApp{URL: http}, false, "Anyone with this URL", true},
		"key, HTTPS":    {k8s.DeployedApp{URL: https, Key: "ut_key"}, false, "unitune deployment key shop", false},
		"public, HTTPS": {k8s.DeployedApp{URL: https}, false, "Anyone with this URL", false},
	} {
		var out strings.Builder
		printAccess(&out, "shop", tc.deployed)
		if strings.Contains(out.String(), "ut_key") != tc.showsKey || !strings.Contains(out.String(), tc.want) || strings.Contains(out.String(), "unitune domain set") != tc.warns {
			t.Errorf("%s: got %s", name, out.String())
		}
	}
}

func TestStartAppDeletesOldImages(t *testing.T) {
	const revision = `{"apiVersion":"serving.knative.dev/v1","kind":"Revision","metadata":{"name":"app-N","namespace":"apps","labels":{` +
		`"serving.knative.dev/service":"app","serving.knative.dev/configurationGeneration":"N"}},"spec":{"containers":[{"image":"reg/unitune:TAG"}]}}`
	tags := []string{"stable"} // by version, the first was not built by unitune
	for range 3 {
		tag, err := imageTag("/src/app", newBuildID())
		if err != nil {
			t.Fatal(err)
		}
		tags = append(tags, tag)
	}
	for name, tc := range map[string]struct {
		works, denied bool
		want          []string // what is sent to ECR
	}{
		"app works":                   {works: true, want: []string{`{"imageIds":[{"imageTag":"` + tags[1] + `"}],"repositoryName":"unitune"}`}},
		"not allowed, still deployed": {works: true, denied: true, want: []string{`{"imageIds":[{"imageTag":"` + tags[1] + `"}],"repositoryName":"unitune"}`}},
		"app does not start":          {works: false},
	} {
		t.Run(name, func(t *testing.T) {
			var deletes []string
			var server *httptest.Server
			server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				service := func(version string) string {
					return `{"apiVersion":"serving.knative.dev/v1","kind":"Service","metadata":{"name":"app","generation":3},"status":{"observedGeneration":3,"url":"` +
						server.URL + `","latestCreatedRevisionName":"` + version + `","latestReadyRevisionName":"` + version + `","conditions":[{"type":"Ready","status":"True"}]}}`
				}
				switch {
				case r.Header.Get("X-Amz-Target") != "":
					body, _ := io.ReadAll(r.Body)
					deletes = append(deletes, string(body))
					if tc.denied {
						w.WriteHeader(http.StatusBadRequest)
						io.WriteString(w, `{"__type":"AccessDeniedException"}`)
						return
					}
					io.WriteString(w, `{}`)
				case r.URL.Path == "/" && r.Header.Get("Authorization") == "": // the app itself, without its key
					w.Header().Set("WWW-Authenticate", `Bearer realm="unitune"`)
					w.WriteHeader(http.StatusUnauthorized)
				case strings.HasSuffix(r.URL.Path, "/secrets/app-key-app"):
					io.WriteString(w, `{"metadata":{"name":"app-key-app","labels":{"unitune/app-key":"app"}},"data":{"key":"dXQ="}}`)
				case r.Method == http.MethodPatch:
					io.WriteString(w, service("app-2"))
				case strings.HasSuffix(r.URL.Path, "/services/app") && tc.works:
					io.WriteString(w, service("app-3"))
				case strings.HasSuffix(r.URL.Path, "/services/app"):
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
				case strings.HasSuffix(r.URL.Path, "/revisions"):
					var items []string
					for number, tag := range tags {
						items = append(items, strings.NewReplacer("N", strconv.Itoa(number), "TAG", tag).Replace(revision))
					}
					io.WriteString(w, `{"apiVersion":"serving.knative.dev/v1","kind":"RevisionList","items":[`+strings.Join(items, ",")+`]}`)
				}
			}))
			defer server.Close()
			client, err := k8s.NewK8sClient(&rest.Config{Host: server.URL}, k8s.BuildNamespace)
			if err != nil {
				t.Fatal(err)
			}
			cfg := awssdk.Config{Region: "us-east-1", BaseEndpoint: &server.URL, Credentials: awssdk.CredentialsProviderFunc(func(context.Context) (awssdk.Credentials, error) {
				return awssdk.Credentials{AccessKeyID: "a", SecretAccessKey: "b"}, nil
			})}

			err = startApp(t.Context(), client, cfg, k8s.AppParams{Name: "app", Namespace: "apps", Image: "reg/unitune:" + tags[3], Port: 80}, "unitune")
			if (err == nil) != tc.works {
				t.Errorf("got error %v", err)
			}
			if !slices.Equal(deletes, tc.want) {
				t.Errorf("deleted %v, want %v", deletes, tc.want)
			}
		})
	}
}
