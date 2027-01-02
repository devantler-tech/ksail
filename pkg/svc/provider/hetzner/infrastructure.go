package hetzner

import (
	"context"
	"fmt"
	"net"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

// EnsureNetwork ensures a network exists for the cluster, creating it if needed.
// The server subnet is reconciled on every call, so a Create retry after a partial
// failure (network created but AddSubnet not yet applied) heals the network instead
// of returning it without a subnet.
func (p *Provider) EnsureNetwork(
	ctx context.Context,
	clusterName string,
	cidr string,
) (*hcloud.Network, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	networkName := clusterName + NetworkSuffix

	// Check if network already exists
	network, _, err := p.client.Network.GetByName(ctx, networkName)
	if err != nil {
		return nil, fmt.Errorf("failed to get network %s: %w", networkName, err)
	}

	if network == nil {
		// Parse the network CIDR
		_, ipRange, parseErr := net.ParseCIDR(cidr)
		if parseErr != nil {
			return nil, fmt.Errorf("invalid network CIDR %s: %w", cidr, parseErr)
		}

		network, _, err = p.client.Network.Create(ctx, hcloud.NetworkCreateOpts{
			Name:    networkName,
			IPRange: ipRange,
			Labels:  ResourceLabels(clusterName),
		})
		if err != nil {
			return nil, fmt.Errorf("failed to create network %s: %w", networkName, err)
		}
	}

	err = p.ensureSubnet(ctx, network, networkName, cidr)
	if err != nil {
		return nil, err
	}

	return network, nil
}

// defaultServerSubnetCIDR is the historical server subnet carved out of the
// default network range; kept so existing default-CIDR clusters reconcile
// unchanged.
const defaultServerSubnetCIDR = "10.0.1.0/24"

// subnetMaskBits is the prefix length of the server subnet derived from a
// custom network range.
const subnetMaskBits = 24

// ipv4Bits is the bit length of an IPv4 mask, used to recognise IPv4 ranges.
const ipv4Bits = 32

// serverSubnetCIDR derives the server subnet from the network CIDR. The
// default network keeps its historical 10.0.1.0/24 subnet; a custom network
// uses its first /24 (a Hetzner subnet must sit inside the network range, and
// the full range would leave no room for further subnets). A custom range
// that is already /24 or smaller — or not IPv4 — is used whole.
func serverSubnetCIDR(cidr string) (string, error) {
	if cidr == v1alpha1.DefaultHetznerNetworkCIDR {
		return defaultServerSubnetCIDR, nil
	}

	_, ipRange, err := net.ParseCIDR(cidr)
	if err != nil {
		return "", fmt.Errorf("invalid network CIDR %s: %w", cidr, err)
	}

	ones, bits := ipRange.Mask.Size()
	if bits != ipv4Bits || ones >= subnetMaskBits {
		return ipRange.String(), nil
	}

	firstSlash24 := net.IPNet{IP: ipRange.IP, Mask: net.CIDRMask(subnetMaskBits, bits)}

	return firstSlash24.String(), nil
}

// ensureSubnet adds the server subnet to the network when it is not already present.
// It reconciles a partial-failure state (network created but AddSubnet failed) on a
// retry and is idempotent: a subnet that already exists on the network is left as-is.
func (p *Provider) ensureSubnet(
	ctx context.Context,
	network *hcloud.Network,
	networkName string,
	cidr string,
) error {
	// Add a subnet for the servers
	subnetCIDR, err := serverSubnetCIDR(cidr)
	if err != nil {
		return err
	}

	_, subnetIPRange, err := net.ParseCIDR(subnetCIDR)
	if err != nil {
		return fmt.Errorf("invalid subnet CIDR %s: %w", subnetCIDR, err)
	}

	// Skip when the network already carries the subnet (idempotent reconcile).
	for _, subnet := range network.Subnets {
		if subnet.IPRange != nil && subnet.IPRange.String() == subnetIPRange.String() {
			return nil
		}
	}

	_, _, err = p.client.Network.AddSubnet(ctx, network, hcloud.NetworkAddSubnetOpts{
		Subnet: hcloud.NetworkSubnet{
			Type:        hcloud.NetworkSubnetTypeCloud,
			NetworkZone: hcloud.NetworkZoneEUCentral,
			IPRange:     subnetIPRange,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to add subnet to network %s: %w", networkName, err)
	}

	return nil
}

// EnsureFirewall ensures the firewall for a Talos cluster, creating it if needed.
// When allowedCIDRs is non-empty, the Kubernetes API and Talos API firewall rules
// restrict source IPs to the specified CIDR blocks instead of 0.0.0.0/0 and ::/0.
// An existing firewall whose rules differ is updated, so one left behind by an
// interrupted Vanilla or K3s create of the same name cannot block the Talos API.
func (p *Provider) EnsureFirewall(
	ctx context.Context,
	clusterName string,
	allowedCIDRs []string,
) (*hcloud.Firewall, error) {
	return p.ensureFirewallRules(ctx, clusterName, buildFirewallRules(allowedCIDRs))
}

// EnsureSSHFirewall ensures the firewall for a cluster whose nodes are bootstrapped
// over SSH (Vanilla and K3s on Hetzner). These nodes need SSH (22) and the
// Kubernetes API (6443) reachable from the machine running ksail, and have no
// Talos API. When allowedCIDRs is non-empty, SSH and the Kubernetes API accept
// only those source CIDRs. An existing firewall whose rules differ is updated, so
// a cluster created before SSH was allowed is repaired on its next create.
func (p *Provider) EnsureSSHFirewall(
	ctx context.Context,
	clusterName string,
	allowedCIDRs []string,
) (*hcloud.Firewall, error) {
	return p.ensureFirewallRules(ctx, clusterName, buildSSHFirewallRules(allowedCIDRs))
}

// ensureFirewallRules creates the cluster firewall with desiredRules, or updates an
// existing one whose rules differ, and returns it once the rules are in effect.
// An existing firewall is changed only when its labels show this cluster owns it,
// so a manually managed firewall that happens to share the name is left alone.
func (p *Provider) ensureFirewallRules(
	ctx context.Context,
	clusterName string,
	desiredRules []hcloud.FirewallRule,
) (*hcloud.Firewall, error) {
	return withFirewallRulesLock(ctx, p, clusterName+FirewallSuffix,
		func(lock *firewallRulesLock) (*hcloud.Firewall, error) {
			return p.ensureLockedFirewallRules(ctx, lock, clusterName, desiredRules)
		},
	)
}

func (p *Provider) ensureLockedFirewallRules(
	ctx context.Context,
	lock *firewallRulesLock,
	clusterName string,
	desiredRules []hcloud.FirewallRule,
) (*hcloud.Firewall, error) {
	firewallName := clusterName + FirewallSuffix

	firewall, _, err := p.client.Firewall.GetByName(ctx, firewallName)
	if err != nil {
		return nil, fmt.Errorf("failed to get firewall %s: %w", firewallName, err)
	}

	if firewall != nil {
		if firewall.Labels[LabelOwned] != LabelOwnedValue ||
			firewall.Labels[LabelClusterName] != clusterName {
			return nil, fmt.Errorf(
				"%w: %s (cluster %s)",
				ErrFirewallNotOwned,
				firewallName,
				clusterName,
			)
		}

		// Keep the API grants of nested clusters hosted here, so a host update does not
		// cut them off; their sources follow the host API rule in desiredRules.
		desiredRules = withNestedAPIGrants(desiredRules, firewall.Rules)

		err = p.setRulesIfChanged(ctx, lock, firewall, desiredRules)
		if err != nil {
			return nil, err
		}

		firewall.Rules = desiredRules

		return firewall, nil
	}

	result, response, err := p.client.Firewall.Create(ctx, hcloud.FirewallCreateOpts{
		Name:   firewallName,
		Labels: ResourceLabels(clusterName),
		Rules:  desiredRules,
	})
	if err != nil {
		lock.recordWriteError(response, err)

		return nil, fmt.Errorf("failed to create firewall %s: %w", firewallName, err)
	}

	err = lock.waitForActions(ctx, result.Actions)
	if err != nil {
		return nil, fmt.Errorf(
			"failed to apply initial firewall rules for %s: %w",
			firewallName,
			err,
		)
	}

	return result.Firewall, nil
}

// SyncFirewallRules updates an existing cluster-owned firewall's rules to match the current secure
// rule set. This migrates already-created clusters to the hardened configuration
// on the next `ksail cluster update`.
// API grants of nested clusters hosted on this cluster are kept, with their sources
// following the host Kubernetes API rule.
// When allowedCIDRs is non-empty, the Kubernetes API and Talos API rules
// restrict source IPs to the specified CIDR blocks instead of 0.0.0.0/0 and ::/0.
func (p *Provider) SyncFirewallRules(
	ctx context.Context,
	clusterName string,
	allowedCIDRs []string,
) error {
	firewallName := clusterName + FirewallSuffix

	return p.mutateFirewallRules(ctx, firewallName, func(lock *firewallRulesLock) error {
		firewall, _, err := p.client.Firewall.GetByName(ctx, firewallName)
		if err != nil {
			return fmt.Errorf("failed to get firewall %s: %w", firewallName, err)
		}

		if firewall == nil {
			return nil // No firewall to sync
		}

		if !ownedByCluster(firewall.Labels, clusterName) {
			return fmt.Errorf("%w: %s (cluster %s)", ErrFirewallNotOwned, firewallName, clusterName)
		}

		return p.setRulesIfChanged(
			ctx,
			lock,
			firewall,
			withNestedAPIGrants(buildFirewallRules(allowedCIDRs), firewall.Rules),
		)
	})
}

// setRulesIfChanged replaces the firewall's rules with desiredRules unless they
// already match, and waits for the resulting actions so the new rules are in
// effect (or their failure is reported) before the caller relies on them.
func (p *Provider) setRulesIfChanged(
	ctx context.Context,
	lock *firewallRulesLock,
	firewall *hcloud.Firewall,
	desiredRules []hcloud.FirewallRule,
) error {
	if firewallRulesMatch(firewall.Rules, desiredRules) {
		return nil
	}

	actions, response, err := p.client.Firewall.SetRules(ctx, firewall, hcloud.FirewallSetRulesOpts{
		Rules: desiredRules,
	})
	if err != nil {
		lock.recordWriteError(response, err)

		return fmt.Errorf("failed to sync firewall rules for %s: %w", firewall.Name, err)
	}

	err = lock.waitForActions(ctx, actions)
	if err != nil {
		return fmt.Errorf("failed to apply firewall rules for %s: %w", firewall.Name, err)
	}

	return nil
}

// firewallRulesMatch returns true if existing and desired rules are equivalent,
// regardless of ordering. Rules are normalized by sorting before comparison so
// that rule ordering differences returned by the Hetzner API do not cause
// unnecessary SetRules calls.
func firewallRulesMatch(existing, desired []hcloud.FirewallRule) bool {
	if len(existing) != len(desired) {
		return false
	}

	sortedExisting := sortedFirewallRules(existing)
	sortedDesired := sortedFirewallRules(desired)

	for ruleIdx := range sortedExisting {
		if !firewallRulesEqual(sortedExisting[ruleIdx], sortedDesired[ruleIdx]) {
			return false
		}
	}

	return true
}

// firewallRulesEqual returns true if two firewall rules have identical fields.
func firewallRulesEqual(left, right hcloud.FirewallRule) bool {
	if left.Protocol != right.Protocol || left.Direction != right.Direction {
		return false
	}

	leftPort := ""
	if left.Port != nil {
		leftPort = *left.Port
	}

	rightPort := ""
	if right.Port != nil {
		rightPort = *right.Port
	}

	return leftPort == rightPort && sourceIPsEqual(left.SourceIPs, right.SourceIPs)
}

// sortedFirewallRules returns a sorted copy of rules, ordered by Direction → Protocol → Port.
func sortedFirewallRules(rules []hcloud.FirewallRule) []hcloud.FirewallRule {
	sorted := slices.Clone(rules)
	slices.SortFunc(sorted, compareFirewallRules)

	return sorted
}

// compareFirewallRules provides a stable sort order for firewall rules.
func compareFirewallRules(left, right hcloud.FirewallRule) int {
	if left.Direction != right.Direction {
		if left.Direction < right.Direction {
			return -1
		}

		return 1
	}

	if left.Protocol != right.Protocol {
		if left.Protocol < right.Protocol {
			return -1
		}

		return 1
	}

	leftPort := ""
	if left.Port != nil {
		leftPort = *left.Port
	}

	rightPort := ""
	if right.Port != nil {
		rightPort = *right.Port
	}

	if leftPort < rightPort {
		return -1
	}

	if leftPort > rightPort {
		return 1
	}

	return 0
}

// sourceIPsEqual returns true if two SourceIPs slices contain the same CIDRs,
// regardless of order.
func sourceIPsEqual(existing, desired []net.IPNet) bool {
	if len(existing) != len(desired) {
		return false
	}

	sortCIDRs := func(cidrs []net.IPNet) []string {
		strs := make([]string, len(cidrs))
		for i, c := range cidrs {
			strs[i] = c.String()
		}

		slices.Sort(strs)

		return strs
	}

	sortedExisting := sortCIDRs(existing)
	sortedDesired := sortCIDRs(desired)

	for idx := range sortedExisting {
		if sortedExisting[idx] != sortedDesired[idx] {
			return false
		}
	}

	return true
}

// EnsurePlacementGroup ensures a placement group exists for the cluster.
// If strategy is None, returns nil without creating a placement group.
// If customName is provided, uses that name; otherwise uses "<clusterName>-placement".
//
//nolint:nilnil // Intentional: nil,nil means "placement groups disabled, no error" - caller checks for nil group
func (p *Provider) EnsurePlacementGroup(
	ctx context.Context,
	clusterName string,
	strategy string,
	customName string,
) (*hcloud.PlacementGroup, error) {
	// Skip placement group creation if strategy is None
	if strategy == "None" || strategy == "" {
		return nil, nil
	}

	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	placementGroupName := customName
	if placementGroupName == "" {
		placementGroupName = clusterName + PlacementGroupSuffix
	}

	// Check if placement group already exists
	placementGroup, _, err := p.client.PlacementGroup.GetByName(ctx, placementGroupName)
	if err != nil {
		return nil, fmt.Errorf("failed to get placement group %s: %w", placementGroupName, err)
	}

	if placementGroup != nil {
		return placementGroup, nil
	}

	// Create placement group with spread strategy for HA
	result, _, err := p.client.PlacementGroup.Create(ctx, hcloud.PlacementGroupCreateOpts{
		Name:   placementGroupName,
		Labels: ResourceLabels(clusterName),
		Type:   hcloud.PlacementGroupTypeSpread,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create placement group %s: %w", placementGroupName, err)
	}

	return result.PlacementGroup, nil
}

// buildFirewallRules creates the firewall rules for the public interface.
// Only ports that need public access are included (Talos API, Kubernetes API, ICMP).
// Cluster-internal ports (etcd, kubelet, trustd) are omitted because Hetzner Cloud
// Firewalls only filter public traffic — private network traffic is unfiltered.
//
// When allowedCIDRs is non-empty, the Kubernetes API (6443) and Talos API (50000) rules
// restrict source IPs to those CIDR blocks. ICMP remains open to all.
// When allowedCIDRs is empty, all rules use 0.0.0.0/0 and ::/0 (open to all).
func buildFirewallRules(allowedCIDRs []string) []hcloud.FirewallRule {
	anyIP := []net.IPNet{
		{IP: net.ParseIP("0.0.0.0"), Mask: net.CIDRMask(0, IPv4CIDRBits)},
		{IP: net.ParseIP("::"), Mask: net.CIDRMask(0, IPv6CIDRBits)},
	}

	// Determine source IPs for API ports: restricted CIDRs or open to all.
	apiSourceIPs := anyIP
	if len(allowedCIDRs) > 0 {
		apiSourceIPs = parseCIDRsToIPNets(allowedCIDRs)
	}

	// Only expose ports that legitimately need public internet access.
	// Cluster-internal ports (etcd, kubelet, trustd) are NOT included because
	// Hetzner Cloud Firewalls only filter public interface traffic — inter-node
	// communication flows through the private Hetzner Cloud Network unfiltered.
	// See: https://docs.hetzner.com/cloud/firewalls/faq/
	// #do-firewalls-filter-traffic-between-servers-on-the-same-private-network
	return []hcloud.FirewallRule{
		// Talos API (apid) - required for talosctl
		{
			Direction:   hcloud.FirewallRuleDirectionIn,
			Protocol:    hcloud.FirewallRuleProtocolTCP,
			Port:        new("50000"),
			SourceIPs:   apiSourceIPs,
			Description: new("Talos API (apid)"),
		},
		// Kubernetes API
		{
			Direction:   hcloud.FirewallRuleDirectionIn,
			Protocol:    hcloud.FirewallRuleProtocolTCP,
			Port:        new("6443"),
			SourceIPs:   apiSourceIPs,
			Description: new("Kubernetes API"),
		},
		// ICMP (ping)
		{
			Direction:   hcloud.FirewallRuleDirectionIn,
			Protocol:    hcloud.FirewallRuleProtocolICMP,
			SourceIPs:   anyIP,
			Description: new("ICMP (ping)"),
		},
	}
}

// buildSSHFirewallRules creates the public-interface firewall rules for nodes that
// ksail bootstraps over SSH (Vanilla and K3s). They differ from the Talos set in
// two ways: SSH (22) is allowed, because ksail waits for and connects to each node
// over SSH, and the Talos API (50000) is not, because nothing listens there.
// SSH and the Kubernetes API follow allowedCIDRs; ICMP stays open to all.
func buildSSHFirewallRules(allowedCIDRs []string) []hcloud.FirewallRule {
	rules := buildFirewallRules(allowedCIDRs)

	for idx := range rules {
		if rules[idx].Port != nil && *rules[idx].Port == "50000" {
			rules[idx].Port = new("22")
			rules[idx].Description = new("SSH (node bootstrap)")
		}
	}

	return rules
}

// parseCIDRsToIPNets converts a slice of CIDR strings to net.IPNet values.
// Invalid CIDRs are silently skipped (they should be validated before reaching here).
func parseCIDRsToIPNets(cidrs []string) []net.IPNet {
	result := make([]net.IPNet, 0, len(cidrs))

	for _, cidr := range cidrs {
		_, ipNet, err := net.ParseCIDR(strings.TrimSpace(cidr))
		if err != nil {
			continue
		}

		result = append(result, *ipNet)
	}

	return result
}

// deleteInfrastructure cleans up infrastructure resources for a cluster.
func (p *Provider) deleteInfrastructure(ctx context.Context, clusterName string) error {
	// Small delay to ensure server deletions are fully processed. The wait is
	// ctx-aware so Ctrl-C during cluster delete is honored instead of blocking.
	waitErr := waitForBackoff(
		ctx,
		"context cancelled before infrastructure deletion",
		DefaultPreDeleteDelay,
	)
	if waitErr != nil {
		return waitErr
	}

	err := p.deletePlacementGroup(ctx, clusterName)
	if err != nil {
		return err
	}

	err = p.deleteFirewallAndLock(ctx, clusterName)
	if err != nil {
		return err
	}

	// Release the cluster's ksail-owned floating IP so `cluster delete` never
	// leaks a billed reserved address (server deletion only unassigns it).
	err = p.deleteFloatingIP(ctx, clusterName)
	if err != nil {
		return err
	}

	return p.deleteLoadBalancersAndNetwork(ctx, clusterName)
}

// deleteLoadBalancersAndNetwork deletes the cluster's load balancers, then its
// network. Load balancers go first because the network cannot be deleted while
// they are attached. When a load balancer KSail does not own stays attached, the
// network is kept too: deleting it would detach that load balancer from its
// private network, which changes a resource KSail does not own.
func (p *Provider) deleteLoadBalancersAndNetwork(ctx context.Context, clusterName string) error {
	keptLoadBalancers, err := p.deleteLoadBalancers(ctx, clusterName)
	if err != nil {
		return err
	}

	if len(keptLoadBalancers) > 0 {
		p.reportNetworkKept(clusterName+NetworkSuffix, keptLoadBalancers)

		return nil
	}

	return p.deleteNetwork(ctx, clusterName)
}

// reportNetworkKept tells the user the cluster's network was left in place
// because load balancers KSail does not own are still attached to it.
func (p *Provider) reportNetworkKept(networkName string, loadBalancers []string) {
	if p.logWriter == nil {
		return
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"Keeping network %q: load balancers not owned by KSail are still attached: %s\n",
		networkName, strings.Join(loadBalancers, ", "),
	)
}

// deletePlacementGroup deletes the placement group for a cluster if it exists.
func (p *Provider) deletePlacementGroup(ctx context.Context, clusterName string) error {
	placementGroupName := clusterName + PlacementGroupSuffix

	placementGroup, err := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.PlacementGroup, error) {
			placementGroup, _, err := p.client.PlacementGroup.GetByName(ctx, placementGroupName)
			if err != nil {
				return nil, fmt.Errorf(
					"failed to get placement group %s: %w",
					placementGroupName,
					err,
				)
			}

			return placementGroup, nil
		},
	)
	if err != nil {
		// GetByName answers (nil, nil) for an absent group, so an error here is a
		// real failure: surface it instead of silently leaving the group behind.
		return err
	}

	if placementGroup == nil {
		return nil
	}

	if !ownedByCluster(placementGroup.Labels, clusterName) {
		p.reportRetained("placement group", placementGroupName, clusterName)

		return nil
	}

	_, deleteErr := p.client.PlacementGroup.Delete(ctx, placementGroup)
	if deleteErr != nil {
		return fmt.Errorf("failed to delete placement group %s: %w", placementGroupName, deleteErr)
	}

	return nil
}

// deleteFirewallAndLock deletes the cluster's firewall and then a lock that an interrupted run
// left for it.
func (p *Provider) deleteFirewallAndLock(ctx context.Context, clusterName string) error {
	err := p.deleteFirewallWithRetry(ctx, clusterName)
	if err != nil {
		return err
	}

	return p.deleteRetainedFirewallLock(ctx, clusterName)
}

// deleteFirewallWithRetry deletes the firewall for a cluster with retry logic.
// It waits while Hetzner still reports the firewall as attached to a deleted server.
// A same-named firewall KSail does not own is left in place.
func (p *Provider) deleteFirewallWithRetry(ctx context.Context, clusterName string) error {
	firewallName := clusterName + FirewallSuffix

	firewall, err := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.Firewall, error) {
			firewall, _, getErr := p.client.Firewall.GetByName(ctx, firewallName)
			if getErr != nil {
				return nil, fmt.Errorf("failed to get firewall %s: %w", firewallName, getErr)
			}

			return firewall, nil
		},
	)
	if err != nil {
		return err
	}

	if firewall == nil {
		return nil
	}

	if !ownedByCluster(firewall.Labels, clusterName) {
		p.reportRetained("firewall", firewallName, clusterName)

		return nil
	}

	return p.waitForFirewallDelete(ctx, firewall)
}

// waitForFirewallDelete deletes the firewall as soon as Hetzner releases it. Hetzner can
// report it in use for minutes after the servers are gone, so that answer is waited out.
// Any other failure ends the wait after [MaxDeleteRetries] attempts.
func (p *Provider) waitForFirewallDelete(ctx context.Context, firewall *hcloud.Firewall) error {
	deadline := time.Now().Add(DefaultFirewallReleaseTimeout)

	for failures := 0; ; {
		done, err := p.attemptFirewallDelete(ctx, firewall)
		if done {
			return nil
		}

		if !hcloud.IsError(err, hcloud.ErrorCodeResourceInUse) {
			failures++
		}

		if failures == MaxDeleteRetries || !time.Now().Before(deadline) {
			return fmt.Errorf("failed to delete firewall %s: %w", firewall.Name, err)
		}

		waitErr := waitForBackoff(
			ctx,
			"context cancelled while retrying firewall deletion",
			DefaultDeleteRetryDelay,
		)
		if waitErr != nil {
			return waitErr
		}
	}
}

// attemptFirewallDelete performs one firewall delete attempt. It returns
// done=true on success or when the firewall is already gone, and (false, err)
// when the delete call fails and should be retried.
func (p *Provider) attemptFirewallDelete(
	ctx context.Context,
	firewall *hcloud.Firewall,
) (bool, error) {
	_, delErr := p.client.Firewall.Delete(ctx, firewall)
	if delErr == nil || hcloud.IsError(delErr, hcloud.ErrorCodeNotFound) {
		return true, nil // Deleted, or already gone.
	}

	return false, delErr //nolint:wrapcheck // identity preserved
}

// getNetworkByClusterName looks up the cluster's private network with
// transient-retry. Returns (nil, nil) when the network does not exist.
func (p *Provider) getNetworkByClusterName(
	ctx context.Context,
	clusterName string,
) (*hcloud.Network, error) {
	networkName := clusterName + NetworkSuffix

	return retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.Network, error) {
			network, _, err := p.client.Network.GetByName(ctx, networkName)
			if err != nil {
				return nil, fmt.Errorf("failed to get network %s: %w", networkName, err)
			}

			return network, nil
		},
	)
}

// deleteNetwork deletes the network for a cluster if it exists.
func (p *Provider) deleteNetwork(ctx context.Context, clusterName string) error {
	networkName := clusterName + NetworkSuffix

	network, err := p.getNetworkByClusterName(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to look up network for deletion: %w", err)
	}

	if network == nil {
		return nil
	}

	if !ownedByCluster(network.Labels, clusterName) {
		p.reportRetained("network", networkName, clusterName)

		return nil
	}

	// Autoscaler servers can outlive their configured pools. Keep the network as
	// the ownership evidence for a retry if any server is still attached.
	if len(network.Servers) > 0 {
		return fmt.Errorf("keeping network %q: %w (%d)",
			networkName, ErrNetworkServersAttached, len(network.Servers))
	}

	// Re-check attachments on this fresh read: a load balancer attached after the
	// owned ones were deleted would be detached by deleting the network.
	if len(network.LoadBalancers) > 0 {
		p.reportNetworkKept(networkName, loadBalancerIDs(network.LoadBalancers))

		return nil
	}

	_, deleteErr := p.client.Network.Delete(ctx, network)
	if deleteErr != nil {
		return fmt.Errorf("failed to delete network %s: %w", networkName, deleteErr)
	}

	return nil
}

// deleteLoadBalancers deletes all Hetzner Cloud Load Balancers attached to the
// cluster's private network. These are typically provisioned by hcloud-ccm for
// Kubernetes Service objects of type LoadBalancer.
//
// Load balancers must be deleted before the network, otherwise network deletion
// will fail because the network still has attached resources. It returns the
// names of the attached load balancers it kept because KSail does not own them.
func (p *Provider) deleteLoadBalancers(ctx context.Context, clusterName string) ([]string, error) {
	// Look up the network with transient-retry to avoid silently skipping LB
	// cleanup on a transient API error (which could leave billed resources).
	network, err := p.getNetworkByClusterName(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to look up network for LB cleanup: %w", err)
	}

	// Load balancers are created by hcloud-ccm, not by KSail. One is deleted only
	// when it sits on this cluster's KSail-owned network AND carries either the
	// hcloud-ccm service label or this cluster's KSail labels. deleteNetwork
	// reports a foreign network, so it is not reported here too.
	if network == nil || !ownedByCluster(network.Labels, clusterName) {
		return nil, nil
	}

	loadBalancers, err := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() ([]*hcloud.LoadBalancer, error) {
			return p.client.LoadBalancer.AllWithOpts(ctx, hcloud.LoadBalancerListOpts{})
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list load balancers: %w", err)
	}

	var kept []string

	for _, loadBalancer := range loadBalancers {
		if !lbInNetwork(loadBalancer, network.ID) {
			continue
		}

		if !loadBalancerOwnedByCluster(loadBalancer.Labels, clusterName) {
			p.reportRetained("load balancer", loadBalancer.Name, clusterName)

			kept = append(kept, loadBalancer.Name)

			continue
		}

		deleteErr := p.deleteLoadBalancerWithRetry(ctx, loadBalancer)
		if deleteErr != nil {
			return nil, deleteErr
		}
	}

	return kept, nil
}

// deleteLoadBalancerWithRetry deletes a single load balancer with retry logic.
// Retries handle the case where the LB is still processing actions from the
// recently deleted cluster.
func (p *Provider) deleteLoadBalancerWithRetry(
	ctx context.Context,
	loadBalancer *hcloud.LoadBalancer,
) error {
	return retryDelete(
		ctx,
		MaxDeleteRetries,
		DefaultDeleteRetryDelay,
		"context cancelled while retrying load balancer deletion",
		func() (bool, error) {
			result, _, err := p.client.LoadBalancer.DeleteWithResult(ctx, loadBalancer)
			if err == nil {
				// Deletion is asynchronous: the API accepts the request and reports
				// the outcome through the returned action. Wait for it so the network
				// is not deleted while the LB is still attached, and so a failed
				// deletion is retried instead of read as done.
				waitErr := p.waitForAction(ctx, result.Action)
				if waitErr != nil {
					return false, waitErr
				}

				return true, nil
			}

			// The LB may have been deleted between list and delete (or is already
			// being removed). Treat not-found as success for idempotency.
			if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
				return true, nil
			}

			return false, err //nolint:wrapcheck // identity preserved
		},
		func(lastErr error) error {
			return fmt.Errorf(
				"failed to delete load balancer %s (ID %d) after %d attempts: %w",
				loadBalancer.Name, loadBalancer.ID, MaxDeleteRetries, lastErr,
			)
		},
	)
}

// loadBalancerIDs names load balancers by ID: a network lists its attached load
// balancers by ID only.
func loadBalancerIDs(loadBalancers []*hcloud.LoadBalancer) []string {
	ids := make([]string, 0, len(loadBalancers))
	for _, loadBalancer := range loadBalancers {
		ids = append(ids, fmt.Sprintf("ID %d", loadBalancer.ID))
	}

	return ids
}

// lbInNetwork reports whether the given load balancer is attached to the given
// private network. It matches by ID: the API names a load balancer's networks
// by ID only, so their Name is always empty in a list response.
func lbInNetwork(lb *hcloud.LoadBalancer, networkID int64) bool {
	for _, privateNet := range lb.PrivateNet {
		if privateNet.Network != nil && privateNet.Network.ID == networkID {
			return true
		}
	}

	return false
}
