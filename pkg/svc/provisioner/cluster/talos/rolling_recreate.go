package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// ErrFloatingIPReconcileBeforeControlPlaneRoll prevents a combined endpoint
// enablement/drift repair and destructive control-plane replacement. The
// endpoint must be established in a separate update before its current direct
// control-plane address can safely be replaced.
var ErrFloatingIPReconcileBeforeControlPlaneRoll = errors.New(
	"floating IP endpoint must be reconciled before a control-plane rolling recreate; " +
		"apply floatingIPEnabled without server-type changes, then retry",
)

// applyRollingRecreateChanges replaces Hetzner nodes one at a time to apply a
// server-type change recorded in result.RollingRecreate. Workers are replaced
// before control planes to minimise control-plane disruption. Each replacement
// drains and removes the outgoing node (with etcd membership cleanup for control
// planes), provisions a server with the new type, applies config so it rejoins
// the cluster, and waits for it to become Ready before moving on — preserving
// etcd quorum throughout.
func (p *Provisioner) applyRollingRecreateChanges(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	if len(result.RollingRecreate) == 0 {
		return nil
	}

	// Rolling node replacement is only implemented for the Hetzner provider.
	// Other providers never classify server-type changes as rolling-recreate.
	if p.hetznerOpts == nil || p.infraProvider == nil {
		return nil
	}

	validateErr := p.validateUpdatePlan(result)
	if validateErr != nil {
		return validateErr
	}

	rollControlPlane, rollWorker := rolesFromRollingChanges(result.RollingRecreate)

	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return err
	}

	return p.rollRolesWorkerFirst(ctx, clientset, clusterName, rollWorker, rollControlPlane, result)
}

// rollRolesWorkerFirst replaces the requested roles' nodes, workers before
// control planes to minimise control-plane disruption.
func (p *Provisioner) rollRolesWorkerFirst(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName string,
	rollWorker, rollControlPlane bool,
	result *clusterupdate.UpdateResult,
) error {
	clients := rollingReplacementClients{nodes: clientset, retiredDisks: map[string]bool{}}

	if rollWorker {
		workerErr := p.rollingReplaceRole(ctx, clients, clusterName, RoleWorker, result)
		if workerErr != nil {
			return workerErr
		}
	}

	if rollControlPlane {
		cpErr := p.rollingReplaceRole(ctx, clients, clusterName, RoleControlPlane, result)
		if cpErr != nil {
			return cpErr
		}
	}

	return nil
}

type rollingReplacementClients struct {
	nodes        kubernetes.Interface
	storage      dynamic.Interface
	retiredDisks map[string]bool
}

// Diff fields of the Hetzner server-type changes, the rolling-recreate changes.
const (
	controlPlaneServerTypeField = "provider.hetzner.controlPlaneServerType"
	workerServerTypeField       = "provider.hetzner.workerServerType"
)

// rolesFromRollingChanges reports which roles have a rolling server-type change.
func rolesFromRollingChanges(changes []clusterupdate.Change) (bool, bool) {
	var controlPlane, worker bool

	for _, change := range changes {
		switch change.Field {
		case controlPlaneServerTypeField:
			controlPlane = true
		case workerServerTypeField:
			worker = true
		}
	}

	return controlPlane, worker
}

// rollingReplaceRole replaces every node of the given role whose server type
// differs from the desired type, one at a time.
func (p *Provisioner) rollingReplaceRole(
	ctx context.Context,
	clients rollingReplacementClients,
	clusterName, role string,
	result *clusterupdate.UpdateResult,
) error {
	hzProvider, existing, err := p.hetznerNodesForRole(ctx, clusterName, role)
	if err != nil {
		return err
	}

	desiredType := p.hetznerServerType(role)

	toReplace := serversNeedingReplacement(existing, desiredType)
	if len(toReplace) == 0 {
		return nil
	}

	clients.storage, err = p.newDynamicClient(clusterName)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPoolServerStorageUnconfirmed, err)
	}

	// Fail fast before mutating infrastructure if the new type is unavailable.
	availErr := p.checkHetznerAvailabilityForRole(ctx, hzProvider, role, stopWhenUnavailable)
	if availErr != nil {
		return availErr
	}

	infra, infraErr := p.ensureHetznerInfra(ctx, hzProvider, clusterName)
	if infraErr != nil {
		return fmt.Errorf("failed to ensure Hetzner infrastructure: %w", infraErr)
	}

	for idx, oldServer := range toReplace {
		// Re-validate etcd-quorum redundancy against the live inventory before
		// each deletion. A prior iteration, a concurrent scale-down, or a node
		// failure could have reduced the count since the loop began.
		guardErr := p.guardControlPlaneQuorum(ctx, hzProvider, clusterName, role)
		if guardErr != nil {
			return guardErr
		}

		_, _ = fmt.Fprintf(p.logWriter,
			"  [%d/%d] Replacing %s server %s with type %s...\n",
			idx+1, len(toReplace), role, oldServer.Name, desiredType)

		replaceErr := p.rollingReplaceSingleNode(
			ctx, clients, hzProvider, clusterName, role, oldServer, infra,
		)
		if replaceErr != nil {
			recordFailedChange(result, role, oldServer.Name, replaceErr)

			return fmt.Errorf("failed to replace %s server %s: %w",
				role, oldServer.Name, replaceErr)
		}

		recordAppliedChange(result, role, oldServer.Name, "replaced")

		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Replaced %s server %s\n", role, oldServer.Name)
	}

	return nil
}

// guardControlPlaneQuorum refuses to proceed with a control-plane replacement
// unless at least MinControlPlanesForRollingReplace control planes are currently
// present, preserving etcd quorum when the outgoing node is deleted. It is a
// no-op for non-control-plane roles.
func (p *Provisioner) guardControlPlaneQuorum(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role string,
) error {
	if role != RoleControlPlane {
		return nil
	}

	current, listErr := p.listHetznerNodesByRole(ctx, hzProvider, clusterName, role)
	if listErr != nil {
		return fmt.Errorf("failed to re-list %s nodes for quorum check: %w", role, listErr)
	}

	if len(current) < clusterupdate.MinControlPlanesForRollingReplace {
		return fmt.Errorf("%w: %d present, need at least %d",
			ErrInsufficientControlPlanesForRoll,
			len(current), clusterupdate.MinControlPlanesForRollingReplace)
	}

	return nil
}

// serversNeedingReplacement returns servers whose type differs from desiredType.
func serversNeedingReplacement(
	servers []*hcloud.Server,
	desiredType string,
) []*hcloud.Server {
	out := make([]*hcloud.Server, 0, len(servers))

	for _, server := range servers {
		if server == nil {
			continue
		}

		if server.ServerType == nil || !strings.EqualFold(server.ServerType.Name, desiredType) {
			out = append(out, server)
		}
	}

	return out
}

// rollingReplaceSingleNode replaces a single node and blocks until the replacement
// is Ready. A worker's replacement joins before the outgoing worker is drained, so a
// server that cannot be created costs no capacity. A control plane leaves first,
// which keeps etcd at its size.
func (p *Provisioner) rollingReplaceSingleNode(
	ctx context.Context,
	clients rollingReplacementClients,
	hzProvider *hetzner.Provider,
	clusterName, role string,
	oldServer *hcloud.Server,
	infra HetznerInfra,
) error {
	oldIP, addrErr := p.hetznerNodeAddress(oldServer)
	if addrErr != nil {
		return fmt.Errorf("resolving address for %s: %w", oldServer.Name, addrErr)
	}

	prepared, prepareErr := p.prepareReplacementBoot(
		ctx,
		hzProvider,
		clusterName,
		role,
		oldServer.Name,
	)
	if prepareErr != nil {
		return prepareErr
	}

	replace := func() error {
		newServer, createErr := p.createReplacementServer(
			ctx, clients, hzProvider, clusterName, role, infra, prepared.imageID,
		)
		if createErr != nil {
			return createErr
		}

		return p.configureAndWaitReplacement(
			ctx, clients.nodes, hzProvider, clusterName,
			oldServer, newServer, role, prepared.floatingIPID,
		)
	}

	remove := func() error {
		return p.drainAndRemoveReplacementTarget(
			ctx, clients, hzProvider, oldServer, clusterName, oldIP, role,
		)
	}

	steps := []func() error{remove, replace}
	if role == RoleWorker {
		steps = []func() error{replace, remove}
	}

	for _, step := range steps {
		stepErr := step()
		if stepErr != nil {
			return stepErr
		}
	}

	return nil
}

// drainAndRemoveReplacementTarget checks storage on both sides of the drain before it
// changes membership or removes the outgoing server.
func (p *Provisioner) drainAndRemoveReplacementTarget(
	ctx context.Context,
	clients rollingReplacementClients,
	hzProvider *hetzner.Provider,
	oldServer *hcloud.Server,
	clusterName, oldIP, role string,
) error {
	drained, drainErr := p.drainHetznerServerWithStorageCheck(
		ctx, clients.nodes, clients.storage, oldServer, oldIP,
		poolServerNames{
			provider:     hzProvider,
			clusterName:  clusterName,
			retiredDisks: clients.retiredDisks,
		},
	)
	if drainErr != nil {
		return drainErr
	}

	return p.removeReplacementTarget(
		ctx, clients, hzProvider, oldServer, oldIP, role, drained,
	)
}

// removeReplacementTarget removes a drained server and then drops its stale node object.
func (p *Provisioner) removeReplacementTarget(
	ctx context.Context,
	clients rollingReplacementClients,
	hzProvider *hetzner.Provider,
	oldServer *hcloud.Server,
	oldIP, role string,
	drained drainedHetznerServer,
) error {
	if role == RoleControlPlane {
		cleanupErr := p.etcdCleanupBeforeRemoval(ctx, oldIP)
		if cleanupErr != nil {
			// An ambiguous leave failure cannot authorize deletion or automatic
			// uncordon of a node that may already have left etcd.
			return fmt.Errorf("etcd cleanup failed; retaining %s: %w", oldServer.Name, cleanupErr)
		}
	}

	deleteErr := p.deleteHetznerServer(ctx, hzProvider, oldServer)
	if deleteErr != nil {
		return deleteErr
	}

	maps.Copy(clients.retiredDisks, drained.diskIDs)

	if drained.nodeName != "" {
		p.deleteK8sNode(ctx, clients.nodes, drained.nodeName, metav1.DeleteOptions{})
	}

	return nil
}

type replacementBoot struct {
	imageID      int64
	floatingIPID int64
}

// prepareReplacementBoot checks that the loaded role config can be serialized
// and resolves the boot image before cordon, drain, or membership mutation. A
// missing snapshot may be built here: this is apply preparation, not a read-only
// plan. A successfully built image is retained for reuse if a later step fails.
func (p *Provisioner) prepareReplacementBoot(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role, serverName string,
) (replacementBoot, error) {
	prepared := replacementBoot{}

	var err error

	prepared.floatingIPID, err = p.prepareReplacementFloatingIP(ctx, hzProvider, clusterName, role)
	if err != nil {
		return prepared, err
	}

	config := p.configForRole(role)
	if config == nil {
		return prepared, fmt.Errorf("%w: %s", ErrNoConfigForRole, role)
	}

	// Exercise the same serialization and hostname patch used at config apply.
	// The secret-bearing bytes remain in memory and are never written or logged.
	_, configErr := marshalConfigWithHostname(config, serverName)
	if configErr != nil {
		return prepared, fmt.Errorf("prepare replacement role config: %w", configErr)
	}

	imageID, imageErr := p.ensureSnapshotImage(ctx, clusterName)
	if imageErr != nil {
		return prepared, fmt.Errorf("prepare replacement boot image: %w", imageErr)
	}

	if imageID == 0 && (p.talosOpts == nil || p.talosOpts.ISO <= 0) {
		return prepared, fmt.Errorf(
			"prepare replacement boot image: %w",
			hetzner.ErrImageOrISORequired,
		)
	}

	if imageID == 0 {
		isoErr := hzProvider.ValidateISO(ctx, p.talosOpts.ISO, p.hetznerServerType(role))
		if isoErr != nil {
			return prepared, fmt.Errorf("prepare replacement ISO: %w", isoErr)
		}
	}

	prepared.imageID = imageID

	return prepared, nil
}

// reattachFloatingIPAfterControlPlaneReplacement restores the stable API
// endpoint when deleting its former control-plane server left the configured
// floating IP unassigned. A surviving control plane may already have claimed
// the IP through Talos VIP election; in that case the assignment is preserved
// instead of being moved unnecessarily. This lookup is deliberately read-only:
// endpoint enablement drift remains the later reconciliation step's job.
func (p *Provisioner) reattachFloatingIPAfterControlPlaneReplacement(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	oldServer, newServer *hcloud.Server,
	expectedFloatingIPID int64,
) error {
	if p.hetznerOpts == nil || !p.hetznerOpts.FloatingIPEnabled {
		return nil
	}

	floatingIP, lookupErr := hzProvider.GetOwnedFloatingIP(ctx, clusterName)
	if lookupErr != nil {
		return fmt.Errorf("looking up floating IP after control-plane replacement: %w", lookupErr)
	}

	if !replacementFloatingIPMatches(floatingIP, expectedFloatingIPID) {
		return ErrFloatingIPMissingForControlPlaneConfig
	}

	if floatingIP == nil {
		return nil
	}

	if floatingIP.Server != nil && floatingIP.Server.ID != oldServer.ID {
		return nil
	}

	attachErr := hzProvider.AttachFloatingIPToServer(ctx, floatingIP, newServer)
	if attachErr != nil {
		return fmt.Errorf(
			"reattaching floating IP to replacement %s: %w", newServer.Name, attachErr,
		)
	}

	return nil
}

// finishControlPlaneReplacement retries a failed endpoint reattachment before
// the endpoint-dependent Kubernetes Ready gate, then always runs that gate and
// reports either or both final failures.
func finishControlPlaneReplacement(reattach, waitReady func() error) error {
	reattachErr := reattach()
	if reattachErr != nil {
		reattachErr = reattach()
	}

	return errors.Join(reattachErr, waitReady())
}

// configureAndWaitReplacement waits for the Talos API on a freshly provisioned
// replacement server, applies its role config so it rejoins the cluster,
// restores a displaced floating-IP endpoint after the replacement is reachable,
// then blocks until it has installed, rebooted, and become Ready in Kubernetes.
func (p *Provisioner) configureAndWaitReplacement(
	ctx context.Context,
	clientset kubernetes.Interface,
	hzProvider *hetzner.Provider,
	clusterName string,
	oldServer, newServer *hcloud.Server,
	role string,
	expectedFloatingIPID int64,
) error {
	prepareErr := p.addReplacementCertSAN(newServer, role)
	if prepareErr != nil {
		return prepareErr
	}

	configErr := p.applyConfigToReplacement(ctx, newServer, role)
	if configErr != nil {
		return configErr
	}

	waitReady := func() error {
		_, _ = fmt.Fprintf(p.logWriter,
			"    Waiting for replacement %s to rejoin and become Ready...\n", newServer.Name)

		readyErr := p.waitForReplacementNodeReady(ctx, clientset, newServer)
		if readyErr != nil {
			return fmt.Errorf("waiting for replacement %s to become Ready: %w",
				newServer.Name, readyErr)
		}

		return nil
	}

	if role != RoleControlPlane {
		return waitReady()
	}

	reattach := func() error {
		reattachErr := p.reattachFloatingIPAfterControlPlaneReplacement(
			ctx, hzProvider, clusterName, oldServer, newServer, expectedFloatingIPID,
		)
		if reattachErr != nil {
			_, _ = fmt.Fprintf(p.logWriter,
				"    ⚠ Floating IP reattachment failed; verifying replacement readiness: %v\n",
				reattachErr)
		}

		return reattachErr
	}

	return finishControlPlaneReplacement(reattach, waitReady)
}

// applyConfigToReplacement waits for the Talos API on a freshly provisioned
// replacement server, applies its role config so it rejoins the cluster, and
// waits for the server to become reachable again afterwards.
func (p *Provisioner) applyConfigToReplacement(
	ctx context.Context,
	newServer *hcloud.Server,
	role string,
) error {
	servers := []*hcloud.Server{newServer}

	_, _ = fmt.Fprintf(p.logWriter,
		"    Waiting for Talos API on replacement %s...\n", newServer.Name)

	apiErr := p.waitForHetznerTalosAPI(ctx, servers)
	if apiErr != nil {
		return fmt.Errorf("waiting for Talos API on replacement %s: %w", newServer.Name, apiErr)
	}

	config := p.configForRole(role)
	if config == nil {
		return fmt.Errorf("%w: %s", ErrNoConfigForRole, role)
	}

	applyErr := p.applyConfigToNode(ctx, newServer, config)
	if applyErr != nil {
		return fmt.Errorf("applying config to replacement %s: %w", newServer.Name, applyErr)
	}

	reachErr := p.waitForServersToBeReachable(ctx, servers)
	if reachErr != nil {
		return fmt.Errorf("waiting for replacement %s to become reachable: %w",
			newServer.Name, reachErr)
	}

	return nil
}

// drainResolvedNode cordons and drains the Kubernetes node backing the given Talos
// node IP, returning its resolved node name. It returns "" with no error when the
// node is not registered in Kubernetes — e.g. already removed by a prior run or
// scaled down by the autoscaler — so the caller can still remove the underlying
// server. A node whose lookup fails for any other reason (a Kubernetes API error,
// not a missing node) is returned as an error so callers fail closed rather than
// deleting an undrained node and abruptly evicting its workloads.
func (p *Provisioner) drainResolvedNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
) (string, error) {
	nodeName, resolveErr := p.resolveNodeName(ctx, clientset, nodeIP)

	switch {
	case resolveErr == nil:
		drainErr := p.cordonAndDrain(ctx, clientset, nodeName)
		if drainErr != nil {
			return "", drainErr
		}

		return nodeName, nil
	case errors.Is(resolveErr, ErrNodeNotFoundByIP):
		_, _ = fmt.Fprintf(p.logWriter,
			"    ⚠ %s not registered in Kubernetes; proceeding with removal\n", nodeIP)

		return "", nil
	default:
		return "", fmt.Errorf("resolve Kubernetes node for %s: %w", nodeIP, resolveErr)
	}
}

// cordonAndDrain cordons then drains the named Kubernetes node.
func (p *Provisioner) cordonAndDrain(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	_, _ = fmt.Fprintf(p.logWriter, "    Cordoning %s...\n", nodeName)

	cordonErr := p.cordonNode(ctx, clientset, nodeName)
	if cordonErr != nil {
		return fmt.Errorf("cordon: %w", cordonErr)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Draining %s...\n", nodeName)

	drainErr := p.drainNode(ctx, clientset, nodeName)
	if drainErr != nil {
		// The drain runs before the node is removed, so a failure aborts the update
		// with the node still cordoned. Uncordon it (best-effort) so the cluster
		// returns to its prior schedulable state instead of permanently losing the
		// node's capacity.
		p.uncordonAfterFailure(ctx, clientset, nodeName, "drain")

		return fmt.Errorf("drain: %w", drainErr)
	}

	return nil
}

// uncordonAfterFailure makes a node schedulable again, best-effort, after the named step
// failed and the node stays. It detaches from the parent ctx (which may already be
// cancelled, e.g. Ctrl-C) but bounds the cleanup so an unreachable API can't hang it.
func (p *Provisioner) uncordonAfterFailure(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName, step string,
) {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), uncordonCleanupTimeout,
	)
	defer cancel()

	uncordonErr := p.uncordonNode(cleanupCtx, clientset, nodeName)
	if uncordonErr != nil {
		_, _ = fmt.Fprintf(p.logWriter,
			"    ⚠ Failed to uncordon %s after %s failure (best-effort): %v\n",
			nodeName, step, uncordonErr)
	}
}

// createReplacementServer provisions a single new server for the role on the lowest
// free index (#5312). A control plane reclaims the name of the server deleted before
// it. A worker joins while the outgoing one still runs, so it takes the next free name
// that Longhorn does not know.
func (p *Provisioner) createReplacementServer(
	ctx context.Context,
	clients rollingReplacementClients,
	hzProvider *hetzner.Provider,
	clusterName, role string,
	infra HetznerInfra,
	imageID int64,
) (*hcloud.Server, error) {
	taken, namesErr := p.workerNamesInStorage(ctx, clients, role)
	if namesErr != nil {
		return nil, namesErr
	}

	existing, listErr := p.listHetznerNodesByRole(ctx, hzProvider, clusterName, role)
	if listErr != nil {
		return nil, fmt.Errorf("failed to list %s nodes: %w", role, listErr)
	}

	for _, name := range taken {
		existing = append(existing, &hcloud.Server{Name: name})
	}

	indices := availableHetznerNodeIndices(existing, clusterName, role, 1)

	// Use the image resolved before the outgoing server was removed. Do not
	// perform a late lookup or build that could strand the replacement sequence.
	creationResults, createErr := p.launchHetznerScaleCreation(
		ctx, hzProvider, clusterName, role, infra, p.hetznerRetryOpts(), indices, imageID,
	)
	if createErr != nil {
		return nil, createErr
	}

	servers, collectErr := p.collectCreatedHetznerServers(creationResults, role)
	if collectErr != nil {
		return nil, collectErr
	}

	if len(servers) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrReplacementServerNotCreated, role)
	}

	return servers[0], nil
}

// workerNamesInStorage returns the server names Longhorn still knows. It keeps the record of
// a deleted server while scheduling is on for it or a copy is listed there. A new worker with
// that name would get the old disk's record, and Longhorn would never use its empty disk.
func (p *Provisioner) workerNamesInStorage(
	ctx context.Context,
	clients rollingReplacementClients,
	role string,
) ([]string, error) {
	if role != RoleWorker {
		return nil, nil
	}

	names, err := p.longhornServerNames(ctx, clients.nodes, clients.storage)
	if err != nil {
		return nil, fmt.Errorf("choose a name for the new worker: %w", err)
	}

	return names, nil
}

// deleteK8sNode removes a stale Kubernetes node object on a best-effort basis.
// A missing node is treated as success; other failures are logged but not fatal,
// since the Talos/etcd-level removal has already happened.
func (p *Provisioner) deleteK8sNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	options metav1.DeleteOptions,
) {
	err := clientset.CoreV1().Nodes().Delete(ctx, nodeName, options)

	switch {
	case err == nil:
		p.logf("    ✓ Removed stale node object %s\n", nodeName)
	case apierrors.IsNotFound(err):
		p.logf("    ✓ Node object %s already removed\n", nodeName)
	default:
		p.logf("    ⚠ Failed to remove stale node object %s (best-effort): %v\n", nodeName, err)
	}
}

// waitForReplacementNodeReady polls until the Kubernetes node backing the new
// server reports Ready=True. The node is matched by name (Talos derives the
// hostname from the Hetzner server name) or by its public IP.
func (p *Provisioner) waitForReplacementNodeReady(
	ctx context.Context,
	clientset kubernetes.Interface,
	server *hcloud.Server,
) error {
	serverIP, addrErr := p.hetznerNodeAddress(server)
	if addrErr != nil {
		return fmt.Errorf("resolving address for %s: %w", server.Name, addrErr)
	}

	pollErr := readiness.PollForReadiness(
		ctx,
		nodeReadinessTimeout,
		func(ctx context.Context) (bool, error) {
			nodes, err := readiness.ListNodesOrContinue(ctx, clientset)
			if err != nil {
				return false, err //nolint:wrapcheck // ListNodesOrContinue never returns non-nil today; kept defensively
			}

			for i := range nodes {
				node := &nodes[i]
				if !nodeMatchesServer(node, server.Name, serverIP) {
					continue
				}

				return nodeIsReady(node), nil
			}

			return false, nil
		},
	)
	if pollErr != nil {
		return fmt.Errorf("wait for replacement node %s readiness: %w", server.Name, pollErr)
	}

	return nil
}

// nodeMatchesServer reports whether a Kubernetes node corresponds to the given
// Hetzner server, matching on node name (case-insensitive) or public IP address.
func nodeMatchesServer(node *corev1.Node, serverName, serverIP string) bool {
	if strings.EqualFold(node.Name, serverName) {
		return true
	}

	for _, addr := range node.Status.Addresses {
		if (addr.Type == corev1.NodeInternalIP || addr.Type == corev1.NodeExternalIP) &&
			addr.Address == serverIP {
			return true
		}
	}

	return false
}

// nodeIsReady reports whether a node has condition Ready=True.
func nodeIsReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
			return true
		}
	}

	return false
}

func replacementFloatingIPMatches(floatingIP *hcloud.FloatingIP, expectedID int64) bool {
	return expectedID == 0 || (floatingIP != nil && floatingIP.ID == expectedID)
}
