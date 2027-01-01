package unitune

import (
	"github.com/Cool-fire/unitune/pkg/cmd/cli/configure"
	"github.com/Cool-fire/unitune/pkg/cmd/cli/deploy"
	"github.com/Cool-fire/unitune/pkg/cmd/cli/deployment"
	"github.com/Cool-fire/unitune/pkg/cmd/cli/destroy"
	"github.com/Cool-fire/unitune/pkg/cmd/cli/domain"
	"github.com/Cool-fire/unitune/pkg/cmd/cli/secret"
	"github.com/spf13/cobra"
)

func NewCommand() *cobra.Command {
	c := &cobra.Command{
		Use:   "unitune",
		Short: "A lightweight tool for deploying and managing Machine learning infrastructure on K8s",
		Long: `Unitune - Deploy ML infrastructure on Kubernetes with ease.

Unitune provisions optimized Kubernetes clusters with:
  • EKS with Karpenter for GPU/CPU autoscaling
  • Pre-configured node pools for ML workloads
  • VPC with proper networking setup`,
		SilenceErrors: true, // main prints them
		PersistentPreRun: func(cmd *cobra.Command, args []string) {
			cmd.SilenceUsage = true // the flags and arguments are fine, so the usage would only hide the error
		},
	}

	c.AddCommand(
		configure.NewCommand(),
		destroy.NewCommand(),
		deploy.AddCommand(),
		deployment.NewCommand(),
		domain.NewCommand(),
		secret.NewCommand(),
	)

	return c
}
