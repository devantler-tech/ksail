package talosprovisioner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosconfigtypes "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	taloscontainer "github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/encoder"
	"github.com/siderolabs/talos/pkg/machinery/config/generate/secrets"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	talosresconfig "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

// fingerprintLength is the number of hex characters shown for a machine-config
// fingerprint in the change summary — enough to distinguish two renders at a
// glance without dumping the whole config into the table.
const fingerprintLength = 12

// redactedSecretPlaceholder replaces secret values before diffing/fingerprinting
// so the comparison never trips on PKI and any surfaced diff is safe to print.
const redactedSecretPlaceholder = "<redacted>"

// maxDriftDiffLines caps how much of the machine-config diff is echoed to the
// change summary so it stays readable; the full config is re-applied regardless.
const maxDriftDiffLines = 60

// managedNodeAnnotationKeys records which machine.nodeAnnotations keys came
// from KSail's desired patch set on the previous successful render. The marker
// lets a later render distinguish an intentionally removed KSail key from a
// live-only key owned by another controller.
const managedNodeAnnotationKeys = "ksail.devantler.tech/managed-node-annotation-keys"

// bootstrapManagedNodeAnnotationKeys is an explicit, one-time migration input
// for clusters that predate ownership tracking. It is consumed from the desired
// patch and never applied to a node; operators list legacy KSail-owned keys here
// when removing them during the first update after upgrading KSail.
const bootstrapManagedNodeAnnotationKeys = "ksail.devantler.tech/bootstrap-managed-node-annotation-keys"

// maxNodeAnnotationBytes matches Kubernetes' aggregate annotation key/value
// limit. Ownership metadata is stored in the same map, so KSail must account for
// its bytes before returning a config that Talos would later reject on apply.
const maxNodeAnnotationBytes = 256 * 1024

// MachineConfigField is the change field reported when the desired Talos machine
// config differs from what is running on the nodes.
const MachineConfigField = "machine.config"

// errNoRoleConfig is returned when the desired config has no machine config for a
// node's role (control-plane/worker) — an unexpected state for a valid cluster.
var errNoRoleConfig = errors.New("no Talos machine config available for node role")

// errMissingControlPlanePKI is returned when the secrets source used to realign a
// desired config lacks the cluster CA private key. That key lives only on
// control-plane nodes; worker configs carry certificates but no CA private keys.
// Seeding a full config-bundle regeneration from a worker config therefore fails
// deep inside Talos with an opaque "failed to parse PEM block" (#4963). Surfacing
// this named error instead makes the precondition actionable.
var errMissingControlPlanePKI = errors.New(
	"secrets source lacks control-plane PKI (cluster CA private key); " +
		"a control-plane node's config is required to realign worker configs",
)

// errManagedNodeAnnotationKeysExpectedJSONArray is returned when the persisted
// ownership marker is valid JSON but not an array (for example, JSON null).
var errManagedNodeAnnotationKeysExpectedJSONArray = errors.New(
	"decode managed node-annotation keys: expected JSON array",
)

var errManagedNodeAnnotationKeysReserved = errors.New(
	"managed node-annotation ownership key is reserved by KSail",
)

var errNodeAnnotationOwnershipMetadataLimit = errors.New(
	"node annotations exceed 256 KiB after ownership metadata",
)

// detectInPlaceMachineConfigDrift reports whether the desired Talos machine
// config (base config + current patch files) differs from what is running on the
// cluster, returning one in-place change per role (control-plane, worker) that
// has drifted.
//
// Talos patch files (everything under talos/, e.g. sysctls, kubelet config,
// user namespaces, registries, API-server flags) are NOT part of ksail's
// ClusterSpec, so the spec-level diff engine cannot see them. This compares the
// fully *regenerated* desired config against the running node config, which
// catches any patch change generally — additions, edits, AND removals (a key
// dropped from a patch file is simply absent from the regenerated config).
//
// The control-plane nodes and the worker nodes are inspected so that role-scoped
// patches are detected on the role they actually target: worker-scoped patches
// (talos/workers/) never reach the control-plane config, so a control-plane-only
// check would silently miss them — and the apply path, which is already
// role-correct, would never run because nothing was detected. The control-plane
// node covers cluster-wide (talos/cluster/) and control-plane-scoped
// (talos/control-planes/) patches; the worker nodes cover cluster-wide and
// worker-scoped patches.
//
// The desired config is realigned with the running cluster's PKI and endpoint,
// and the node-managed sections that ksail injects post-generation at create
// (registry-mirror endpoints, cert SANs — see buildDesiredNodeConfig) are grafted
// from the running config, so none of those read as drift. The diff itself uses
// configdiff.DiffConfigs — the canonical, comments-stripped diff that
// `talosctl apply-config --dry-run` uses — with secrets redacted on both sides.
//
// applyInPlaceConfigChanges applies the very same desired config to every node,
// so detection and apply are consistent (including removals).
//
// Caveats:
//   - Omni-managed clusters are skipped (Omni owns node configuration).
func (p *Provisioner) detectInPlaceMachineConfigDrift(
	ctx context.Context,
	clusterName string,
) ([]clusterupdate.Change, error) {
	if p.talosConfigs == nil || p.omniOpts != nil {
		return nil, nil
	}

	// List the cluster's nodes once; both the control-plane and worker drift checks
	// resolve their representative node from this single listing.
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to discover nodes for config comparison: %w", err)
	}

	// The cluster PKI (CA private key) needed to realign any regenerated config
	// lives only on control-plane nodes; resolve one control-plane config up front
	// and reuse it as the secrets source for both drift checks (worker configs
	// carry no CA private key — see #4963).
	cpRunning, found, err := p.fetchNodeConfigForRole(ctx, nodes, RoleControlPlane)
	if err != nil {
		return nil, err
	}

	// No reachable control-plane node (e.g. cluster not yet up): nothing to compare.
	if !found {
		return nil, nil
	}

	// Control-plane node: catches cluster-wide and control-plane-scoped patch drift.
	changes, err := p.detectControlPlaneConfigDrift(ctx, nodes, cpRunning)
	if err != nil {
		return nil, err
	}

	// Worker nodes: catch worker-scoped patch drift, invisible to the
	// control-plane check above. The control-plane config supplies the PKI.
	//
	// Best-effort: a worker being unreachable must not suppress the control-plane
	// drift already detected (and pushed), so a worker-detection failure is logged
	// and skipped rather than aborting the whole detection.
	workerChanges, workerErr := p.detectWorkerMachineConfigDrift(ctx, nodes, cpRunning)
	if workerErr != nil {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Failed to detect worker machine config drift: %v\n",
			workerErr,
		)

		return changes, nil
	}

	return append(changes, workerChanges...), nil
}

// detectControlPlaneConfigDrift compares every control plane with its desired config
// and returns the first drift found. One node cannot stand for the others: a roll
// that stopped part-way leaves the first control planes on the new config and the
// rest on the old one (#8633). cpRunning is the config of the first control plane.
//
// A further control plane that cannot be read is logged and skipped, so it does not
// hide drift on the others.
func (p *Provisioner) detectControlPlaneConfigDrift(
	ctx context.Context,
	nodes []nodeWithRole,
	cpRunning talosconfig.Provider,
) ([]clusterupdate.Change, error) {
	changes, err := p.detectRoleMachineConfigDrift(cpRunning, cpRunning, RoleControlPlane)
	if err != nil || (len(changes) > 0 && !onlyKubernetesUpgrade(changes)) {
		return changes, err
	}

	// The first control plane is the one just compared.
	others, err := p.detectConfigDriftOnNodes(
		ctx, nodesWithRole(nodes, RoleControlPlane)[1:], cpRunning,
	)
	if err != nil || len(changes) == 0 || (len(others) > 0 && !onlyKubernetesUpgrade(others)) {
		return others, err
	}

	return changes, nil
}

// onlyKubernetesUpgrade reports whether the upgrade to the pinned Kubernetes version
// accounts for the whole drift. Such a drift must not hide another one on a later node.
func onlyKubernetesUpgrade(changes []clusterupdate.Change) bool {
	return !slices.ContainsFunc(changes, func(change clusterupdate.Change) bool {
		left := change.SettingsAfterKubernetesUpgrade

		return left == nil || len(*left) > 0
	})
}

// detectWorkerMachineConfigDrift compares the desired worker config (base +
// cluster/worker patch files) against every worker, returning the first drift found.
// One worker cannot stand for the others: only the older ones may still hold a
// setting that has since left the patch files (#9249). It is a no-op (no changes)
// when the cluster has no worker nodes. secretsSource must be a control-plane
// config: worker configs carry no cluster CA private key, so the desired-config
// rebuild is seeded from the control-plane PKI (#4963), exactly as the apply path
// threads it.
func (p *Provisioner) detectWorkerMachineConfigDrift(
	ctx context.Context,
	nodes []nodeWithRole,
	secretsSource talosconfig.Provider,
) ([]clusterupdate.Change, error) {
	return p.detectConfigDriftOnNodes(ctx, nodesWithRole(nodes, RoleWorker), secretsSource)
}

// detectConfigDriftOnNodes compares the given nodes with their desired config and
// returns the first drift found. A node that cannot be read is logged and skipped,
// so it does not hide drift on the others.
func (p *Provisioner) detectConfigDriftOnNodes(
	ctx context.Context,
	nodes []nodeWithRole,
	secretsSource talosconfig.Provider,
) ([]clusterupdate.Change, error) {
	var upgradeOnly []clusterupdate.Change

	for _, node := range nodes {
		running, fetchErr := p.nodeConfigFetcher(ctx, node.IP)
		if fetchErr != nil {
			p.logf("  ⚠ Failed to compare the machine config of %s: %v\n", node.IP, fetchErr)

			continue
		}

		changes, err := p.detectRoleMachineConfigDrift(running, secretsSource, node.Role)
		if err != nil || (len(changes) > 0 && !onlyKubernetesUpgrade(changes)) {
			return changes, err
		}

		if len(upgradeOnly) == 0 {
			upgradeOnly = changes
		}
	}

	return upgradeOnly, nil
}

// nodesWithRole returns the nodes that have the given role, in their order.
func nodesWithRole(nodes []nodeWithRole, role string) []nodeWithRole {
	var matching []nodeWithRole

	for _, node := range nodes {
		if node.Role == role {
			matching = append(matching, node)
		}
	}

	return matching
}

// detectRoleMachineConfigDrift reports patch drift for the given node role.
// Docker mirror changes must be reported before live mirrors are grafted into
// the desired config for in-place updates. secretsSource supplies the cluster PKI
// for the desired-config rebuild and must be a control-plane config (see
// buildDesiredNodeConfig); pass running itself for the control-plane role.
func (p *Provisioner) detectRoleMachineConfigDrift(
	running, secretsSource talosconfig.Provider,
	role string,
) ([]clusterupdate.Change, error) {
	if p.dockerMirrorConfigChanged(running, role) {
		return []clusterupdate.Change{dockerMirrorRecreateChange(role)}, nil
	}

	desired, err := p.buildDesiredNodeConfig(running, secretsSource, role)
	if err != nil {
		return nil, err
	}

	diff, err := machineConfigDiff(running, desired)
	if err != nil {
		return nil, err
	}

	if diff == "" {
		return nil, nil
	}

	settings, err := machineConfigChangedSettings(running, desired)
	if err != nil {
		return nil, err
	}

	afterUpgrade, err := p.settingsAfterKubernetesUpgrade(running, secretsSource, role)
	if err != nil {
		return nil, err
	}

	changes := []clusterupdate.Change{
		{
			Field:           MachineConfigField,
			OldValue:        configFingerprint(running),
			NewValue:        configFingerprint(desired),
			ChangedSettings: &settings,
			Category:        clusterupdate.ChangeCategoryInPlace,
			Reason:          machineConfigChangeReason(role, settings),

			SettingsAfterKubernetesUpgrade: afterUpgrade,
		},
	}

	// Every node differs before a Kubernetes upgrade, so its images are not worth a diff each.
	if !onlyKubernetesUpgrade(changes) {
		p.logMachineConfigDrift(diff, settings)
	}

	return changes, nil
}

func dockerMirrorRecreateChange(role string) clusterupdate.Change {
	return clusterupdate.Change{
		Field:    "machine.registries.mirrors",
		OldValue: "running configuration",
		NewValue: "project configuration",
		Category: clusterupdate.ChangeCategoryRecreateRequired,
		Reason: fmt.Sprintf(
			"Recreate the Talos Docker cluster to apply registry mirror changes to %s nodes",
			role,
		),
	}
}

// settingsAfterKubernetesUpgrade returns the settings that still differ once the pinned
// Kubernetes version runs. A real update upgrades first and compares again, so a dry run
// needs this to tell a changed patch from the upgrade itself. It returns nil when no other
// version is pinned than the one that runs.
func (p *Provisioner) settingsAfterKubernetesUpgrade(
	running, secretsSource talosconfig.Provider,
	role string,
) (*[]string, error) {
	runningVersion := talosconfigmanager.KubernetesVersionFromProvider(secretsSource)
	if !p.pinsKubernetesVersion() || runningVersion == "" ||
		strings.TrimPrefix(runningVersion, "v") ==
			strings.TrimPrefix(p.talosConfigs.KubernetesVersion(), "v") {
		return nil, nil //nolint:nilnil // nil says that the upgrade changes nothing here.
	}

	desired, err := p.desiredNodeConfig(running, secretsSource, role, false, nil)
	if err != nil {
		return nil, err
	}

	settings, err := machineConfigChangedSettings(running, desired)
	if err != nil {
		return nil, err
	}

	return &settings, nil
}

// pinsKubernetesVersion reports whether spec.cluster.kubernetesVersion is set.
func (p *Provisioner) pinsKubernetesVersion() bool {
	return p.options != nil && strings.TrimSpace(p.options.KubernetesVersion) != ""
}

// buildDesiredNodeConfig produces the config ksail wants on a node: the freshly
// regenerated config (base + current patch files) for the node's role, realigned
// with the running cluster's PKI and endpoint, then with the node-managed sections
// grafted from the running config.
//
// Regenerating (rather than patching the running config) is what makes patch
// *removals* detectable: a key dropped from a patch file is simply absent from
// the regenerated config. The graft then restores the settings ksail injects
// post-generation at create — which are not user patches and must not read as
// drift. secretsSource supplies the cluster PKI for realignment and must be a
// control-plane node's config (see the body); pass nil to use running. It returns
// an error if the secrets source lacks control-plane PKI, if secret/endpoint
// alignment fails, or if the desired config has no machine config for the role.
func (p *Provisioner) buildDesiredNodeConfig(
	running talosconfig.Provider,
	secretsSource talosconfig.Provider,
	role string,
	poolPatches ...string,
) (talosconfig.Provider, error) {
	return p.desiredNodeConfig(
		running, secretsSource, role, p.pinsKubernetesVersion(), poolPatches,
	)
}

// desiredNodeConfig is buildDesiredNodeConfig for the pinned Kubernetes version, or for the
// running one when usePin is false.
func (p *Provisioner) desiredNodeConfig(
	running, secretsSource talosconfig.Provider,
	role string,
	usePin bool,
	poolPatches []string,
) (talosconfig.Provider, error) {
	aligned, err := p.alignSecretsFromSource(running, secretsSource)
	if err != nil {
		return nil, err
	}

	// Most updates must preserve the endpoint the node currently runs. A
	// floating-IP reconcile is the exception: updateConfigsWithEndpoint has just
	// made the desired bundle authoritative by pairing its endpoint with an
	// HCloud VIP. Replacing that endpoint with the stale running direct-node IP
	// would undo the reconcile immediately before the in-place push (#5947).
	// The disable transition is the mirror case: the desired direct-node
	// endpoint must replace the running floating IP (#6032).
	if !p.hasDesiredHetznerFloatingIPEndpoint() && !p.revertFloatingIPEndpoint {
		endpointIP := clusterEndpointHostname(running)
		if endpointIP != "" {
			aligned, err = aligned.WithEndpoint(endpointIP)
			if err != nil {
				return nil, fmt.Errorf("align endpoint for config comparison: %w", err)
			}
		}
	}

	// Align the Kubernetes version from secretsSource (a control-plane config),
	// not running: a parsed worker config has no explicit kube-apiserver image, so
	// its KubernetesVersionFromProvider resolves to the Talos machinery's bundled
	// default version rather than the cluster's actual running version — which
	// would read as (and apply) a phantom worker kubelet upgrade on every update.
	// The control-plane config carries the authoritative apiserver version. For the
	// control-plane drift path secretsSource == running, so this is a no-op there.
	if !usePin {
		aligned, err = alignKubernetesVersion(aligned, secretsSource)
		if err != nil {
			return nil, err
		}
	}

	desired := aligned.ControlPlane()
	if role == RoleWorker {
		desired = aligned.Worker()
	}

	if desired == nil {
		return nil, fmt.Errorf("%w: %s", errNoRoleConfig, role)
	}

	return p.finishDesiredNodeConfig(desired, running, poolPatches)
}

// finishDesiredNodeConfig applies pool patches before restoring the values
// managed by the node and provider.
func (p *Provisioner) finishDesiredNodeConfig(
	desired, running talosconfig.Provider,
	poolPatches []string,
) (talosconfig.Provider, error) {
	desired, err := applyAutoscalerPoolPatches(desired, poolPatches)
	if err != nil {
		return nil, err
	}

	grafted, err := graftNodeManagedSectionsFor(desired, running, !p.revertFloatingIPEndpoint)
	if err != nil {
		return nil, err
	}

	grafted, err = graftEndpointCertSANs(grafted, running, p.endpointCertSANs(running))
	if err != nil {
		return nil, err
	}

	return graftNodeHostname(grafted, running)
}

// hasDesiredHetznerFloatingIPEndpoint reports whether the desired bundle carries
// a self-consistent HCloud VIP and matching cluster endpoint. That pair is only
// present after floating-IP reconciliation (or an equivalent explicit desired
// patch), so it is safe to treat as authoritative over stale running endpoints.
// The control-plane config is the source of truth for both control-plane and
// worker rebuilds because only control planes carry the VIP block.
func (p *Provisioner) hasDesiredHetznerFloatingIPEndpoint() bool {
	if p.talosConfigs == nil {
		return false
	}

	controlPlane := p.talosConfigs.ControlPlane()
	if controlPlane == nil || controlPlane.K8sClusterConfig() == nil ||
		controlPlane.K8sClusterConfig().ClusterEndpoint() == nil {
		return false
	}

	endpointIP := controlPlane.K8sClusterConfig().ClusterEndpoint().Hostname()

	return hasHetznerFloatingIPConfig(controlPlane, endpointIP)
}

// alignSecretsFromSource regenerates the desired config bundle realigned with the
// running cluster's PKI. That PKI must come from a control-plane node: worker
// configs carry only certificates (no CA private keys, no etcd/aggregator/
// service-account material), so seeding the rebuild from a worker config fails
// inside Talos with an opaque "failed to parse PEM block" (#4963). secretsSource
// falls back to running only when no explicit source is given — valid when running
// is itself a control-plane config (e.g. drift detection).
func (p *Provisioner) alignSecretsFromSource(
	running, secretsSource talosconfig.Provider,
) (*talosconfigmanager.Configs, error) {
	if secretsSource == nil {
		secretsSource = running
	}

	if !hasControlPlanePKI(secretsSource) {
		return nil, errMissingControlPlanePKI
	}

	bundle, err := secrets.NewBundleFromConfig(secrets.NewFixedClock(time.Now()), secretsSource)
	if err != nil {
		return nil, fmt.Errorf("derive secrets bundle for config comparison: %w", err)
	}

	aligned, err := p.talosConfigs.WithSecrets(bundle)
	if err != nil {
		return nil, fmt.Errorf("align secrets for config comparison: %w", err)
	}

	return aligned, nil
}

// graftNodeHostname preserves the per-node static hostname
// (machine.network.hostname) that ksail injects post-generation on Hetzner nodes
// via patchTalosHostname at create/scale time — so the Hetzner CCM can match the
// Kubernetes Node to its server. That hostname is neither in the base config nor
// in any user patch, so a freshly regenerated desired config omits it and instead
// carries the SDK's default standalone HostnameConfig document (auto: stable).
// Grafting it here keeps the hostname out of the drift diff and, on apply,
// prevents the node from re-registering under a generated talos-xxxxx name on its
// next reboot (e.g. during a Talos OS upgrade via `ksail cluster update`).
//
// When the running node has no static hostname (e.g. Docker nodes, which derive
// their hostname from the container), desired is returned unchanged so its own
// HostnameConfig document — which already matches running — is preserved.
func graftNodeHostname(
	desired, running talosconfig.Provider,
) (talosconfig.Provider, error) {
	runningRaw := running.RawV1Alpha1()
	if runningRaw == nil {
		return desired, nil
	}

	hostname := runningRaw.Hostname()
	if hostname == "" {
		return desired, nil
	}

	desiredBytes, err := desired.Bytes()
	if err != nil {
		return nil, fmt.Errorf("encode desired config for hostname graft: %w", err)
	}

	// patchTalosHostname sets machine.network.hostname and strips the conflicting
	// standalone HostnameConfig document, mirroring the create-time transform so
	// the grafted config matches what the node already runs.
	patched, err := patchTalosHostname(desiredBytes, hostname)
	if err != nil {
		return nil, fmt.Errorf("graft node hostname %q: %w", hostname, err)
	}

	provider, err := configloader.NewFromBytes(patched)
	if err != nil {
		return nil, fmt.Errorf("reload config after hostname graft: %w", err)
	}

	return provider, nil
}

// hasControlPlanePKI reports whether a config provider carries the cluster CA
// private key. That key is present only on control-plane nodes; worker configs
// include the cluster CA certificate but not its key. Without it, regenerating a
// full Talos config bundle (which re-issues certificates) cannot proceed and Talos
// fails with an opaque "failed to parse PEM block".
func hasControlPlanePKI(provider talosconfig.Provider) bool {
	if provider == nil {
		return false
	}

	caConfig := provider.K8sAPIServerCAConfig()
	if caConfig == nil {
		return false
	}

	ca := caConfig.IssuingCA()

	return ca != nil && len(ca.Key) > 0
}

// alignKubernetesVersion renders the desired config at the Kubernetes version
// already running on the cluster, for a user who has not pinned one
// (spec.cluster.kubernetesVersion). Without this, an unrelated update would
// regenerate the desired config at KSail's built-in default — which, after KSail
// bumps that default, reads as an unrequested (and possibly Talos-incompatible)
// Kubernetes upgrade. When a version is pinned, callers leave the pin in place so
// an intentional change is still detected and applied.
//
// versionSource is the running config the version is read from; callers pass a
// control-plane config because only it carries the authoritative kube-apiserver
// image tag (a parsed worker config defaults that image to the Talos machinery's
// bundled version).
func alignKubernetesVersion(
	aligned *talosconfigmanager.Configs,
	versionSource talosconfig.Provider,
) (*talosconfigmanager.Configs, error) {
	runningVersion := talosconfigmanager.KubernetesVersionFromProvider(versionSource)
	if runningVersion == "" {
		return aligned, nil
	}

	updated, err := aligned.WithKubernetesVersion(runningVersion)
	if err != nil {
		return nil, fmt.Errorf("align Kubernetes version for config comparison: %w", err)
	}

	return updated, nil
}

// graftNodeManagedSections copies machine-config state that must survive a
// regeneration — registry mirrors/auth, cert SANs, externally managed node
// annotations, and the Hetzner HCloud VIP endpoint — from the running config
// into the desired config, so it does not read as removable drift.
//
// If ksail gains another post-generation machine-config transform, graft its
// section here too (otherwise it will surface as phantom drift). The per-node
// hostname is a separate-document transform, so it is grafted in graftNodeHostname
// rather than here.
//
// graftNodeManagedSections is graftNodeManagedSectionsFor with the runtime HCloud
// VIP preserved, the behaviour every update needs except the floating-IP disable
// transition.
func graftNodeManagedSections(
	desired, running talosconfig.Provider,
) (talosconfig.Provider, error) {
	return graftNodeManagedSectionsFor(desired, running, true)
}

// graftNodeManagedSectionsFor grafts the node-managed sections, including the
// runtime HCloud VIP only when preserveHCloudVIP is set. The floating-IP disable
// transition (#6032) passes false so the in-place push strips the VIP.
func graftNodeManagedSectionsFor(
	desired, running talosconfig.Provider,
	preserveHCloudVIP bool,
) (talosconfig.Provider, error) {
	runningRaw := running.RawV1Alpha1()
	if runningRaw == nil || runningRaw.MachineConfig == nil {
		return desired, nil
	}

	// Under the Talos 1.14 contract the node annotations live in the
	// KubeNodeConfig document, and Talos refuses a v1alpha1 machine.nodeAnnotations
	// next to it, so the annotation graft follows the desired config's layout.
	multiDocAnnotations := hasKubeNodeConfig(desired)

	grafted, err := desired.PatchV1Alpha1(func(cfg *v1alpha1.Config) error {
		if cfg.MachineConfig == nil {
			return nil
		}

		return graftMachineSections(
			cfg.MachineConfig,
			runningRaw.MachineConfig,
			preserveHCloudVIP,
			!multiDocAnnotations,
		)
	})
	if err != nil {
		return nil, fmt.Errorf("graft node-managed config sections: %w", err)
	}

	if multiDocAnnotations {
		grafted, err = graftKubeNodeAnnotations(grafted, running)
		if err != nil {
			return nil, fmt.Errorf("graft node-managed config sections: %w", err)
		}
	}

	return grafted, nil
}

// graftMachineSections grafts the v1alpha1 machine sections, including
// machine.nodeAnnotations when legacyAnnotations is set.
//
//nolint:staticcheck // MachineRegistries is deprecated but still functional in Talos v1.x
func graftMachineSections(
	desired, running *v1alpha1.MachineConfig,
	preserveHCloudVIP, legacyAnnotations bool,
) error {
	graftMachineRegistries(&desired.MachineRegistries, &running.MachineRegistries)
	// Cert SANs: preserve create-time SANs only when the desired config has no
	// authoritative refreshed set (for example after a topology change).
	if len(desired.MachineCertSANs) == 0 {
		desired.MachineCertSANs = running.MachineCertSANs
	}

	if legacyAnnotations {
		err := graftLegacyNodeAnnotations(desired, running)
		if err != nil {
			return err
		}
	}

	if preserveHCloudVIP {
		graftHCloudVIP(desired, running)
	}

	return nil
}

// graftMachineRegistries carries over the registry mirrors, and the sign-ins of
// mirrored hosts, that ApplyMirrorRegistries injects at create. KSail writes a sign-in
// only for a host it also mirrors, so any other entry came from a patch file and
// follows the desired config. Copying it instead would keep a sign-in on the nodes for
// good after its patch was removed, and hide it from the plan (#9249). For a mirrored
// host, a sign-in in the patch files wins over the one on the node.
func graftMachineRegistries(desired, running *v1alpha1.RegistriesConfig) {
	for host := range running.RegistryMirrors {
		injected := running.RegistryConfig[host]
		if injected == nil {
			continue
		}

		entry := *injected
		if patched := desired.RegistryConfig[host]; patched != nil {
			entry = *patched
			if entry.RegistryAuth == nil {
				entry.RegistryAuth = injected.RegistryAuth
			}
		}

		if desired.RegistryConfig == nil {
			desired.RegistryConfig = make(map[string]*v1alpha1.RegistryConfig)
		}

		desired.RegistryConfig[host] = &entry
	}

	desired.RegistryMirrors = running.RegistryMirrors
}

// hasKubeNodeConfig reports whether a config carries a KubeNodeConfig document,
// which owns the node labels, annotations and taints under the 1.14 contract.
func hasKubeNodeConfig(provider talosconfig.Provider) bool {
	return kubeNodeConfigDocument(provider) != nil
}

func kubeNodeConfigDocument(provider talosconfig.Provider) *k8s.KubeNodeConfigV1Alpha1 {
	for _, document := range provider.Documents() {
		if nodeConfig, ok := document.(*k8s.KubeNodeConfigV1Alpha1); ok {
			return nodeConfig
		}
	}

	return nil
}

// graftLegacyNodeAnnotations grafts machine.nodeAnnotations for configs
// rendered under a contract that predates the KubeNodeConfig document.
//
//nolint:staticcheck // machine.nodeAnnotations is the annotation field of pre-1.14 contracts
func graftLegacyNodeAnnotations(desired, running *v1alpha1.MachineConfig) error {
	annotations, err := graftExternalNodeAnnotations(
		desired.MachineNodeAnnotations,
		running.MachineNodeAnnotations,
	)
	if err != nil {
		return err
	}

	desired.MachineNodeAnnotations = annotations

	return nil
}

// graftKubeNodeAnnotations grafts the KubeNodeConfig annotations. A running
// config rendered before the 1.14 contract still carries them in
// machine.nodeAnnotations, so that is the live source when it has no
// KubeNodeConfig document.
func graftKubeNodeAnnotations(
	desired, running talosconfig.Provider,
) (talosconfig.Provider, error) {
	runningAnnotations := legacyNodeAnnotations(running)
	if runningNode := kubeNodeConfigDocument(running); runningNode != nil {
		runningAnnotations = runningNode.AnnotationsConfig
	}

	grafted, err := taloscontainer.PatchDocument(
		desired,
		func(node *k8s.KubeNodeConfigV1Alpha1) error {
			annotations, err := graftExternalNodeAnnotations(
				node.AnnotationsConfig,
				runningAnnotations,
			)
			if err != nil {
				return err
			}

			node.AnnotationsConfig = annotations

			return nil
		},
	)
	if err != nil {
		return nil, fmt.Errorf("graft KubeNodeConfig annotations: %w", err)
	}

	return grafted, nil
}

//nolint:staticcheck // reads the annotation field of configs rendered before the 1.14 contract
func legacyNodeAnnotations(provider talosconfig.Provider) map[string]string {
	raw := provider.RawV1Alpha1()
	if raw == nil || raw.MachineConfig == nil {
		return nil
	}

	return raw.MachineConfig.MachineNodeAnnotations
}

// graftExternalNodeAnnotations is the node-annotation graft shared by both
// config layouts. Node annotations are a shared extension map: KSail owns keys
// present in its rendered desired config, and live-only keys are preserved so
// another controller can annotate nodes without making every KSail update
// delete those entries and re-apply the whole machine config (#6549). Desired
// values win on collisions, while the managed-key marker prevents a key removed
// from KSail's patch set from being reclassified as external and copied back.
// It returns the desired map, allocated when the graft adds the first entry.
func graftExternalNodeAnnotations(
	desired, running map[string]string,
) (map[string]string, error) {
	previousOwnedKeys, hasMarker, err := resolvePreviousNodeAnnotationKeys(desired, running)
	if err != nil {
		return nil, err
	}

	currentOwnedKeys := nodeAnnotationKeys(desired)
	sort.Strings(currentOwnedKeys)

	if desired == nil && (len(running) > 0 || hasMarker) {
		desired = make(map[string]string, len(running)+1)
	}

	mergeExternalNodeAnnotations(desired, running, previousOwnedKeys)

	err = persistNodeAnnotationOwnership(desired, currentOwnedKeys, hasMarker)
	if err != nil {
		return nil, err
	}

	return desired, nil
}

func resolvePreviousNodeAnnotationKeys(
	desired, running map[string]string,
) (map[string]struct{}, bool, error) {
	if _, claimsOwnershipMarker := desired[managedNodeAnnotationKeys]; claimsOwnershipMarker {
		return nil, false, errManagedNodeAnnotationKeysReserved
	}

	bootstrapOwnedKeys, hasBootstrapMarker, err := previousNodeAnnotationKeys(
		desired,
		bootstrapManagedNodeAnnotationKeys,
	)
	if err != nil {
		return nil, false, fmt.Errorf("decode bootstrap managed node-annotation keys: %w", err)
	}

	// The bootstrap directive is input only. Strip it before deriving the current
	// ownership set and before returning a config that Talos can apply.
	delete(desired, bootstrapManagedNodeAnnotationKeys)

	previousOwnedKeys, hasRunningMarker, err := previousNodeAnnotationKeys(
		running,
		managedNodeAnnotationKeys,
	)
	if err != nil {
		return nil, false, err
	}

	if !hasRunningMarker && hasBootstrapMarker {
		previousOwnedKeys = bootstrapOwnedKeys
	}

	return previousOwnedKeys, hasRunningMarker || hasBootstrapMarker, nil
}

func persistNodeAnnotationOwnership(
	annotations map[string]string,
	currentOwnedKeys []string,
	hasMarker bool,
) error {
	if hasMarker || len(currentOwnedKeys) > 0 {
		encodedKeys, err := json.Marshal(currentOwnedKeys)
		if err != nil {
			return fmt.Errorf("encode managed node-annotation keys: %w", err)
		}

		annotations[managedNodeAnnotationKeys] = string(encodedKeys)

		annotationBytes := nodeAnnotationBytes(annotations)
		if annotationBytes > maxNodeAnnotationBytes {
			return fmt.Errorf(
				"%w: %d bytes",
				errNodeAnnotationOwnershipMetadataLimit,
				annotationBytes,
			)
		}
	}

	return nil
}

func nodeAnnotationBytes(annotations map[string]string) int {
	total := 0
	for key, value := range annotations {
		total += len(key) + len(value)
	}

	return total
}

func mergeExternalNodeAnnotations(
	desired, running map[string]string,
	previousOwnedKeys map[string]struct{},
) {
	for key, value := range running {
		if key == managedNodeAnnotationKeys {
			continue
		}

		if _, ownedNow := desired[key]; ownedNow {
			continue
		}

		if _, ownedBefore := previousOwnedKeys[key]; ownedBefore {
			continue
		}

		desired[key] = value
	}
}

func nodeAnnotationKeys(annotations map[string]string) []string {
	keys := make([]string, 0, len(annotations))
	for key := range annotations {
		if key != managedNodeAnnotationKeys && key != bootstrapManagedNodeAnnotationKeys {
			keys = append(keys, key)
		}
	}

	return keys
}

func previousNodeAnnotationKeys(
	annotations map[string]string,
	markerKey string,
) (map[string]struct{}, bool, error) {
	markerValue, hasMarker := annotations[markerKey]
	if !hasMarker {
		return nil, false, nil
	}

	var keys []string

	err := json.Unmarshal([]byte(markerValue), &keys)
	if err != nil {
		return nil, true, fmt.Errorf("decode managed node-annotation keys: %w", err)
	}

	if keys == nil {
		return nil, true, errManagedNodeAnnotationKeysExpectedJSONArray
	}

	keySet := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		keySet[key] = struct{}{}
	}

	return keySet, true, nil
}

// graftHCloudVIP preserves the runtime-injected Hetzner VIP on its network
// interface. When the desired config already declares that interface, only the
// VIP and its DHCP prerequisite are grafted so unrelated user-owned interface
// changes remain visible as drift.
//
//nolint:staticcheck // Talos v1alpha1 machine networking remains the active config API
func graftHCloudVIP(desired, running *v1alpha1.MachineConfig) {
	if running.MachineNetwork == nil || machineNetworkHasHCloudVIP(desired.MachineNetwork) {
		return
	}

	for _, runningDevice := range running.MachineNetwork.NetworkInterfaces {
		if !deviceHasHCloudVIP(runningDevice) {
			continue
		}

		if desired.MachineNetwork == nil {
			desired.MachineNetwork = new(v1alpha1.NetworkConfig)
		}

		desiredDevice := networkDeviceByInterface(
			desired.MachineNetwork.NetworkInterfaces,
			runningDevice.DeviceInterface,
		)
		if desiredDevice == nil {
			runningIdentity := runningDevice.DeepCopy()

			graftedDevice := &v1alpha1.Device{
				DeviceInterface: runningIdentity.DeviceInterface,
				DeviceSelector:  runningIdentity.DeviceSelector,
				DeviceVIPConfig: runningDevice.DeviceVIPConfig.DeepCopy(),
			}
			if runningDevice.DeviceDHCP != nil {
				dhcp := *runningDevice.DeviceDHCP
				graftedDevice.DeviceDHCP = &dhcp
			}

			desired.MachineNetwork.NetworkInterfaces = append(
				desired.MachineNetwork.NetworkInterfaces,
				graftedDevice,
			)

			continue
		}

		desiredDevice.DeviceVIPConfig = runningDevice.DeviceVIPConfig.DeepCopy()
		if runningDevice.DeviceDHCP != nil {
			dhcp := *runningDevice.DeviceDHCP
			desiredDevice.DeviceDHCP = &dhcp
		}
	}
}

// deviceHasHCloudVIP reports whether a network device carries a runtime
// Hetzner VIP declaration.
func deviceHasHCloudVIP(device *v1alpha1.Device) bool {
	return device != nil && device.DeviceVIPConfig != nil &&
		device.DeviceVIPConfig.HCloudConfig != nil
}

// machineNetworkHasHCloudVIP reports whether the desired config declares an
// authoritative Hetzner VIP that must not be replaced by stale runtime state.
//
//nolint:staticcheck // Talos v1alpha1 machine networking remains the active config API
func machineNetworkHasHCloudVIP(network *v1alpha1.NetworkConfig) bool {
	if network == nil {
		return false
	}

	for _, device := range network.NetworkInterfaces {
		if device != nil && device.DeviceVIPConfig != nil &&
			device.DeviceVIPConfig.HCloudConfig != nil {
			return true
		}
	}

	return false
}

// networkDeviceByInterface returns the declared device with name interfaceName,
// or nil when the desired config does not declare it.
func networkDeviceByInterface(
	devices v1alpha1.NetworkDeviceList,
	interfaceName string,
) *v1alpha1.Device {
	if interfaceName == "" {
		return nil
	}

	for _, device := range devices {
		if device != nil && device.DeviceInterface == interfaceName {
			return device
		}
	}

	return nil
}

// machineConfigDiff returns the Talos-native textual diff between two configs,
// with secrets redacted, after one line for each registry sign-in of which only a
// secret changed. An empty string means no difference. It delegates to
// configdiff.DiffConfigs, which encodes both sides with the canonical,
// comments-stripped encoder before diffing.
func machineConfigDiff(oldConfig, newConfig talosconfig.Provider) (string, error) {
	diff, err := configdiff.DiffConfigs(
		oldConfig.RedactSecrets(redactedSecretPlaceholder),
		newConfig.RedactSecrets(redactedSecretPlaceholder),
	)
	if err != nil {
		return "", fmt.Errorf("compute machine config diff: %w", err)
	}

	// The sign-ins come first, so the line limit of the plan cannot cut them off.
	return changedRegistrySecrets(oldConfig, newConfig) + diff, nil
}

// changedRegistrySecrets returns one line for each registry whose sign-in differs
// only in a secret. The redacted diff cannot show that, so without the line a new
// password would neither appear in the plan nor be applied.
func changedRegistrySecrets(oldConfig, newConfig talosconfig.Provider) string {
	oldSignIns := oldConfig.RegistryAuthConfigs()
	newSignIns := newConfig.RegistryAuthConfigs()

	var lines strings.Builder

	for _, host := range slices.Sorted(maps.Keys(newSignIns)) {
		before, found := oldSignIns[host]
		after := newSignIns[host]

		if found && !sameRegistrySecrets(before, after) {
			fmt.Fprintf(&lines, "registry sign-in for %s changed (values not shown)\n", host)
		}
	}

	return lines.String()
}

// sameRegistrySecrets compares the fields Talos redacts from registry sign-ins.
func sameRegistrySecrets(before, after talosconfigtypes.RegistryAuthConfig) bool {
	return before.Password() == after.Password() &&
		before.Auth() == after.Auth() &&
		before.IdentityToken() == after.IdentityToken()
}

// containerdRestartNotice says what a registry change can do although no node reboots.
const containerdRestartNotice = "Registry changes may restart containerd on Talos 1.14 and newer"

func machineConfigChangeReason(role string, settings []string) string {
	reason := fmt.Sprintf(
		"Talos machine config (patches) differs from running %s nodes; "+
			"will be re-applied without reboot",
		role,
	)

	if changesRegistries(settings) {
		reason += ". " + containerdRestartNotice
	}

	return reason
}

// changesRegistries reports whether a changed setting is part of the registry configuration.
func changesRegistries(settings []string) bool {
	return slices.ContainsFunc(settings, func(setting string) bool {
		return setting == "machine.registries" ||
			strings.HasPrefix(setting, "machine.registries.") ||
			strings.HasPrefix(setting, "RegistryAuthConfig[") ||
			strings.HasPrefix(setting, "RegistryMirrorConfig[") ||
			strings.HasPrefix(setting, "RegistryTLSConfig[")
	})
}

// logMachineConfigDrift prints the (already secret-redacted) diff so operators
// can see what changed, truncated to keep the change summary readable.
func (p *Provisioner) logMachineConfigDrift(diff string, settings []string) {
	lines := strings.Split(strings.TrimRight(diff, "\n"), "\n")
	if len(lines) > maxDriftDiffLines {
		omitted := len(lines) - maxDriftDiffLines

		lines = append(
			lines[:maxDriftDiffLines],
			fmt.Sprintf("... (%d more diff lines)", omitted),
		)
		if len(settings) > 0 {
			lines = append(lines, "Changed settings:")
			for _, setting := range settings {
				lines = append(lines, "  - "+setting)
			}
		}
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"  Machine config drift (secrets redacted):\n%s\n",
		strings.Join(lines, "\n"),
	)

	// The change table has no column for a reason, so the notice stands beside the diff.
	if changesRegistries(settings) {
		_, _ = fmt.Fprintf(p.logWriter, "  ⚠ %s\n", containerdRestartNotice)
	}
}

// configFingerprint returns a short, stable hex fingerprint of a provider's
// redacted, canonical, comments-stripped encoding — the same normalisation
// machineConfigDiff uses, so equal fingerprints mean that at most a secret differs.
func configFingerprint(provider talosconfig.Provider) string {
	canonical, err := provider.
		RedactSecrets(redactedSecretPlaceholder).
		EncodeBytes(encoder.WithComments(encoder.CommentsDisabled))
	if err != nil {
		return "unknown"
	}

	sum := sha256.Sum256(canonical)

	return hex.EncodeToString(sum[:])[:fingerprintLength]
}

// fetchRunningControlPlaneConfig discovers a control-plane node and returns its
// running Talos machine config provider. It returns (nil, false, nil) when no
// control-plane node is reachable so callers can treat "cannot compare" as "no
// detected drift" rather than failing the update.
func (p *Provisioner) fetchRunningControlPlaneConfig(
	ctx context.Context,
	clusterName string,
) (talosconfig.Provider, bool, error) {
	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return nil, false, fmt.Errorf("failed to discover nodes for config comparison: %w", err)
	}

	return p.fetchNodeConfigForRole(ctx, nodes, RoleControlPlane)
}

// fetchNodeConfigForRole returns the running Talos machine config of the first
// node of the given role from an already-discovered node set, so callers that
// need more than one role's config list the cluster's nodes only once. It returns
// (nil, false, nil) when no node of that role is present, so callers can treat
// "cannot compare" as "no detected drift" rather than failing the update.
func (p *Provisioner) fetchNodeConfigForRole(
	ctx context.Context,
	nodes []nodeWithRole,
	role string,
) (talosconfig.Provider, bool, error) {
	var nodeIP string

	for _, node := range nodes {
		if node.Role == role {
			nodeIP = node.IP

			break
		}
	}

	if nodeIP == "" {
		return nil, false, nil
	}

	config, err := p.nodeConfigFetcher(ctx, nodeIP)
	if err != nil {
		return nil, false, err
	}

	return config, true, nil
}

// fetchNodeConfig fetches the running Talos machine config provider from a single
// node by IP. A fresh client is dialed per attempt and the fetch is retried for
// transient gRPC failures (e.g. a flaky TLS handshake to apid) so one dropped
// flow doesn't abort the operation.
func (p *Provisioner) fetchNodeConfig(
	ctx context.Context,
	nodeIP string,
) (talosconfig.Provider, error) {
	var provider talosconfig.Provider

	err := p.retryTransientTalosAPICall(ctx, nodeIP, "Machine config fetch",
		func(ctx context.Context) error {
			talosClient, clientErr := p.createTalosClient(ctx, nodeIP)
			if clientErr != nil {
				return fmt.Errorf("failed to create Talos client for %s: %w", nodeIP, clientErr)
			}

			defer talosClient.Close() //nolint:errcheck

			machineConfig, fetchErr := safe.StateGet[*talosresconfig.MachineConfig](
				ctx,
				talosClient.State(),
				talosresconfig.NewMachineConfig(nil).Metadata(),
			)
			if fetchErr != nil {
				return fmt.Errorf(
					"failed to fetch running machine config from %s: %w",
					nodeIP,
					fetchErr,
				)
			}

			provider = machineConfig.Provider()

			return nil
		})
	if err != nil {
		return nil, err
	}

	return provider, nil
}
