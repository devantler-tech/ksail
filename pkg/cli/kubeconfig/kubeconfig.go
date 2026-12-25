package kubeconfig

import (
	"fmt"
	"io"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/spf13/cobra"
)

// GetKubeconfigPathFromConfig extracts and expands the kubeconfig path from a loaded cluster config.
// A config loaded by the config manager already follows the documented order: --kubeconfig, the
// config file, KUBECONFIG, then the default. A config without a path gets KUBECONFIG, then the default.
//
// The function always expands tilde (~) characters in the path to the user's home directory,
// regardless of whether the path came from the config or is the default.
//
// Returns an error if path expansion fails.
func GetKubeconfigPathFromConfig(cfg *v1alpha1.Cluster) (string, error) {
	kubeconfigPath, err := k8s.ResolveKubeconfigPath(cfg.Spec.Cluster.Connection.Kubeconfig)
	if err != nil {
		return "", fmt.Errorf("failed to resolve kubeconfig path: %w", err)
	}

	return kubeconfigPath, nil
}

// GetKubeconfigPath returns the kubeconfig a command works on, without printing anything. When cmd is
// non-nil, its --config flag is honored.
//
// It fails when a ksail.yaml is there but cannot be loaded. The file may name another kubeconfig, so
// carrying on with KUBECONFIG or ~/.kube/config could reach the wrong cluster. A file that loads but
// is not valid is fine here: only the path matters. Without a ksail.yaml it returns the active
// kubeconfig.
func GetKubeconfigPath(cmd *cobra.Command) (string, error) {
	return getKubeconfigPath(NewSilentConfigManager(cmd))
}

// GetKubeconfigPathSilently is GetKubeconfigPath for help texts and shell completion, which run no
// command against a cluster: when the config cannot be loaded, it returns the active kubeconfig
// (KUBECONFIG, else ~/.kube/config) instead of an error.
//
// Like GetKubeconfigPath, it avoids NewCommandConfigManager, whose AddFlagsFromFields panics with
// "flag redefined" on commands that already define --kubeconfig.
func GetKubeconfigPathSilently(cmd *cobra.Command) string {
	kubeconfigPath, err := GetKubeconfigPath(cmd)
	if err != nil {
		// If we can't load config, use the active kubeconfig
		return k8s.ActiveKubeconfigPath()
	}

	return kubeconfigPath
}

// NewSilentConfigManager creates a config manager from the command's --config
// flag with all output suppressed via [io.Discard].
//
// This is a shared helper used by both [GetKubeconfigPathSilently] and the
// kubeconfighook package to avoid duplicating flag-resolution boilerplate.
func NewSilentConfigManager(cmd *cobra.Command) *ksailconfigmanager.ConfigManager {
	var configFile string

	if cmd != nil {
		cfgPath, err := flags.GetConfigPath(cmd)
		if err == nil {
			configFile = cfgPath
		}
	}

	return ksailconfigmanager.NewConfigManager(io.Discard, configFile)
}

// getKubeconfigPath loads the KSail configuration using the provided manager
// and extracts the kubeconfig path from the loaded cluster configuration.
//
// This is an internal helper function used by GetKubeconfigPath.
// It creates a minimal timer for config loading and delegates to GetKubeconfigPathFromConfig
// for path extraction and expansion.
func getKubeconfigPath(cfgManager *ksailconfigmanager.ConfigManager) (string, error) {
	// Create a minimal timer for config loading
	tmr := timer.New()
	tmr.Start()

	clusterCfg, err := cfgManager.Load(configmanager.LoadOptions{
		Timer:                  tmr,
		Silent:                 true,
		SkipValidation:         true,
		SkipDistributionConfig: true,
	})
	if err != nil {
		return "", fmt.Errorf("failed to load cluster configuration: %w", err)
	}

	return GetKubeconfigPathFromConfig(clusterCfg)
}
