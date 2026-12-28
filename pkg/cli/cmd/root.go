package cmd

import (
	"fmt"

	cluster "github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/open"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/operator"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/project"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/steeragent"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/telemetry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/tenant"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfighook"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/asciiart"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/errorhandler"
	"github.com/spf13/cobra"
)

// NewRootCmd creates and returns the root command with version info and subcommands.
func NewRootCmd(version, commit, date string) *cobra.Command {
	// Create the command using the helper (no field selectors needed for root command)
	cmd := &cobra.Command{
		Use:          "ksail",
		Short:        "One CLI to create Kubernetes clusters on your laptop or in the cloud and deploy to them with GitOps.",
		Long:         "One CLI to create Kubernetes clusters on your laptop or in the cloud and deploy to them with GitOps.",
		RunE:         handleRootRunE,
		SilenceUsage: true,
	}

	// Set version if available
	cmd.Version = fmt.Sprintf("%s (Built on %s from Git SHA %s)", version, date, commit)

	cmd.PersistentFlags().Bool(
		flags.BenchmarkFlagName,
		false,
		"Show per-activity benchmark output",
	)

	cmd.PersistentFlags().String(
		flags.ConfigFlagName,
		"",
		"Path to config file (default: ksail.yaml found via directory traversal)",
	)

	cmd.PersistentFlags().Bool(
		flags.ExperimentalFlagName,
		false,
		"Enable experimental (unstable) commands and features",
	)

	// Transparently refresh expired Omni kubeconfig tokens before any command.
	// Cobra does not chain PersistentPreRunE: when a child command defines its own
	// (e.g. workload via wrapWithKubeconfigResolution), the child's hook replaces
	// this one. Workload commands wire the hook separately in their own hook.
	cmd.PersistentPreRunE = func(child *cobra.Command, _ []string) error {
		kubeconfighook.MaybeRefreshOmniKubeconfig(child)

		return nil
	}

	// Add all subcommands
	cmd.AddCommand(cluster.NewClusterCmd())
	cmd.AddCommand(workload.NewWorkloadCmd())
	cmd.AddCommand(operator.NewOperatorCmd())
	cmd.AddCommand(steeragent.NewSteerAgentCmd())
	cmd.AddCommand(project.NewProjectCmd())
	cmd.AddCommand(tenant.NewTenantCmd())
	cmd.AddCommand(open.NewOpenCmd())
	cmd.AddCommand(telemetry.NewTelemetryCmd())

	return cmd
}

// Execute runs the provided root command and handles errors.
func Execute(cmd *cobra.Command) error {
	_, err := ExecuteC(cmd)

	return err
}

// ExecuteC is Execute, and also returns the command that ran.
func ExecuteC(cmd *cobra.Command) (*cobra.Command, error) {
	executed, err := errorhandler.NewExecutor().ExecuteC(cmd)
	if err != nil {
		return executed, fmt.Errorf("%w", err)
	}

	return executed, nil
}

// --- internals ---

// handleRootRunE handles the root command.
func handleRootRunE(
	cmd *cobra.Command,
	_ []string,
) error {
	_, _ = fmt.Fprintln(cmd.OutOrStdout(), asciiart.Logo())
	_, _ = fmt.Fprintln(cmd.OutOrStdout())

	// The err can safely be ignored, as it can never fail at runtime.
	_ = cmd.Help()

	return nil
}
