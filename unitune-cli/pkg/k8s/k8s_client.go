package k8s

import (
	"fmt"

	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
)

// K8sClient wraps the Kubernetes clients. The dynamic one is for Knative objects, which the clientset does not know.
type K8sClient struct {
	clientset kubernetes.Interface
	dynamic   dynamic.Interface
	namespace string
}

// NewK8sClient creates a generic Kubernetes client from a REST config
func NewK8sClient(restConfig *rest.Config, namespace string) (*K8sClient, error) {
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create kubernetes client: %w", err)
	}

	// Knative warns about security defaults on every request, which would bury the deploy output
	quietConfig := rest.CopyConfig(restConfig)
	quietConfig.WarningHandler = rest.NoWarnings{}
	dynamicClient, err := dynamic.NewForConfig(quietConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to create dynamic kubernetes client: %w", err)
	}

	return &K8sClient{
		clientset: clientset,
		dynamic:   dynamicClient,
		namespace: namespace,
	}, nil
}
