package k3dprovisioner

import (
	"context"
	"fmt"
	"io"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	k3dclient "github.com/k3d-io/k3d/v5/pkg/client"
	k3dlogger "github.com/k3d-io/k3d/v5/pkg/logger"
	"github.com/k3d-io/k3d/v5/pkg/runtimes"
	k3dtypes "github.com/k3d-io/k3d/v5/pkg/types"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
)

// k3d itself only knows the default kubeconfig: create adds the cluster there and makes it
// the current context, and delete makes any remaining context the current one. KSail
// therefore keeps k3d away from kubeconfig files and maintains the configured one itself.

// fetchKubeconfig reads the access for a running cluster from its server node.
func fetchKubeconfig(ctx context.Context, clusterName string) ([]byte, error) {
	config, err := k3dclient.KubeconfigGet(
		ctx, runtimes.SelectedRuntime, &k3dtypes.Cluster{Name: clusterName},
	)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig from cluster %q: %w", clusterName, err)
	}

	data, err := clientcmd.Write(*config)
	if err != nil {
		return nil, fmt.Errorf("serialize kubeconfig of cluster %q: %w", clusterName, err)
	}

	return data, nil
}

// writeKubeconfig adds the cluster to the configured kubeconfig and makes it the current
// context there.
func (k *Provisioner) writeKubeconfig(ctx context.Context, clusterName string) error {
	path, err := k8s.ResolveKubeconfigPath(k.kubeconfig)
	if err != nil {
		return fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	data, err := k.fetchKubeconfig(ctx, clusterName)
	if err != nil {
		return err
	}

	err = k8s.MergeKubeconfig(path, data)
	if err != nil {
		return fmt.Errorf("write kubeconfig %q: %w", path, err)
	}

	return nil
}

// removeFromKubeconfigs removes the cluster from the configured kubeconfig, and from the
// default one, where KSail 7.224 and older always put it. A file without the cluster is not
// written. If the cluster was the current context, no context is current afterwards.
//
// The cluster is already deleted at this point, so a file that cannot be cleaned up is only
// reported: an error would make callers skip the rest of their own clean-up.
func (k *Provisioner) removeFromKubeconfigs(clusterName string) {
	name := k3dtypes.DefaultObjectNamePrefix + "-" + clusterName

	for _, configured := range []string{k.kubeconfig, ""} {
		path, err := k8s.ResolveKubeconfigPath(configured)
		if err == nil {
			err = k8s.CleanupKubeconfig(path, name, name, "admin@"+name, io.Discard)
		}

		if err != nil {
			k3dlogger.Log().
				Warnf("cluster %q could not be removed from a kubeconfig: %v", clusterName, err)
		}
	}
}

// newDeleteCommand is k3d's delete command without its changes to kubeconfig files, which
// k3d has no option for: it edits the default file, and removes the separate file that its
// own "kubeconfig write" makes, which KSail never uses.
func newDeleteCommand() *cobra.Command {
	return &cobra.Command{
		Use:  "delete NAME",
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cluster, err := k3dclient.ClusterGet(
				cmd.Context(), runtimes.SelectedRuntime, &k3dtypes.Cluster{Name: args[0]},
			)
			if err != nil {
				return fmt.Errorf("get cluster %q: %w", args[0], err)
			}

			err = k3dclient.ClusterDelete(
				cmd.Context(), runtimes.SelectedRuntime, cluster, k3dtypes.ClusterDeleteOpts{},
			)
			if err != nil {
				return fmt.Errorf("delete cluster %q: %w", args[0], err)
			}

			return nil
		},
	}
}
