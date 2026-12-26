package kubeconfig

import (
	"fmt"
	"io"
	"strings"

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

// GetKubeconfigPath returns the kubeconfig a command works on. When cmd is non-nil, its --config flag
// is honored, and keys in ksail.yaml that KSail ignores are reported on its error output: a misspelled
// kubeconfig or context would otherwise send the command to another cluster without a word.
//
// It fails when a ksail.yaml is there but cannot be loaded. The file may name another kubeconfig, so
// carrying on with KUBECONFIG or ~/.kube/config could reach the wrong cluster. A file that loads but
// is not valid is fine here: only the path matters. Without a ksail.yaml it returns the active
// kubeconfig.
func GetKubeconfigPath(cmd *cobra.Command) (string, error) {
	kubeconfigPath, _, err := GetTarget(cmd)

	return kubeconfigPath, err
}

// GetTarget is GetKubeconfigPath for a command that works on one cluster. It also returns the context
// that ksail.yaml names, which the command must use: the context selected in the kubeconfig may be
// another cluster. The context is empty when ksail.yaml names none, and the selected one applies.
func GetTarget(cmd *cobra.Command) (string, string, error) {
	cfgManager := NewSilentConfigManager(cmd)

	kubeconfigPath, kubeContext, err := getTarget(cfgManager)
	if err != nil {
		return "", "", err
	}

	if cmd != nil {
		cfgManager.WarnUnknownKeys(cmd)
	}

	return kubeconfigPath, kubeContext, nil
}

// GetKubeconfigPathSilently is GetKubeconfigPath for help texts and shell completion, which run no
// command against a cluster. It prints nothing, and when the config cannot be loaded, it returns the
// active kubeconfig (KUBECONFIG, else ~/.kube/config) instead of an error.
//
// Like GetKubeconfigPath, it avoids NewCommandConfigManager, whose AddFlagsFromFields panics with
// "flag redefined" on commands that already define --kubeconfig.
func GetKubeconfigPathSilently(cmd *cobra.Command) string {
	kubeconfigPath, _, err := getTarget(NewSilentConfigManager(cmd))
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

// getTarget loads the KSail configuration using the provided manager and returns the kubeconfig
// path, expanded, and the context that the configuration names.
func getTarget(cfgManager *ksailconfigmanager.ConfigManager) (string, string, error) {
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
		return "", "", fmt.Errorf("failed to load cluster configuration: %w", err)
	}

	kubeconfigPath, err := GetKubeconfigPathFromConfig(clusterCfg)
	if err != nil {
		return "", "", err
	}

	return kubeconfigPath, strings.TrimSpace(clusterCfg.Spec.Cluster.Connection.Context), nil
}
