package workload

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer"
	"github.com/spf13/cobra"
)

// ErrUnknownOutputFormat is returned when an unrecognized output format is specified.
var ErrUnknownOutputFormat = errors.New("unknown output format")

const imagesCmdLong = `List container images required by the configured cluster components.

The image list is derived from the ksail.yaml configuration and includes
images for all enabled components (GitOps engine, CNI, policy engine, etc.).

This command is useful for:
  - Pre-pulling images before cluster creation
  - Creating offline image archives
  - Understanding infrastructure image requirements
  - CI/CD caching strategies

Output formats:
  - plain: One image per line (default, suitable for scripting)
  - json: JSON array of image strings

Examples:
  # List all images for current ksail.yaml config
  ksail workload images

  # List images as JSON array
  ksail workload images --output=json

  # Pipe to docker pull
  ksail workload images | xargs -n1 docker pull

  # Save to file for CI caching
  ksail workload images > required-images.txt`

// NewImagesCmd creates the command to list required container images.
func NewImagesCmd() *cobra.Command {
	var outputFormat string

	cmd := &cobra.Command{
		Use:          "images",
		Short:        "List container images required by cluster components",
		Long:         imagesCmdLong,
		Args:         cobra.NoArgs,
		SilenceUsage: true,
	}

	// Create config manager with full field selectors to detect all components
	cfgManager := createImagesConfigManager(cmd)

	cmd.Flags().StringVarP(&outputFormat, "output", "o", "plain",
		"Output format: plain, json")

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		return runImagesCommand(cmd, cfgManager, outputFormat)
	}

	return cmd
}

// createImagesConfigManager creates a config manager for the images command.
// It needs to load the full cluster config to understand which components are enabled.
func createImagesConfigManager(cmd *cobra.Command) *configmanager.ConfigManager {
	fieldSelectors := []configmanager.FieldSelector[v1alpha1.Cluster]{
		configmanager.DefaultDistributionFieldSelector(),
		configmanager.DefaultProviderFieldSelector(),
		configmanager.DefaultCNIFieldSelector(),
		configmanager.DefaultCSIFieldSelector(),
		configmanager.DefaultMetricsServerFieldSelector(),
		configmanager.DefaultLoadBalancerFieldSelector(),
		configmanager.DefaultCertManagerFieldSelector(),
		configmanager.DefaultPolicyEngineFieldSelector(),
		configmanager.DefaultGitOpsEngineFieldSelector(),
	}

	return configmanager.NewCommandConfigManager(cmd, fieldSelectors)
}

// loadConfigSilently loads the config for a command whose output can be read by a script. The load prints
// nothing, and keys that KSail does not know are reported on the error output.
func loadConfigSilently(
	cmd *cobra.Command,
	cfgManager *configmanager.ConfigManager,
) (*v1alpha1.Cluster, error) {
	clusterCfg, err := cfgManager.Load(configmanagerinterface.LoadOptions{
		Silent:                 true,
		SkipValidation:         true,
		SkipTalosMachineConfig: true,
	})
	if err != nil {
		return nil, fmt.Errorf("load config: %w", err)
	}

	cfgManager.WarnUnknownKeys(cmd)

	return clusterCfg, nil
}

func runImagesCommand(
	cmd *cobra.Command,
	cfgManager *configmanager.ConfigManager,
	outputFormat string,
) error {
	var writeImages func(*cobra.Command, []string) error

	switch strings.ToLower(outputFormat) {
	case "json":
		writeImages = outputJSON
	case "plain", "":
		writeImages = outputPlain
	default:
		return fmt.Errorf("%w: %s (valid: plain, json)", ErrUnknownOutputFormat, outputFormat)
	}

	clusterCfg, err := loadConfigSilently(cmd, cfgManager)
	if err != nil {
		return err
	}

	// Create Helm client for dynamic image extraction from Helm charts
	// Uses template-only client that doesn't require kubeconfig
	helmClient, err := helm.NewTemplateOnlyClient()
	if err != nil {
		return fmt.Errorf("create helm client: %w", err)
	}

	// Use Factory to get images dynamically from Helm charts
	var factoryOpts []installer.Option

	// The AWS Load Balancer Controller installer requires the EKS cluster
	// name; Load cached the parsed eksctl metadata on the config manager.
	if cfgManager.DistributionConfig != nil && cfgManager.DistributionConfig.EKS != nil {
		factoryOpts = append(
			factoryOpts,
			installer.WithEKSClusterName(cfgManager.DistributionConfig.EKS.Name),
		)
	}

	factory := installer.NewFactory(
		helmClient,
		nil, // dockerClient not needed for image extraction
		"",  // kubeconfig not needed for image extraction
		"",  // kubecontext not needed for image extraction
		0,
		clusterCfg.Spec.Cluster.Distribution,
		factoryOpts...,
	)

	images, err := factory.GetImagesForCluster(cmd.Context(), clusterCfg)
	if err != nil {
		return fmt.Errorf("extract images from installers: %w", err)
	}

	// Sort and deduplicate for consistent, stable output
	slices.Sort(images)
	images = slices.Compact(images)

	return writeImages(cmd, images)
}

func outputPlain(cmd *cobra.Command, images []string) error {
	if len(images) == 0 {
		// Write warning to stderr to keep stdout clean for scripting (e.g., xargs docker pull)
		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: "no images required for current configuration",
			Writer:  cmd.ErrOrStderr(),
		})

		return nil
	}

	for _, img := range images {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), img)
		if err != nil {
			return fmt.Errorf("write image to stdout: %w", err)
		}
	}

	return nil
}

func outputJSON(cmd *cobra.Command, images []string) error {
	data, err := json.Marshal(images)
	if err != nil {
		return fmt.Errorf("marshal images to JSON: %w", err)
	}

	_, err = fmt.Fprintln(cmd.OutOrStdout(), string(data))
	if err != nil {
		return fmt.Errorf("write JSON to stdout: %w", err)
	}

	return nil
}
