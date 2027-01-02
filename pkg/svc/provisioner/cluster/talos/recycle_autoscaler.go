package talosprovisioner

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// autoscalerRolloutTimeout bounds the wait for the restarted cluster-autoscaler
// Deployment to become ready before recycling nodes. Recycling drains nodes, which
// can make pods pending and trigger a scale-up; waiting first ensures that scale-up
// is served by the autoscaler pod that already carries the refreshed snapshot and
// worker config — not the pre-restart pod still holding the old template.
const autoscalerRolloutTimeout = 5 * time.Minute

// recycleAutoscalerNodes drains and deletes the cluster-autoscaler-managed nodes so
// the autoscaler re-provisions any still-needed capacity from the refreshed Talos
// snapshot + worker config. It is the disruptive propagation path, reserved for
// changes that can only reach an already-booted node by replacing it with a fresh
// server: a new Talos boot image (snapshot/OS bump) or a wipe/recreate-class change.
// A reboot-required change (CNI/disk-quota) instead reboots the same servers in
// place via rollingRebootAutoscalerNodes, and config-only drift that Talos applies
// with NO_REBOOT goes through applyInPlaceToAutoscalerNodes — neither needs a fresh
// server. See autoscalerRecycleRequired / autoscalerRebootRequired for the gate.
//
// Why this is needed: `cluster update` upgrades only KSail-owned nodes in place
// (control planes + static workers, listed via the ksail.owned label). Autoscaler
// nodes carry the hcloud/node-group label instead, so the rolling Talos/Kubernetes
// upgrade never touches them; left alone they keep their old versions until organic
// scale-down. Refreshing the Secret only fixes *newly* provisioned nodes.
//
// The design mirrors the upstream Cluster Autoscaler model: the autoscaler owns node
// *creation*, so KSail does not provision replacements here — it removes the stale
// nodes gracefully (cordon + drain via the eviction API, honoring PodDisruption
// Budgets) and lets the autoscaler bring up fresh nodes from the new template on
// demand. Autoscaler nodes hold no etcd membership, but they can hold Longhorn volume
// copies, and deleting the server destroys those. waitForPoolServerStorage therefore
// stops the recycle, with the server left running, unless every volume keeps its full
// number of copies without it. A server of a pool that is no longer configured has no
// autoscaler to replace it, so it is reported on result and never drained or deleted
// (listAutoscalerServers).
//
// Only the servers with the old setup are replaced: their IDs are saved before the first
// deletion, so a later update continues where a failed one stopped (selectServersToRecycle).
func (p *Provisioner) recycleAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	recycle *autoscalerRecycle,
	result *clusterupdate.UpdateResult,
) error {
	return p.recycleAutoscalerNodesWithImageCheck(ctx, clusterName, nil, recycle, result)
}

// recycleAutoscalerImageNodes recycles only the servers of configured pools whose
// live boot image differs from the target, so a server a partial attempt already
// replaced survives the retry.
func (p *Provisioner) recycleAutoscalerImageNodes(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.recycleAutoscalerNodesWithImageCheck(ctx, clusterName,
		func(ctx context.Context, ip string) (bool, error) {
			if p.talosOpts == nil || p.talosOpts.Version == "" {
				return false, ErrSchematicRequiresVersion
			}

			return p.nodeImageMatchesTarget(ctx, ip, p.talosOpts.Version)
		}, nil, result)
}

func (p *Provisioner) recycleAutoscalerNodesWithImageCheck(
	ctx context.Context,
	clusterName string,
	imageMatches func(context.Context, string) (bool, error),
	recycle *autoscalerRecycle,
	result *clusterupdate.UpdateResult,
) error {
	clientset, ordered, err := p.autoscalerServersToReplace(
		ctx, clusterName, imageMatches, recycle, result,
	)
	if err != nil || len(ordered) == 0 {
		return err
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return err
	}

	storage, err := p.newDynamicClient(clusterName)
	if err != nil {
		return err
	}

	return p.recycleAutoscalerServers(ctx, clientset, storage, hzProvider, recycle, ordered)
}

// autoscalerServersToReplace returns the servers of configured pools that the mark lists or,
// without a recycle, those whose image differs.
func (p *Provisioner) autoscalerServersToReplace(
	ctx context.Context,
	clusterName string,
	imageMatches func(context.Context, string) (bool, error),
	recycle *autoscalerRecycle,
	result *clusterupdate.UpdateResult,
) (kubernetes.Interface, []*hcloud.Server, error) {
	clientset, servers, found, err := p.prepareAutoscalerNodeConvergence(
		ctx, clusterName, "  ⓘ No autoscaler nodes to recycle\n", result,
	)
	if err != nil {
		return nil, nil, err
	}

	if recycle == nil {
		if !found {
			return nil, nil, nil
		}

		servers, err = selectAutoscalerImageServers(ctx, servers, imageMatches)

		return clientset, servers, err
	}

	// Without servers the mark still has to become a list, or a mark that another update sets
	// from here on would look like the one this update worked through.
	if !found {
		clientset, err = p.newSecretKubeclient("autoscaler server replacement")
		if err != nil {
			return nil, nil, err
		}
	}

	servers, err = selectServersToRecycle(ctx, clientset, recycle,
		func() ([]*hcloud.Server, []*hcloud.Server, error) {
			configured, listErr := p.listAutoscalerServers(ctx, clusterName, result)
			if listErr != nil {
				return nil, nil, listErr
			}

			removedPools, listErr := p.listRemovedPoolServers(ctx, clusterName)

			return configured, removedPools, listErr
		})

	return clientset, servers, err
}

// Inspect every live image before authorizing a drain. A successful replacement
// from a partial attempt is already at the target and must survive the retry.
// Wipe/config recreation uses the ordinary path and still replaces every server.
func selectAutoscalerImageServers(
	ctx context.Context,
	servers []*hcloud.Server,
	imageMatches func(context.Context, string) (bool, error),
) ([]*hcloud.Server, error) {
	selected := make([]*hcloud.Server, 0, len(servers))
	for _, server := range sortServersByName(servers) {
		ip, err := hetznerNodeTalosAddress(server)
		if err != nil {
			return nil, fmt.Errorf("resolving address for %s: %w", server.Name, err)
		}

		matches, err := imageMatches(ctx, ip)
		if err != nil {
			return nil, fmt.Errorf("checking autoscaler image on %s: %w", server.Name, err)
		}

		if !matches {
			selected = append(selected, server)
		}
	}

	return selected, nil
}

// listAutoscalerServers returns the running autoscaler-managed servers of the
// cluster's configured pools, or nil when the node autoscaler is disabled. The
// recycle, rolling-reboot and in-place propagation paths all enumerate nodes this
// way, so the disabled-guard, the discovery and the unconfigured-pool guard live in
// one place.
//
// Discovery is cluster-wide rather than per configured pool: every server carrying
// the autoscaler's node-group label in the cluster's private network is found, so a
// pool removed from the configuration — including the last one — cannot hide its
// servers from the update. Each server of an unconfigured pool is reported on
// result and left out of the returned list (see excludeUnconfiguredPoolServers).
func (p *Provisioner) listAutoscalerServers(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) ([]*hcloud.Server, error) {
	if p.hetznerOpts == nil || !p.hetznerOpts.NodeAutoscalerEnabled {
		return nil, nil
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return nil, err
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("listing autoscaler nodes: %w", err)
	}

	return p.excludeUnconfiguredPoolServers(servers, result), nil
}

// listRemovedPoolServers returns the running servers of pools that are no longer
// configured, the ones excludeUnconfiguredPoolServers reports and leaves untouched.
func (p *Provisioner) listRemovedPoolServers(
	ctx context.Context,
	clusterName string,
) ([]*hcloud.Server, error) {
	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return nil, err
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("listing autoscaler nodes of removed pools: %w", err)
	}

	return slices.DeleteFunc(sortServersByName(servers), func(server *hcloud.Server) bool {
		pool := server.Labels[hetzner.LabelAutoscalerNodeGroup]
		_, poolErr := p.autoscalerNodePool(pool)

		return poolErr == nil || p.externallyManagedNodeGroup(pool)
	}), nil
}

// excludeUnconfiguredPoolServers returns the servers whose pool is still in
// spec.cluster.autoscaler.node.pools. A server of any other pool is reported as a
// failed change and left untouched, before anything drains, reboots, reconfigures or
// deletes it: KSail cannot rebuild the config it booted from, and the cluster
// autoscaler no longer manages it, so it would otherwise keep running unnoticed.
// The user resolves it by restoring the pool or by draining the node and deleting
// its server.
//
// A server of a node group the user declared in autoscalerNodePoolNames without a
// KSail pool belongs to an autoscaler they run themselves: it is left out of the
// result and is not reported.
func (p *Provisioner) excludeUnconfiguredPoolServers(
	servers []*hcloud.Server,
	result *clusterupdate.UpdateResult,
) []*hcloud.Server {
	configured := make([]*hcloud.Server, 0, len(servers))

	for _, server := range sortServersByName(servers) {
		if p.externallyManagedNodeGroup(server.Labels[hetzner.LabelAutoscalerNodeGroup]) {
			continue
		}

		_, poolErr := p.autoscalerNodePool(server.Labels[hetzner.LabelAutoscalerNodeGroup])
		if poolErr != nil {
			// An image roll lists the servers twice in one update (the selective
			// recycle, then the reboot or in-place step), so report each once.
			if recordFailedChangeOnce(result, RoleWorker, server.Name, fmt.Errorf(
				"%w; restore the pool, or drain the node and delete its server", poolErr,
			)) {
				_, _ = fmt.Fprintf(p.logWriter,
					"  ⚠ Autoscaler node %s is left untouched: %v\n", server.Name, poolErr)
			}

			continue
		}

		configured = append(configured, server)
	}

	return configured
}

// prepareAutoscalerNodeConvergence lists the cluster's autoscaler servers and, when
// any exist, creates a Kubernetes client and waits for the refreshed cluster-
// autoscaler rollout — so a scale-up a subsequent drain triggers is served by the
// autoscaler pod already carrying the new template, not the pre-restart one. It
// returns ok=false (after logging noneMsg) when there are no autoscaler nodes of a
// configured pool, so the caller no-ops. The returned servers are sorted by name for
// deterministic, one-at-a-time processing. Shared by the recycle and rolling-reboot
// paths.
func (p *Provisioner) prepareAutoscalerNodeConvergence(
	ctx context.Context,
	clusterName string,
	noneMsg string,
	result *clusterupdate.UpdateResult,
) (kubernetes.Interface, []*hcloud.Server, bool, error) {
	servers, err := p.listAutoscalerServers(ctx, clusterName, result)
	if err != nil {
		return nil, nil, false, err
	}

	if len(servers) == 0 {
		_, _ = fmt.Fprint(p.logWriter, noneMsg)

		return nil, nil, false, nil
	}

	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return nil, nil, false, err
	}

	rolloutErr := p.waitForAutoscalerRollout(ctx, clientset)
	if rolloutErr != nil {
		return nil, nil, false, rolloutErr
	}

	return clientset, sortServersByName(servers), true, nil
}

// applyInPlaceToAutoscalerNodes pushes the refreshed worker configuration to the
// running autoscaler nodes with a NO_REBOOT apply — the same non-disruptive path
// KSail-owned workers get for in-place changes. It is the counterpart to
// recycleAutoscalerNodes for config-only drift: because it never cordons or drains,
// a strict PodDisruptionBudget (e.g. a singleton with maxUnavailable: 0) can no
// longer stall the whole update the way a recycle's eviction loop can.
//
// Each node is reconciled independently via applyNodeConfig, which overlays the
// role-scoped worker patches onto the node's *running* config and gives the result
// its pool's autoscaler worker shape (buildDesiredConfigForNode) — keeping its
// server-name hostname, the autoscaled marker and pool labels/taints while still
// landing the new patch. A server of an unconfigured pool is reported as failed and
// left untouched (listAutoscalerServers). Per-node failures are recorded on result
// (surfacing as a failed update) rather than aborting the loop, so one unreachable
// node does not block the rest.
func (p *Provisioner) applyInPlaceToAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	servers, err := p.listAutoscalerServers(ctx, clusterName, result)
	if err != nil {
		return err
	}

	if len(servers) == 0 {
		_, _ = fmt.Fprintf(p.logWriter, "  ⓘ No autoscaler nodes to reconcile\n")

		return nil
	}

	_, _ = fmt.Fprintf(p.logWriter,
		"Applying refreshed config to %d autoscaler node(s) in place (no reboot)...\n",
		len(servers))

	// buildDesiredNodeConfig rebuilds each node's config from its running config +
	// the cluster PKI, which only a control-plane node carries; seed it from one
	// up front and reuse it for every node (see fetchSecretsSource / #4963).
	secretsSource := p.fetchSecretsSource(ctx, clusterName)

	for _, server := range sortServersByName(servers) {
		serverIP, addrErr := p.hetznerNodeAddress(server)
		if addrErr != nil {
			p.recordNodeConfigFailure(
				nodeWithRole{IP: server.Name, Role: RoleWorker}, result,
				fmt.Sprintf("resolve address: %v", addrErr),
			)

			continue
		}

		node, poolErr := p.autoscalerNode(server, serverIP)
		if poolErr != nil {
			p.recordNodeConfigFailure(
				nodeWithRole{IP: server.Name, Role: RoleWorker}, result, poolErr.Error(),
			)

			continue
		}

		err = p.applyNodeConfig(ctx, node, secretsSource, result)
		if err != nil {
			return err
		}
	}

	return nil
}

// recycleAutoscalerServers recycles the given autoscaler servers one at a time,
// reporting progress. It stops at the first failure so a partial run leaves the
// remaining nodes untouched rather than draining the whole pool on a transient error.
func (p *Provisioner) recycleAutoscalerServers(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	hzProvider *hetzner.Provider,
	recycle *autoscalerRecycle,
	ordered []*hcloud.Server,
) error {
	authorizeErr := p.authorizeServerReplacement(ctx, recycle, ordered...)
	if authorizeErr != nil {
		return authorizeErr
	}

	_, _ = fmt.Fprintf(p.logWriter,
		"Recycling %d autoscaler node(s) so they follow the new baseline...\n", len(ordered))

	recycled := map[string]bool{}

	for idx, server := range ordered {
		_, _ = fmt.Fprintf(p.logWriter,
			"  [%d/%d] Recycling autoscaler node %s...\n", idx+1, len(ordered), server.Name)

		recycleErr := p.drainAndDeleteHetznerWorker(
			ctx, clientset, storage, hzProvider, recycle, server, recycled,
		)
		if recycleErr != nil {
			return fmt.Errorf("recycling autoscaler node %s: %w", server.Name, recycleErr)
		}

		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Recycled autoscaler node %s\n", server.Name)
	}

	return nil
}

// drainAndDeleteHetznerWorker checks storage before and after draining a worker. A recycle also makes
// it check that the user agreed; removing a worker the configuration dropped passes nil.
// The names of a deleted server are added to recycled so its copies never count
// as healthy when the next worker is checked.
func (p *Provisioner) drainAndDeleteHetznerWorker(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	hzProvider *hetzner.Provider,
	recycle *autoscalerRecycle,
	server *hcloud.Server,
	recycled map[string]bool,
) error {
	serverIP, addrErr := p.hetznerNodeAddress(server)
	if addrErr != nil {
		return fmt.Errorf("resolving address for %s: %w", server.Name, addrErr)
	}

	drained, drainErr := p.drainHetznerServerWithStorageCheck(
		ctx, clientset, storage, recycle, server, serverIP, poolServerNames{recycled: recycled},
	)
	if drainErr != nil {
		return drainErr
	}

	for _, name := range drained.outgoing {
		recycled[name] = true
	}

	deleteErr := p.deleteHetznerServer(ctx, hzProvider, server)
	if deleteErr != nil {
		p.reopenPoolServer(
			ctx,
			clientset,
			drained.nodeName,
			drained.closedBefore,
			"server deletion",
		)

		return deleteErr
	}

	if drained.nodeName != "" {
		p.deleteK8sNode(ctx, clientset, drained.nodeName, metav1.DeleteOptions{})
	}

	return nil
}

// checkServerDeletable waits until the server's storage is safe without it, and then refuses when the
// user did not agree to replace the server or another update changed what is replaced. It returns the
// server's Longhorn disks.
func (p *Provisioner) checkServerDeletable(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	names poolServerNames,
	recycle *autoscalerRecycle,
	server *hcloud.Server,
) (map[string]bool, error) {
	disks, err := p.waitForPoolServerStorage(ctx, clientset, storage, names, p.drainTimeout())
	if err != nil {
		return nil, err
	}

	return disks, p.authorizeServerReplacement(ctx, recycle, server)
}

type drainedHetznerServer struct {
	nodeName     string
	closedBefore bool
	outgoing     []string
	diskIDs      map[string]bool
}

// drainHetznerServerWithStorageCheck protects the disk before draining and
// rechecks it before the caller can change membership or delete the server. With a recycle it also
// checks at both points that the user agreed, so a server that must stay is not disturbed.
func (p *Provisioner) drainHetznerServerWithStorageCheck(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	recycle *autoscalerRecycle,
	server *hcloud.Server,
	serverIP string,
	names poolServerNames,
) (drainedHetznerServer, error) {
	outgoing, closedBefore, namesErr := p.resolvePoolServer(ctx, clientset, server, serverIP)
	if namesErr != nil {
		return drainedHetznerServer{}, namesErr
	}

	names.outgoing = outgoing

	originalDisks, checkErr := p.checkServerDeletable(
		ctx, clientset, storage, names, recycle, server,
	)
	if checkErr != nil {
		return drainedHetznerServer{}, checkErr
	}

	nodeName, drainErr := p.drainResolvedNode(ctx, clientset, serverIP)
	if drainErr != nil {
		return drainedHetznerServer{}, drainErr
	}

	// Draining can detach volumes, and healthy copies can disappear while it runs. Another update
	// can also have changed what is replaced.
	drainedDisks, checkErr := p.checkServerDeletable(
		ctx, clientset, storage, names, recycle, server,
	)
	if checkErr != nil {
		p.reopenPoolServer(ctx, clientset, nodeName, closedBefore, "last check")

		return drainedHetznerServer{}, checkErr
	}

	disks := make(map[string]bool, len(originalDisks)+len(drainedDisks))
	maps.Copy(disks, originalDisks)
	maps.Copy(disks, drainedDisks)

	return drainedHetznerServer{
		nodeName:     nodeName,
		closedBefore: closedBefore,
		outgoing:     outgoing,
		diskIDs:      disks,
	}, nil
}

// reopenPoolServer lets a drained server that stays take workloads again after the named
// step failed, unless someone else had closed it before this run.
func (p *Provisioner) reopenPoolServer(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	closedBefore bool,
	step string,
) {
	if nodeName != "" && !closedBefore {
		p.uncordonAfterFailure(ctx, clientset, nodeName, step)
	}
}

// resolvePoolServer returns every name Longhorn may record copies on the server under:
// the names of all Kubernetes nodes that match it by address, name or provider ID, and the
// server name, which is all that is left once the node is gone from Kubernetes. It also
// reports whether someone else already closed the server for new workloads, which a failed
// recycle must not undo. Failed reads are retried until the drain timeout.
func (p *Provisioner) resolvePoolServer(
	ctx context.Context,
	clientset kubernetes.Interface,
	server *hcloud.Server,
	serverIP string,
) ([]string, bool, error) {
	var (
		nodes   *corev1.NodeList
		lastErr error
	)

	pollErr := readiness.PollForReadiness(ctx, p.drainTimeout(),
		func(ctx context.Context) (bool, error) {
			nodes, lastErr = clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})

			return lastErr == nil, nil
		})
	if pollErr != nil {
		if lastErr == nil {
			lastErr = pollErr
		}

		return nil, false, fmt.Errorf(
			"%w: list nodes: %w", ErrPoolServerStorageUnconfirmed, lastErr)
	}

	names := []string{server.Name}
	closedBefore := false

	for i := range nodes.Items {
		node := &nodes.Items[i]
		hasAddress := slices.ContainsFunc(node.Status.Addresses,
			func(address corev1.NodeAddress) bool { return address.Address == serverIP })

		if !hasAddress && !isNodeOfServer(node, server) {
			continue
		}

		if node.Name != server.Name {
			names = append(names, node.Name)
		}

		// A cordon with this mark is KSail's own, left by an interrupted upgrade.
		if node.Spec.Unschedulable &&
			node.Annotations[imageUpgradeCordonAnnotation] != labelValueTrue {
			closedBefore = true
		}
	}

	return names, closedBefore, nil
}

// isNodeOfServer reports whether the Kubernetes node is the given server. Its name can differ, and the
// provider ID is only there once the cloud controller has set it, so either one is enough.
func isNodeOfServer(node *corev1.Node, server *hcloud.Server) bool {
	return node.Name == server.Name ||
		node.Spec.ProviderID == hetznerProviderIDPrefix+strconv.FormatInt(server.ID, 10)
}

// waitForAutoscalerRollout blocks until every cluster-autoscaler Deployment matching
// the standard instance label is ready, so a freshly restarted autoscaler is serving
// requests before nodes are recycled. A missing Deployment is not an error — the
// autoscaler may not be installed, in which case there is nothing to wait for.
func (p *Provisioner) waitForAutoscalerRollout(
	ctx context.Context,
	clientset kubernetes.Interface,
) error {
	deployments, err := clientset.AppsV1().
		Deployments(autoscalerConfigSecretNamespace).
		List(ctx, metav1.ListOptions{LabelSelector: autoscalerDeploymentSelector})
	if err != nil {
		return fmt.Errorf("listing cluster-autoscaler deployment: %w", err)
	}

	for index := range deployments.Items {
		name := deployments.Items[index].Name

		readyErr := readiness.WaitForDeploymentReady(
			ctx, clientset, autoscalerConfigSecretNamespace, name, autoscalerRolloutTimeout,
		)
		if readyErr != nil {
			return fmt.Errorf("waiting for cluster-autoscaler %s rollout: %w", name, readyErr)
		}
	}

	return nil
}

// sortServersByName returns the servers ordered by name for deterministic,
// one-at-a-time recycling.
func sortServersByName(servers []*hcloud.Server) []*hcloud.Server {
	ordered := slices.Clone(servers)
	slices.SortFunc(ordered, func(a, b *hcloud.Server) int {
		return strings.Compare(a.Name, b.Name)
	})

	return ordered
}
