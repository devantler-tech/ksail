package cluster

import (
	"context"
	"fmt"
	"net/url"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfighook"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/spf13/cobra"
	"k8s.io/client-go/tools/clientcmd"
)

// floatingIPLookupTimeout bounds the lookup of the floating IP at the end of an update, and
// then the check that it answers.
const floatingIPLookupTimeout = 30 * time.Second

//nolint:gochecknoglobals // Offline endpoint tests control the interval between real probes.
var isAPIServerUnreachable = kubeconfighook.IsAPIServerUnreachable

// floatingIPReader is implemented by provisioners that can look up the floating IP of a
// cluster. The address is empty when the cluster has none.
type floatingIPReader interface {
	FloatingIPAddress(ctx context.Context, clusterName string) (string, error)
}

func usesFloatingIP(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.Provider == v1alpha1.ProviderHetzner &&
		clusterCfg.Spec.Provider.Hetzner.FloatingIPEnabled
}

// floatingIPOffline reports whether the Kubernetes API does not answer at the address the
// kubeconfig names, and that address is the floating IP of a Hetzner cluster. When ksail.yaml
// turns the floating IP off, only the cluster can tell whether it still has one (ksail#9236).
func floatingIPOffline(
	ctx context.Context,
	refresher clusterprovisioner.KubeconfigRefresher,
	clusterCfg *v1alpha1.Cluster,
	kubeconfigPath, clusterName string,
) bool {
	if clusterCfg.Spec.Cluster.Provider != v1alpha1.ProviderHetzner ||
		!isAPIServerUnreachable(
			ctx, kubeconfigPath, kubeContextFor(clusterCfg, clusterName),
		) {
		return false
	}

	if usesFloatingIP(clusterCfg) {
		return true
	}

	reader, ok := refresher.(floatingIPReader)
	if !ok {
		return false
	}

	ctx, cancel := context.WithTimeout(ctx, floatingIPLookupTimeout)
	defer cancel()

	// Without an answer the kubeconfig stays as it is. The update reports the problem itself.
	address, err := reader.FloatingIPAddress(ctx, clusterName)

	return err == nil && namesHost(kubeconfigEntryOf(clusterCfg, clusterName).server, address)
}

// kubeconfigEntry is the cluster entry of the saved kubeconfig that an update uses.
type kubeconfigEntry struct {
	path   string
	key    string
	server string
}

// savedKubeconfigEntry returns the entry of a cluster with a floating IP. It is empty for
// every other cluster and when the kubeconfig has no such entry.
func savedKubeconfigEntry(clusterCfg *v1alpha1.Cluster, clusterName string) kubeconfigEntry {
	if !usesFloatingIP(clusterCfg) {
		return kubeconfigEntry{}
	}

	return kubeconfigEntryOf(clusterCfg, clusterName)
}

// kubeconfigEntryOf returns the entry of a cluster in the saved kubeconfig. It is empty when
// the kubeconfig has no such entry.
func kubeconfigEntryOf(clusterCfg *v1alpha1.Cluster, clusterName string) kubeconfigEntry {
	path, err := kubeconfig.GetKubeconfigPathFromConfig(clusterCfg)
	if err != nil {
		return kubeconfigEntry{}
	}

	config, err := clientcmd.LoadFromFile(path)
	if err != nil {
		return kubeconfigEntry{}
	}

	kubeContext, found := config.Contexts[kubeContextFor(clusterCfg, clusterName)]
	if !found {
		return kubeconfigEntry{}
	}

	cluster, found := config.Clusters[kubeContext.Cluster]
	if !found {
		return kubeconfigEntry{}
	}

	return kubeconfigEntry{path: path, key: kubeContext.Cluster, server: cluster.Server}
}

// prepareProvisioner shares a private kubeconfig between the provisioner and drift checks
// when a Hetzner preview may refresh it or a Docker control plane needs a temporary route.
func (o *updateOrchestrator) prepareProvisioner() (clusterprovisioner.Provisioner, func(), error) {
	dockerRecovery := o.dockerRecoveryRequired()
	if !dockerRecovery &&
		(!o.dryRun || o.ctx.ClusterCfg.Spec.Cluster.Provider != v1alpha1.ProviderHetzner) {
		return createProvisionerKeepingFloatingIP(o.cmd, o.ctx, o.clusterName)
	}

	original := o.ctx

	path, remove, err := kubeconfig.NewDryRunCopy(original.ClusterCfg)
	if err != nil {
		return nil, nil, fmt.Errorf("prepare temporary kubeconfig: %w", err)
	}

	cleanup := func() {
		o.ctx = original
		o.persistentConnection = nil

		removeErr := remove()
		if removeErr != nil {
			notify.Warningf(o.cmd.ErrOrStderr(), "%v", removeErr)
		}
	}

	preview := *original
	preview.ClusterCfg = original.ClusterCfg.DeepCopy()
	preview.ClusterCfg.Spec.Cluster.Connection.Kubeconfig = path
	o.ctx = &preview
	o.persistentConnection = &original.ClusterCfg.Spec.Cluster.Connection

	provisioner, err := createAndVerifyProvisioner(o.cmd, o.ctx, o.clusterName, dockerRecovery)
	if err != nil {
		cleanup()

		return nil, nil, err
	}

	return provisioner, cleanup, nil
}

// createProvisionerKeepingFloatingIP is createAndVerifyProvisioner for an update. The
// caller runs restore when the update ends, whatever its outcome.
func createProvisionerKeepingFloatingIP(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) (clusterprovisioner.Provisioner, func(), error) {
	before := savedKubeconfigEntry(ctx.ClusterCfg, clusterName)

	provisioner, err := createAndVerifyProvisioner(cmd, ctx, clusterName, false)
	if err != nil {
		return nil, nil, err
	}

	moved := savedKubeconfigEntry(ctx.ClusterCfg, clusterName)

	return provisioner, func() {
		restoreFloatingIPServer(cmd, provisioner, ctx.ClusterCfg, clusterName, before, moved)
	}, nil
}

// restoreFloatingIPServer puts the floating IP back as the server of the saved kubeconfig
// after an update that went through a node because that address was offline. The node may be
// replaced one day, and the kubeconfig would then name an address that is gone. before is
// the entry as it was before the update, moved the one the update worked with.
//
// It does so even when the floating IP still does not answer: the next update then goes
// through a node again, but nothing would replace a node address later. It leaves the file
// alone when the update saved another server, and when the address it had before is not the
// cluster's floating IP: that one is no better than the node. An update that turns the
// floating IP off leaves the node in place.
func restoreFloatingIPServer(
	cmd *cobra.Command,
	provisioner clusterprovisioner.Provisioner,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	before, moved kubeconfigEntry,
) {
	if before.server == "" || moved.server == before.server ||
		savedKubeconfigEntry(clusterCfg, clusterName) != moved {
		return
	}

	reader, ok := provisioner.(floatingIPReader)
	if !ok {
		return
	}

	// A cancelled update has to clean up after itself too.
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(cmd.Context()), floatingIPLookupTimeout,
	)
	defer cancel()

	address, err := reader.FloatingIPAddress(ctx, clusterName)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"the kubeconfig still names a control-plane node: %v", err)

		return
	}

	// The lookup takes a while, and another program may have saved a server since.
	if !namesHost(before.server, address) ||
		savedKubeconfigEntry(clusterCfg, clusterName) != moved {
		return
	}

	err = k8s.ModifyKubeconfigCluster(moved.path, moved.key, before.server)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"the kubeconfig still names a control-plane node: %v", err)

		return
	}

	reportRestoredFloatingIP(cmd, clusterCfg, clusterName, address, moved)
}

// namesHost reports whether server is a URL with the given host. No server names an empty
// host.
func namesHost(server, host string) bool {
	parsed, err := url.Parse(server)

	return err == nil && host != "" && parsed.Hostname() == host
}

// reportRestoredFloatingIP says that the kubeconfig names the floating IP again. While that
// address does not answer, kubectl fails, so it names the node the update went through.
func reportRestoredFloatingIP(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	clusterName, address string,
	moved kubeconfigEntry,
) {
	// A slow lookup must not use up the time of this check: it would then find no problem.
	ctx, cancel := context.WithTimeout(
		context.WithoutCancel(cmd.Context()), floatingIPLookupTimeout,
	)
	defer cancel()

	if isAPIServerUnreachable(
		ctx, moved.path, kubeContextFor(clusterCfg, clusterName),
	) {
		notify.Warningf(cmd.ErrOrStderr(),
			"the kubeconfig names the floating IP %s again, which still does not answer. "+
				"Until it does, run kubectl with --server %s", address, moved.server)

		return
	}

	notify.Infof(cmd.ErrOrStderr(), "The kubeconfig names the floating IP %s again", address)
}
