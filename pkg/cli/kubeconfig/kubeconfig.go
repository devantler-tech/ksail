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
// A config loaded by the config manager already follows the documented order: --kubeconfig, KUBECONFIG,
// the config file, then the default. A config without a path gets KUBECONFIG, then the default.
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

// GetKubeconfigPathSilently attempts to load the KSail config and extract the kubeconfig path
// without producing any output. All config loading output is suppressed using io.Discard.
//
// When cmd is non-nil, the --config persistent flag is honored so that an explicit
// config file is used instead of auto-discovery.
//
// This function intentionally avoids NewCommandConfigManager (which calls AddFlagsFromFields)
// to prevent "flag redefined" panics on commands that already define flags like --kubeconfig.
// Instead, it resolves the --config flag value directly and passes it to NewConfigManager.
//
// If config loading fails for any reason, this function returns the active kubeconfig path
// (KUBECONFIG, else ~/.kube/config)
// rather than propagating the error. This makes it suitable for scenarios where a best-effort
// path is acceptable.
func GetKubeconfigPathSilently(cmd *cobra.Command) string {
	cfgManager := NewSilentConfigManager(cmd)

	kubeconfigPath, err := getKubeconfigPath(cfgManager)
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
// This is an internal helper function used by GetKubeconfigPathSilently.
// It creates a minimal timer for config loading and delegates to GetKubeconfigPathFromConfig
// for path extraction and expansion.
func getKubeconfigPath(cfgManager *ksailconfigmanager.ConfigManager) (string, error) {
	// Create a minimal timer for config loading
	tmr := timer.New()
	tmr.Start()

	clusterCfg, err := cfgManager.Load(configmanager.LoadOptions{
		Timer:                  tmr,
		Silent:                 true,
		SkipDistributionConfig: true,
	})
	if err != nil {
		return "", fmt.Errorf("failed to load cluster configuration: %w", err)
	}

	return GetKubeconfigPathFromConfig(clusterCfg)
}
