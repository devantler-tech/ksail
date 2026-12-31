package talosprovisioner

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"k8s.io/client-go/kubernetes"
)

// rollingRebootAutoscalerNodes brings existing autoscaler nodes to the refreshed
// baseline by rebooting each one IN PLACE — cordon → drain → stage the desired
// config (STAGED) → reboot the same Hetzner server → wait Ready → uncordon — the
// same mechanism KSail-owned static nodes use for reboot-required changes
// (rollingApplyRebootChanges). It is the propagation path for a reboot-required
// change (CNI swap, disk-quota toggle) that a NO_REBOOT apply cannot land: unlike
// recycleAutoscalerNodes it never deletes a server, so a capacity-constrained
// project at its Hetzner server limit still converges (the #5219 incident) — no
// fresh server is ever needed.
//
// The reboot-required classification is cluster-wide (detectDisruptiveConfigChanges
// compares one control-plane node; the CNI/disk-quota patches apply identically to
// workers), so this does not diff each autoscaler worker individually. A worker
// already carrying the change just stages an equivalent config and reboots
// harmlessly. Each node's config is rebuilt from its RUNNING config via
// buildDesiredConfigForNode, which keeps its server-name hostname and gives it its
// pool's autoscaler worker shape (the ksail.io/autoscaled marker, pool labels and
// taints) — see applyInPlaceToAutoscalerNodes.
//
// Draining a node can make pods pending and briefly prompt the autoscaler to add a
// node, which it scales back down once the rebooted node returns; nodes are handled
// one at a time to bound that transient — still strictly cheaper than recycle's hard
// requirement of spare server headroom. waitForAutoscalerRollout first ensures any
// such scale-up is served by the autoscaler pod already carrying the refreshed
// template (the Secret changed and the Deployment was restarted upstream). The PKI
// the staged-config rebuild needs is present because needsSecretSync forces a
// secrets sync whenever the autoscaler is enabled, ahead of this step.
func (p *Provisioner) rollingRebootAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	observed *autoscalerTemplateObservation,
	result *clusterupdate.UpdateResult,
) error {
	clientset, ordered, ok, err := p.prepareAutoscalerNodeConvergence(
		ctx, clusterName, "  ⓘ No autoscaler nodes to reboot\n", observed, result,
	)
	if err != nil || !ok {
		return err
	}

	// buildDesiredConfigForNode rebuilds each node's config from its running config + the
	// cluster PKI, which only a control-plane node carries; seed it once and reuse it
	// for every node (see fetchSecretsSource / #4963). A worker source would fail
	// "parse PEM block".
	secretsSource := p.fetchSecretsSource(ctx, clusterName)

	// Autoscaler workers can hold Longhorn replicas too, so apply the same between-node
	// storage-health gate (#5467) here when it is enabled — build the prober once and
	// reuse it for every node, matching the primary roll (rollingApplyRebootChanges).
	// It is nil when the gate is disabled or no replicated storage backend is detected.
	storageProber := p.buildStorageHealthProberOrWarn(ctx, clientset, clusterName)

	return p.rollingRebootAutoscalerServers(
		ctx, clientset, ordered, secretsSource, storageProber, result,
	)
}

// rollingRebootAutoscalerServers reboots the given autoscaler servers in place, one
// at a time, recording progress. A server with no usable address, or any node whose
// reboot fails, aborts the run so a partial reboot leaves the remaining nodes
// untouched — except a server present in Hetzner but not (yet) registered in
// Kubernetes, which is skipped: it cannot be cordoned/drained, and wedging the whole
// convergence on one half-joined node is the #5219 failure mode this avoids (mirrors
// the recycle path's drainResolvedNode tolerance).
func (p *Provisioner) rollingRebootAutoscalerServers(
	ctx context.Context,
	clientset kubernetes.Interface,
	ordered []*hcloud.Server,
	secretsSource talosconfig.Provider,
	storageProber storageHealthProber,
	result *clusterupdate.UpdateResult,
) error {
	_, _ = fmt.Fprintf(p.logWriter,
		"Rolling reboot of %d autoscaler node(s) in place (same servers)...\n", len(ordered))

	for idx, server := range ordered {
		serverIP, addrErr := p.hetznerNodeAddress(server)
		if addrErr != nil {
			// No usable private address is a real misconfiguration, not a transient
			// half-joined node: abort rather than silently skip (a skipped node stays
			// stale and re-creates the stale-node-pins-project condition this fixes).
			recordFailedChange(result, RoleWorker, server.Name, addrErr)

			return fmt.Errorf("resolving address for autoscaler node %s: %w", server.Name, addrErr)
		}

		// Resolve the pool before the drain: a node whose boot config is unknown is left
		// untouched rather than drained and then refused a staged config.
		node, poolErr := p.autoscalerNode(server, serverIP)
		if poolErr != nil {
			recordFailedChange(result, RoleWorker, server.Name, poolErr)

			return poolErr
		}

		_, _ = fmt.Fprintf(
			p.logWriter,
			"  [%d/%d] Rolling reboot for autoscaler node %s...\n",
			idx+1, len(ordered), server.Name,
		)

		// storageProber gates progression to the next autoscaler node on Longhorn
		// volume health, the same as the primary roll. It is nil (gate skipped) when
		// the gate is disabled or no replicated storage backend is detected.
		rebootErr := p.rollingRebootSingleNode(
			ctx,
			clientset,
			node,
			secretsSource,
			storageProber,
		)

		switch {
		case rebootErr == nil:
			result.RebootsPerformed++

			recordAppliedChange(result, RoleWorker, server.Name, "rebooted")

			_, _ = fmt.Fprintf(p.logWriter, "  ✓ Rebooted autoscaler node %s\n", server.Name)
		case errors.Is(rebootErr, ErrNodeNotFoundByIP):
			// Present in Hetzner but not (yet) joined: it can't be drained, so skip it
			// instead of wedging the whole convergence (mirrors drainResolvedNode).
			_, _ = fmt.Fprintf(p.logWriter,
				"  ⚠ Autoscaler node %s is not registered in Kubernetes; skipping reboot\n",
				server.Name)
		default:
			recordFailedChange(result, RoleWorker, server.Name, rebootErr)

			return fmt.Errorf("rolling reboot autoscaler node %s: %w", server.Name, rebootErr)
		}
	}

	return nil
}
