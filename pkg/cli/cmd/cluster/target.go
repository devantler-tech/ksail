package cluster

import (
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// resolveTarget resolves the kubeconfig path AND context for backup/restore.
//
//   - When nameFlag is empty (the existing behavior), it returns the config-derived
//     kubeconfig path via GetKubeconfigPathSilently and an empty context, so
//     backup/restore operate on the kubeconfig's current-context.
//   - When nameFlag is set, it resolves the targeted cluster's kubeconfig path AND
//     its actual kubeconfig context (via the same prefix-matching resolver `cluster
//     switch` uses), so the operation targets that specific cluster rather than
//     silently acting on whatever current-context happens to be — critical for
//     restore, which would otherwise write into the wrong cluster.
//
// Only a context of exactly that cluster is accepted.
//
// A missing path is reported as ErrKubeconfigNotFound, and a name that matches no
// (or multiple) contexts as ErrContextNotFound/ErrAmbiguousCluster, so callers
// fail fast rather than backing up or restoring the wrong (or no) cluster.
func resolveTarget(cmd *cobra.Command, nameFlag string) (string, string, error) {
	if nameFlag == "" {
		path := kubeconfig.GetKubeconfigPathSilently(cmd)
		if path == "" {
			return "", "", ErrKubeconfigNotFound
		}

		return path, "", nil
	}

	resolved, err := lifecycle.ResolveClusterInfo(cmd, nameFlag, "", "")
	if err != nil {
		return "", "", fmt.Errorf("resolve cluster info: %w", err)
	}

	if resolved.KubeconfigPath == "" {
		return "", "", ErrKubeconfigNotFound
	}

	config, err := clientcmd.LoadFromFile(resolved.KubeconfigPath)
	if err != nil {
		return "", "", fmt.Errorf("load kubeconfig %q: %w", resolved.KubeconfigPath, err)
	}

	kubeContext, err := resolveNamedContext(config, resolved.ClusterName)
	if err != nil {
		return "", "", err
	}

	return resolved.KubeconfigPath, kubeContext, nil
}

// resolveNamedContext finds the context of exactly this cluster. resolveContextName also accepts a context
// that only contains the name, such as prod-dev-eu for dev, which could restore into another cluster.
func resolveNamedContext(config *clientcmdapi.Config, clusterName string) (string, error) {
	if strings.HasSuffix(clusterName, unmanagedMarker) {
		return resolveContextName(config, clusterName)
	}

	for _, name := range []string{clusterName, stripParenthetical(clusterName)} {
		var matches []string

		for contextName := range config.Contexts {
			if clusterdetector.NamesCluster(contextName, name) {
				matches = append(matches, contextName)
			}
		}

		if len(matches) > 0 {
			return resolveContextMatches(config, clusterName, matches)
		}
	}

	closest, err := resolveContextName(config, clusterName)
	if err != nil {
		return "", err
	}

	return "", fmt.Errorf(
		"%w: %s (to use the context %s, pass its full name)",
		ErrContextNotFound,
		clusterName,
		closest,
	)
}
