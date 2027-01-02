package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
)

// AuditUpdate reports autoscaler servers that no longer have a configured pool,
// or all leftover autoscaler servers when the autoscaler is disabled, and any
// stray floating IP labelled for the cluster. This is inventory-only: it does
// not refresh Secrets, converge nodes or change state.
func (p *Provisioner) AuditUpdate(
	ctx context.Context,
	name string,
	result *clusterupdate.UpdateResult,
) error {
	clusterName := p.resolveClusterName(name)

	// An update with no changes at all ends in this audit rather than in the
	// floating-IP step, so the read-only stray check runs here as well and every
	// update reports it (ksail#7695). Like that step, it never fails the update.
	p.checkStrayFloatingIPs(ctx, clusterName)

	if p.hetznerOpts != nil && p.hetznerOpts.NodeAutoscalerEnabled {
		_, err := p.listAutoscalerServers(ctx, clusterName, result)

		return err
	}

	return p.reportServersOfDisabledAutoscaler(ctx, clusterName, result)
}

// Update applies configuration changes to all nodes in a running Talos cluster.
// It implements the ClusterUpdater interface.
func (p *Provisioner) Update(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	opts clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	plan, prepErr := p.planUpdate(ctx, name, oldSpec, newSpec, opts)
	if !plan.proceed {
		return plan.result, p.maskErr(prepErr)
	}

	clusterName := p.resolveClusterName(name)

	result, err := p.applyUpdateChanges(
		ctx,
		clusterName,
		oldSpec,
		newSpec,
		plan.diff,
		plan.result,
		opts,
	)

	p.maskUpdateResult(result)

	return result, p.maskErr(err)
}

// CheckUpdate refuses what Update would refuse before its first change, and what it cannot check,
// because Update could refuse that later. It only reads.
func (p *Provisioner) CheckUpdate(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	opts clusterupdate.UpdateOptions,
) error {
	plan, err := p.planUpdate(ctx, name, oldSpec, newSpec, opts)
	if err == nil {
		err = plan.unread
	}

	if err == nil && plan.proceed {
		err = p.validateUpdatePlan(plan.result)
	}

	return p.maskErr(err)
}

// updatePlan is what an update will do, and whether it should proceed.
type updatePlan struct {
	diff *clusterupdate.UpdateResult
	// result holds the planned changes and records what became of them.
	result  *clusterupdate.UpdateResult
	proceed bool
	// unread is why some changes may be missing.
	unread error
}

// planUpdate determines what changed and refuses what the options do not allow.
func (p *Provisioner) planUpdate(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	opts clusterupdate.UpdateOptions,
) (updatePlan, error) {
	diff, diffErr := p.diffConfig(ctx, name, oldSpec, newSpec)

	// Reboots and wipes: encryption, CNI and disk quota. DiffConfig reports the same ones, because
	// the command shows, and asks about, what is found there (#9131).
	unread := p.mergeDisruptiveChanges(ctx, name, diff, diffErr)

	// Server types are compared here and not in DiffConfig. The command already shows them,
	// because it reads the live types. The operator calls Update for any change that DiffConfig
	// reports, so a different server type alone would make it replace servers without asking.
	unread = errors.Join(unread, p.mergeServerTypeRollingChanges(ctx, name, diff, diffErr))

	result, proceed, err := clusterupdate.PrepareUpdate(
		diff, diffErr, opts, clustererr.ErrRecreationRequired,
	)
	plan := updatePlan{diff: diff, result: result, proceed: proceed && err == nil, unread: unread}

	if err != nil {
		return plan, fmt.Errorf("plan update: %w", err)
	}

	if (proceed || opts.DryRun) && updateAddsTalosNodes(oldSpec, newSpec, result) {
		bootErr := p.checkHetznerUpdateISO(ctx, p.resolveClusterName(name))
		if bootErr != nil {
			plan.proceed = false

			return plan, bootErr
		}
	}

	return plan, nil
}

// maskUpdateResult hides server addresses in the applied and failed change
// records an update hands back, because the caller prints them in its summary.
// Those two lists are only ever reported. The planned-change lists are left
// untouched: the caller reconciles components from their values.
func (p *Provisioner) maskUpdateResult(result *clusterupdate.UpdateResult) {
	if result == nil || p.addressMask == nil {
		return
	}

	for _, changes := range [][]clusterupdate.Change{
		result.AppliedChanges, result.FailedChanges,
	} {
		for index := range changes {
			changes[index].OldValue = p.addressMask.Mask(changes[index].OldValue)
			changes[index].NewValue = p.addressMask.Mask(changes[index].NewValue)
			changes[index].Reason = p.addressMask.Mask(changes[index].Reason)
		}
	}
}

// autoscalerWipeNote tells the user that a wipe goes further than the disks of the permanent
// nodes: autoscalerRecycleRequired replaces every autoscaler server for it when the
// worker template changes too, whatever setting that is.
const autoscalerWipeNote = "; if the worker settings change in the same update, every " +
	"autoscaler server is deleted and the autoscaler creates new ones"

// mergeDisruptiveChanges detects disruptive config changes (encryption, CNI, disk quota)
// and merges them into the diff.
func (p *Provisioner) mergeDisruptiveChanges(
	ctx context.Context,
	name string,
	diff *clusterupdate.UpdateResult,
	diffErr error,
) error {
	if diffErr != nil {
		return diffErr
	}

	if diff == nil {
		return nil
	}

	clusterName := p.resolveClusterName(name)

	wipeChanges, detectErr := p.detectDisruptiveConfigChanges(ctx, clusterName)
	if detectErr != nil {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Failed to detect disruptive config changes: %v\n",
			detectErr,
		)

		return detectErr
	}

	for _, change := range wipeChanges {
		switch change.Category { //nolint:exhaustive // only actionable categories need routing
		case clusterupdate.ChangeCategoryWipeRequired:
			if p.autoscalerSecretApplicable() {
				change.Reason += autoscalerWipeNote
			}

			diff.WipeRequired = append(diff.WipeRequired, change)
		case clusterupdate.ChangeCategoryRebootRequired:
			diff.RebootRequired = append(diff.RebootRequired, change)
		case clusterupdate.ChangeCategoryRecreateRequired:
			diff.RecreateRequired = append(diff.RecreateRequired, change)
		default:
			diff.InPlaceChanges = append(diff.InPlaceChanges, change)
		}
	}

	return nil
}

// mergeServerTypeRollingChanges detects Hetzner control-plane / worker
// server-type changes by comparing the running servers against the desired
// configuration, and merges them into diff so that PrepareUpdate can gate them
// (behind --force) and applyRollingRecreateChanges can apply them. It is a no-op
// for non-Hetzner providers, or when the desired and running types already match.
//
// Change impact is classified from the *current* node inventory (not the desired
// spec), so a control-plane roll is only offered when enough control planes are
// actually present to preserve etcd quorum. A runtime guard in rollingReplaceRole
// re-checks this immediately before any node is deleted.
func (p *Provisioner) mergeServerTypeRollingChanges(
	ctx context.Context,
	name string,
	diff *clusterupdate.UpdateResult,
	diffErr error,
) error {
	if diffErr != nil {
		return diffErr
	}

	if diff == nil {
		return nil
	}

	if p.hetznerOpts == nil || p.infraProvider == nil {
		return nil
	}

	clusterName := p.resolveClusterName(name)

	nodes, listErr := p.infraProvider.ListNodes(ctx, clusterName)
	if listErr != nil {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Failed to detect server types for rolling update: %v\n",
			listErr,
		)

		return fmt.Errorf("list servers: %w", listErr)
	}

	cpDesired := p.hetznerServerType(RoleControlPlane)
	workerDesired := p.hetznerServerType(RoleWorker)
	cpCount, workerCount := countServerNodesByRole(nodes)

	appendServerTypeChange(diff, RoleControlPlane,
		representativeServerType(nodes, RoleControlPlane, cpDesired), cpDesired,
		clusterupdate.ControlPlaneServerTypeChangeCategory(cpCount))
	appendServerTypeChange(diff, RoleWorker,
		representativeServerType(nodes, RoleWorker, workerDesired), workerDesired,
		clusterupdate.WorkerServerTypeChangeCategory(workerCount))

	return nil
}

// appendServerTypeChange appends a server-type change to the appropriate diff
// slice based on its classified category. It is a no-op when the current type is
// unknown (no running nodes of the role), when the types match, or for the
// in-place category (no existing nodes to replace).
func appendServerTypeChange(
	diff *clusterupdate.UpdateResult,
	role, current, desired string,
	category clusterupdate.ChangeCategory,
) {
	if current == "" || desired == "" || strings.EqualFold(current, desired) {
		return
	}

	field := workerServerTypeField
	if role == RoleControlPlane {
		field = controlPlaneServerTypeField
	}

	change := clusterupdate.Change{
		Field:    field,
		OldValue: current,
		NewValue: desired,
		Category: category,
		Reason:   "existing " + role + " servers are replaced one at a time to apply the new VM type",
	}

	switch category { //nolint:exhaustive // only rolling/recreate categories are actionable here
	case clusterupdate.ChangeCategoryRollingRecreate:
		diff.RollingRecreate = append(diff.RollingRecreate, change)
	case clusterupdate.ChangeCategoryRecreateRequired:
		change.Reason = "control plane lacks etcd-quorum redundancy to roll; recreation required"
		diff.RecreateRequired = append(diff.RecreateRequired, change)
	default:
		// In-place: no existing nodes to replace; future nodes use the new type.
	}
}

// floatingIPEnabledField is the diff field name for the Hetzner floating-IP
// enablement change, shared by its detector and apply step.
const floatingIPEnabledField = "provider.hetzner.floatingIPEnabled"

// mergeFloatingIPChanges detects a `floatingIPEnabled: true` configuration
// whose ksail-owned floating IP is absent or whose stored control-plane config
// lacks the matching endpoint/VIP block or carries a VIP API token other than
// the current one (ksail#8885). These states merge an idempotent
// in-place reconcile change, so a retry can recover when a prior update created
// the address but failed before pushing Talos config (#5947). Cloud state is
// read live because introspection echoes the desired flag and cannot reveal
// address drift. A `floatingIPEnabled: false` configuration whose ksail-owned
// address still exists merges the disable change (#6032). Ownership collisions
// propagate as errors rather than being swallowed.
func (p *Provisioner) mergeFloatingIPChanges(
	ctx context.Context,
	name string,
	diff *clusterupdate.UpdateResult,
) error {
	if diff == nil {
		return nil
	}

	floatingIP, detected, err := p.detectOwnedFloatingIP(ctx, name)
	if err != nil {
		if !p.hetznerOpts.FloatingIPEnabled && errors.Is(err, hetzner.ErrFloatingIPNotOwned) {
			return nil
		}

		return err
	}

	if !detected {
		return nil
	}

	if !p.hetznerOpts.FloatingIPEnabled && floatingIP == nil {
		return p.mergeStaleFloatingIPConfig(ctx, name, diff)
	}

	configured, configDetected, configErr := p.detectHetznerFloatingIPConfig(
		ctx, name, floatingIP,
	)
	if configErr != nil {
		return configErr
	}

	if !configDetected {
		return nil
	}

	p.mergeDetectedFloatingIPChanges(diff, floatingIP, configured)

	return nil
}

// mergeDetectedFloatingIPChanges records the enabled-state repair or the
// disable transition after live detection. The disable change names the
// address in its reason because applying it releases that address, which
// cannot be undone, so the preflight diff is where the user sees it first.
func (p *Provisioner) mergeDetectedFloatingIPChanges(
	diff *clusterupdate.UpdateResult,
	floatingIP *hcloud.FloatingIP,
	configured bool,
) {
	exists := floatingIP != nil

	if p.hetznerOpts.FloatingIPEnabled {
		if exists && configured {
			return
		}

		diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
			Field:    floatingIPEnabledField,
			OldValue: strconv.FormatBool(exists && configured),
			NewValue: strconv.FormatBool(p.hetznerOpts.FloatingIPEnabled),
			Category: clusterupdate.ChangeCategoryInPlace,
			Reason:   floatingIPReconcileReason(exists),
		})

		return
	}

	if !exists {
		return
	}

	// Keep the planned address: if the floating IP is released outside KSail
	// before the release step, its lookup finds nothing, and this is then the
	// only record of the address the talosconfig must move off.
	if floatingIP.IP != nil {
		p.staleFloatingIPAddress = floatingIP.IP.String()
	}

	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field:    floatingIPEnabledField,
		OldValue: strconv.FormatBool(true),
		NewValue: strconv.FormatBool(false),
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   floatingIPDisableReason(floatingIP),
	})
}

// floatingIPDisableReason describes the disable transition, naming the
// ksail-owned address it releases.
func floatingIPDisableReason(floatingIP *hcloud.FloatingIP) string {
	address := floatingIP.Name
	if floatingIP.IP != nil {
		address = floatingIP.IP.String()
	}

	return "control planes drop the VIP config and move back to the first " +
		"control-plane node's endpoint without reboot, then the ksail-owned " +
		"floating IP " + address + " is released"
}

// mergeStaleFloatingIPConfig merges the disable transition when the cluster's
// floating IP is already gone (released outside KSail) but running control
// planes still carry its HCloud VIP. Introspection echoes the desired flag and
// normal drift detection keeps the running endpoint and VIP, so without this
// the nodes, kubeconfig and talosconfig would keep pointing at a deleted
// address. A node whose config cannot be fetched leaves the state unproven, so
// nothing is merged and the next update retries.
func (p *Provisioner) mergeStaleFloatingIPConfig(
	ctx context.Context,
	name string,
	diff *clusterupdate.UpdateResult,
) error {
	staleIP, err := p.detectStaleHCloudVIP(ctx, p.resolveClusterName(name))
	if err != nil || staleIP == "" {
		return err
	}

	p.staleFloatingIPAddress = staleIP

	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field:    floatingIPEnabledField,
		OldValue: strconv.FormatBool(true),
		NewValue: strconv.FormatBool(false),
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason: "control planes drop the stale VIP config for the already released " +
			"floating IP " + staleIP + " and move back to the first control-plane " +
			"node's endpoint without reboot",
	})

	return nil
}

// detectStaleHCloudVIP returns the address of a KSail-shaped HCloud VIP that a
// running control plane still carries, or "" when there is none to clean up.
// Only control planes carry the VIP, so workers are not fetched and an
// unreachable worker cannot hide the proof. A VIP counts as KSail's residue only
// when it is also the node's cluster endpoint (the way KSail configures it) and
// the desired configuration declares no HCloud VIP: a VIP the user supplies
// through a Talos patch is theirs to keep.
func (p *Provisioner) detectStaleHCloudVIP(
	ctx context.Context,
	clusterName string,
) (string, error) {
	if p.desiredDeclaresHCloudVIP() {
		return "", nil
	}

	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("failed to inventory nodes for stale VIP detection: %w", err)
	}

	for _, node := range nodes {
		if node.Role != RoleControlPlane {
			continue
		}

		config, fetched, err := p.fetchFloatingIPNodeConfig(ctx, node)
		if err != nil {
			return "", err
		}

		if staleIP := ksailHCloudVIP(config); fetched && staleIP != "" {
			return staleIP, nil
		}
	}

	return "", nil
}

// clusterEndpointHostname returns the host of config's cluster endpoint, or ""
// when config has no Kubernetes cluster config or endpoint. Under the 1.14
// contract either accessor can be nil, so callers fall back on "".
func clusterEndpointHostname(config talosconfig.Provider) string {
	if config == nil {
		return ""
	}

	clusterConfig := config.K8sClusterConfig()
	if clusterConfig == nil || clusterConfig.ClusterEndpoint() == nil {
		return ""
	}

	return clusterConfig.ClusterEndpoint().Hostname()
}

// ksailHCloudVIP returns the HCloud VIP address config carries when it is also
// the config's cluster endpoint, the shape KSail's floating-IP patch produces.
func ksailHCloudVIP(config talosconfig.Provider) string {
	endpoint := clusterEndpointHostname(config)
	if endpoint == "" {
		return ""
	}

	for _, device := range config.Machine().Network().Devices() {
		vip := device.VIPConfig()
		if vip != nil && vip.HCloud() != nil && vip.IP() != "" && vip.IP() == endpoint {
			return vip.IP()
		}
	}

	return ""
}

// desiredDeclaresHCloudVIP reports whether the desired control-plane
// configuration declares an HCloud VIP itself, or cannot be read: either way a
// running VIP cannot be proven to be KSail's residue.
//
//nolint:staticcheck // Talos v1alpha1 machine networking remains the active config API
func (p *Provisioner) desiredDeclaresHCloudVIP() bool {
	if p.talosConfigs == nil || p.talosConfigs.ControlPlane() == nil {
		return true
	}

	raw := p.talosConfigs.ControlPlane().RawV1Alpha1()
	if raw == nil || raw.MachineConfig == nil {
		return true
	}

	return machineNetworkHasHCloudVIP(raw.MachineConfig.MachineNetwork)
}

// detectHetznerFloatingIPConfig detects running endpoint/VIP state only when
// the feature is enabled and its cloud address already exists. Other states need
// no running-config lookup and are considered successfully detected.
func (p *Provisioner) detectHetznerFloatingIPConfig(
	ctx context.Context,
	name string,
	floatingIP *hcloud.FloatingIP,
) (bool, bool, error) {
	if !p.hetznerOpts.FloatingIPEnabled || floatingIP == nil {
		return false, true, nil
	}

	return p.detectRunningHetznerFloatingIPConfig(
		ctx, p.resolveClusterName(name), floatingIP.IP.String(),
	)
}

// floatingIPReconcileReason describes whether reconciliation creates the cloud
// address or repairs stored Talos endpoint/VIP configuration around one that
// already exists.
func floatingIPReconcileReason(exists bool) string {
	if exists {
		return "the existing floating IP endpoint and missing or outdated VIP config " +
			"(including a rotated Hetzner API token) are " +
			"regenerated and pushed to control planes without reboot"
	}

	return "the floating IP is created and attached, and control planes " +
		"receive the VIP config without reboot"
}

// detectRunningHetznerFloatingIPConfig reports whether every inventoried node
// carries the expected endpoint state, with the HCloud VIP additionally
// required on control planes. An individual config fetch failure is treated as
// needing idempotent reconciliation so a partial prior apply is retried.
// Inventory failures and an empty control-plane set fail closed: a lossy or
// empty view cannot prove every node carries the stable endpoint.
func (p *Provisioner) detectRunningHetznerFloatingIPConfig(
	ctx context.Context,
	clusterName, expectedIP string,
) (bool, bool, error) {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return false, false, fmt.Errorf(
			"failed to inventory nodes for floating IP config detection: %w", err,
		)
	}

	controlPlaneConfigs, workerConfigs, fetchedAll, err := p.fetchFloatingIPConfigsByRole(
		ctx,
		nodes,
	)
	if err != nil {
		return false, false, err
	}

	if !fetchedAll {
		return false, true, nil
	}

	if len(controlPlaneConfigs) == 0 {
		return false, false, fmt.Errorf("%w: %s", clustererr.ErrNoControlPlaneNodes, clusterName)
	}

	configured := allControlPlanesHaveHetznerFloatingIPConfig(controlPlaneConfigs, expectedIP) &&
		allControlPlanesHaveHetznerVIPToken(
			controlPlaneConfigs,
			expectedIP,
			p.currentHetznerVIPToken(),
		) &&
		allWorkersHaveHetznerFloatingIPEndpoint(workerConfigs, expectedIP)

	return configured, true, nil
}

// fetchFloatingIPConfigsByRole fetches the running configuration for every
// inventoried control plane and worker. A transient fetch miss is reported via
// fetchedAll so detection can request idempotent reconciliation.
func (p *Provisioner) fetchFloatingIPConfigsByRole(
	ctx context.Context,
	nodes []nodeWithRole,
) ([]talosconfig.Provider, []talosconfig.Provider, bool, error) {
	controlPlaneConfigs := make([]talosconfig.Provider, 0, len(nodes))
	workerConfigs := make([]talosconfig.Provider, 0, len(nodes))

	for _, node := range nodes {
		if node.Role != RoleControlPlane && node.Role != RoleWorker {
			continue
		}

		config, fetched, err := p.fetchFloatingIPNodeConfig(ctx, node)
		if err != nil {
			return nil, nil, false, err
		}

		if !fetched {
			return nil, nil, false, nil
		}

		if node.Role == RoleControlPlane {
			controlPlaneConfigs = append(controlPlaneConfigs, config)
		} else {
			workerConfigs = append(workerConfigs, config)
		}
	}

	return controlPlaneConfigs, workerConfigs, true, nil
}

// fetchFloatingIPNodeConfig fetches one running node config. Context
// termination is fatal; other transient failures are logged and represented by
// a nil config so the caller schedules idempotent reconciliation.
func (p *Provisioner) fetchFloatingIPNodeConfig(
	ctx context.Context,
	node nodeWithRole,
) (talosconfig.Provider, bool, error) {
	config, err := p.nodeConfigFetcher(ctx, node.IP)
	if err == nil {
		return config, true, nil
	}

	if isContextTermination(err) {
		return nil, false, fmt.Errorf(
			"failed to fetch %s floating IP config from %s: %w",
			node.Role,
			node.IP,
			err,
		)
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"  ⚠ Failed to fetch %s floating IP config from %s: %v\n",
		node.Role,
		node.IP,
		err,
	)

	return nil, false, nil
}

// allControlPlanesHaveHetznerFloatingIPConfig reports whether every supplied
// running control-plane config carries the expected endpoint and HCloud VIP.
func allControlPlanesHaveHetznerFloatingIPConfig(
	configs []talosconfig.Provider,
	expectedIP string,
) bool {
	if len(configs) == 0 {
		return false
	}

	for _, config := range configs {
		if !hasHetznerFloatingIPConfig(config, expectedIP) {
			return false
		}
	}

	return true
}

// floatingIPSettledWithoutEndpointCertSANs reports whether the floating-IP
// config on the running nodes is complete, the Hetzner API token aside, and the
// control planes run the certificate SANs an ordinary update pushes. The only
// thing left to reconcile is then the token, or nothing when another update got
// there first, and writing the endpoint SANs would change the API server's
// configuration for it. Anything it cannot establish reads as false, which
// keeps the full reconcile.
func (p *Provisioner) floatingIPSettledWithoutEndpointCertSANs(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) bool {
	floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, clusterName)
	if err != nil || floatingIP == nil {
		return false
	}

	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return false
	}

	controlPlaneConfigs, workerConfigs, fetchedAll, err := p.fetchFloatingIPConfigsByRole(
		ctx,
		nodes,
	)
	if err != nil || !fetchedAll || len(controlPlaneConfigs) == 0 {
		return false
	}

	expectedIP := floatingIP.IP.String()

	return allControlPlanesHaveHetznerFloatingIPConfig(controlPlaneConfigs, expectedIP) &&
		allWorkersHaveHetznerFloatingIPEndpoint(workerConfigs, expectedIP) &&
		p.runsBundleCertSANs(controlPlaneConfigs)
}

// runsBundleCertSANs reports whether every supplied control plane runs exactly
// the API server certificate SANs of the loaded bundle, the list an ordinary
// update pushes. Anything else, a list with the endpoint SANs included, reads
// as false.
func (p *Provisioner) runsBundleCertSANs(controlPlaneConfigs []talosconfig.Provider) bool {
	if p.talosConfigs == nil || p.talosConfigs.ControlPlane() == nil ||
		p.talosConfigs.ControlPlane().K8sAPIServerConfig() == nil {
		return false
	}

	bundle := p.talosConfigs.ControlPlane().K8sAPIServerConfig().CertSANs()

	for _, config := range controlPlaneConfigs {
		if config == nil || config.K8sAPIServerConfig() == nil ||
			!slices.Equal(bundle, config.K8sAPIServerConfig().CertSANs()) {
			return false
		}
	}

	return true
}

// currentHetznerVIPToken returns the Hetzner API token this run would render into
// the control-plane VIP block, or "" when it cannot be read. An unreadable token
// leaves the comparison out instead of failing detection: the reconcile it would
// request needs the same token and reports the missing variable itself.
func (p *Provisioner) currentHetznerVIPToken() string {
	token, err := p.hetznerAPIToken()
	if err != nil {
		return ""
	}

	return token
}

// allControlPlanesHaveHetznerVIPToken reports whether every supplied running
// control-plane config carries expectedToken in its HCloud VIP block. An empty
// expectedToken matches everything.
//
// Presence of the VIP block is not enough. Talos claims the floating IP with the
// token stored in the machine config, and the in-place push grafts a running VIP
// block back onto the desired config, so a rotated token never reached the control
// planes: they kept the revoked one, and the API endpoint went dark at the next VIP
// election (ksail#8885). Treating a different token as drift routes the rotation
// through the same no-reboot reconcile that installs the block.
func allControlPlanesHaveHetznerVIPToken(
	configs []talosconfig.Provider,
	expectedIP, expectedToken string,
) bool {
	if expectedToken == "" {
		return true
	}

	for _, config := range configs {
		if !hasHetznerVIPToken(config, expectedIP, expectedToken) {
			return false
		}
	}

	return true
}

// hasHetznerVIPToken reports whether config carries expectedToken on the HCloud
// VIP for expectedIP.
func hasHetznerVIPToken(config talosconfig.Provider, expectedIP, expectedToken string) bool {
	token, found := hetznerPublicNICVIPToken(config, expectedIP)

	return found && token == expectedToken
}

// hetznerPublicNICVIPToken returns the Hetzner API token of the HCloud VIP for
// expectedIP on the public NIC, the one declaration KSail's patch renders. found
// is false when config carries no such declaration.
func hetznerPublicNICVIPToken(config talosconfig.Provider, expectedIP string) (string, bool) {
	if config == nil || config.Machine() == nil || config.Machine().Network() == nil {
		return "", false
	}

	for _, device := range config.Machine().Network().Devices() {
		vip := device.VIPConfig()
		if vip == nil || vip.HCloud() == nil || vip.IP() != expectedIP {
			continue
		}

		selector := device.Selector()
		if selector != nil && selector.Bus() == talosconfigmanager.HetznerPublicNICBusPath {
			return vip.HCloud().APIToken(), true
		}
	}

	return "", false
}

// allWorkersHaveHetznerFloatingIPEndpoint reports whether every supplied worker
// uses the stable floating-IP cluster endpoint. Workers do not carry the HCloud
// VIP block, so endpoint equality is the complete invariant for that role.
func allWorkersHaveHetznerFloatingIPEndpoint(
	configs []talosconfig.Provider,
	expectedIP string,
) bool {
	for _, config := range configs {
		if !hasHetznerFloatingIPEndpoint(config, expectedIP) {
			return false
		}
	}

	return true
}

// hasHetznerFloatingIPEndpoint reports whether config uses the expected stable
// floating IP as its cluster endpoint.
func hasHetznerFloatingIPEndpoint(config talosconfig.Provider, expectedIP string) bool {
	if config == nil || expectedIP == "" || config.K8sClusterConfig() == nil ||
		config.K8sClusterConfig().ClusterEndpoint() == nil {
		return false
	}

	return config.K8sClusterConfig().ClusterEndpoint().Hostname() == expectedIP
}

// hasHetznerFloatingIPConfig reports whether config carries a Hetzner-managed
// VIP matching the expected cloud address and cluster endpoint, on a device
// addressed the way the current patch addresses it.
//
// The bus-path check is what makes an already-deployed cluster migrate. A cluster
// created before ksail#6070 carries the VIP on a device named `eth0` — a link that
// does not exist under Talos's predictable names, so the VIP was never claimed and
// the floating IP stayed attached-but-unbound. That config satisfies every other
// condition here, so matching on the VIP alone would report it as fully configured,
// emit no reconciliation, and leave the endpoint dead through any number of
// `cluster update` runs. Requiring the selector treats the old form as drift.
func hasHetznerFloatingIPConfig(config talosconfig.Provider, expectedIP string) bool {
	if !hasHetznerFloatingIPEndpoint(config, expectedIP) {
		return false
	}

	_, found := hetznerPublicNICVIPToken(config, expectedIP)

	return found
}

// detectOwnedFloatingIP reads the cluster's ksail-owned floating IP, returning
// the address with a detected flag. detected is false when the answer is
// genuinely unavailable — not a Hetzner cluster, no infra provider, or a
// transient lookup failure — so callers skip rather than act on a guess. An
// ownership collision is definitive and returned as an error.
func (p *Provisioner) detectOwnedFloatingIP(
	ctx context.Context,
	name string,
) (*hcloud.FloatingIP, bool, error) {
	if p.hetznerOpts == nil {
		return nil, false, nil
	}

	hzProvider, isHetzner := p.infraProvider.(*hetzner.Provider)
	if !isHetzner {
		return nil, false, nil
	}

	floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, p.resolveClusterName(name))
	if err != nil {
		return nil, false, p.classifyFloatingIPDetectionErr(err)
	}

	return floatingIP, true, nil
}

// FloatingIPAddress returns the address of the cluster's floating IP. It is empty when the
// cluster has none.
func (p *Provisioner) FloatingIPAddress(ctx context.Context, name string) (string, error) {
	floatingIP, _, err := p.detectOwnedFloatingIP(ctx, name)
	if err != nil || floatingIP == nil {
		return "", err
	}

	return floatingIP.IP.String(), nil
}

// classifyFloatingIPDetectionErr fails closed on every detection error while
// floating-IP management is enabled. When management is disabled, ownership
// collisions and context termination remain definitive, while transient
// provider failures are logged and skipped because they cannot hide a required
// reconcile.
func (p *Provisioner) classifyFloatingIPDetectionErr(err error) error {
	if (p.hetznerOpts != nil && p.hetznerOpts.FloatingIPEnabled) ||
		errors.Is(err, hetzner.ErrFloatingIPNotOwned) ||
		isContextTermination(err) {
		return fmt.Errorf("failed to detect floating IP state: %w", err)
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"  ⚠ Failed to detect floating IP state: %v\n",
		err,
	)

	return nil
}

// isContextTermination reports request-scoped termination errors even when
// provider or transport layers wrap them with additional context.
func isContextTermination(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// hasFloatingIPChange reports whether diff carries the floatingIPEnabled
// in-place change mergeFloatingIPChanges produces.
func hasFloatingIPChange(diff *clusterupdate.UpdateResult) bool {
	if diff == nil {
		return false
	}

	for _, change := range diff.InPlaceChanges {
		if change.Field == floatingIPEnabledField {
			return true
		}
	}

	return false
}

// applyUpdateChanges applies all update changes after PrepareUpdate succeeds by
// running the ordered apply steps (see updateApplySteps) and stopping at the
// first failure.
func (p *Provisioner) applyUpdateChanges(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
	result *clusterupdate.UpdateResult,
	opts clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	// An explicit --force/--yes also authorizes node drains to delete pods directly,
	// bypassing PodDisruptionBudgets so a rolling reboot/recreate can complete even
	// when a budget would never permit graceful eviction (see drainNode). Scope it to
	// this update by setting it on the (per-invocation) provisioner here.
	p.drainForce = opts.Force

	for _, step := range p.updateApplySteps(clusterName, oldSpec, newSpec, diff, result, opts) {
		err := step.run(ctx)
		if err != nil {
			return result, err
		}
	}

	return result, nil
}

// validateUpdatePlan rejects incompatible changes before the apply sequence can
// mutate cloud or cluster state.
func (p *Provisioner) validateUpdatePlan(result *clusterupdate.UpdateResult) error {
	if result == nil {
		return nil
	}

	if hasFloatingIPChange(result) {
		rollControlPlane, _ := rolesFromRollingChanges(result.RollingRecreate)
		if rollControlPlane {
			return ErrFloatingIPReconcileBeforeControlPlaneRoll
		}

		// Workers reboot first and need a serving API endpoint to become Ready.
		// During floating-IP enablement the new endpoint may only start serving
		// after a control plane receives its new config.
		if result.HasRebootRequired() {
			return ErrFloatingIPReconcileBeforeReboot
		}
	}

	return nil
}

// updateStep is one named step in the post-PrepareUpdate apply sequence. The name
// carries error context and lets tests assert the step ordering.
type updateStep struct {
	name string
	run  func(ctx context.Context) error
}

// updateApplySteps returns the ordered apply steps run after PrepareUpdate
// succeeds. The order is significant and asserted by tests.
//
// The autoscaler tier baseline (ensureAutoscalerSecretIfNeeded) is refreshed
// BEFORE static-node scaling. Autoscaler nodes are a separate, independent tier,
// and on a capacity-constrained cluster a static scale-up can hard-fail at the
// Hetzner project server limit — the very limit the stale autoscaler nodes pin
// the project to. Running the autoscaler refresh first guarantees that a scaling
// (or any later reboot/in-place) failure can never strand the autoscaler on a
// stale machine-config template; otherwise it keeps minting broken nodes that
// hold the project at its server limit and re-wedge every subsequent update at
// the same failing step (#5219).
//
//nolint:funlen // Ordered update steps are clearer as one declarative sequence.
func (p *Provisioner) updateApplySteps(
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
	opts clusterupdate.UpdateOptions,
) []updateStep {
	rollingReboot := diff.HasRebootRequired() && opts.RollingReboot

	return []updateStep{
		{"validate update plan", func(ctx context.Context) error {
			err := p.validateUpdatePlan(result)
			if err != nil {
				return err
			}

			return p.checkDockerScaling(ctx, clusterName, oldSpec, newSpec)
		}},
		{"sync Hetzner firewall rules", func(ctx context.Context) error {
			// syncHetznerFirewallRules already wraps its own errors.
			return p.syncHetznerFirewallRules(ctx, clusterName)
		}},
		{"refresh Omni configs", func(ctx context.Context) error {
			return wrapStepErr(p.refreshOmniConfigsIfNeeded(ctx, clusterName),
				"failed to refresh Omni configs before update")
		}},
		{"sync cluster secrets", func(ctx context.Context) error {
			return wrapStepErr(p.syncSecretsFromCluster(ctx, clusterName, oldSpec, newSpec, result),
				"failed to sync cluster secrets")
		}},
		{"move kubeconfig off disabled floating IP", func(ctx context.Context) error {
			// Before the first step that builds a Kubernetes client from the saved
			// kubeconfig: a rerun may start from one that still names an address no
			// node answers on, and the wipe below would fail on it every time.
			return wrapStepErr(p.moveKubeconfigOffDisabledFloatingIP(ctx, clusterName, diff),
				"failed to move kubeconfig off the disabled floating IP")
		}},
		{"apply wipe-required changes", func(ctx context.Context) error {
			// PrepareUpdate already blocks wipe-required changes without --force.
			if !result.HasWipeRequired() {
				return nil
			}

			return wrapStepErr(p.applyWipeRequiredChanges(ctx, clusterName, result),
				"failed to apply wipe-required changes")
		}},
		{"reconcile floating IP endpoint", func(ctx context.Context) error {
			// The autoscaler Secret embeds p.talosConfigs.Worker(), so establish
			// the stable endpoint before rendering that template. Secret sync has
			// already aligned the bundle with the running cluster's PKI.
			return wrapStepErr(p.prepareFloatingIPEndpointBeforeNodeChanges(
				ctx, clusterName, oldSpec, newSpec, diff, result,
			),
				"failed to reconcile floating IP endpoint")
		}},
		{"ensure autoscaler config secret", func(ctx context.Context) error {
			return wrapStepErr(p.ensureAutoscalerSecretIfNeeded(ctx, clusterName, diff, result),
				"failed to ensure autoscaler config secret")
		}},
		{"apply node scaling changes", func(ctx context.Context) error {
			return wrapStepErr(
				p.applyNodeScalingChanges(ctx, clusterName, oldSpec, newSpec, result),
				"failed to apply node scaling changes",
			)
		}},
		{"apply rolling recreate changes", func(ctx context.Context) error {
			return wrapStepErr(p.applyRollingRecreateChanges(ctx, clusterName, result),
				"failed to apply rolling recreate changes")
		}},
		{"refresh floating IP endpoint after node changes", func(ctx context.Context) error {
			// Re-run the idempotent reconcile after scaling/rolling replacement so
			// the final control-plane set is reflected in certificate SANs and the
			// address is attached to a surviving server. The first reconcile above
			// remains load-bearing for the autoscaler template.
			return wrapStepErr(p.refreshFloatingIPEndpointAfterNodeChanges(
				ctx, clusterName, oldSpec, newSpec, result,
			),
				"failed to refresh floating IP endpoint after node changes")
		}},
		{"apply in-place config changes", func(ctx context.Context) error {
			// The rolling reboot stages the complete desired config on each node.
			// Talos would refuse that config if sent in NO_REBOOT mode first.
			if rollingReboot || !p.shouldApplyInPlaceChanges(diff) {
				return nil
			}

			return wrapStepErr(p.applyInPlaceConfigChanges(ctx, clusterName, result),
				"failed to apply in-place config changes")
		}},
		{"apply reboot-required changes", func(ctx context.Context) error {
			if !rollingReboot {
				return nil
			}

			return wrapStepErr(p.applyRebootRequiredChanges(ctx, clusterName, result),
				"failed to apply reboot-required changes")
		}},
		{"refresh floating IP kubeconfig", func(ctx context.Context) error {
			return wrapStepErr(p.refreshFloatingIPKubeconfigAfterChanges(
				ctx, clusterName, oldSpec, newSpec, diff, result,
			), "failed to refresh floating IP kubeconfig")
		}},
		{"release disabled floating IP", func(ctx context.Context) error {
			// Always the LAST step: a release cannot be undone, so it runs only once
			// every fallible step has succeeded and nodes, kubeconfig and talosconfig
			// have left the address (#6032).
			return wrapStepErr(p.releaseDisabledFloatingIP(ctx, clusterName, diff, result),
				"failed to release disabled floating IP")
		}},
	}
}

// wrapStepErr annotates a failed update step's error with the step's intent,
// returning nil when err is nil so step closures wrap-and-return in a single
// expression instead of repeating the err-check boilerplate.
func wrapStepErr(err error, msg string) error {
	if err == nil {
		return nil
	}

	return fmt.Errorf("%s: %w", msg, err)
}

// DiffConfig computes the differences between current and desired configurations.
//
// Besides comparing the spec-level node counts, it performs a live comparison of
// the regenerated desired machine config (base config + every Talos patch file
// under talos/, with create-time node-managed sections such as registry mirrors
// and cert SANs preserved from the running config) against the running
// control-plane node. Those patches are not part of the ClusterSpec, so this is
// the only place drift in them surfaces — including patch removals — both in the
// change summary and as the trigger for re-pushing config to existing nodes.
func (p *Provisioner) DiffConfig(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	result, err := p.diffConfig(ctx, name, oldSpec, newSpec)

	// Reboots and wipes: encryption, CNI and disk quota. A check that fails is logged, and Update
	// looks again.
	_ = p.mergeDisruptiveChanges(ctx, name, result, err)

	return result, p.maskErr(err)
}

// diffConfig computes the diff; DiffConfig hides server addresses in its error.
func (p *Provisioner) diffConfig(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	validationErr := p.validateAutoscalerPoolPatches()
	if validationErr != nil {
		return nil, validationErr
	}

	// Talos clusters support in-place changes for most config paths.
	result, ok := clusterupdate.NewDiffResult(oldSpec, newSpec)
	if !ok {
		return result, nil
	}

	// Guard: control-plane count must remain >= 1 regardless of autoscaling.
	if newSpec.ControlPlanes < 1 {
		return nil, ErrMinimumControlPlanes
	}

	formatErr := p.prepareConfigForUpdate(ctx, name, newSpec)
	if formatErr != nil {
		return nil, formatErr
	}

	appendNodeCountChanges(oldSpec, newSpec, result)
	p.appendMachineConfigDrift(ctx, name, result)

	err := p.appendOmniScalingChanges(ctx, name, oldSpec, newSpec, result)
	if err != nil {
		return result, err
	}

	err = p.appendAutoscalerTemplateDrift(ctx, result)
	if err != nil {
		return result, err
	}

	// Live floating-IP drift must be part of DiffConfig because the CLI uses this
	// result as its preflight gate. Detecting it only inside Update is unreachable
	// when floatingIPEnabled is the sole desired change: the CLI would otherwise
	// report "No changes detected" and never call Update (#5947).
	err = p.mergeFloatingIPChanges(ctx, name, result)
	if err != nil {
		return result, err
	}

	return result, nil
}

// appendNodeCountChanges adds a new number of control planes or workers.
func appendNodeCountChanges(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) {
	// Compare control plane count
	if oldSpec.ControlPlanes != newSpec.ControlPlanes {
		result.InPlaceChanges = append(result.InPlaceChanges, clusterupdate.Change{
			Field:    "controlPlanes",
			OldValue: strconv.Itoa(int(oldSpec.ControlPlanes)),
			NewValue: strconv.Itoa(int(newSpec.ControlPlanes)),
			Category: clusterupdate.ChangeCategoryInPlace,
			Reason:   "control-plane nodes can be added/removed via provider",
		})
	}

	// Compare worker count
	if oldSpec.Workers != newSpec.Workers {
		result.InPlaceChanges = append(result.InPlaceChanges, clusterupdate.Change{
			Field:    "workers",
			OldValue: strconv.Itoa(int(oldSpec.Workers)),
			NewValue: strconv.Itoa(int(newSpec.Workers)),
			Category: clusterupdate.ChangeCategoryInPlace,
			Reason:   "worker nodes can be added/removed via provider",
		})
	}
}

// appendAutoscalerTemplateDrift detects drift between the rendered worker
// bootstrap template and the cluster-autoscaler-config Secret, appending an
// in-place change when it differs or is absent so a worker-only talos/ patch
// change is not silently dropped from `cluster update` (#5194). Environmental
// detection failures are non-fatal (see detectAutoscalerTemplateDrift); a
// deterministic render failure (e.g. ErrAutoscalerUserDataTooLarge) is surfaced,
// aborting the update loudly rather than shipping a broken template to future
// autoscaler nodes.
func (p *Provisioner) appendAutoscalerTemplateDrift(
	ctx context.Context,
	result *clusterupdate.UpdateResult,
) error {
	changes, err := p.detectAutoscalerTemplateDrift(ctx)
	if err != nil {
		return err
	}

	result.InPlaceChanges = append(result.InPlaceChanges, changes...)

	return nil
}

// appendMachineConfigDrift detects drift between the rendered Talos
// machine config (all patch files) and the running control-plane node, appending
// any change to the diff. Detection failures are non-fatal and logged: they must not
// turn DiffConfig into an error, or callers (computeUpdateDiff, the drift display)
// would drop the spec-level diff entirely. A clean unreachable cluster yields no
// changes (the guard short-circuits before any network call when configs are
// absent, e.g. in unit tests).
func (p *Provisioner) appendMachineConfigDrift(
	ctx context.Context,
	name string,
	result *clusterupdate.UpdateResult,
) {
	clusterName := p.resolveClusterName(name)

	changes, err := p.detectInPlaceMachineConfigDrift(ctx, clusterName)
	if err != nil {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Failed to detect machine config drift for cluster %q: %v\n",
			clusterName,
			err,
		)

		return
	}

	for _, change := range changes {
		if change.Category == clusterupdate.ChangeCategoryRecreateRequired {
			result.RecreateRequired = append(result.RecreateRequired, change)
		} else {
			result.InPlaceChanges = append(result.InPlaceChanges, change)
		}
	}
}

// checkDockerScaling checks the kernel before any change in an update that adds
// Docker nodes, including plans that remove one role before adding the other.
func (p *Provisioner) checkDockerScaling(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
) error {
	if p.dockerClient == nil || p.hetznerOpts != nil || p.omniOpts != nil ||
		oldSpec == nil || newSpec == nil {
		return nil
	}

	if newSpec.ControlPlanes <= oldSpec.ControlPlanes && newSpec.Workers <= oldSpec.Workers {
		return nil
	}

	if newSpec.ControlPlanes < 1 {
		return ErrMinimumControlPlanes
	}

	return p.prepareDockerScaleUp(ctx, clusterName)
}

// applyNodeScalingChanges handles adding or removing Talos nodes.
// For Docker: creates or removes containers with static IPs and Talos config.
// For Hetzner: creates or deletes servers via the Hetzner API.
func (p *Provisioner) applyNodeScalingChanges(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) error {
	if oldSpec == nil || newSpec == nil {
		return nil
	}

	cpDelta := int(newSpec.ControlPlanes - oldSpec.ControlPlanes)
	workerDelta := int(newSpec.Workers - oldSpec.Workers)

	if cpDelta == 0 && workerDelta == 0 {
		return nil
	}

	// Prevent scaling control-plane nodes below 1
	if newSpec.ControlPlanes < 1 {
		return ErrMinimumControlPlanes
	}

	_, _ = fmt.Fprintf(p.logWriter, "  Node scaling for Talos cluster %q: CP %+d, Workers %+d\n",
		clusterName, cpDelta, workerDelta)

	if p.omniOpts != nil {
		return p.scaleOmniByRole(
			ctx, clusterName,
			int(oldSpec.ControlPlanes), int(oldSpec.Workers),
			int(newSpec.ControlPlanes), int(newSpec.Workers),
			result,
		)
	}

	return p.scaleByProvider(ctx, clusterName, []roleScaling{
		{role: RoleControlPlane, planned: int(oldSpec.ControlPlanes), delta: cpDelta},
		{role: RoleWorker, planned: int(oldSpec.Workers), delta: workerDelta},
	}, result)
}

// roleScaling is the planned change to the number of nodes with one role.
type roleScaling struct {
	role    string
	planned int // nodes with the role when the update was planned
	delta   int // nodes to add, or to remove when negative
}

// scaleByProvider applies node scaling changes using the Docker or Hetzner provider backend.
// Omni scaling is handled separately by scaleOmniByRole before this method is called.
//
// The deltas only fit the node counts they were planned from. Another update can finish in
// between, so every count is compared before the first change. Each count is compared again
// right before its own change, because scaling the control planes takes minutes.
func (p *Provisioner) scaleByProvider(
	ctx context.Context,
	clusterName string,
	scalings []roleScaling,
	result *clusterupdate.UpdateResult,
) error {
	scaleRole := p.scaleDockerByRole
	if p.hetznerOpts != nil {
		scaleRole = p.scaleHetznerByRole
	}

	scalings = slices.DeleteFunc(scalings, func(scaling roleScaling) bool {
		return scaling.delta == 0
	})

	err := p.requirePlannedNodeCounts(ctx, clusterName, scalings)
	if err != nil {
		return err
	}

	for idx, scaling := range scalings {
		if idx > 0 {
			err = p.requirePlannedNodeCounts(ctx, clusterName, scalings[idx:])
			if err != nil {
				return err
			}
		}

		err = scaleRole(ctx, clusterName, scaling.role, scaling.delta, result)
		if err != nil {
			return err
		}
	}

	return nil
}

// requirePlannedNodeCounts refuses to scale when the cluster no longer has the number of nodes
// that the update was planned from.
func (p *Provisioner) requirePlannedNodeCounts(
	ctx context.Context,
	clusterName string,
	scalings []roleScaling,
) error {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("count nodes before scaling: %w", err)
	}

	controlPlanes, workers := countNodeRoles(nodes)

	for _, scaling := range scalings {
		current := int(workers)
		if scaling.role == RoleControlPlane {
			current = int(controlPlanes)
		}

		if current != scaling.planned {
			return fmt.Errorf(
				"%w: the cluster has %d %s node(s), but this update was planned for %d; "+
					"check that no other update is running, then run the update again",
				ErrNodeCountChanged, current, scaling.role, scaling.planned,
			)
		}
	}

	return nil
}

// applyInPlaceConfigChanges applies user patch changes to running nodes without a
// reboot. For each node it overlays the role-scoped user patches onto the node's
// running config and pushes the result via ApplyConfiguration (NO_REBOOT).
//
// Using running+patches (rather than a freshly regenerated config) preserves the
// create-time/runtime-injected settings the node already carries — registry-mirror
// endpoints, PKI, the real cluster endpoint — which a regenerated config would
// drop. This mirrors detectInPlaceMachineConfigDrift, so detection and apply stay
// consistent.
func (p *Provisioner) applyInPlaceConfigChanges(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	if p.talosConfigs == nil {
		return nil
	}

	// Get nodes with role information from the cluster
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to get nodes: %w", err)
	}

	if len(nodes) == 0 {
		_, _ = fmt.Fprintf(p.logWriter, "  No nodes found for cluster %s\n", clusterName)

		return nil
	}

	// The desired-config rebuild needs the cluster PKI, which only a control-plane
	// node carries. Resolve one control-plane config up front and reuse it as the
	// secrets source for every node — seeding the rebuild from a worker's own config
	// fails with "failed to parse PEM block" (#4963). All control-planes share the
	// same PKI, so any one is a valid source.
	secretsSource := p.fetchSecretsSource(ctx, clusterName)

	// On Hetzner, buildDesiredNodeConfig strips any user HostnameConfig and imposes
	// the server-name static hostname for CCM compatibility. Surface that override
	// once per update so a user's talos/cluster/hostname.yaml isn't silently dropped.
	// ControlPlane() returns nil when the bundle is not fully loaded (the guard above
	// only checks p.talosConfigs itself), so nil-check before calling Bytes().
	if p.hetznerOpts != nil {
		cpConfig := p.talosConfigs.ControlPlane()
		if cpConfig != nil {
			cpBytes, bytesErr := cpConfig.Bytes()
			if bytesErr == nil {
				p.warnIfOverridingUserHostname(cpBytes)
			}
		}
	}

	return p.applyNodesInOrder(ctx, nodes, func(node nodeWithRole) error {
		return p.applyNodeConfig(ctx, node, secretsSource, result)
	})
}

// fetchSecretsSource returns a control-plane node's running config, used to seed
// the per-node desired-config rebuild with the cluster PKI. It returns nil when no
// control-plane is reachable; callers then fall back to each node's own config,
// which carries complete PKI only on control-plane nodes (see buildDesiredNodeConfig
// and #4963).
func (p *Provisioner) fetchSecretsSource(
	ctx context.Context,
	clusterName string,
) talosconfig.Provider {
	cpConfig, found, err := p.fetchRunningControlPlaneConfig(ctx, clusterName)
	if err != nil || !found {
		return nil
	}

	return cpConfig
}

const talosConfigField = "talos.config"

// applyNodeConfig overlays the role-scoped user patches onto a node's running
// config and applies the result (NO_REBOOT), recording success or failure. The
// secretsSource (a control-plane config) supplies the cluster PKI for the rebuild;
// see buildDesiredNodeConfig. The returned error is non-nil only when no further
// node may be changed (see applyAndSettleAPIServer).
func (p *Provisioner) applyNodeConfig(
	ctx context.Context,
	node nodeWithRole,
	secretsSource talosconfig.Provider,
	result *clusterupdate.UpdateResult,
) error {
	running, err := p.nodeConfigFetcher(ctx, node.IP)
	if err != nil {
		p.recordNodeConfigFailure(node, result, fmt.Sprintf("fetch running config: %v", err))

		return stopAtUnreadControlPlane(node, "fetch running config", err)
	}

	desired, err := p.buildDesiredConfigForNode(running, secretsSource, node)
	if err != nil {
		p.recordNodeConfigFailure(node, result, fmt.Sprintf("build desired config: %v", err))

		return stopAtUnreadControlPlane(node, "build desired config", err)
	}

	err = p.applyAndSettleAPIServer(ctx, node, running, desired, func() error {
		return p.applyConfigWithMode(
			ctx, node.IP, desired, machineapi.ApplyConfigurationRequest_NO_REBOOT,
		)
	})
	if err != nil {
		p.recordNodeConfigFailure(node, result, fmt.Sprintf("apply %s config: %v", node.Role, err))

		if errors.Is(err, errAPIServerRollStopped) {
			return err
		}

		return nil
	}

	_, _ = fmt.Fprintf(
		p.logWriter, "  ✓ Config applied to %s (%s, no reboot)\n",
		node.IP, node.Role,
	)

	result.AppliedChanges = append(result.AppliedChanges, clusterupdate.Change{
		Field:    talosConfigField,
		NewValue: node.IP,
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   node.Role + " config applied successfully",
	})

	return nil
}

// recordNodeConfigFailure logs and records a failed node config application.
func (p *Provisioner) recordNodeConfigFailure(
	node nodeWithRole,
	result *clusterupdate.UpdateResult,
	reason string,
) {
	_, _ = fmt.Fprintf(
		p.logWriter, "  ⚠ Config update failed on %s (%s): %s\n",
		node.IP, node.Role, reason,
	)

	result.FailedChanges = append(result.FailedChanges, clusterupdate.Change{
		Field:    talosConfigField,
		NewValue: node.IP,
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   reason,
	})
}

// applyRebootRequiredChanges applies changes that require node reboots.
// Uses rolling reboot strategy: for each node, cordon → drain → apply config
// with STAGED mode → reboot → wait for Ready → uncordon. Workers are processed
// first to minimize control-plane disruption.
func (p *Provisioner) applyRebootRequiredChanges(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	_, _ = fmt.Fprintf(p.logWriter,
		"  %d changes require a rolling reboot\n", len(result.RebootRequired))

	return p.rollingApplyRebootChanges(ctx, clusterName, result)
}

// needsSecretSync returns true when the update requires the in-memory configs
// to match the running cluster's PKI. This is needed when pushing machine
// configs to nodes (scale-up, in-place, reboot) or when generating the
// autoscaler config secret (which embeds a worker config derived from the
// bundle). This avoids unnecessary Talos API calls for no-op updates or
// operations that don't touch machine configs (e.g., pure scale-down).
//
//nolint:cyclop // sequence of independent conditions that each warrant a secret sync
func (p *Provisioner) needsSecretSync(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) bool {
	if p.talosConfigs == nil || p.omniOpts != nil {
		return false
	}

	// Scale-up: new nodes need the existing cluster's PKI.
	if oldSpec != nil && newSpec != nil &&
		(newSpec.ControlPlanes > oldSpec.ControlPlanes || newSpec.Workers > oldSpec.Workers) {
		return true
	}

	// Rolling node replacement creates new servers that must join with the
	// existing cluster's PKI and endpoint.
	if diff.HasRollingRecreate() {
		return true
	}

	// Node autoscaler: the autoscaler config secret embeds a worker config
	// derived from the bundle. Without syncing, it would contain freshly-generated
	// PKI that doesn't match the running cluster — autoscaler-provisioned nodes
	// would fail to join with "certificate signed by unknown authority".
	if p.hetznerOpts != nil && p.hetznerOpts.NodeAutoscalerEnabled {
		return true
	}

	// In-place or reboot-required config changes push configs to existing nodes.
	return p.shouldApplyInPlaceChanges(diff) || diff.HasRebootRequired()
}

// syncSecretsFromCluster connects to a running control-plane node, fetches its
// machine configuration, extracts the PKI secrets and cluster endpoint, and
// rebuilds the in-memory talosConfigs. This ensures that configs applied to new
// nodes during scale-up use the same CA, tokens, bootstrap secrets, and cluster
// endpoint as the running cluster.
//
// Without secrets sync, ConfigManager.Load() generates fresh PKI on every call,
// causing certificate mismatch errors when new nodes try to join.
// Without endpoint sync, the configs default to a CIDR-derived private IP which
// is unreachable on cloud providers like Hetzner (where the endpoint must be the
// control-plane's public IP).
//
// This is a no-op when no machine configs will be pushed (no scale-up, no in-place
// changes, no reboot-required changes). When secrets ARE needed but no control-plane
// node is available, it fails closed to prevent PKI mismatch.
func (p *Provisioner) syncSecretsFromCluster(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) error {
	if !p.needsSecretSync(oldSpec, newSpec, diff) {
		return nil
	}

	err := p.checkConfigFormat(ctx, clusterName)
	if err != nil {
		return err
	}

	cpIP, err := p.controlPlaneForSecretSync(ctx, clusterName)
	if err != nil {
		return err
	}

	existingSecrets, runningConfig, endpointIP, err := p.fetchClusterSecretsAndEndpoint(ctx, cpIP)
	if err != nil {
		return err
	}

	rebuilt, err := p.talosConfigs.WithSecrets(existingSecrets)
	if err != nil {
		return fmt.Errorf("failed to rebuild configs with cluster secrets: %w", err)
	}

	rebuilt, err = rebuilt.WithEndpoint(endpointIP)
	if err != nil {
		return fmt.Errorf("failed to update configs with cluster endpoint: %w", err)
	}

	err = p.useClusterMirrors(ctx, clusterName, runningConfig, rebuilt)
	if err != nil {
		return fmt.Errorf("failed to use the registry mirrors of the cluster: %w", err)
	}

	p.talosConfigs = rebuilt

	_, _ = fmt.Fprintf(
		p.logWriter,
		"  ✓ Synced cluster secrets and endpoint (%s) from %s\n",
		endpointIP,
		cpIP,
	)

	return nil
}

// controlPlaneForSecretSync returns the address of a control plane of the cluster.
func (p *Provisioner) controlPlaneForSecretSync(
	ctx context.Context,
	clusterName string,
) (string, error) {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("failed to discover nodes for secret sync: %w", err)
	}

	for _, node := range nodes {
		if node.Role == RoleControlPlane {
			return node.IP, nil
		}
	}

	return "", fmt.Errorf("%w: cluster %q", ErrNoControlPlaneForSecretSync, clusterName)
}

// fetchClusterSecretsAndEndpoint connects to a control-plane node via the Talos
// API, fetches its running MachineConfig, and extracts the PKI secrets bundle
// and cluster endpoint. The endpoint is read from the running config (not
// derived from node IPs) so that HA clusters with multiple control-plane nodes
// always produce a deterministic endpoint.
func (p *Provisioner) fetchClusterSecretsAndEndpoint(
	ctx context.Context,
	cpIP string,
) (*secrets.Bundle, talosconfig.Provider, string, error) {
	// The default nodeConfigFetcher retries transient gRPC failures (flaky TLS
	// handshakes to apid on public IPs). Keeping this path on the shared fetcher
	// also lets tests pin endpoint propagation without opening a real Talos API.
	runningConfig, err := p.nodeConfigFetcher(ctx, cpIP)
	if err != nil {
		return nil, nil, "", err
	}

	existingSecrets, err := secrets.NewBundleFromConfig(
		secrets.NewFixedClock(time.Now()),
		runningConfig,
	)
	if err != nil {
		return nil, nil, "", fmt.Errorf("extracting secrets bundle from running config: %w", err)
	}

	// Read the endpoint from the running cluster's config rather than deriving
	// it from node IPs. This avoids non-deterministic ordering in HA clusters
	// where getNodesByRole may return a different first CP node between updates.
	// Falls back to cpIP if the running config has no endpoint set.
	endpointIP := clusterEndpointHostname(runningConfig)
	if endpointIP == "" {
		endpointIP = cpIP
	}

	// The running config can carry a dead endpoint — a floating IP that was
	// attached but never claimed on the node (ksail#6070) — and adopting it
	// verbatim would re-record the dead address into the rebuilt bundle. cpIP
	// is the node this sync just fetched the config from, so it is known
	// reachable.
	endpointIP = p.verifiedEndpointIP(ctx, endpointIP, cpIP, secretsSyncEndpointProbeTimeout)

	return existingSecrets, runningConfig, endpointIP, nil
}
