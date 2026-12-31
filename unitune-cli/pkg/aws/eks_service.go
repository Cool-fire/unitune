package aws

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"

	"github.com/Cool-fire/unitune/pkg/k8s"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/eks"
	"github.com/aws/aws-sdk-go-v2/service/eks/types"
	"golang.org/x/oauth2"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/transport"
	"sigs.k8s.io/aws-iam-authenticator/pkg/token"
)

const defaultClusterName = "unitune-cluster"

// ClusterInfo holds EKS cluster information
type ClusterInfo struct {
	Endpoint string
	CAData   []byte
}

type EksService struct {
	eksClient *eks.Client
}

func NewEksService(cfg aws.Config) *EksService {
	return &EksService{
		eksClient: eks.NewFromConfig(cfg),
	}
}

// DescribeCluster retrieves information about an EKS cluster
func (s *EksService) DescribeCluster(ctx context.Context, clusterName string) (*ClusterInfo, error) {
	describeOutput, err := s.eksClient.DescribeCluster(ctx, &eks.DescribeClusterInput{
		Name: aws.String(clusterName),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to describe EKS cluster %s: %w", clusterName, err)
	}

	cluster := describeOutput.Cluster
	if cluster == nil {
		return nil, fmt.Errorf("cluster %s not found", clusterName)
	}

	if cluster.Endpoint == nil {
		return nil, fmt.Errorf("cluster %s has no endpoint", clusterName)
	}

	if cluster.CertificateAuthority == nil || cluster.CertificateAuthority.Data == nil {
		return nil, fmt.Errorf("cluster %s has no certificate authority data", clusterName)
	}

	// Decode the CA certificate
	caData, err := base64.StdEncoding.DecodeString(*cluster.CertificateAuthority.Data)
	if err != nil {
		return nil, fmt.Errorf("failed to decode cluster CA: %w", err)
	}

	return &ClusterInfo{
		Endpoint: *cluster.Endpoint,
		CAData:   caData,
	}, nil
}

// GenerateEKSToken generates an authentication token for EKS cluster access
// If roleArn is provided, the token will be generated using the assumed role
func generateEKSToken(clusterName string, roleArn string) (*oauth2.Token, error) {
	gen, err := token.NewGenerator(true, false)
	if err != nil {
		return nil, fmt.Errorf("failed to create token generator: %w", err)
	}

	tokenOpts := &token.GetTokenOptions{
		ClusterID: clusterName,
	}

	// If a role ARN is provided, assume that role for authentication
	if roleArn != "" {
		tokenOpts.AssumeRoleARN = roleArn
		tokenOpts.SessionName = "unitune-cli"
	}

	tok, err := gen.GetWithOptions(tokenOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to get EKS token: %w", err)
	}

	return &oauth2.Token{AccessToken: tok.Token, Expiry: tok.Expiration}, nil
}

// eksTokenSource generates a new token whenever the last one expires, which EKS tokens do after about 15 minutes
type eksTokenSource struct {
	clusterName string
	roleArn     string
}

func (s eksTokenSource) Token() (*oauth2.Token, error) {
	return generateEKSToken(s.clusterName, s.roleArn)
}

// CreateEKSRestConfig creates a Kubernetes REST config for connecting to an EKS cluster
func createEKSRestConfig(clusterInfo *ClusterInfo, tokens oauth2.TokenSource) *rest.Config {
	return &rest.Config{
		Host:          clusterInfo.Endpoint,
		WrapTransport: transport.TokenSourceWrapTransport(tokens),
		TLSClientConfig: rest.TLSClientConfig{
			CAData: clusterInfo.CAData,
		},
	}
}

// NewK8sClientForEKS creates a K8s client that connects to an EKS cluster
// If roleArn is provided, the client will assume that role for authentication
func (s *EksService) NewK8sClientForEKS(clusterName string, roleArn string, namespace string) (*k8s.K8sClient, error) {
	ctx := context.TODO()

	// Get cluster information (endpoint and CA certificate)
	clusterInfo, err := s.DescribeCluster(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to get cluster info: %w", err)
	}

	// Get the first token now, so credential problems are reported here
	tokens := transport.NewCachedTokenSource(eksTokenSource{clusterName, roleArn})
	if _, err := tokens.Token(); err != nil {
		return nil, fmt.Errorf("failed to generate EKS token: %w", err)
	}

	// Create REST config for Kubernetes client
	restConfig := createEKSRestConfig(clusterInfo, tokens)

	return k8s.NewK8sClient(restConfig, namespace)
}

// Connection is a client for the unitune EKS cluster, with the AWS settings and account it uses
type Connection struct {
	Client    *k8s.K8sClient
	Config    aws.Config
	AccountID string
}

// Connect signs in to AWS and connects to the unitune EKS cluster
func Connect() (Connection, error) {
	cfg, err := GetAwsConfig()
	if err != nil {
		return Connection{}, fmt.Errorf("failed to get AWS config: %w", err)
	}
	accountID, err := GetAccountID(cfg)
	if err != nil {
		return Connection{}, fmt.Errorf("failed to get AWS account ID: %w", err)
	}
	client, err := ConnectToCluster(cfg, accountID)
	return Connection{client, cfg, accountID}, err
}

// ConnectToCluster returns a client for the unitune EKS cluster
func ConnectToCluster(cfg aws.Config, accountID string) (*k8s.K8sClient, error) {
	fmt.Fprintln(os.Stderr, "🔌 Connecting to EKS cluster...") // stdout can hold the logs of an app
	clusterAdminRoleArn := fmt.Sprintf("arn:aws:iam::%s:role/%s-admin", accountID, defaultClusterName)

	client, err := NewEksService(cfg).NewK8sClientForEKS(defaultClusterName, clusterAdminRoleArn, k8s.BuildNamespace)
	var notFound *types.ResourceNotFoundException
	if errors.As(err, &notFound) {
		return nil, fmt.Errorf("no unitune cluster found in %s: create one with `unitune configure`, or check AWS_REGION", cfg.Region)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to connect to EKS: %w", err)
	}
	return client, nil
}
