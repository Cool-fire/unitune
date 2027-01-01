// app-guard is asked by Kourier, the entrance of the cluster, about each request to an app.
// It lets a request through if it carries the app's key, or if the app is public.
package main

import (
	"context"
	"crypto/subtle"
	"log"
	"net/http"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	listers "k8s.io/client-go/listers/core/v1"
	"k8s.io/client-go/rest"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// The same as in unitune-cli/pkg/k8s/app_key.go, which writes these secrets
const (
	appNamespace  = "unitune-apps"
	keyLabel      = "unitune/app-key"
	keySecretName = "app-key-" // followed by the name of the app
	keyField      = "key"
	publicField   = "public"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM)
	defer stop()
	config, err := rest.InClusterConfig()
	if err != nil {
		log.Fatal(err)
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		log.Fatal(err)
	}
	secrets := watchSecrets(ctx, client)
	if ctx.Err() != nil {
		return
	}

	// Kubernetes sends requests here once the port is open, so it opens only now that the keys are known
	server := &http.Server{Addr: ":8080", Handler: guard(secrets), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			log.Fatal(err)
		}
	}()
	log.Print("The keys are loaded")
	<-ctx.Done()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	server.Shutdown(ctx)
}

// watchSecrets returns the key secrets from memory, once all are loaded. Changes arrive by themselves, and while
// the cluster's API does not answer, the last known ones stay.
func watchSecrets(ctx context.Context, client kubernetes.Interface) listers.SecretNamespaceLister {
	factory := informers.NewSharedInformerFactoryWithOptions(client, 0, informers.WithNamespace(appNamespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = keyLabel }))
	secrets := factory.Core().V1().Secrets().Lister().Secrets(appNamespace)
	factory.Start(ctx.Done())
	factory.WaitForCacheSync(ctx.Done())
	return secrets
}

// guard answers 200 to let a request through. Any other answer goes back to the caller instead.
// Knative's own probes are refused too: Kourier does not send the headers that mark them, and Knative counts a 401
// as "the route is there", so apps still become ready.
func guard(secrets listers.SecretNamespaceLister) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Also for the addresses inside the cluster, such as my-app.unitune-apps.svc.cluster.local
		app, _, _ := strings.Cut(strings.ToLower(r.Host), ".")
		secret, err := secrets.Get(keySecretName + app)
		if err == nil && allowed(secret, r.Header.Get("Authorization")) {
			return
		}
		// `unitune deploy` tells by this header that the answer is not the app's own
		w.Header().Set("WWW-Authenticate", `Bearer realm="unitune"`)
		http.Error(w, "This app needs its key. Send it in the header \"Authorization: Bearer KEY\".", http.StatusUnauthorized)
	})
}

func allowed(secret *corev1.Secret, authorization string) bool {
	if string(secret.Data[publicField]) == "true" {
		return true
	}
	want := secret.Data[keyField]
	scheme, key, _ := strings.Cut(authorization, " ")
	return len(want) > 0 && strings.EqualFold(scheme, "Bearer") && subtle.ConstantTimeCompare([]byte(key), want) == 1
}
