package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	corev1client "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/util/retry"
)

// ensureHetznerInfra creates the network, firewall, placement group, and retrieves
// the SSH key needed for Hetzner cluster provisioning.
func (p *Provisioner) ensureHetznerInfra(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) (HetznerInfra, error) {
	_, _ = fmt.Fprintf(p.logWriter, "Creating infrastructure resources...\n")

	network, err := p.selectHetznerNetwork(ctx, hzProvider, clusterName)
	if err != nil {
		return HetznerInfra{}, fmt.Errorf("failed to prepare Hetzner network: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "  ✓ Network %s ready\n", network.Name)

	firewall, err := hzProvider.EnsureFirewall(ctx, clusterName, p.hetznerOpts.AllowedCIDRs)
	if err != nil {
		return HetznerInfra{}, fmt.Errorf("failed to create firewall: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "  ✓ Firewall %s created\n", firewall.Name)

	placementGroup, err := hzProvider.EnsurePlacementGroup(
		ctx,
		clusterName,
		p.hetznerOpts.PlacementGroupStrategy.String(),
		p.hetznerOpts.PlacementGroup,
	)
	if err != nil {
		return HetznerInfra{}, fmt.Errorf("failed to create placement group: %w", err)
	}

	var placementGroupID int64

	if placementGroup != nil {
		placementGroupID = placementGroup.ID
		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Placement group %s created\n", placementGroup.Name)
	} else {
		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Placement group disabled (strategy: None)\n")
	}

	// Get SSH key if configured
	var sshKeyID int64

	if p.hetznerOpts.SSHKeyName != "" {
		sshKey, keyErr := hzProvider.GetSSHKey(ctx, p.hetznerOpts.SSHKeyName)
		if keyErr != nil {
			return HetznerInfra{}, fmt.Errorf("failed to get SSH key: %w", keyErr)
		}

		if sshKey != nil {
			sshKeyID = sshKey.ID
		}
	}

	return HetznerInfra{
		NetworkID:        network.ID,
		FirewallID:       firewall.ID,
		PlacementGroupID: placementGroupID,
		SSHKeyID:         sshKeyID,
	}, nil
}

func (p *Provisioner) selectHetznerNetwork(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) (*hcloud.Network, error) {
	binding, prepared := hetzner.BootstrapResourcesFromContext(ctx)
	if !prepared {
		err := hetzner.CheckNetworkName(p.hetznerOpts.NetworkName, clusterName)
		if err != nil {
			return nil, fmt.Errorf("check network name: %w", err)
		}

		network, err := hzProvider.EnsureNetwork(ctx, clusterName, p.hetznerOpts.NetworkCIDR)
		if err != nil {
			return nil, fmt.Errorf("ensure network: %w", err)
		}

		return network, nil
	}

	name := p.hetznerOpts.NetworkName
	if name != "" && name != clusterName+hetzner.NetworkSuffix {
		return nil, fmt.Errorf(
			"%w: configured network name differs",
			hetzner.ErrBootstrapResourceMismatch,
		)
	}

	network, err := hzProvider.RequireBootstrapNetwork(
		ctx,
		binding,
		clusterName,
		p.hetznerOpts.NetworkCIDR,
	)
	if err != nil {
		return nil, fmt.Errorf("check prepared network: %w", err)
	}

	return network, nil
}

// createHetznerNodeGroups creates both control plane and worker node groups.
// When imageID > 0 (snapshot-based), servers boot directly from the snapshot image.
// When imageID == 0 (ISO-based, legacy), servers use the public Talos ISO.
func (p *Provisioner) createHetznerNodeGroups(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	infra HetznerInfra,
	clusterName string,
	imageID int64,
) ([]*hcloud.Server, []*hcloud.Server, error) {
	// A snapshot image takes precedence over the maintenance-mode ISO; the same
	// boot-source rule is shared with scale-up and rolling-recreate so all node
	// creation paths boot the cluster's Talos version (see hetznerBootSource).
	isoID, imageID := hetznerBootSource(p.talosOpts.ISO, imageID)

	controlPlaneServers, err := p.createHetznerNodes(ctx, hzProvider, infra, HetznerNodeGroupOpts{
		ClusterName: clusterName,
		Role:        RoleControlPlane,
		Count:       p.options.ControlPlaneNodes,
		ServerType:  p.hetznerOpts.ControlPlaneServerType,
		ISOID:       isoID,
		ImageID:     imageID,
		Location:    p.hetznerOpts.Location,
	})
	if err != nil {
		return nil, nil, err
	}

	workerServers, err := p.createHetznerNodes(ctx, hzProvider, infra, HetznerNodeGroupOpts{
		ClusterName: clusterName,
		Role:        RoleWorker,
		Count:       p.options.WorkerNodes,
		ServerType:  p.hetznerOpts.WorkerServerType,
		ISOID:       isoID,
		ImageID:     imageID,
		Location:    p.hetznerOpts.Location,
	})
	if err != nil {
		return nil, nil, err
	}

	return controlPlaneServers, workerServers, nil
}

// updateConfigsWithEndpoint regenerates Talos configs with the correct endpoint IP.
//
// By default the endpoint is the first control-plane node's reachable IP. When
// FloatingIPEnabled is set, a cluster-owned Hetzner floating IP is ensured,
// initially attached when unassigned, and rendered as the endpoint instead.
// An existing control-plane holder is preserved because Talos owns VIP elections.
// The control-plane node IPs are added to the certificate SANs so
// direct node access (and the readiness checks, which dial the first node)
// keeps verifying, and a Talos VIP block on the control-plane configs so the
// elected leader owns the address from then on (the explicit attach is only
// the initial claim).
func (p *Provisioner) updateConfigsWithEndpoint(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	controlPlaneServers []*hcloud.Server,
) error {
	if len(controlPlaneServers) == 0 {
		return clustererr.ErrNoControlPlaneNodes
	}

	// Regenerate configs with the first control-plane node's reachable IP as the
	// endpoint. This is necessary because:
	// 1. The original configs were generated with internal network IPs
	// 2. KSail reaches Hetzner nodes via their public IPv4, or their private-network
	//    IP when the node is IPv4-less
	// 3. The endpoint IP is embedded in certificates and must match
	firstCPIP, addrErr := p.hetznerNodeAddress(controlPlaneServers[0])
	if addrErr != nil {
		return addrErr
	}

	endpointIP := firstCPIP

	var certSANs []string

	if p.hetznerOpts.FloatingIPEnabled {
		// The VIP patch rendered below needs the hcloud token — validate it
		// before ensureFloatingIPEndpoint mutates anything cloud-side, so a
		// missing token fails fast with no floating IP ensured or attached.
		_, tokenErr := p.hetznerAPIToken()
		if tokenErr != nil {
			return tokenErr
		}

		floatingEndpoint, sans, err := p.ensureFloatingIPEndpoint(
			ctx, hzProvider, clusterName, controlPlaneServers,
		)
		if err != nil {
			return err
		}

		endpointIP = floatingEndpoint

		if !p.keepEndpointCertSANs {
			certSANs = sans
		}
	}

	return p.regenerateHetznerEndpointConfigs(endpointIP, certSANs)
}

// regenerateHetznerEndpointConfigs rebuilds the loaded Talos configs around
// the supplied endpoint and certificate SAN set. Cloud-side floating-IP
// lifecycle belongs to callers so the same renderer can support a read-only
// pre-first-boot refresh after a new control plane has been created.
func (p *Provisioner) regenerateHetznerEndpointConfigs(
	endpointIP string,
	certSANs []string,
) error {
	if p.talosConfigs == nil {
		return errFloatingIPConfigsUnavailable
	}

	_, _ = fmt.Fprintf(p.logWriter, "Regenerating configs with endpoint IP %s...\n", endpointIP)

	updatedConfigs, err := hetznerEndpointConfigs(
		p.talosConfigs, endpointIP, certSANs, p.hetznerOpts.FloatingIPEnabled, p.hetznerAPIToken,
	)
	if err != nil {
		return err
	}

	// Update the stored configs and remember the effective endpoint for the
	// kubeconfig rewrite in saveHetznerKubeconfig.
	p.talosConfigs = updatedConfigs
	p.clusterEndpointIP = endpointIP

	return nil
}

// prepareFloatingIPConfigForNewControlPlane refreshes the in-memory bundle
// after a control-plane server is created but before its first config apply.
// The existing cluster-owned address is read without ensuring or attaching it;
// only the endpoint, VIP, and full live control-plane SAN set are regenerated.
func (p *Provisioner) prepareFloatingIPConfigForNewControlPlane(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role string,
) error {
	if role != RoleControlPlane || p.hetznerOpts == nil || !p.hetznerOpts.FloatingIPEnabled {
		return nil
	}

	_, err := p.prepareFloatingIPConfig(ctx, hzProvider, clusterName)

	return err
}

// prepareFloatingIPConfig resolves and renders existing endpoint prerequisites
// without changing cloud resources. The returned identity can fence later reads.
func (p *Provisioner) prepareFloatingIPConfig(
	ctx context.Context, hzProvider *hetzner.Provider, clusterName string,
) (*hcloud.FloatingIP, error) {
	floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("looking up floating IP before control-plane config apply: %w", err)
	}

	if floatingIP == nil {
		return nil, fmt.Errorf("%w: %s", ErrFloatingIPMissingForControlPlaneConfig, clusterName)
	}

	controlPlaneServers, err := p.listHetznerNodesByRole(
		ctx, hzProvider, clusterName, RoleControlPlane,
	)
	if err != nil {
		return nil, fmt.Errorf("listing control planes before config apply: %w", err)
	}

	if len(controlPlaneServers) == 0 {
		return nil, fmt.Errorf("%w: %s", clustererr.ErrNoControlPlaneNodes, clusterName)
	}

	endpointIP := floatingIP.IP.String()

	certSANs, err := hetznerFloatingIPEndpointCertSANs(endpointIP, controlPlaneServers)
	if err != nil {
		return nil, err
	}

	err = p.regenerateHetznerEndpointConfigs(endpointIP, certSANs)
	if err != nil {
		return nil, err
	}

	return floatingIP, nil
}

// hetznerEndpointConfigs regenerates configs around the Hetzner endpoint: the
// endpoint itself, the certificate SAN set when one is supplied, and — when
// floatingIPEnabled is set — the Talos VIP block for the floating-IP endpoint on
// the control-plane configs (the node-side ownership handover that makes the
// elected leader claim the floating IP via the hcloud API on every leader
// change). It touches no cloud API: the token is only embedded in the VIP block.
// It is the single renderer shared by cluster create/update and the offline
// cluster render command, so the two cannot drift.
func hetznerEndpointConfigs(
	configs *talosconfigmanager.Configs,
	endpointIP string,
	certSANs []string,
	floatingIPEnabled bool,
	token func() (string, error),
) (*talosconfigmanager.Configs, error) {
	updated, err := configs.WithEndpoint(endpointIP)
	if err != nil {
		return nil, fmt.Errorf("failed to regenerate configs with endpoint: %w", err)
	}

	if len(certSANs) > 0 {
		updated, err = updated.WithCertSANs(certSANs)
		if err != nil {
			return nil, fmt.Errorf("failed to regenerate configs with cert SANs: %w", err)
		}
	}

	if !floatingIPEnabled {
		return updated, nil
	}

	return withHetznerVIP(updated, endpointIP, token)
}

// withHetznerVIP renders the Talos VIP block for the floating-IP endpoint onto
// the control-plane configs.
func withHetznerVIP(
	configs *talosconfigmanager.Configs,
	endpointIP string,
	tokenFn func() (string, error),
) (*talosconfigmanager.Configs, error) {
	token, err := tokenFn()
	if err != nil {
		return nil, err
	}

	updated, err := configs.WithHetznerVIP(endpointIP, token)
	if err != nil {
		return nil, fmt.Errorf("failed to regenerate configs with Hetzner VIP: %w", err)
	}

	return updated, nil
}

// hetznerAPIToken reads the Hetzner Cloud API token from the configured
// environment variable (defaulting to DefaultHetznerTokenEnvVar), erroring
// when it is unset.
func (p *Provisioner) hetznerAPIToken() (string, error) {
	tokenEnvVar := p.hetznerOpts.TokenEnvVar
	if tokenEnvVar == "" {
		tokenEnvVar = v1alpha1.DefaultHetznerTokenEnvVar
	}

	token := os.Getenv(tokenEnvVar)
	if token == "" {
		return "", fmt.Errorf("%w: %s", ErrHcloudTokenNotSet, tokenEnvVar)
	}

	return token, nil
}

// ensureFloatingIPEndpoint ensures the cluster's floating IP exists, initially
// attaches an unassigned address, and returns it as the stable endpoint.
// Existing control-plane attachments belong to Talos's VIP election. It also
// returns the certificate SAN set (floating IP + every control-plane
// node IP). The node IPs must stay in the SAN set because clients — including
// KSail's own cluster-readiness checks — still dial nodes directly.
func (p *Provisioner) ensureFloatingIPEndpoint(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	controlPlaneServers []*hcloud.Server,
) (string, []string, error) {
	floatingIP, err := hzProvider.EnsureFloatingIP(
		ctx, clusterName, p.hetznerOpts.FloatingIPLocation,
	)
	if err != nil {
		return "", nil, fmt.Errorf("failed to ensure floating IP: %w", err)
	}

	holder := controlPlaneServers[0]
	if floatingIP.Server != nil {
		index := slices.IndexFunc(controlPlaneServers, func(server *hcloud.Server) bool {
			return server != nil && server.ID > 0 && server.ID == floatingIP.Server.ID
		})
		if index < 0 {
			return "", nil, errFloatingIPHolderOutsideControlPlanes
		}

		holder = controlPlaneServers[index]
	} else {
		err = hzProvider.AttachFloatingIPToServer(ctx, floatingIP, holder)
		if err != nil {
			return "", nil, fmt.Errorf("failed to attach floating IP: %w", err)
		}
	}

	endpointIP := floatingIP.IP.String()

	_, _ = fmt.Fprintf(
		p.logWriter,
		"  ✓ Floating IP %s attached to %s\n",
		endpointIP,
		holder.Name,
	)

	p.warnAboutStrayFloatingIPs(ctx, hzProvider, clusterName)

	certSANs, err := hetznerFloatingIPEndpointCertSANs(endpointIP, controlPlaneServers)
	if err != nil {
		return "", nil, err
	}

	return endpointIP, certSANs, nil
}

// checkStrayFloatingIPs runs the read-only stray check on an update that changes
// neither the endpoint nor the control plane (ksail#7695). Every other path
// reaches the check through ensureFloatingIPEndpoint, so without this an
// ordinary update never reported a stray address. Like that check, it never
// fails the update.
func (p *Provisioner) checkStrayFloatingIPs(ctx context.Context, clusterName string) {
	if !p.floatingIPEnabled() {
		return
	}

	hzProvider, err := p.hetznerProvider()
	if err != nil {
		_, _ = fmt.Fprintf(p.logWriter, "  ⚠ Failed to check for stray floating IPs: %v\n", err)

		return
	}

	p.warnAboutStrayFloatingIPs(ctx, hzProvider, clusterName)
}

// warnAboutStrayFloatingIPs surfaces ksail-owned floating IPs labelled for the
// cluster that reconcile does not manage (ksail#6277). Reconcile adopts by name,
// so a leaked address under another name is never attached or released, yet it
// is billed. Releasing an address cannot be undone, so this only reports it; a
// failed lookup is reported too and never fails the reconcile.
func (p *Provisioner) warnAboutStrayFloatingIPs(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) {
	strays, err := hzProvider.StrayFloatingIPs(ctx, clusterName)
	if err != nil {
		_, _ = fmt.Fprintf(p.logWriter, "  ⚠ Failed to check for stray floating IPs: %v\n", err)

		return
	}

	// Say that the check ran, so a log without a warning reads as "checked, none found"
	// rather than "never checked" (ksail#7695).
	if len(strays) == 0 {
		_, _ = fmt.Fprintln(p.logWriter, "  ✓ No stray floating IPs labelled for this cluster")

		return
	}

	for _, stray := range strays {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Floating IP %s (%s) is labelled for this cluster but not managed by it;"+
				" it is billed while it exists, so release it if it is unused\n",
			stray.Name,
			stray.IP,
		)
	}
}

// hetznerFloatingIPEndpointCertSANs returns the stable endpoint plus every
// directly reachable control-plane address required for TLS-safe first boot
// and readiness checks.
func hetznerFloatingIPEndpointCertSANs(
	endpointIP string,
	controlPlaneServers []*hcloud.Server,
) ([]string, error) {
	certSANs := make([]string, 0, len(controlPlaneServers)+1)
	certSANs = append(certSANs, endpointIP)

	for _, server := range controlPlaneServers {
		nodeIP, nodeAddrErr := hetznerNodeTalosAddress(server)
		if nodeAddrErr != nil {
			return nil, nodeAddrErr
		}

		certSANs = append(certSANs, nodeIP)
	}

	return certSANs, nil
}

// errFloatingIPConfigsUnavailable reports that the floating-IP change cannot be
// reconciled because the Talos configs are not loaded — failing loudly here
// beats the silent no-op the change was detected to fix (#5947).
var errFloatingIPConfigsUnavailable = errors.New(
	"cannot reconcile floating IP: talos configs are not loaded",
)

var errFloatingIPHolderOutsideControlPlanes = errors.New(
	"floating IP holder is outside the control-plane inventory",
)

// reconcileFloatingIPEndpoint applies a detected floatingIPEnabled change
// during `cluster update` (#5947): it ensures + attaches the cluster's
// floating IP and regenerates the stored configs with the floating-IP
// endpoint, certificate SANs, and control-plane VIP block (the same
// updateConfigsWithEndpoint path the create flow uses), so the subsequent
// in-place config step pushes the VIP onto the running control planes and the
// elected leader claims the address. A diff without the floating-IP change is
// a no-op.
func (p *Provisioner) reconcileFloatingIPEndpoint(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
) error {
	if !hasFloatingIPChange(diff) {
		return nil
	}

	return p.applyFloatingIPEndpointConfig(ctx, clusterName, false)
}

// prepareFloatingIPEndpointBeforeNodeChanges makes the desired bundle safe for
// control-plane scaling or rolling replacement before topology is mutated. A
// clean running cluster emits no floating-IP drift, but replacement nodes still
// need the runtime VIP patch that a fresh generated bundle does not contain.
func (p *Provisioner) prepareFloatingIPEndpointBeforeNodeChanges(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
) error {
	hasEndpointDrift := hasFloatingIPChange(diff)

	hasControlPlaneChange, rollControlPlane := p.floatingIPControlPlaneChange(
		oldSpec, newSpec, result,
	)
	if !hasEndpointDrift && !hasControlPlaneChange {
		p.checkStrayFloatingIPs(ctx, clusterName)

		return nil
	}

	err := p.requireCleanFloatingIPEndpointBeforeRoll(
		ctx, clusterName, rollControlPlane, hasEndpointDrift,
	)
	if err != nil {
		return err
	}

	// A drift change while management is disabled is the disable transition:
	// the regenerated node-IP endpoint without a VIP must win over the running
	// floating-IP state when the in-place push rebuilds each node's config.
	p.revertFloatingIPEndpoint = hasEndpointDrift && !p.floatingIPEnabled()

	err = p.applyFloatingIPEndpointConfig(ctx, clusterName, hasControlPlaneChange)
	if err != nil {
		return err
	}

	// A topology-only refresh means live detection proved every node already uses
	// the floating endpoint. Persist it before createK8sClient starts a destructive
	// roll. Drift repairs wait for the in-place push before switching kubeconfig.
	if rollControlPlane && !hasEndpointDrift {
		return p.refreshFloatingIPKubeconfig(ctx, clusterName)
	}

	return nil
}

// floatingIPControlPlaneChange reports whether an enabled floating-IP update
// changes control-plane topology and whether that change includes a roll.
func (p *Provisioner) floatingIPControlPlaneChange(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) (bool, bool) {
	if p.hetznerOpts == nil || !p.hetznerOpts.FloatingIPEnabled {
		return false, false
	}

	var rolling bool

	if result != nil {
		rolling, _ = rolesFromRollingChanges(result.RollingRecreate)
	}

	return hasControlPlaneTopologyChange(oldSpec, newSpec, result), rolling
}

// requireCleanFloatingIPEndpointBeforeRoll fails closed when a topology-only
// control-plane roll cannot positively verify the live stable endpoint.
func (p *Provisioner) requireCleanFloatingIPEndpointBeforeRoll(
	ctx context.Context,
	clusterName string,
	rollControlPlane, hasEndpointDrift bool,
) error {
	if !rollControlPlane || hasEndpointDrift {
		return nil
	}

	verified, err := p.runningFloatingIPEndpointIsClean(ctx, clusterName)
	if err != nil {
		return err
	}

	if !verified {
		return ErrFloatingIPReconcileBeforeControlPlaneRoll
	}

	return nil
}

// runningFloatingIPEndpointIsClean positively verifies the cloud address and
// every running node's endpoint state before a topology-only control-plane roll
// switches kubeconfig to the floating IP. Unavailable detection is not clean.
func (p *Provisioner) runningFloatingIPEndpointIsClean(
	ctx context.Context,
	clusterName string,
) (bool, error) {
	floatingIP, detected, err := p.detectOwnedFloatingIP(ctx, clusterName)
	if err != nil {
		return false, err
	}

	if !detected || floatingIP == nil {
		return false, nil
	}

	configured, configDetected, err := p.detectHetznerFloatingIPConfig(
		ctx, clusterName, floatingIP,
	)
	if err != nil {
		return false, err
	}

	return configDetected && configured, nil
}

// refreshFloatingIPKubeconfigAfterChanges persists the stable endpoint after
// endpoint drift has been pushed to running nodes or control-plane topology has
// changed. The operation is idempotent and skipped for unrelated updates.
//
// The disable transition takes the same path: the reconciled bundle's endpoint
// is then the first control-plane node, so the kubeconfig moves off the
// floating IP before that address is released.
func (p *Provisioner) refreshFloatingIPKubeconfigAfterChanges(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
) error {
	if p.hetznerOpts == nil {
		return nil
	}

	topologyRefresh := p.floatingIPEnabled() &&
		hasControlPlaneTopologyChange(oldSpec, newSpec, result)
	if !hasFloatingIPChange(diff) && !topologyRefresh {
		return nil
	}

	if result != nil && result.HasFailedChanges() {
		return nil
	}

	return p.refreshFloatingIPKubeconfig(ctx, clusterName)
}

// refreshFloatingIPKubeconfig fetches credentials through a directly reachable
// control-plane Talos API while persisting the stable floating IP as the
// Kubernetes API endpoint.
func (p *Provisioner) refreshFloatingIPKubeconfig(ctx context.Context, clusterName string) error {
	if p.options == nil || p.options.KubeconfigPath == "" {
		return nil
	}

	endpointIP := p.desiredControlPlaneEndpoint()
	if endpointIP == "" {
		return errFloatingIPConfigsUnavailable
	}

	controlPlaneServers, err := p.kubeconfigRefreshControlPlanes(ctx, clusterName)
	if err != nil {
		return err
	}

	talosEndpoint, err := p.hetznerNodeAddress(controlPlaneServers[0])
	if err != nil {
		return err
	}

	// The endpoint change restarts kube-apiserver; persisting and using the
	// kubeconfig before that restart has finished hits `connection refused`
	// (#6032).
	err = p.waitForAPIServersServingEndpoint(ctx, controlPlaneServers, endpointIP)
	if err != nil {
		return err
	}

	// The floating IP is attached via the cloud API, but only the Talos hcloud
	// VIP controller makes it answer — persisting it unverified can bake a
	// dead endpoint into the kubeconfig (ksail#6070). The node address stays
	// in the cert SANs, so falling back to it keeps the kubeconfig working.
	verifiedIP := p.verifiedEndpointIP(
		ctx, endpointIP, talosEndpoint, floatingIPEndpointProbeTimeout,
	)

	kubernetesEndpoint := "https://" + net.JoinHostPort(verifiedIP, "6443")

	return p.fetchAndWriteKubeconfigForCP(ctx, talosEndpoint, kubernetesEndpoint)
}

// moveKubeconfigToNodeEndpoint persists the first control-plane node as the
// Kubernetes API endpoint. The node address is always in the serving
// certificate, so this is safe while the floating IP still answers and keeps the
// kubeconfig usable once it no longer does.
func (p *Provisioner) moveKubeconfigToNodeEndpoint(ctx context.Context, clusterName string) error {
	if p.options == nil || p.options.KubeconfigPath == "" {
		return nil
	}

	controlPlaneServers, err := p.kubeconfigRefreshControlPlanes(ctx, clusterName)
	if err != nil {
		return err
	}

	nodeAddress, err := p.hetznerNodeAddress(controlPlaneServers[0])
	if err != nil {
		return err
	}

	return p.fetchAndWriteKubeconfigForCP(
		ctx, nodeAddress, "https://"+net.JoinHostPort(nodeAddress, "6443"),
	)
}

// moveKubeconfigOffDisabledFloatingIP moves the kubeconfig to the node endpoint
// at the start of the disable transition, before any node drops the VIP and
// before any step needs the Kubernetes API. A partly failed push skips the later
// refresh, and a rerun can start from a kubeconfig that still names the floating
// IP (another machine, a CI runner): the wipe and autoscaler Secret steps would
// otherwise dial an address no node answers on, on that run and every rerun.
func (p *Provisioner) moveKubeconfigOffDisabledFloatingIP(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
) error {
	if p.hetznerOpts == nil || p.floatingIPEnabled() || !hasFloatingIPChange(diff) {
		return nil
	}

	return p.moveKubeconfigToNodeEndpoint(ctx, clusterName)
}

// kubeconfigRefreshControlPlanes lists the cluster's live control-plane
// servers, failing with ErrNoControlPlaneForRefresh when there are none.
func (p *Provisioner) kubeconfigRefreshControlPlanes(
	ctx context.Context,
	clusterName string,
) ([]*hcloud.Server, error) {
	_, controlPlaneServers, err := p.hetznerNodesForRole(ctx, clusterName, RoleControlPlane)
	if err != nil {
		return nil, fmt.Errorf("list control-plane servers for kubeconfig refresh: %w", err)
	}

	if len(controlPlaneServers) == 0 {
		return nil, fmt.Errorf("%w: cluster %q", ErrNoControlPlaneForRefresh, clusterName)
	}

	return controlPlaneServers, nil
}

// disableTransitionSucceeded reports whether this update carried the disable
// transition and every change succeeded, logging why the address is kept when
// a change failed.
func (p *Provisioner) disableTransitionSucceeded(diff, result *clusterupdate.UpdateResult) bool {
	if p.hetznerOpts == nil || p.hetznerOpts.FloatingIPEnabled || !hasFloatingIPChange(diff) {
		return false
	}

	if result != nil && result.HasFailedChanges() {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⚠ Keeping the floating IP because the update had failed changes;"+
				" re-run cluster update to finish disabling it\n",
		)

		return false
	}

	return true
}

// desiredControlPlaneEndpoint returns the host of the reconciled control-plane
// endpoint, or "" when no control-plane config is loaded.
func (p *Provisioner) desiredControlPlaneEndpoint() string {
	if p.talosConfigs == nil {
		return ""
	}

	return clusterEndpointHostname(p.talosConfigs.ControlPlane())
}

// floatingIPEnabled reports whether Hetzner floating-IP management is enabled.
func (p *Provisioner) floatingIPEnabled() bool {
	return p.hetznerOpts != nil && p.hetznerOpts.FloatingIPEnabled
}

// releaseDisabledFloatingIP completes the disable transition (#6032) by
// moving the saved talosconfig off the cluster's ksail-owned floating IP and
// then releasing it. It is the last update step, so it runs only after every
// other fallible step succeeded, the in-place push has moved every node off the
// address, and the kubeconfig has been rewritten — and never when any change
// failed: releasing an address cannot be undone, so a partial update keeps it
// and the next `cluster update` re-detects the transition and retries the whole
// idempotent sequence.
func (p *Provisioner) releaseDisabledFloatingIP(
	ctx context.Context,
	clusterName string,
	diff, result *clusterupdate.UpdateResult,
) error {
	if !p.disableTransitionSucceeded(diff, result) {
		return nil
	}

	hzProvider, isHetzner := p.infraProvider.(*hetzner.Provider)
	if !isHetzner {
		return nil
	}

	name := p.resolveClusterName(clusterName)

	floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, name)
	if err != nil {
		return fmt.Errorf("look up floating IP before release: %w", err)
	}

	if floatingIP == nil {
		// Released outside KSail: only the talosconfig still names the address.
		return p.repointTalosconfigEndpoint(
			name, p.staleFloatingIPAddress, p.desiredControlPlaneEndpoint(),
		)
	}

	if floatingIP.IP != nil {
		err = p.repointTalosconfigEndpoint(
			name, floatingIP.IP.String(), p.desiredControlPlaneEndpoint(),
		)
		if err != nil {
			return err
		}
	}

	err = hzProvider.ReleaseFloatingIP(ctx, name)
	if err != nil {
		return fmt.Errorf("release floating IP: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "  ✓ Floating IP %s released\n", name+hetzner.FloatingIPSuffix)

	return nil
}

// refreshFloatingIPEndpointAfterNodeChanges rebuilds the floating-IP endpoint,
// VIP, and certificate SANs from final live control-plane inventory after a
// scale or rolling replacement. This refresh is topology-driven rather than
// drift-driven: the pre-update inventory may have been fully configured and
// therefore produced no floating-IP change.
func (p *Provisioner) refreshFloatingIPEndpointAfterNodeChanges(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) error {
	if p.hetznerOpts == nil || !p.hetznerOpts.FloatingIPEnabled ||
		!hasControlPlaneTopologyChange(oldSpec, newSpec, result) {
		return nil
	}

	return p.applyFloatingIPEndpointConfig(ctx, clusterName, true)
}

// hasControlPlaneTopologyChange reports whether scaling or rolling replacement
// changed the set of control-plane servers represented in endpoint SANs.
func hasControlPlaneTopologyChange(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) bool {
	if oldSpec != nil && newSpec != nil && oldSpec.ControlPlanes != newSpec.ControlPlanes {
		return true
	}

	if result == nil {
		return false
	}

	rollControlPlane, _ := rolesFromRollingChanges(result.RollingRecreate)

	return rollControlPlane
}

// applyFloatingIPEndpointConfig regenerates the loaded Talos config bundle from
// live control-plane inventory. Callers decide whether drift or topology makes
// the operation necessary.
//
// When the control-plane set is unchanged, the floating-IP config on the running
// nodes is complete apart from the VIP's Hetzner API token, and the control
// planes run the certificate SANs of an ordinary update, the endpoint SANs are
// not written.
// Control planes that already run the endpoint SANs get the same list again from
// the full reconcile. Either way a token rotation changes nothing
// outside the VIP block, so it cannot restart an API server (ksail#8885).
func (p *Provisioner) applyFloatingIPEndpointConfig(
	ctx context.Context,
	clusterName string,
	controlPlanesChanged bool,
) error {
	if p.talosConfigs == nil {
		return errFloatingIPConfigsUnavailable
	}

	hzProvider, controlPlaneServers, err := p.hetznerNodesForRole(
		ctx, clusterName, RoleControlPlane,
	)
	if err != nil {
		return fmt.Errorf("list control-plane servers: %w", err)
	}

	p.keepEndpointCertSANs = !controlPlanesChanged &&
		p.floatingIPSettledWithoutEndpointCertSANs(ctx, hzProvider, clusterName)

	defer func() { p.keepEndpointCertSANs = false }()

	return p.updateConfigsWithEndpoint(ctx, hzProvider, clusterName, controlPlaneServers)
}

// prepareAndApplyConfigs prepares config bundle and applies configuration to all nodes.
func (p *Provisioner) prepareAndApplyConfigs(
	ctx context.Context,
	clusterName string,
	controlPlaneServers, workerServers, allServers []*hcloud.Server,
) error {
	configBundle := p.talosConfigs.Bundle()

	// Wait for Talos API to be reachable on all nodes (maintenance mode)
	_, _ = fmt.Fprintf(p.logWriter, "Waiting for Talos API on %d nodes...\n", len(allServers))

	err := p.waitForHetznerTalosAPI(ctx, allServers)
	if err != nil {
		return fmt.Errorf("failed waiting for Talos API: %w", err)
	}

	// Apply machine configuration to all nodes
	_, _ = fmt.Fprintf(p.logWriter, "Applying machine configuration to nodes...\n")

	return p.applyHetznerConfigs(
		ctx,
		clusterName,
		controlPlaneServers,
		workerServers,
		configBundle,
	)
}

// bootstrapAndFinalize bootstraps etcd, saves configs, and waits for cluster readiness.
// When the node autoscaler is enabled and a snapshot image was used, it also creates
// the cluster-autoscaler-config Secret in kube-system so the Cluster Autoscaler chart
// can provision new worker nodes via the Hetzner Cloud API.
func (p *Provisioner) bootstrapAndFinalize(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	controlPlaneServers, workerServers, allServers []*hcloud.Server,
	snapshotImageID int64,
) error {
	err := p.detachOrWaitForReboot(ctx, hzProvider, allServers)
	if err != nil {
		return err
	}

	// Bootstrap etcd cluster
	_, _ = fmt.Fprintf(p.logWriter, "Bootstrapping etcd cluster...\n")

	configBundle := p.talosConfigs.Bundle()

	err = p.bootstrapHetznerCluster(ctx, controlPlaneServers[0], configBundle)
	if err != nil {
		return fmt.Errorf("failed to bootstrap cluster: %w", err)
	}

	// Save talosconfig
	if p.options.TalosconfigPath != "" {
		err = p.saveTalosconfig(configBundle)
		if err != nil {
			return fmt.Errorf("failed to save talosconfig: %w", err)
		}
	}

	// Save kubeconfig and wait for readiness
	if p.options.KubeconfigPath != "" {
		_, _ = fmt.Fprintf(p.logWriter, "Fetching and saving kubeconfig...\n")

		err = p.saveHetznerKubeconfig(ctx, controlPlaneServers[0], configBundle)
		if err != nil {
			return fmt.Errorf("failed to save kubeconfig: %w", err)
		}

		// Wait for cluster to be fully ready before reporting success
		_, _ = fmt.Fprintf(p.logWriter, "Waiting for cluster to be ready...\n")

		err = p.waitForHetznerClusterReady(
			ctx,
			clusterName,
			controlPlaneServers,
			workerServers,
			configBundle,
		)
		if err != nil {
			return fmt.Errorf("cluster readiness check failed: %w", err)
		}

		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Cluster is ready\n")
	}

	// Create the cluster-autoscaler-config Secret when applicable. No restart on
	// create: the autoscaler Deployment is installed afterwards and starts with
	// this config, so the changed result is irrelevant here.
	_, err = p.ensureAutoscalerSecret(ctx, configBundle, snapshotImageID, false, newServersNeed{})
	if err != nil {
		return err
	}

	return nil
}

const (
	hcloudSecretName      = "hcloud"
	hcloudSecretNamespace = "kube-system"
)

// newSecretKubeclient builds a Kubernetes clientset from the provisioner's
// configured kubeconfig for managing Hetzner-related secrets. It names the cluster's
// context, never the one that is selected in the file: that can be another cluster, which
// would then get this cluster's secrets. purpose is woven
// into the error messages to identify the calling context.
func (p *Provisioner) newSecretKubeclient(purpose string) (kubernetes.Interface, error) {
	if p.options.KubeconfigPath == "" {
		return nil, fmt.Errorf(
			"creating kubeclient for %s: %w",
			purpose,
			k8s.ErrKubeconfigPathEmpty,
		)
	}

	kubeconfigPath, kubeconfigContext, err := p.resolveKubeconfig(p.resolveClusterName(""))
	if err != nil {
		return nil, fmt.Errorf("resolving kubeconfig for %s: %w", purpose, err)
	}

	kubeclient, err := k8s.NewClientset(kubeconfigPath, kubeconfigContext)
	if err != nil {
		return nil, fmt.Errorf("creating kubeclient for %s: %w", purpose, err)
	}

	return kubeclient, nil
}

// ensureHcloudSecret creates or updates the "hcloud" Secret in kube-system with
// the API token and network name. The cluster autoscaler Helm chart reads both
// keys from this secret. Normally created by hcloud-ccm during cluster create,
// but must be ensured during update when enabling the autoscaler for the first
// time (the secret may be missing or lack the "network" key).
func (p *Provisioner) ensureHcloudSecret(ctx context.Context, clusterName string) error {
	token, err := p.hetznerAPIToken()
	if err != nil {
		return err
	}

	networkName := p.hetznerOpts.NetworkName
	if networkName == "" {
		networkName = clusterName + hetzner.NetworkSuffix
	}

	kubeclient, err := p.newSecretKubeclient("hcloud secret")
	if err != nil {
		return err
	}

	desiredData := map[string][]byte{
		"token":   []byte(token),
		"network": []byte(networkName),
	}

	secretsClient := kubeclient.CoreV1().Secrets(hcloudSecretNamespace)

	needsUpdate, err := p.getOrCreateHcloudSecret(ctx, secretsClient, desiredData)
	if err != nil {
		return err
	}

	if !needsUpdate {
		return nil
	}

	return p.updateHcloudSecret(ctx, secretsClient, desiredData)
}

// getOrCreateHcloudSecret attempts to get the hcloud secret, creating it if it
// doesn't exist. Returns true if an update is still needed (secret exists but
// has stale data), or false when no further action is required.
func (p *Provisioner) getOrCreateHcloudSecret(
	ctx context.Context,
	secretsClient corev1client.SecretInterface,
	desiredData map[string][]byte,
) (bool, error) {
	existing, err := secretsClient.Get(ctx, hcloudSecretName, metav1.GetOptions{})
	if err == nil {
		return k8s.MergeSecretData(existing, desiredData), nil
	}

	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("get hcloud secret: %w", err)
	}

	secret := &corev1.Secret{
		Name:      hcloudSecretName,
		Namespace: hcloudSecretNamespace,
		Data:      desiredData,
	}

	_, createErr := secretsClient.Create(ctx, secret, metav1.CreateOptions{})
	if createErr == nil {
		return false, nil
	}

	if !apierrors.IsAlreadyExists(createErr) {
		return false, fmt.Errorf("create hcloud secret: %w", createErr)
	}

	// Race: another caller created it between Get and Create — fetch for update.
	existing, err = secretsClient.Get(ctx, hcloudSecretName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("get hcloud secret after conflict: %w", err)
	}

	return k8s.MergeSecretData(existing, desiredData), nil
}

// updateHcloudSecret performs a conflict-retrying update of the hcloud secret.
func (p *Provisioner) updateHcloudSecret(
	ctx context.Context,
	secretsClient corev1client.SecretInterface,
	desiredData map[string][]byte,
) error {
	retryErr := k8s.RetryOnConflict(retry.DefaultRetry, func() error {
		latest, getErr := secretsClient.Get(ctx, hcloudSecretName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("get hcloud secret for update: %w", getErr)
		}

		if !k8s.MergeSecretData(latest, desiredData) {
			return nil
		}

		_, updateErr := secretsClient.Update(ctx, latest, metav1.UpdateOptions{})
		if updateErr != nil {
			return fmt.Errorf("updating hcloud secret: %w", updateErr)
		}

		return nil
	})
	if retryErr != nil {
		return fmt.Errorf("update hcloud secret: %w", retryErr)
	}

	return nil
}

// ensureAutoscalerSecret creates the cluster-autoscaler-config Secret when the
// node autoscaler is enabled and bootstrap used a snapshot image. It reports
// whether the Secret's data changed.
//
// When restartIfChanged is true (cluster update) and the data actually changed,
// it rolls the running cluster-autoscaler Deployment so it reloads the new config
// — the autoscaler reads the Secret as environment variables, which Kubernetes
// does not live-reload, so without the restart new nodes would keep booting from
// the stale Kubernetes version / snapshot. On cluster create restartIfChanged is
// false: the Deployment does not exist yet (the installer runs afterwards and
// starts with the correct config). The changed result lets callers trigger
// follow-up work (e.g. recycling existing autoscaler nodes) only on a real change.
// need says whether only new servers can adopt the change (markAutoscalerRecycle).
func (p *Provisioner) ensureAutoscalerSecret(
	ctx context.Context,
	configBundle *bundle.Bundle,
	snapshotImageID int64,
	restartIfChanged bool,
	need newServersNeed,
) (bool, error) {
	if p.hetznerOpts == nil || !p.hetznerOpts.NodeAutoscalerEnabled || snapshotImageID <= 0 {
		return false, nil
	}

	_, _ = fmt.Fprintf(p.logWriter, "Applying cluster-autoscaler config secret...\n")

	kubeclient, err := p.newSecretKubeclient("autoscaler secret")
	if err != nil {
		return false, err
	}

	poolConfigs, err := p.buildAutoscalerPoolConfigs(configBundle)
	if err != nil {
		return false, err
	}

	changed, err := p.storeAutoscalerTemplates(
		ctx, kubeclient, strconv.FormatInt(snapshotImageID, 10), poolConfigs, need,
	)
	if err != nil {
		return false, fmt.Errorf("applying autoscaler config secret: %w", err)
	}

	if changed {
		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Cluster autoscaler config secret applied\n")
	} else {
		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Cluster autoscaler config secret already up to date\n")
	}

	if !restartIfChanged || !changed {
		return changed, nil
	}

	return changed, p.restartAutoscalerAfterConfigChange(ctx, kubeclient)
}

// storeAutoscalerTemplates writes pools to the cluster-autoscaler-config Secret with the
// endpoint SANs their stored templates carry. It reports whether the Secret changed.
// need is passed on to applyAutoscalerTemplates.
func (p *Provisioner) storeAutoscalerTemplates(
	ctx context.Context,
	kubeclient kubernetes.Interface,
	snapshotImageID string,
	pools []AutoscalerPoolConfig,
	need newServersNeed,
) (bool, error) {
	return applyAutoscalerTemplates(ctx, kubeclient, snapshotImageID,
		func(stored *corev1.Secret) []AutoscalerPoolConfig {
			return p.keepTemplateEndpointSANs(stored, pools)
		},
		need,
	)
}

// buildAutoscalerPoolConfigs builds the per-pool autoscaler configs from the
// configured node pools and the cluster's base worker config. Each pool gets its
// own cloud-init worker config with the pool's labels/taints baked into
// machine.nodeLabels/nodeTaints (so they land on the real Node), plus the same
// labels/taints attributed to its scale-from-zero template node. PatchV1Alpha1
// deep-copies the base config, so per-pool patches do not leak across pools.
func (p *Provisioner) buildAutoscalerPoolConfigs(
	configBundle *bundle.Bundle,
) ([]AutoscalerPoolConfig, error) {
	pools := p.hetznerOpts.AutoscalerNodePools
	poolConfigs := make([]AutoscalerPoolConfig, 0, len(pools))

	for _, pool := range pools {
		taints := poolTaintsToCoreV1(pool.Taints)

		worker, err := applyAutoscalerPoolPatches(configBundle.Worker(), pool.TalosPatches)
		if err != nil {
			return nil, fmt.Errorf("patching worker config for pool %q: %w", pool.Name, err)
		}

		workerConfigYAML, err := GenerateAutoscalerWorkerConfig(
			worker,
			pool.Labels,
			taints,
		)
		if err != nil {
			return nil, fmt.Errorf(
				"generating autoscaler worker config for pool %q: %w", pool.Name, err,
			)
		}

		poolConfigs = append(poolConfigs, AutoscalerPoolConfig{
			Name:             pool.Name,
			WorkerConfigYAML: workerConfigYAML,
			Labels:           autoscalerTemplateLabels(pool.Labels),
			Taints:           taints,
		})
	}

	return poolConfigs, nil
}

// poolTaintsToCoreV1 converts ksail node-pool taints to corev1 taints for the
// autoscaler scale-from-zero template and the Talos nodeTaints encoding.
func poolTaintsToCoreV1(taints []v1alpha1.NodePoolTaint) []corev1.Taint {
	if len(taints) == 0 {
		return nil
	}

	out := make([]corev1.Taint, 0, len(taints))
	for _, taint := range taints {
		out = append(out, corev1.Taint{
			Key:    taint.Key,
			Value:  taint.Value,
			Effect: corev1.TaintEffect(taint.Effect),
		})
	}

	return out
}

// autoscalerTemplateLabels returns the labels the autoscaler should attribute to
// a pool's scale-from-zero template node: the pool's labels plus the
// LabelAutoscaled marker every autoscaler node carries on the real Node. Keeping
// the template in sync with the real node labels lets the autoscaler correctly
// decide whether scaling the pool would satisfy a pending pod's node selector.
func autoscalerTemplateLabels(poolLabels map[string]string) map[string]string {
	labels := make(map[string]string, len(poolLabels)+1)
	maps.Copy(labels, poolLabels)
	delete(labels, longhornDefaultDiskLabel)
	labels[LabelAutoscaled] = labelValueTrue

	return labels
}

// restartAutoscalerAfterConfigChange rolls the cluster-autoscaler Deployment so it
// reloads the cluster-autoscaler-config Secret. A missing Deployment is not an
// error — the autoscaler may not be installed yet, in which case its next install
// starts with the current config.
func (p *Provisioner) restartAutoscalerAfterConfigChange(
	ctx context.Context,
	kubeclient kubernetes.Interface,
) error {
	restarted, err := k8s.RolloutRestartDeploymentsByLabel(
		ctx,
		kubeclient,
		autoscalerConfigSecretNamespace,
		autoscalerDeploymentSelector,
	)
	if err != nil {
		return fmt.Errorf("restarting cluster-autoscaler after config change: %w", err)
	}

	if restarted == 0 {
		_, _ = fmt.Fprintf(
			p.logWriter,
			"  ⓘ cluster-autoscaler not running; it will use the updated config when installed\n",
		)

		return nil
	}

	_, _ = fmt.Fprintf(p.logWriter, "  ✓ Restarted cluster-autoscaler to load the updated config\n")

	return nil
}

// detachOrWaitForReboot handles the post-config boot sequence.
// For ISO-based boot: detaches ISOs from all servers and waits for auto-reboot.
// For snapshot-based boot: no ISO is attached, so only wait for servers to be reachable.
func (p *Provisioner) detachOrWaitForReboot(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	allServers []*hcloud.Server,
) error {
	schematicID := ""
	if p.talosOpts != nil {
		schematicID = strings.TrimSpace(p.talosOpts.SchematicID)
	}

	// Fall back to extensions-derived schematic
	if schematicID == "" && p.talosConfigs != nil {
		schematicID = p.talosConfigs.SchematicID()
	}

	if schematicID != "" {
		_, _ = fmt.Fprintf(p.logWriter, "Waiting for nodes to be reachable after reboot...\n")

		return p.waitForServersToBeReachable(ctx, allServers)
	}

	_, _ = fmt.Fprintf(p.logWriter, "Detaching ISOs and rebooting nodes...\n")

	return p.detachISOsAndReboot(ctx, hzProvider, allServers)
}

// createHetznerCluster creates a Talos cluster on Hetzner Cloud infrastructure.
func (p *Provisioner) createHetznerCluster(ctx context.Context, clusterName string) error {
	hzProvider, err := p.hetznerProvider()
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "Creating Talos cluster %q on Hetzner Cloud...\n", clusterName)

	err = p.checkNewHetznerCluster(ctx, hzProvider, clusterName)
	if err != nil {
		return err
	}

	snapshotImageID, err := p.ensureSnapshotImage(ctx, clusterName)
	if err != nil {
		return err
	}

	// Verify server type availability before creating infrastructure resources
	err = p.checkHetznerAvailability(ctx, hzProvider)
	if err != nil {
		return err
	}

	// Create infrastructure resources
	infra, err := p.ensureHetznerInfra(ctx, hzProvider, clusterName)
	if err != nil {
		return err
	}

	// Create node groups
	controlPlaneServers, workerServers, err := p.createHetznerNodeGroups(
		ctx, hzProvider, infra, clusterName, snapshotImageID,
	)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "\nInfrastructure created. Bootstrapping Talos cluster...\n")

	err = p.applyConfigsAndBootstrap(
		ctx, hzProvider, clusterName, controlPlaneServers, workerServers, snapshotImageID,
	)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"\nSuccessfully created Talos cluster %q on Hetzner Cloud\n",
		clusterName,
	)

	return nil
}

// checkNewHetznerCluster refuses a cluster before anything is made for it, such as a paid snapshot.
func (p *Provisioner) checkNewHetznerCluster(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) error {
	err := hetzner.CheckNetworkName(p.hetznerOpts.NetworkName, clusterName)
	if err != nil {
		return fmt.Errorf("check network name: %w", err)
	}

	exists, err := hzProvider.NodesExist(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to check if cluster exists: %w", err)
	}

	if exists {
		return fmt.Errorf("%w: %s", ErrClusterAlreadyExists, clusterName)
	}

	return nil
}

// hetznerSnapshotSchematic returns the schematic that enables managed snapshot boot.
func (p *Provisioner) hetznerSnapshotSchematic() string {
	if p.snapshotManager == nil || p.talosOpts == nil {
		return ""
	}

	schematicID := strings.TrimSpace(p.talosOpts.SchematicID)
	if schematicID == "" && p.talosConfigs != nil {
		return p.talosConfigs.SchematicID()
	}

	return schematicID
}

// ensureSnapshotImage ensures a Talos snapshot image exists when a schematic ID is configured.
// It returns the snapshot image ID (0 when snapshot boot is not configured).
// The schematic ID can come from either:
//   - Explicit spec.cluster.talos.schematicId (takes precedence)
//   - Auto-computed from spec.cluster.talos.extensions via the Configs
func (p *Provisioner) ensureSnapshotImage(ctx context.Context, clusterName string) (int64, error) {
	if binding, prepared := hetzner.BootstrapResourcesFromContext(ctx); prepared {
		return p.preparedSnapshotImage(ctx, clusterName, binding)
	}

	schematicID := p.hetznerSnapshotSchematic()
	if schematicID == "" {
		return 0, nil
	}

	version := strings.TrimSpace(p.talosOpts.Version)
	if version == "" {
		return 0, ErrSchematicRequiresVersion
	}

	if p.hetznerUsesARM() {
		return 0, ErrARM64SnapshotNotSupported
	}

	_, _ = fmt.Fprintf(p.logWriter, "Ensuring Talos snapshot image...\n")

	snapshotImageID, err := p.snapshotManager.EnsureTalosSnapshot(
		ctx,
		clusterName,
		version,
		schematicID,
		func(ctx context.Context) error { return p.ensureSchematicRegistered(ctx, schematicID) },
	)
	if err != nil {
		return 0, fmt.Errorf("failed to ensure Talos snapshot: %w", err)
	}

	return snapshotImageID, nil
}

func (p *Provisioner) preparedSnapshotImage(
	ctx context.Context,
	clusterName string,
	binding hetzner.BootstrapResources,
) (int64, error) {
	if p.talosOpts == nil || p.hetznerOpts == nil {
		return 0, fmt.Errorf(
			"%w: Talos settings are required",
			hetzner.ErrBootstrapResourceMismatch,
		)
	}

	if p.hetznerUsesARM() {
		return 0, ErrARM64SnapshotNotSupported
	}

	provider, err := p.hetznerProvider()
	if err != nil {
		return 0, err
	}

	imageID, err := provider.RequireBootstrapImage(ctx, binding, clusterName,
		strings.TrimSpace(p.talosOpts.Version), p.resolveSchematicID())
	if err != nil {
		return 0, fmt.Errorf("check prepared snapshot: %w", err)
	}

	return imageID, nil
}

func (p *Provisioner) hetznerUsesARM() bool {
	return strings.HasPrefix(strings.ToLower(p.hetznerOpts.ControlPlaneServerType), "cax") ||
		strings.HasPrefix(strings.ToLower(p.hetznerOpts.WorkerServerType), "cax")
}

// checkHetznerAvailability verifies that the configured server types exist and
// reports whether Hetzner lists them as available in the primary location or any
// fallback location. It runs before infrastructure resource creation. A type that
// does not exist stops provisioning; a type reported unavailable everywhere is a
// warning only (see availabilityCheckResult).
func (p *Provisioner) checkHetznerAvailability(
	ctx context.Context,
	hzProvider *hetzner.Provider,
) error {
	if p.hetznerOpts == nil {
		return nil
	}

	serverTypes := uniqueServerTypes(
		p.hetznerOpts.ControlPlaneServerType,
		p.hetznerOpts.WorkerServerType,
	)

	_, _ = fmt.Fprintf(p.logWriter, "Checking server type availability...\n")

	err := hzProvider.CheckServerAvailabilityWithRetry(
		ctx,
		serverTypes,
		p.hetznerOpts.Location,
		p.hetznerOpts.FallbackLocations,
		hetzner.DefaultMaxAvailabilityCheckRetries,
		p.logWriter,
	)
	if err != nil {
		return availabilityCheckResult(
			p.logWriter,
			"server type(s) "+strings.Join(serverTypes, ", "),
			err,
			warnWhenUnavailable,
		)
	}

	_, _ = fmt.Fprintf(p.logWriter, "  ✓ Server types available\n")

	return nil
}

// uniqueServerTypes returns a deduplicated list of non-empty server type names.
func uniqueServerTypes(types ...string) []string {
	seen := make(map[string]struct{}, len(types))
	result := make([]string, 0, len(types))

	for _, serverType := range types {
		if serverType == "" {
			continue
		}

		if _, ok := seen[serverType]; ok {
			continue
		}

		seen[serverType] = struct{}{}
		result = append(result, serverType)
	}

	return result
}

// applyConfigsAndBootstrap updates machine configs with the correct endpoint,
// applies them to all nodes, and bootstraps the Talos cluster.
func (p *Provisioner) applyConfigsAndBootstrap(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	controlPlaneServers, workerServers []*hcloud.Server,
	snapshotImageID int64,
) error {
	err := p.updateConfigsWithEndpoint(ctx, hzProvider, clusterName, controlPlaneServers)
	if err != nil {
		return err
	}

	allServers := slices.Concat(controlPlaneServers, workerServers)

	err = p.prepareAndApplyConfigs(ctx, clusterName, controlPlaneServers, workerServers, allServers)
	if err != nil {
		return err
	}

	return p.bootstrapAndFinalize(
		ctx, hzProvider, clusterName,
		controlPlaneServers, workerServers, allServers,
		snapshotImageID,
	)
}

func (p *Provisioner) deleteHetznerCluster(ctx context.Context, clusterName string) error {
	hetznerProv, err := p.hetznerProvider()
	if err != nil {
		return err
	}

	// Check cluster existence via the KSail-managed network rather than
	// KSail-owned nodes. The network persists even when all KSail nodes are
	// gone but autoscaler-created nodes remain, so this guard holds in the
	// mixed-state scenario and still prevents accidental deletion when the
	// cluster name is wrong.
	networkExists, err := hetznerProv.NetworkExists(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to check if cluster network exists: %w", err)
	}

	if !networkExists {
		return fmt.Errorf("%w: %s", clustererr.ErrClusterNotFound, clusterName)
	}

	// Delete autoscaler-managed nodes before KSail-managed infrastructure.
	if len(p.hetznerOpts.AutoscalerNodePoolNames) > 0 {
		deleteErr := hetznerProv.DeleteAutoscalerNodes(
			ctx, clusterName, p.hetznerOpts.AutoscalerNodePoolNames,
		)
		if deleteErr != nil {
			return fmt.Errorf("failed to delete autoscaler nodes: %w", deleteErr)
		}
	}

	// Delete all nodes and infrastructure
	_, _ = fmt.Fprintf(p.logWriter, "Deleting Talos cluster %q on Hetzner...\n", clusterName)

	// Same-named resources KSail does not own are kept; report them here.
	hetznerProv.SetLogWriter(p.logWriter)

	err = hetznerProv.DeleteNodes(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to delete Hetzner nodes: %w", err)
	}

	// Delete Talos snapshot images when --delete-storage is set
	if p.deleteStorage && p.snapshotManager != nil {
		snapshotErr := p.snapshotManager.DeleteTalosSnapshots(ctx, clusterName)
		if snapshotErr != nil {
			return fmt.Errorf("failed to delete Talos snapshots: %w", snapshotErr)
		}
	}

	// Clean up config files (kubeconfig and talosconfig)
	p.cleanupConfigFiles(clusterName)

	_, _ = fmt.Fprintf(p.logWriter, "Successfully deleted Talos cluster %q\n", clusterName)

	return nil
}
