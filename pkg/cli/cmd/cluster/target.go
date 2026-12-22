package cluster

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

// errEmptyName stops a script whose variable is not set, which would otherwise act on the active cluster.
var errEmptyName = errors.New("--name is empty; leave it out to use the active cluster")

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
	if cmd.Flags().Changed("name") && strings.TrimSpace(nameFlag) == "" {
		return "", "", errEmptyName
	}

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

	for _, name := range []string{clusterName, withoutDistribution(clusterName)} {
		var matches []string

		for contextName := range config.Contexts {
			if clusterdetector.NamesCluster(contextName, name) {
				matches = append(matches, contextName)
			}
		}

		switch len(matches) {
		case 0:
		case 1:
			return matches[0], nil
		default:
			slices.Sort(matches)

			return "", fmt.Errorf(
				"%w: '%s' is the name of several contexts: %s (%s)",
				ErrAmbiguousCluster,
				clusterName,
				strings.Join(matches, ", "),
				howToChoose(clusterName, matches),
			)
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

// howToChoose tells how to name one of several contexts. The name itself is also the full name of one
// of them when that context is not from KSail, so it needs the mark that the list shows.
func howToChoose(clusterName string, matches []string) string {
	hint := "pass the full name of one"
	if slices.Contains(matches, clusterName) {
		hint += fmt.Sprintf(", or '%s%s' for %s", clusterName, unmanagedMarker, clusterName)
	}

	return hint
}

// withoutDistribution removes the distribution that the cluster list shows behind a name, such as
// " (Vanilla)". Other text in parentheses belongs to the name.
func withoutDistribution(clusterName string) string {
	for _, distribution := range v1alpha1.ValidDistributions() {
		if name, found := strings.CutSuffix(clusterName, " ("+distribution.String()+")"); found {
			return name
		}
	}

	return clusterName
}
