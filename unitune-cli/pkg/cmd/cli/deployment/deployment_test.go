package deployment

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Cool-fire/unitune/pkg/k8s"
	awssdk "github.com/aws/aws-sdk-go-v2/aws"
	"k8s.io/client-go/rest"
)

func TestPrint(t *testing.T) {
	settings := k8s.AppParams{Name: "my-model", CPU: 3000, Memory: 12000, MaxScale: 3, Port: 8080, GPUs: 1, GPUType: "t4", Nydus: true, Secrets: []string{"hugging-face"}}
	model := k8s.AppInfo{Status: "Running, update failed", URL: "http://my-model", Copies: 1, Access: "key", Serving: "my-model-00002", Newest: "my-model-00003",
		Problem: "the app stopped", Settings: settings, Running: settings}
	site := k8s.AppInfo{Status: "Starting", Access: "public", Settings: k8s.AppParams{Name: "my-site"}, Running: settings, Problem: "downloading the image"}

	var out strings.Builder
	printList(&out, nil)
	printList(&out, []k8s.AppInfo{model, site})
	printApp(&out, model)
	printApp(&out, site)
	const want = `No apps yet. Create one with ` + "`unitune deploy`" + `.
NAME      STATUS                  COPIES  GPU   URL
my-model  Running, update failed  1       1 T4  http://my-model
my-site   Starting                0       1 T4  -
my-model
  Status:   Running, update failed
  URL:      http://my-model
  Access:   key
  Serving:  my-model-00002
  Newest:   my-model-00003
  Problem:  the app stopped
  Copies:   1 (min 0, max 3)
  GPU:      1 T4, Nydus on
  CPU:      3000m
  Memory:   12000 MiB
  Port:     8080
  Secrets:  hugging-face
The settings are those of the newest version.
my-site
  Status:    Starting
  URL:       none yet
  Access:    public
  Serving:   none
  Newest:    none yet
  Progress:  downloading the image
  Copies:    0 (min 0, max 0)
  GPU:       1 T4, Nydus on (newest version: -)
  CPU:       0m
  Memory:    0 MiB
  Port:      0
  Secrets:   -
`
	if out.String() != want {
		t.Errorf("got:\n%s\nwant:\n%s", out.String(), want)
	}
}

func TestDeleteApp(t *testing.T) {
	const registry = "1.dkr.ecr.us-east-1.amazonaws.com"
	tag := func(name string) string { return name + "-20260101000000-abcdefgh" }
	object := func(kind, name, app, spec string) string {
		return fmt.Sprintf(`{"apiVersion":"serving.knative.dev/v1","kind":%q,"metadata":{"name":%q,"namespace":"unitune-apps","uid":"%s-uid","resourceVersion":"7","generation":1,`+
			`"labels":{"serving.knative.dev/service":%q,"serving.knative.dev/serviceUID":"%s-uid"}},"spec":%s}`, kind, name, name, app, app, spec)
	}
	containers := func(tag string) string { return `{"containers":[{"image":"` + registry + "/unitune:" + tag + `"}]}` }
	const getApp, deleteAppRequest = "GET app", `DELETE app {"uid":"app-uid","resourceVersion":"7"}`
	const deleteKey = "DELETE key"
	ecrDelete := func(tag string) string {
		return `{"imageIds":[{"imageTag":"` + tag + `"}],"repositoryName":"unitune"}`
	}

	for name, tc := range map[string]struct {
		no          error // the answer to the question, nil is yes
		sharedLater bool  // another app takes over the image of version 1 after the question
		stuck       bool  // the copies do not stop
		denied      bool  // by ECR
		want        []string
		wantErr     []string
	}{
		"yes":                 {want: []string{getApp, getApp, deleteAppRequest, deleteKey, "GET pods", ecrDelete(tag("v1"))}},
		"no":                  {no: context.Canceled, want: []string{getApp}},
		"no terminal":         {no: errors.New("use --yes"), want: []string{getApp}, wantErr: []string{"use --yes"}},
		"image is taken over": {sharedLater: true, want: []string{getApp, getApp, deleteAppRequest, deleteKey, "GET pods"}},
		"copies do not stop": {stuck: true, want: []string{getApp, getApp, deleteAppRequest, deleteKey, "GET pods"},
			wantErr: []string{"app app is deleted", "still stopping: 1", "\n  unitune:" + tag("v1")}},
		"ecr refuses": {denied: true, want: []string{getApp, getApp, deleteAppRequest, deleteKey, "GET pods", ecrDelete(tag("v1"))},
			wantErr: []string{"AccessDenied", "\n  unitune:" + tag("v1")}},
	} {
		t.Run(name, func(t *testing.T) {
			var requests []string
			deleted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Header.Get("X-Amz-Target") != "":
					requests = append(requests, string(body))
					if tc.denied {
						w.WriteHeader(http.StatusBadRequest)
						io.WriteString(w, `{"__type":"AccessDeniedException"}`)
						return
					}
					io.WriteString(w, `{"imageIds":[{}]}`)
				case strings.HasSuffix(r.URL.Path, "/revisions"):
					items := []string{object("Revision", "other-1", "other", containers(tag("shared")))}
					if !deleted {
						items = append(items, object("Revision", "app-1", "app", containers(tag("v1"))), object("Revision", "app-2", "app", containers(tag("shared"))))
					} else if tc.sharedLater {
						items = append(items, object("Revision", "late-1", "late", containers(tag("v1"))))
					}
					io.WriteString(w, `{"apiVersion":"serving.knative.dev/v1","kind":"RevisionList","items":[`+strings.Join(items, ",")+`]}`)
				case strings.HasSuffix(r.URL.Path, "/pods"):
					if !deleted {
						io.WriteString(w, `{}`)
						return
					}
					if !slices.Contains(requests, "GET pods") {
						requests = append(requests, "GET pods")
					}
					if tc.stuck {
						io.WriteString(w, `{"items":[{}]}`)
						return
					}
					io.WriteString(w, `{}`)
				case strings.HasSuffix(r.URL.Path, "/secrets/app-key-app"):
					if r.Method == http.MethodDelete {
						requests = append(requests, deleteKey)
					}
					io.WriteString(w, `{"metadata":{"name":"app-key-app","labels":{"unitune/app-key":"app"}}}`)
				case deleted && strings.HasSuffix(r.URL.Path, "/services/app"):
					w.WriteHeader(http.StatusNotFound)
					io.WriteString(w, `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"NotFound","code":404}`)
				case r.Method == http.MethodDelete:
					var options struct{ Preconditions json.RawMessage }
					json.Unmarshal(body, &options)
					requests = append(requests, "DELETE app "+string(options.Preconditions))
					deleted = true
					io.WriteString(w, `{}`)
				case strings.HasSuffix(r.URL.Path, "/v1/services"):
					io.WriteString(w, `{"apiVersion":"serving.knative.dev/v1","kind":"ServiceList","items":[]}`)
				default:
					requests = append(requests, getApp)
					io.WriteString(w, object("Service", "app", "", `{"template":{"spec":`+containers(tag("v1"))+`}}`))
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
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			if tc.stuck {
				time.AfterFunc(time.Second, cancel)
			}

			err = deleteApp(ctx, client, cfg, registry, "app", func(string) (bool, error) {
				if tc.no == context.Canceled {
					return false, nil
				}
				return tc.no == nil, tc.no
			})
			if (tc.wantErr == nil) != (err == nil) {
				t.Errorf("got error %v, want %q", err, tc.wantErr)
			}
			for _, want := range tc.wantErr {
				if err != nil && !strings.Contains(err.Error(), want) {
					t.Errorf("error does not contain %q: %v", want, err)
				}
			}
			if !slices.Equal(requests, tc.want) {
				t.Errorf("got requests:\n%s\nwant:\n%s", strings.Join(requests, "\n"), strings.Join(tc.want, "\n"))
			}
		})
	}
}

func TestPrintKey(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "/secrets"):
			io.WriteString(w, `{"metadata":{"name":"app-key-app","labels":{"unitune/app-key":"app"}},"data":{"key":"dXRfb2xk"}}`)
		case strings.Contains(r.URL.Path, "/knativeservings/"):
			io.WriteString(w, `{"apiVersion":"operator.knative.dev/v1beta1","kind":"KnativeServing","spec":{"config":{"kourier":{"extauthz-host":"guard:80"}}}}`)
		case strings.HasSuffix(r.URL.Path, "/pods"):
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{"apiVersion":"serving.knative.dev/v1","kind":"Service","metadata":{"name":"app"}}`)
		}
	}))
	defer server.Close()
	client, err := k8s.NewK8sClient(&rest.Config{Host: server.URL}, k8s.BuildNamespace)
	if err != nil {
		t.Fatal(err)
	}
	for _, replace := range []bool{false, true} {
		var out, messages strings.Builder
		if err := printKey(t.Context(), client, "app", replace, &out, &messages); err != nil {
			t.Fatal(err)
		}
		key, rest, _ := strings.Cut(out.String(), "\n")
		if !strings.HasPrefix(key, "ut_") || rest != "" || (key == "ut_old") == replace || strings.Contains(messages.String(), key) || (messages.Len() > 0) != replace {
			t.Errorf("replace %v: got %q and the messages %q", replace, out.String(), messages.String())
		}
	}
}
