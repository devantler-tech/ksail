package cluster

import (
	"errors"
	"net"
	"net/url"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/clusterdiscovery"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/spf13/cobra"
)

// deleteWithoutNodes handles a cluster that the guard refused because Docker does not list it. A KSail
// cluster whose nodes were removed looks like somebody else's: only its kubeconfig context is left
// (#9333). The registries that KSail labelled for it tell the two apart. Without them, or without a
// local context that KSail names, the refusal stands. It never calls a provisioner.
func deleteWithoutNodes(
	cmd *cobra.Command,
	flags *deleteFlags,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
	refusal error,
) error {
	if !errors.Is(refusal, ErrUnmanagedCluster) ||
		resolved.Provider != v1alpha1.ProviderDocker ||
		len(localContextsOf(resolved)) == 0 {
		return refusal
	}

	_, _, clusterInfo := detectDeleteClusterInfo(cmd, resolved)

	leftovers := registriesLabelledFor(
		resolved, discoverDockerRegistries(cmd, resolved, clusterInfo),
	)
	if len(leftovers) == 0 {
		return refusal
	}

	discovered := &mirrorregistry.DiscoveredRegistries{Registries: leftovers}

	err := confirmAndReverifyDeleteTarget(cmd, flags, resolved, discovered, false)
	if err != nil {
		return err
	}

	err = removeLeftoverRegistries(cmd, tmr, resolved, flags.storage, discovered)
	if err != nil {
		return err
	}

	removeLeftoverContexts(cmd, resolved)

	return nil
}

// localContextsOf returns the contexts that KSail names after the cluster and that lead to this
// computer. A cluster elsewhere can have the same context name, and its entry must stay.
func localContextsOf(resolved *lifecycle.ResolvedClusterInfo) []string {
	config := clusterdiscovery.LoadKubeconfig(resolved.KubeconfigPath)
	if config == nil {
		return nil
	}

	var names []string

	for contextName, entry := range config.Contexts {
		_, clusterName, known := clusterdetector.StripContextPrefix(contextName)
		if !known || clusterName != resolved.ClusterName {
			continue
		}

		server := config.Clusters[entry.Cluster]
		if server != nil && leadsToThisComputer(server.Server) {
			names = append(names, contextName)
		}
	}

	return names
}

// leadsToThisComputer reports whether the address of an API server is a local one. K3d uses 0.0.0.0.
func leadsToThisComputer(server string) bool {
	address, err := url.Parse(server)
	if err != nil {
		return false
	}

	host := address.Hostname()
	ip := net.ParseIP(host)

	return host == "localhost" || (ip != nil && (ip.IsLoopback() || ip.IsUnspecified()))
}

// removeLeftoverContexts removes the kubeconfig entries of a cluster that no longer exists. A failure
// is a warning: the registries are gone by then, and the entry can be removed by hand.
func removeLeftoverContexts(cmd *cobra.Command, resolved *lifecycle.ResolvedClusterInfo) {
	config := clusterdiscovery.LoadKubeconfig(resolved.KubeconfigPath)
	if config == nil {
		return
	}

	for _, contextName := range localContextsOf(resolved) {
		entry := config.Contexts[contextName]

		err := k8s.CleanupKubeconfig(
			resolved.KubeconfigPath, entry.Cluster, contextName, entry.AuthInfo, cmd.OutOrStdout(),
		)
		if err != nil {
			notify.Warningf(
				cmd.OutOrStderr(), "failed to remove context '%s' from the kubeconfig: %v",
				contextName, err,
			)
		}
	}
}
