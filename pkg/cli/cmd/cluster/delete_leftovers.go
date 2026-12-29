package cluster

import (
	"context"
	"errors"
	"net"
	"net/url"
	"time"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/clusterdiscovery"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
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
	if !errors.Is(refusal, ErrUnmanagedCluster) || resolved.Provider != v1alpha1.ProviderDocker {
		return refusal
	}

	kubeconfigPath, err := fsutil.EvalCanonicalPath(resolved.KubeconfigPath)
	if err != nil ||
		len(localContextsOf(cmd.Context(), kubeconfigPath, resolved.ClusterName)) == 0 {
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

	err = confirmAndReverifyDeleteTarget(cmd, flags, resolved, discovered, false)
	if err != nil {
		return err
	}

	err = removeLeftoverRegistries(cmd, tmr, resolved, flags.storage, discovered)
	if err != nil {
		return err
	}

	removeLeftoverContexts(cmd, kubeconfigPath, resolved.ClusterName)
	removeLeftoverState(cmd, resolved)

	return nil
}

// localContextsOf returns the contexts that KSail writes for a Docker cluster with this name, that lead
// to this computer and that nothing answers for. A cluster elsewhere, or one that runs inside another
// Kubernetes cluster behind a forwarded port, can have the same name, and its entry must stay.
func localContextsOf(ctx context.Context, kubeconfigPath, clusterName string) []string {
	config := clusterdiscovery.LoadKubeconfig(kubeconfigPath)
	if config == nil {
		return nil
	}

	var names []string

	for contextName, entry := range config.Contexts {
		distribution, _, known := clusterdetector.StripContextPrefix(contextName)
		if !known || contextName != distribution.ContextName(clusterName) {
			continue
		}

		server := config.Clusters[entry.Cluster]
		if server != nil && leadsToThisComputer(server.Server) && !answers(ctx, server.Server) {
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

// answers reports whether something listens at the address of an API server. The nodes of a cluster that
// is gone no longer do.
func answers(ctx context.Context, server string) bool {
	address, err := url.Parse(server)
	if err != nil {
		return false
	}

	dialer := net.Dialer{Timeout: time.Second}

	connection, err := dialer.DialContext(ctx, "tcp", address.Host)
	if err != nil {
		return false
	}

	_ = connection.Close()

	return true
}

// removeLeftoverContexts removes the contexts of a cluster that no longer exists. Cluster and user
// entries that another context still uses stay. A failure is a warning: the registries are gone by then,
// and the context can be removed by hand.
func removeLeftoverContexts(cmd *cobra.Command, kubeconfigPath, clusterName string) {
	for _, contextName := range localContextsOf(cmd.Context(), kubeconfigPath, clusterName) {
		_, err := k8s.ForgetContext(cmd.Context(), kubeconfigPath, contextName)
		if err != nil {
			notify.Warningf(
				cmd.OutOrStderr(), "failed to remove context '%s' from the kubeconfig: %v",
				contextName, err,
			)

			continue
		}

		notify.Infof(cmd.OutOrStdout(), "removed context '%s' from the kubeconfig", contextName)
	}
}

// removeLeftoverState removes what KSail saved about a cluster that no longer exists. A new cluster with
// the same name would otherwise be compared with it.
//
// It keeps the state when a cluster with that name may still exist: one on another provider, one of
// another kind in Docker, or any when Docker cannot tell. EKS state is bound to a region and an account,
// and the EKS delete looks after it.
func removeLeftoverState(cmd *cobra.Command, resolved *lifecycle.ResolvedClusterInfo) {
	if resolved.Provider == v1alpha1.ProviderAWS {
		return
	}

	removed, err := state.DeleteMissingClusterState(
		resolved.ClusterName,
		func(saved *v1alpha1.ClusterSpec) bool {
			provider := saved.Provider
			if provider == "" {
				provider = v1alpha1.ProviderDocker
			}

			if provider != resolved.Provider {
				return false
			}

			if provider != v1alpha1.ProviderDocker {
				return true
			}

			existing, complete := listDockerClustersFunc(cmd.Context())
			_, exists := existing[resolved.ClusterName]

			return complete && !exists
		},
	)
	if err != nil {
		notify.Warningf(cmd.OutOrStdout(), "failed to clean up cluster state: %v", err)

		return
	}

	if removed {
		notify.Infof(
			cmd.OutOrStdout(),
			"cluster '%s' does not exist, so its saved state was removed",
			resolved.ClusterName,
		)
	}
}
