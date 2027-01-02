package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// syncHetznerFirewallRules synchronizes the Hetzner Cloud Firewall rules to the
// hardened set, migrating clusters created with the old insecure rules.
// No-ops when the provisioner was not initialized with Hetzner opts.
func (p *Provisioner) syncHetznerFirewallRules(
	ctx context.Context,
	clusterName string,
) error {
	if p.hetznerOpts == nil {
		return nil
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return err
	}

	syncErr := hzProvider.SyncFirewallRules(ctx, clusterName, p.hetznerOpts.AllowedCIDRs)
	if syncErr != nil {
		return fmt.Errorf("failed to sync Hetzner firewall rules for %s: %w", clusterName, syncErr)
	}

	return nil
}

// ensureAutoscalerSecretIfNeeded creates or updates the cluster-autoscaler-config
// Secret when the node autoscaler is enabled on Hetzner. It manages no Secret when
// autoscaling is disabled, the provider is not Hetzner, or the config bundle is
// unavailable; with autoscaling disabled on Hetzner it still reports the servers the
// autoscaler left behind (reportServersOfDisabledAutoscaler). Returns
// ErrAutoscalerRequiresSchematic early when no
// schematic is configured, before performing any side effects.
//
// When the Secret changes it brings existing autoscaler nodes to the new baseline
// — but only as disruptively as the change demands (see
// propagateAutoscalerBaseline): a NO_REBOOT in-place apply for config-only drift,
// an in-place reboot of the same servers for a reboot-required change, and a
// drain-and-replace recycle only when a new boot image or a wipe/recreate-class
// change genuinely requires fresh nodes.
func (p *Provisioner) ensureAutoscalerSecretIfNeeded(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	result *clusterupdate.UpdateResult,
) error {
	if !p.autoscalerSecretApplicable() {
		return p.reportServersOfDisabledAutoscaler(ctx, clusterName, result)
	}

	configBundle := p.talosConfigs.Bundle()
	if configBundle == nil {
		return p.auditAutoscalerServersWithoutBundle(ctx, clusterName, result)
	}

	snapshotImageID, previous, err := p.prepareAutoscalerSnapshot(ctx, clusterName)
	if err != nil {
		return err
	}

	// Restart the autoscaler when the config changed so it reloads the new
	// Kubernetes version / snapshot baked into the Secret (read as env vars,
	// which Kubernetes does not live-reload).
	changed, err := p.ensureAutoscalerSecret(
		ctx, configBundle, snapshotImageID, true, newServersNeed{
			classified: autoscalerRecycleRequired(diff, false),
			agreed:     func() error { return p.checkEveryServerAgreed(ctx, clusterName) },
		},
	)
	if err != nil {
		return err
	}

	desiredImageID := strconv.FormatInt(snapshotImageID, 10)
	imageChanged := autoscalerImageChanged(
		changed, previous.imagePending, previous.imageID, desiredImageID,
	)

	recyclePending, err := p.continuesAutoscalerRecycle(
		ctx, previous.recyclePending, changed && (diff != nil || imageChanged),
	)
	if err != nil {
		return err
	}

	return p.convergeAutoscalerBaseline(
		ctx,
		clusterName,
		diff,
		result,
		changed,
		imageChanged,
		recyclePending,
		desiredImageID,
	)
}

// prepareAutoscalerSnapshot returns the snapshot image that new autoscaler servers boot from,
// and what the saved Secret says about the existing ones. It must run before the Secret is
// overwritten, so that a Talos OS bump (new boot image) can be detected afterwards.
func (p *Provisioner) prepareAutoscalerSnapshot(
	ctx context.Context,
	clusterName string,
) (int64, savedAutoscalerBaseline, error) {
	// Fail fast: check that a schematic is available before performing
	// side effects (creating secrets, uploading snapshots). The autoscaler
	// requires a snapshot image to provision new nodes.
	if !p.hasSchematicConfigured() {
		return 0, savedAutoscalerBaseline{}, ErrAutoscalerRequiresSchematic
	}

	// Ensure the hcloud secret (token + network) exists. The autoscaler Helm
	// chart references this secret for HCLOUD_TOKEN and HCLOUD_NETWORK.
	err := p.ensureHcloudSecret(ctx, clusterName)
	if err != nil {
		return 0, savedAutoscalerBaseline{},
			fmt.Errorf("ensuring hcloud secret for autoscaler: %w", err)
	}

	snapshotImageID, err := p.ensureSnapshotImage(ctx, clusterName)
	if err != nil {
		return 0, savedAutoscalerBaseline{},
			fmt.Errorf("looking up snapshot image for autoscaler secret: %w", err)
	}

	previous, err := p.currentAutoscalerSnapshotBaseline(ctx)
	if err == nil && previous.listsServers() {
		err = p.resumeRestoredPools(ctx, clusterName)
		if err != nil {
			return 0, savedAutoscalerBaseline{}, err
		}

		previous, err = p.currentAutoscalerSnapshotBaseline(ctx)
	}

	if err != nil {
		return 0, savedAutoscalerBaseline{},
			fmt.Errorf("reading autoscaler snapshot baseline: %w", err)
	}

	if previous.unfinished() && snapshotImageID <= 0 {
		return 0, savedAutoscalerBaseline{}, errAutoscalerSnapshotImageUnavailable
	}

	return snapshotImageID, previous, nil
}

// continuesAutoscalerRecycle reports whether this pass replaces the servers the Secret
// marks: an earlier update left them, or this pass just marked them and may act on it. A
// pass that runs before the change is classified may do so only when a new boot image
// replaces the servers anyway. Otherwise it leaves the mark for the classified pass, which
// asks first.
func (p *Provisioner) continuesAutoscalerRecycle(
	ctx context.Context,
	pendingBefore, mayStart bool,
) (bool, error) {
	if pendingBefore || !mayStart {
		return pendingBefore, nil
	}

	saved, err := p.currentAutoscalerSnapshotBaseline(ctx)
	if err != nil {
		return false, fmt.Errorf("reading saved autoscaler template: %w", err)
	}

	return saved.recyclePending, nil
}

// convergeAutoscalerBaseline activates a template that needs new servers, reconciles the
// existing autoscaler nodes, and acknowledges the boot image and the replacement only once
// every node converged. recyclePending says that the Secret already marks the servers to
// replace, also when an earlier update left them and this one changes nothing.
func (p *Provisioner) convergeAutoscalerBaseline(
	ctx context.Context,
	clusterName string,
	diff, result *clusterupdate.UpdateResult,
	changed, imageChanged, recyclePending bool,
	desiredImageID string,
) error {
	secretChanged := p.autoscalerSecretChangedThisUpdate(changed, diff)
	required := secretChanged && autoscalerRecycleRequired(diff, false)

	// Read before the restart below, also when the autoscaler restarted for this change
	// already: it then runs with these settings or with later ones. When another update
	// saves other settings from here on, this one must neither list servers for them nor
	// report them as done.
	recycle, err := p.neededAutoscalerRecycle(ctx, recyclePending, required)
	if err != nil {
		return err
	}

	if imageChanged || recycle != nil {
		err = p.activateAutoscalerRollout(
			ctx, recycle, required && !changed, !changed || recycle != nil,
		)
		if err != nil {
			return err
		}
	}

	err = p.convergeAutoscalerServers(
		ctx, clusterName, recycle, diff, result, secretChanged, imageChanged,
	)
	if err != nil || !imageChanged {
		return err
	}

	return p.acknowledgeAutoscalerImage(ctx, result, desiredImageID)
}

// neededAutoscalerRecycle returns the replacement this update works on, or nil when no server is
// marked and the change needs no new ones.
func (p *Provisioner) neededAutoscalerRecycle(
	ctx context.Context,
	pending, planned bool,
) (*autoscalerRecycle, error) {
	if !pending && !planned {
		return nil, nil //nolint:nilnil // nil means that no server is replaced
	}

	return p.newAutoscalerRecycle(ctx, planned)
}

// convergeAutoscalerServers replaces the marked servers, or brings the change to the running
// ones when none has to be replaced.
func (p *Provisioner) convergeAutoscalerServers(
	ctx context.Context,
	clusterName string,
	recycle *autoscalerRecycle,
	diff, result *clusterupdate.UpdateResult,
	secretChanged, imageChanged bool,
) error {
	if recycle != nil {
		return p.replaceMarkedAutoscalerServers(ctx, clusterName, recycle, result)
	}

	return p.reconcileAutoscalerNodes(
		ctx, clusterName, diff, secretChanged, imageChanged, result,
	)
}

// acknowledgeAutoscalerImage ends a boot image rollout unless a node failed to converge.
func (p *Provisioner) acknowledgeAutoscalerImage(
	ctx context.Context,
	result *clusterupdate.UpdateResult,
	desiredImageID string,
) error {
	if failed := autoscalerConvergenceFailures(result); failed > 0 {
		return fmt.Errorf("autoscaler image convergence: %d changes failed: %w",
			failed, errAutoscalerNodeConfigurationChangesFailed)
	}

	return p.completeAutoscalerImageBaseline(ctx, desiredImageID)
}

// activateAutoscalerRollout makes the autoscaler run with the saved template before any
// existing server is touched. With mark set it marks every server first: a Secret that
// changed just now is already marked.
func (p *Provisioner) activateAutoscalerRollout(
	ctx context.Context,
	recycle *autoscalerRecycle,
	mark, restart bool,
) error {
	if mark {
		err := p.startAutoscalerRecycle(ctx, recycle)
		if err != nil {
			return err
		}
	}

	return p.activateAutoscalerTemplate(ctx, restart)
}

// replaceMarkedAutoscalerServers replaces the servers the Secret marks and then removes the
// mark. New servers boot the saved template, a changed boot image included, and a template
// that changed during unfinished work marked every server again. So every server has the
// saved template afterwards, and a later pass of this update has nothing left to bring to
// them unless it saves another one.
func (p *Provisioner) replaceMarkedAutoscalerServers(
	ctx context.Context,
	clusterName string,
	recycle *autoscalerRecycle,
	result *clusterupdate.UpdateResult,
) error {
	err := p.recycleAutoscalerNodes(ctx, clusterName, recycle, result)
	if err != nil {
		return err
	}

	removedPools, err := p.listRemovedPoolServers(ctx, clusterName)
	if err != nil {
		return err
	}

	err = p.completeAutoscalerRecycle(ctx, recycle, removedPools)
	if err != nil {
		return err
	}

	p.autoscalerSecretRefreshedEarly = false

	return nil
}

// autoscalerSecretChangedThisUpdate reports whether the autoscaler Secret changed
// during this update, counting a refresh an earlier pass of the same update made.
//
// A same-version image roll refreshes the Secret before the regular update computes
// its diff (diff == nil). That pass can only apply NO_REBOOT, so it is remembered: the
// classified pass then finds the Secret unchanged, yet a reboot- or recreate-class
// change in its diff must still reach the existing nodes. Without an earlier refresh
// an unchanged Secret means the worker template did not change, and the existing
// nodes are left alone whatever the diff carries for other nodes.
func (p *Provisioner) autoscalerSecretChangedThisUpdate(
	changed bool,
	diff *clusterupdate.UpdateResult,
) bool {
	if diff == nil {
		p.autoscalerSecretRefreshedEarly = p.autoscalerSecretRefreshedEarly || changed

		return changed
	}

	refreshedEarly := p.autoscalerSecretRefreshedEarly
	p.autoscalerSecretRefreshedEarly = false

	return shouldPropagateAutoscalerBaseline(changed, refreshedEarly, diff)
}

// shouldPropagateAutoscalerBaseline reports whether the classified pass must bring
// the existing autoscaler nodes to the baseline: the Secret changed now, or an
// earlier pass of this update refreshed it and the diff still carries a change.
func shouldPropagateAutoscalerBaseline(
	changed, refreshedEarly bool,
	diff *clusterupdate.UpdateResult,
) bool {
	if changed {
		return true
	}

	if !refreshedEarly || diff == nil {
		return false
	}

	return autoscalerRecycleRequired(diff, false) || autoscalerRebootRequired(diff) ||
		diff.HasInPlaceChanges()
}

// errAutoscalerDisabled reports a server the cluster autoscaler created that outlived
// the autoscaler: nothing scales it down or replaces it, and KSail does not own it.
var errAutoscalerDisabled = errors.New(
	"the node autoscaler is disabled, so nothing manages the servers it created",
)

// reportServersOfDisabledAutoscaler reports every server the cluster autoscaler
// created for the cluster while the node autoscaler is disabled. Disabling it
// uninstalls the autoscaler but leaves its servers running: no update path converges
// them, so without this report they would keep running unnoticed, whether or not
// their pool is still listed. Each server is recorded as a failed change and left
// untouched; the user resolves it by re-enabling the autoscaler or by draining the
// node and deleting its server.
//
// A server of a node group the user declared in autoscalerNodePoolNames without a
// KSail pool is not reported: an autoscaler the user runs themselves manages it.
//
// It is report-only and independent of listAutoscalerServers, whose disabled-guard
// keeps the recycle, reboot and in-place paths from acting on servers while the
// autoscaler is off. It is a silent no-op when the autoscaler is enabled, when the
// infrastructure provider is not Hetzner, and when the cluster has no such servers.
func (p *Provisioner) reportServersOfDisabledAutoscaler(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	if p.hetznerOpts == nil || p.hetznerOpts.NodeAutoscalerEnabled {
		return nil
	}

	hzProvider, ok := p.infraProvider.(*hetzner.Provider)
	if !ok {
		return nil
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("listing autoscaler nodes: %w", err)
	}

	for _, server := range sortServersByName(servers) {
		if p.externallyManagedNodeGroup(server.Labels[hetzner.LabelAutoscalerNodeGroup]) {
			continue
		}

		_, _ = fmt.Fprintf(p.logWriter,
			"  ⚠ Autoscaler node %s is left untouched: %v\n", server.Name, errAutoscalerDisabled)

		recordFailedChange(result, RoleWorker, server.Name, fmt.Errorf(
			"%w; re-enable the autoscaler, or drain the node and delete its server",
			errAutoscalerDisabled,
		))
	}

	return nil
}

// reconcileAutoscalerNodes follows the autoscaler Secret refresh. The refreshed Secret
// alone only fixes newly provisioned nodes; existing autoscaler nodes are not
// KSail-owned, so the in-place rolling apply and rolling reboot never touch them.
// They are brought to the new baseline only when the Secret changed during this
// update or a changed boot image is still waiting for them.
//
// A server of a pool that is no longer configured is reported on every update, not
// only on the one that rewrites the Secret: removing a pool changes the Secret once,
// so a later update would otherwise succeed while the server keeps running
// unreported. Propagation lists the servers itself and reports such a server as it
// does, so the audit runs only when nothing is propagated and each server is
// reported once per update.
func (p *Provisioner) reconcileAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	secretChanged bool,
	imageChanged bool,
	result *clusterupdate.UpdateResult,
) error {
	if !secretChanged && !imageChanged {
		_, err := p.listAutoscalerServers(ctx, clusterName, result)

		return err
	}

	return p.propagateAutoscalerBaseline(ctx, clusterName, diff, imageChanged, result)
}

// propagateAutoscalerBaseline brings existing autoscaler nodes to the refreshed
// baseline, choosing the least disruptive mechanism the change allows. A change that needs
// fresh servers does not come here (replaceMarkedAutoscalerServers):
//
//   - recycle (drain → delete → the autoscaler re-provisions a fresh node from the
//     new template) — only for servers that still have an old boot image (Talos OS bump),
//     before configuration reaches the others.
//   - in-place reboot of the SAME servers (rollingRebootAutoscalerNodes) — for a
//     reboot-required change (CNI swap, disk-quota toggle) an already-booted node
//     can adopt by rebooting, with no fresh server. This keeps a capacity-constrained
//     project at its Hetzner server limit converging where a recycle could not (#5219).
//   - in-place NO_REBOOT apply (applyInPlaceToAutoscalerNodes) — for config-only
//     drift; no drain, so it never stalls on a PodDisruptionBudget.
func (p *Provisioner) propagateAutoscalerBaseline(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	imageChanged bool,
	result *clusterupdate.UpdateResult,
) error {
	if imageChanged {
		err := p.recycleAutoscalerImageNodes(ctx, clusterName, result)
		if err != nil {
			return err
		}
	}

	if autoscalerRebootRequired(diff) {
		return p.rollingRebootAutoscalerNodes(ctx, clusterName, result)
	}

	return p.applyInPlaceToAutoscalerNodes(ctx, clusterName, result)
}

// autoscalerRecycleRequired reports whether the refreshed baseline can only reach
// existing autoscaler nodes by replacing them with fresh servers. That is true when
// the Talos boot image changed (a new snapshot an already-booted node cannot adopt
// in place) or when the diff carries a wipe/recreate/rolling-recreate change that no
// apply against the running server can land. A nil diff (no classification
// available) defers to the image signal alone, defaulting to the non-disruptive
// in-place path.
//
// A reboot-required change (CNI swap, disk-quota toggle) is deliberately NOT here:
// an already-booted server can adopt it via an in-place reboot of the SAME server
// (autoscalerRebootRequired → rollingRebootAutoscalerNodes) — no fresh server, so a
// capacity-constrained project at its Hetzner server limit still converges (#5219).
// Wipe/recreate-class configuration replaces the entire tier. An image-only
// replacement filters out completed target-image servers before the reboot path.
//
// A control-plane or worker server-type change is not here either: its rolling
// recreate replaces only the KSail-owned servers of that role, and autoscaler
// pools set their own server type. Recycling them for it would drain and delete
// every autoscaler server, including servers that hold storage replicas.
func autoscalerRecycleRequired(diff *clusterupdate.UpdateResult, imageChanged bool) bool {
	if imageChanged {
		return true
	}

	if diff == nil {
		return false
	}

	return diff.HasWipeRequired() || diff.HasRecreateRequired() ||
		slices.ContainsFunc(diff.RollingRecreate, rollingRecreateReachesAutoscalerNodes)
}

// rollingRecreateReachesAutoscalerNodes reports whether a rolling-recreate change
// needs fresh autoscaler servers. Server-type changes do not; see
// autoscalerRecycleRequired.
func rollingRecreateReachesAutoscalerNodes(change clusterupdate.Change) bool {
	switch change.Field {
	case controlPlaneServerTypeField, workerServerTypeField:
		return false
	default:
		return true
	}
}

// autoscalerRebootRequired reports whether the refreshed baseline carries a
// reboot-required change (CNI swap, disk-quota toggle) that an in-place NO_REBOOT
// apply cannot land but an in-place reboot of the SAME server can — no fresh server
// needed. Wipe/recreate-class configuration takes precedence. A changed image
// selectively replaces stale servers first, then this path updates the survivors.
func autoscalerRebootRequired(diff *clusterupdate.UpdateResult) bool {
	return diff != nil && diff.HasRebootRequired()
}

// autoscalerSecretApplicable reports whether the cluster-autoscaler-config Secret
// can be managed: the provider is Hetzner, the node autoscaler is enabled, and a
// Talos config bundle is loaded to derive the worker config from.
func (p *Provisioner) autoscalerSecretApplicable() bool {
	return p.hetznerOpts != nil && p.hetznerOpts.NodeAutoscalerEnabled && p.talosConfigs != nil
}

// hasSchematicConfigured reports whether a Talos schematic ID is available
// (either explicit via talosOpts.SchematicID or auto-computed from extensions
// via talosConfigs.SchematicID()).
func (p *Provisioner) hasSchematicConfigured() bool {
	return p.resolveSchematicID() != ""
}

// autoscalerConvergenceFailures counts the failed changes that mean a node KSail
// converges did not reach the baseline. The inventory reports — a server of a removed
// pool, a server that outlived a disabled autoscaler — are failed changes too, so the
// update that carries them fails, but KSail never converges those servers: they must
// not hold a boot-image rollout of the managed nodes pending, nor stop the static
// nodes from rolling.
func autoscalerConvergenceFailures(result *clusterupdate.UpdateResult) int {
	if result == nil {
		return 0
	}

	failed := 0

	for _, change := range result.FailedChanges {
		if !isAutoscalerInventoryReport(change) {
			failed++
		}
	}

	return failed
}

// isAutoscalerInventoryReport reports whether a failed change is one of the two
// report-only inventory findings (excludeUnconfiguredPoolServers,
// reportServersOfDisabledAutoscaler).
func isAutoscalerInventoryReport(change clusterupdate.Change) bool {
	return strings.Contains(change.Reason, errUnknownAutoscalerPool.Error()) ||
		strings.Contains(change.Reason, errAutoscalerDisabled.Error())
}

// auditAutoscalerServersWithoutBundle runs the removed-pool audit when no config
// bundle is loaded. Nothing can be converged without a bundle, but a server of a pool
// that is no longer configured must still be reported on this update. Without a
// Hetzner provider there is no inventory to read.
func (p *Provisioner) auditAutoscalerServersWithoutBundle(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	if _, ok := p.infraProvider.(*hetzner.Provider); !ok {
		return nil
	}

	_, err := p.listAutoscalerServers(ctx, clusterName, result)

	return err
}
