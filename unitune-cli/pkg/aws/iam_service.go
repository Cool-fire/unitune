package aws

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/iam"
	"github.com/aws/aws-sdk-go-v2/service/iam/types"
	"github.com/aws/aws-sdk-go-v2/service/sts"
)

//go:embed permissions/permissions.json
var permissionsJSON []byte

type Permission struct {
	Sid      string   `json:"Sid"`
	Effect   string   `json:"Effect"`
	Action   []string `json:"Action"`
	Resource []string `json:"Resource"`
}

type PermissionsConfig struct {
	Version   string       `json:"Version"`
	Statement []Permission `json:"Statement"`
}

func GetPolicySourceArn(cfg aws.Config) (string, error) {
	stsClient := sts.NewFromConfig(cfg)

	result, err := stsClient.GetCallerIdentity(context.TODO(), &sts.GetCallerIdentityInput{})
	if err != nil {
		return "", err
	}

	callerArn := *result.Arn

	if strings.HasSuffix(callerArn, ":root") {
		return callerArn, nil
	}

	if strings.Contains(callerArn, ":user/") {
		return callerArn, nil
	}

	if strings.Contains(callerArn, ":assumed-role/") {
		parts := strings.Split(callerArn, "/")
		// The caller ARN leaves out the role's path, which SSO roles have
		role, err := iam.NewFromConfig(cfg).GetRole(context.TODO(), &iam.GetRoleInput{RoleName: &parts[1]})
		if err != nil {
			return "", fmt.Errorf("failed to look up role %s: %w", parts[1], err)
		}
		return *role.Role.Arn, nil
	}

	return "", errors.New("Unable to determine the caller ARN")
}

func HasSimulatePrincipalPolicyPermission(cfg aws.Config, sourceArn string) (bool, error) {
	iamClient := iam.NewFromConfig(cfg)

	_, err := iamClient.SimulatePrincipalPolicy(context.TODO(), &iam.SimulatePrincipalPolicyInput{
		PolicySourceArn: &sourceArn,
		ActionNames:     []string{"iam:SimulatePrincipalPolicy"},
		ResourceArns:    []string{"*"},
	})

	return err == nil, err
}

func CheckRequiredPermissions(cfg aws.Config, sourceArn string) error {
	var permConfig PermissionsConfig
	if err := json.Unmarshal(permissionsJSON, &permConfig); err != nil {
		return fmt.Errorf("failed to parse permissions.json: %v", err)
	}

	caller, err := arn.Parse(sourceArn)
	if err != nil {
		return fmt.Errorf("failed to parse caller ARN: %w", err)
	}

	iamClient := iam.NewFromConfig(cfg)
	names := strings.NewReplacer("{account}", caller.AccountID, "{region}", cfg.Region)

	var denied []string
	for _, perm := range permConfig.Statement {
		// Ask about the exact resources, so policies scoped to them still match
		resources := make([]string, len(perm.Resource))
		for i, resource := range perm.Resource {
			resources[i] = names.Replace(resource)
		}
		pages := iam.NewSimulatePrincipalPolicyPaginator(iamClient, &iam.SimulatePrincipalPolicyInput{
			PolicySourceArn: &sourceArn,
			ActionNames:     perm.Action,
			ResourceArns:    resources,
		})
		for pages.HasMorePages() {
			page, err := pages.NextPage(context.TODO())
			if err != nil {
				return fmt.Errorf("failed to check permissions %v on %s: %w", perm.Action, resources, err)
			}
			for _, result := range page.EvaluationResults {
				if result.EvalDecision != types.PolicyEvaluationDecisionTypeAllowed {
					denied = append(denied, aws.ToString(result.EvalActionName))
				}
			}
		}
	}

	if len(denied) > 0 {
		return fmt.Errorf("missing permissions: %s", strings.Join(denied, ", "))
	}
	return nil
}

// AssumeRole assumes an IAM role and returns a new AWS config with the assumed role credentials
func AssumeRole(cfg aws.Config, roleArn string, sessionName string) (aws.Config, error) {
	stsClient := sts.NewFromConfig(cfg)

	result, err := stsClient.AssumeRole(context.TODO(), &sts.AssumeRoleInput{
		RoleArn:         aws.String(roleArn),
		RoleSessionName: aws.String(sessionName),
	})
	if err != nil {
		return aws.Config{}, fmt.Errorf("failed to assume role %s: %w", roleArn, err)
	}

	if result.Credentials == nil {
		return aws.Config{}, errors.New("no credentials returned from AssumeRole")
	}

	// Create a new config with the assumed role credentials
	assumedCfg, err := config.LoadDefaultConfig(context.TODO(),
		config.WithCredentialsProvider(aws.CredentialsProviderFunc(func(ctx context.Context) (aws.Credentials, error) {
			return aws.Credentials{
				AccessKeyID:     *result.Credentials.AccessKeyId,
				SecretAccessKey: *result.Credentials.SecretAccessKey,
				SessionToken:    *result.Credentials.SessionToken,
				Source:          "AssumeRole",
			}, nil
		})),
		config.WithRegion(cfg.Region),
	)
	if err != nil {
		return aws.Config{}, fmt.Errorf("failed to create config with assumed role credentials: %w", err)
	}

	return assumedCfg, nil
}
