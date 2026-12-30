package secret

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/Cool-fire/unitune/pkg/aws"
	"github.com/Cool-fire/unitune/pkg/k8s"
	"github.com/charmbracelet/huh"
	"github.com/spf13/cobra"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Knative sets these in every app, so a secret could not
var knativeVariables = []string{"PORT", "K_SERVICE", "K_CONFIGURATION", "K_REVISION"}

func connect() (*k8s.K8sClient, error) {
	cfg, err := aws.GetAwsConfig()
	if err != nil {
		return nil, fmt.Errorf("failed to get AWS config: %w", err)
	}
	accountID, err := aws.GetAccountID(cfg)
	if err != nil {
		return nil, fmt.Errorf("failed to get AWS account ID: %w", err)
	}
	return aws.ConnectToCluster(cfg, accountID)
}

// parseValues turns KEY and KEY=VALUE arguments into the content of a secret.
// The value of a lone KEY comes from the environment, else from ask.
// Errors leave out the argument, because a mistyped one can hold a value.
func parseValues(args []string, ask func(key string) (string, error)) (map[string][]byte, error) {
	data := map[string][]byte{}
	for i, arg := range args {
		key, _, _ := strings.Cut(arg, "=")
		if len(validation.IsCIdentifier(key)) > 0 {
			return nil, fmt.Errorf("key number %d cannot be the name of an environment variable: use letters, digits and _, and do not start with a digit", i+1)
		}
		if slices.Contains(knativeVariables, key) {
			return nil, fmt.Errorf("the key %s is reserved: Knative sets it for every app", key)
		}
		if _, ok := data[key]; ok {
			return nil, fmt.Errorf("key number %d is there twice", i+1)
		}
		data[key] = nil
	}

	for _, arg := range args {
		key, value, given := strings.Cut(arg, "=")
		if !given {
			value = os.Getenv(key)
			if value != "" {
				fmt.Printf("Using the value of %s from the environment\n", key)
			} else {
				var err error
				if value, err = ask(key); err != nil {
					return nil, fmt.Errorf("could not ask for the value of %s (set it as an environment variable instead): %w", key, err)
				}
			}
		}
		if value == "" {
			return nil, fmt.Errorf("the value of %s is empty", key)
		}
		data[key] = []byte(value)
	}
	return data, nil
}

func askValue(key string) (string, error) {
	var value string
	err := huh.NewInput().
		Title("Value of " + key).
		EchoMode(huh.EchoModePassword).
		Validate(func(s string) error {
			if strings.TrimSpace(s) == "" {
				return errors.New("the value cannot be empty")
			}
			return nil
		}).
		Value(&value).
		Run()
	// A pasted line break arrives as a space
	trimmed := strings.TrimSpace(value)
	if trimmed != value {
		fmt.Printf("Removed the spaces around the value of %s. To keep them, set it as an environment variable instead.\n", key)
	}
	return trimmed, err
}

func newCreateCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "create NAME KEY[=VALUE]...",
		Short: "Save a secret, or replace it if it exists",
		Long: `Save a secret, or replace it with all its keys if it exists.

With only KEY, the value comes from the environment variable of that name, else you are asked for it.
KEY=VALUE leaves the value in your shell history.`,
		Example: "  unitune secret create hugging-face HUGGING_FACE_HUB_TOKEN",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			name := args[0]
			if strings.Contains(name, "=") { // do not print it, it holds a value
				return errors.New("the first argument must be the name of the secret, without a value")
			}
			if err := k8s.ValidateSecretName(name); err != nil {
				return err
			}
			data, err := parseValues(args[1:], askValue)
			if err != nil {
				return err
			}
			client, err := connect()
			if err != nil {
				return err
			}
			replaced, err := client.SaveSecret(c.Context(), name, data)
			if err != nil {
				return err
			}
			if replaced {
				fmt.Printf("✅ Secret %s replaced. Deploy the apps that use it again to give them the new values.\n", name)
			} else {
				fmt.Printf("✅ Secret %s created. Use it with: unitune deploy --secret %s\n", name, name)
			}
			return nil
		},
	}
}

func newListCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "Show the names and keys of all secrets, not their values",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, args []string) error {
			client, err := connect()
			if err != nil {
				return err
			}
			secrets, err := client.ListSecrets(c.Context())
			if err != nil {
				return err
			}
			if len(secrets) == 0 {
				fmt.Println("No secrets yet.")
			}
			for _, secret := range secrets {
				note := ""
				if !secret.Complete {
					note = "  ⚠️  only partly saved, create or delete it again"
				}
				fmt.Printf("%s: %s%s\n", secret.Name, strings.Join(secret.Keys, ", "), note)
			}
			return nil
		},
	}
}

func newDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "delete NAME",
		Short: "Delete a secret that no app or running build uses",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			if err := k8s.ValidateSecretName(args[0]); err != nil {
				return err
			}
			client, err := connect()
			if err != nil {
				return err
			}
			if err := client.DeleteSecret(c.Context(), args[0]); err != nil {
				return err
			}
			fmt.Printf("✅ Secret %s deleted\n", args[0])
			return nil
		},
	}
}

func NewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "secret",
		Short: "Manage secrets, such as access tokens, for builds and apps",
	}
	c.AddCommand(newCreateCommand(), newListCommand(), newDeleteCommand())
	return c
}
