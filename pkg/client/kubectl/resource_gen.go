package kubectl

import (
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"k8s.io/cli-runtime/pkg/genericiooptions"
)

// CreateNamespaceCmd creates a Namespace manifest generator command using the client's IO streams.
func (c *Client) CreateNamespaceCmd() (*cobra.Command, error) {
	return c.newResourceCmd("namespace", false)
}

// CreateConfigMapCmd creates a ConfigMap manifest generator command using the client's IO streams.
func (c *Client) CreateConfigMapCmd() (*cobra.Command, error) {
	return c.newResourceCmd("configmap", true)
}

// CreateSecretCmd creates a Secret manifest generator command using the client's IO streams.
func (c *Client) CreateSecretCmd() (*cobra.Command, error) {
	return c.newResourceCmd("secret", true)
}

// CreateServiceAccountCmd creates a ServiceAccount manifest generator command using the client's IO streams.
func (c *Client) CreateServiceAccountCmd() (*cobra.Command, error) {
	return c.newResourceCmd("serviceaccount", true)
}

// CreateDeploymentCmd creates a Deployment manifest generator command using the client's IO streams.
func (c *Client) CreateDeploymentCmd() (*cobra.Command, error) {
	return c.newResourceCmd("deployment", true)
}

// CreateJobCmd creates a Job manifest generator command using the client's IO streams.
func (c *Client) CreateJobCmd() (*cobra.Command, error) {
	return c.newResourceCmd("job", true)
}

// CreateCronJobCmd creates a CronJob manifest generator command using the client's IO streams.
func (c *Client) CreateCronJobCmd() (*cobra.Command, error) {
	return c.newResourceCmd("cronjob", true)
}

// CreateServiceCmd creates a Service manifest generator command using the client's IO streams.
func (c *Client) CreateServiceCmd() (*cobra.Command, error) {
	return c.newResourceCmd("service", true)
}

// CreateIngressCmd creates an Ingress manifest generator command using the client's IO streams.
func (c *Client) CreateIngressCmd() (*cobra.Command, error) {
	return c.newResourceCmd("ingress", true)
}

// CreateRoleCmd creates a Role manifest generator command using the client's IO streams.
func (c *Client) CreateRoleCmd() (*cobra.Command, error) {
	return c.newResourceCmd("role", true)
}

// CreateRoleBindingCmd creates a RoleBinding manifest generator command using the client's IO streams.
func (c *Client) CreateRoleBindingCmd() (*cobra.Command, error) {
	return c.newResourceCmd("rolebinding", true)
}

// CreateClusterRoleCmd creates a ClusterRole manifest generator command using the client's IO streams.
func (c *Client) CreateClusterRoleCmd() (*cobra.Command, error) {
	return c.newResourceCmd("clusterrole", false)
}

// CreateClusterRoleBindingCmd creates a ClusterRoleBinding manifest generator command using the client's IO streams.
func (c *Client) CreateClusterRoleBindingCmd() (*cobra.Command, error) {
	return c.newResourceCmd("clusterrolebinding", false)
}

// CreateQuotaCmd creates a ResourceQuota manifest generator command using the client's IO streams.
func (c *Client) CreateQuotaCmd() (*cobra.Command, error) {
	return c.newResourceCmd("quota", true)
}

// CreatePodDisruptionBudgetCmd creates a PodDisruptionBudget manifest generator command using the client's IO streams.
func (c *Client) CreatePodDisruptionBudgetCmd() (*cobra.Command, error) {
	return c.newResourceCmd("poddisruptionbudget", true)
}

// CreatePriorityClassCmd creates a PriorityClass manifest generator command using the client's IO streams.
func (c *Client) CreatePriorityClassCmd() (*cobra.Command, error) {
	return c.newResourceCmd("priorityclass", false)
}

// newResourceCmd creates a gen command that wraps kubectl create with forced --dry-run=client -o yaml.
func (c *Client) newResourceCmd(resourceType string, namespaced bool) (*cobra.Command, error) {
	tempCreateCmd := c.createCommandSafely("")

	// Find the subcommand for this resource type
	var resourceCmd *cobra.Command

	for _, subCmd := range tempCreateCmd.Commands() {
		if subCmd.Name() == resourceType {
			resourceCmd = subCmd

			break
		}
	}

	if resourceCmd == nil {
		return nil, fmt.Errorf("%w: %s", ErrResourceCommandNotFound, resourceType)
	}

	// Create a wrapper command
	wrapperCmd := &cobra.Command{
		Use:          resourceCmd.Use,
		Short:        resourceCmd.Short,
		Long:         resourceCmd.Long,
		Example:      resourceCmd.Example,
		Aliases:      resourceCmd.Aliases,
		SilenceUsage: true,
	}

	// Set default output to client streams for standalone usage
	// When added as subcommand to another command, this can be overridden by parent
	wrapperCmd.SetOut(c.ioStreams.Out)
	wrapperCmd.SetErr(c.ioStreams.ErrOut)

	if namespaced {
		wrapperCmd.PersistentFlags().
			StringP("namespace", "n", "", "Namespace for the generated resource")
	}

	// If the resource has subcommands (like secret/service), recursively copy them
	if len(resourceCmd.Commands()) > 0 {
		for _, subCmd := range resourceCmd.Commands() {
			subWrapper := c.createSubcommandWrapper(resourceType, subCmd)
			wrapperCmd.AddCommand(subWrapper)
		}
	} else {
		// Create our custom RunE that calls kubectl with forced flags
		wrapperCmd.RunE = func(cmd *cobra.Command, args []string) error {
			return c.executeResourceGen(resourceType, cmd, args)
		}

		// Copy all flags from the resource command
		wrapperCmd.Flags().AddFlagSet(resourceCmd.Flags())
	}

	return wrapperCmd, nil
}

// createSubcommandWrapper creates a wrapper for a subcommand (e.g., secret generic).
func (c *Client) createSubcommandWrapper(parentType string, subCmd *cobra.Command) *cobra.Command {
	wrapper := &cobra.Command{
		Use:          subCmd.Use,
		Short:        subCmd.Short,
		Long:         subCmd.Long,
		Example:      subCmd.Example,
		Aliases:      subCmd.Aliases,
		SilenceUsage: true,
	}

	// Don't set output here - subcommand wrappers inherit from parent command
	// This allows tests to call SetOut() on parent and have it propagate

	// Create RunE for the subcommand
	wrapper.RunE = func(cmd *cobra.Command, args []string) error {
		return c.executeSubcommandGen(parentType, subCmd.Name(), cmd, args)
	}

	// Copy all flags from the subcommand
	wrapper.Flags().AddFlagSet(subCmd.Flags())

	return wrapper
}

// createFreshClient creates a fresh client from the command's IO streams.
func (c *Client) createFreshClient(cmd *cobra.Command) *Client {
	return NewClient(genericiooptions.IOStreams{
		In:     cmd.InOrStdin(),
		Out:    cmd.OutOrStdout(),
		ErrOut: cmd.ErrOrStderr(),
	})
}

// prepareAndExecuteGen applies the generator flags before running the selected kubectl command.
func (c *Client) prepareAndExecuteGen(
	createCmd, targetCmd, wrapperCmd *cobra.Command,
	args []string,
) error {
	// Kubectl binds its factory's config flags to the create command, even
	// when the generator executes one of that command's descendants.
	if namespace := wrapperCmd.Flag("namespace"); namespace != nil && namespace.Changed {
		err := createCmd.Flags().Set(namespace.Name, namespace.Value.String())
		if err != nil {
			return fmt.Errorf("set generator namespace: %w", err)
		}
	}

	// Force --dry-run=client and -o yaml
	err := c.setForcedFlags(targetCmd)
	if err != nil {
		return err
	}

	// Ensure command output is captured by the wrapper command
	targetCmd.SetOut(wrapperCmd.OutOrStdout())
	targetCmd.SetErr(wrapperCmd.ErrOrStderr())

	// Copy user flags
	err = c.copyUserFlags(wrapperCmd, targetCmd)
	if err != nil {
		return err
	}

	// Execute
	return c.executeCommand(targetCmd, args)
}

// executeSubcommandGen executes kubectl create with subcommand and forced flags.
func (c *Client) executeSubcommandGen(
	parentType, subType string,
	cmd *cobra.Command,
	args []string,
) error {
	freshClient := c.createFreshClient(cmd)
	createCmd := freshClient.createCommandSafely("")

	// Find the parent resource command
	parentCmd := freshClient.findResourceCommand(createCmd, parentType)
	if parentCmd == nil {
		return fmt.Errorf("%w: %s", ErrResourceCommandNotFound, parentType)
	}

	// Find the subcommand
	freshSubCmd := freshClient.findResourceCommand(parentCmd, subType)
	if freshSubCmd == nil {
		return fmt.Errorf("%w: %s %s", ErrResourceCommandNotFound, parentType, subType)
	}

	return freshClient.prepareAndExecuteGen(createCmd, freshSubCmd, cmd, args)
}

// executeResourceGen executes kubectl create with forced --dry-run=client -o yaml flags.
func (c *Client) executeResourceGen(resourceType string, cmd *cobra.Command, args []string) error {
	freshClient := c.createFreshClient(cmd)
	createCmd := freshClient.createCommandSafely("")

	freshResourceCmd := freshClient.findResourceCommand(createCmd, resourceType)
	if freshResourceCmd == nil {
		return fmt.Errorf("%w: %s", ErrResourceCommandNotFound, resourceType)
	}

	return freshClient.prepareAndExecuteGen(createCmd, freshResourceCmd, cmd, args)
}

// findResourceCommand finds a kubectl create subcommand by resource type name.
func (c *Client) findResourceCommand(createCmd *cobra.Command, resourceType string) *cobra.Command {
	for _, subCmd := range createCmd.Commands() {
		if subCmd.Name() == resourceType {
			return subCmd
		}
	}

	return nil
}

// createCommandSafely wraps CreateCreateCommand. The RLock inside
// CreateCreateCommand prevents data races with withSafeFatal's writes
// to kubectl's global fatalErrHandler.
func (c *Client) createCommandSafely(kubeconfig string) *cobra.Command {
	return c.CreateCreateCommand(kubeconfig)
}

// setForcedFlags sets the --dry-run=client and -o yaml flags.
func (c *Client) setForcedFlags(cmd *cobra.Command) error {
	err := cmd.Flags().Set("dry-run", "client")
	if err != nil {
		return fmt.Errorf("failed to set dry-run flag: %w", err)
	}

	err = cmd.Flags().Set("output", "yaml")
	if err != nil {
		return fmt.Errorf("failed to set output flag: %w", err)
	}

	return nil
}

// copyUserFlags copies user-provided flags from wrapper command to kubectl command.
func (c *Client) copyUserFlags(wrapperCmd, targetCmd *cobra.Command) error {
	var errs []error

	wrapperCmd.Flags().Visit(func(flag *pflag.Flag) {
		if flag.Name == "dry-run" || flag.Name == "output" {
			return
		}

		targetFlag := targetCmd.Flags().Lookup(flag.Name)
		if targetFlag != nil {
			err := c.copyFlagValue(flag, targetCmd)
			if err != nil {
				errs = append(errs, fmt.Errorf("failed to copy flag %s: %w", flag.Name, err))
			}
		}
	})

	if len(errs) > 0 {
		return fmt.Errorf("failed to copy flags: %w", errors.Join(errs...))
	}

	return nil
}

// copyFlagValue copies a flag value, handling slice flags specially.
func (c *Client) copyFlagValue(flag *pflag.Flag, targetCmd *cobra.Command) error {
	// For slice flags, we need to get the actual slice values
	if sliceVal, ok := flag.Value.(pflag.SliceValue); ok {
		strSlice := sliceVal.GetSlice()
		for _, v := range strSlice {
			err := targetCmd.Flags().Set(flag.Name, v)
			if err != nil {
				return fmt.Errorf("failed to set flag %s: %w", flag.Name, err)
			}
		}
	} else {
		// For non-slice flags, just copy the string value
		err := targetCmd.Flags().Set(flag.Name, flag.Value.String())
		if err != nil {
			return fmt.Errorf("failed to set flag %s: %w", flag.Name, err)
		}
	}

	return nil
}

// executeCommand executes the kubectl command's Run or RunE function safely.
// kubectl commands use Run with cmdutil.CheckErr which calls os.Exit on error.
// This method intercepts fatal errors via BehaviorOnFatal + panic/recover.
func (c *Client) executeCommand(cmd *cobra.Command, args []string) error {
	if cmd.RunE != nil {
		err := cmd.RunE(cmd, args)
		if err != nil {
			return fmt.Errorf("kubectl command execution failed: %w", err)
		}

		return nil
	}

	if cmd.Run != nil {
		return executeSafeRun(cmd, args)
	}

	return ErrNoRunFunction
}

// executeSafeRun wraps cmd.Run in withSafeFatal to catch os.Exit from
// kubectl's cmdutil.CheckErr. This is necessary because kubectl commands
// use Run (not RunE) with CheckErr which calls os.Exit on any error.
func executeSafeRun(cmd *cobra.Command, args []string) error {
	err := withSafeFatal(func() {
		cmd.Run(cmd, args)
	})
	if err != nil {
		return fmt.Errorf("kubectl command execution failed: %w", err)
	}

	return nil
}
