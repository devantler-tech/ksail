package hetzner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strconv"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
)

const (
	// nestedAPIRuleDescriptionPrefix marks a host firewall rule that admits the API of one
	// nested cluster. The nested cluster's name follows the prefix, so a rule belongs to
	// exactly one nested cluster and host updates can tell it apart from the base rules.
	nestedAPIRuleDescriptionPrefix = "KSail nested API: "
	// kubernetesAPIPort is the host's own Kubernetes API port. Its rule's sources are the
	// host's access restriction, which every nested API grant inherits.
	kubernetesAPIPort = "6443"
	maxPort           = 65535
)

// nestedAPIRuleDescription returns the description that identifies the grant for nestedCluster.
func nestedAPIRuleDescription(nestedCluster string) string {
	return nestedAPIRuleDescriptionPrefix + nestedCluster
}

// isNestedAPIRule reports whether rule is a nested cluster's API grant.
func isNestedAPIRule(rule hcloud.FirewallRule) bool {
	return rule.Description != nil &&
		strings.HasPrefix(*rule.Description, nestedAPIRuleDescriptionPrefix)
}

// isNestedAPIRuleFor reports whether rule is the API grant of nestedCluster.
func isNestedAPIRuleFor(rule hcloud.FirewallRule, nestedCluster string) bool {
	return rule.Description != nil && *rule.Description == nestedAPIRuleDescription(nestedCluster)
}

func matchesInboundTCPPort(rule hcloud.FirewallRule, port string) bool {
	return rule.Direction == hcloud.FirewallRuleDirectionIn &&
		rule.Protocol == hcloud.FirewallRuleProtocolTCP &&
		rule.Port != nil && *rule.Port == port
}

// kubernetesAPISourceIPs returns the sources of every inbound TCP rule for the host's
// Kubernetes API, without duplicates and in rule order, and false when rules hold no such
// rule. A grant then admits exactly the clients that can reach the host's own API.
func kubernetesAPISourceIPs(rules []hcloud.FirewallRule) ([]net.IPNet, bool) {
	var sources []net.IPNet

	found := false
	seen := map[string]bool{}

	for _, rule := range rules {
		if !matchesInboundTCPPort(rule, kubernetesAPIPort) || isNestedAPIRule(rule) {
			continue
		}

		found = true

		for _, source := range rule.SourceIPs {
			key := source.String()
			if !seen[key] {
				seen[key] = true

				sources = append(sources, source)
			}
		}
	}

	return sources, found
}

// withNestedAPIGrants returns baseRules followed by every nested API grant in existingRules.
// Each kept grant takes the sources of the Kubernetes API rule in baseRules, so a change to
// the host's allowed CIDRs applies to its nested grants too and never leaves one wider than
// the host's own API. When baseRules has no Kubernetes API rule, the grants are dropped
// rather than kept with sources nothing restricts.
func withNestedAPIGrants(baseRules, existingRules []hcloud.FirewallRule) []hcloud.FirewallRule {
	sources, ok := kubernetesAPISourceIPs(baseRules)
	if !ok {
		return baseRules
	}

	rules := append([]hcloud.FirewallRule(nil), baseRules...)

	for _, rule := range existingRules {
		if !isNestedAPIRule(rule) {
			continue
		}

		grant := rule

		grant.SourceIPs = append([]net.IPNet(nil), sources...)
		rules = append(rules, grant)
	}

	return rules
}

// GrantNestedAPIPort admits inbound TCP traffic to port on the KSail-owned firewall of
// hostCluster, for the API of the nested cluster nestedCluster. The grant takes the sources
// of the host's Kubernetes API rule, so it is never reachable from more addresses than the
// host's own API. Granting again for the same nested cluster replaces its earlier grant;
// other nested clusters' grants are kept. It returns once the rules are in effect.
//
// created reports whether this call wrote a grant where nestedCluster had none, so a caller
// compensating a failed create removes only a grant that its own attempt added. It is true
// when that write failed too, because a failed action wait can follow an applied rule.
func (p *Provider) GrantNestedAPIPort(
	ctx context.Context,
	hostCluster string,
	nestedCluster string,
	port int,
) (bool, error) {
	if nestedCluster == "" {
		return false, fmt.Errorf(
			"%w: %w: nested cluster name is required",
			ErrNestedAPIGrantNotAttempted,
			ErrInvalidNestedAPIGrant,
		)
	}

	if port < 1 || port > maxPort {
		return false, fmt.Errorf(
			"%w: %w: port %d is outside 1-%d",
			ErrNestedAPIGrantNotAttempted, ErrInvalidNestedAPIGrant, port, maxPort,
		)
	}

	_, err := p.ownedHostFirewall(ctx, hostCluster)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrNestedAPIGrantNotAttempted, err)
	}

	result, err := withFirewallRulesLock(ctx, p, hostCluster+FirewallSuffix,
		func(lock *firewallRulesLock) (nestedGrantMutation, error) {
			return p.grantLockedNestedAPIPort(ctx, lock, hostCluster, nestedCluster, port)
		},
	)
	if err != nil && !result.mayHaveWritten {
		err = fmt.Errorf("%w: %w", ErrNestedAPIGrantNotAttempted, err)
	}

	return result.created, err
}

type nestedGrantMutation struct {
	created        bool
	mayHaveWritten bool
}

func (p *Provider) grantLockedNestedAPIPort(
	ctx context.Context,
	lock *firewallRulesLock,
	hostCluster, nestedCluster string,
	port int,
) (nestedGrantMutation, error) {
	firewall, err := p.ownedHostFirewall(ctx, hostCluster)
	if err != nil {
		return nestedGrantMutation{}, err
	}

	sources, ok := kubernetesAPISourceIPs(firewall.Rules)
	if !ok {
		return nestedGrantMutation{}, fmt.Errorf("%w: %s", ErrNoKubernetesAPIRule, firewall.Name)
	}

	rules := withoutNestedAPIGrant(firewall.Rules, nestedCluster)
	created := len(rules) == len(firewall.Rules)
	rules = append(rules, hcloud.FirewallRule{
		Direction:   hcloud.FirewallRuleDirectionIn,
		Protocol:    hcloud.FirewallRuleProtocolTCP,
		Port:        new(strconv.Itoa(port)),
		SourceIPs:   append([]net.IPNet(nil), sources...),
		Description: new(nestedAPIRuleDescription(nestedCluster)),
	})

	return nestedGrantMutation{created: created, mayHaveWritten: true},
		p.setRulesIfChanged(ctx, lock, firewall, rules)
}

// RevokeNestedAPIPort removes the API grant of nestedCluster from the KSail-owned firewall
// of hostCluster and leaves every other rule in place. It is a no-op when the firewall or
// the grant does not exist.
func (p *Provider) RevokeNestedAPIPort(
	ctx context.Context,
	hostCluster string,
	nestedCluster string,
) error {
	if nestedCluster == "" {
		return fmt.Errorf("%w: nested cluster name is required", ErrInvalidNestedAPIGrant)
	}

	firewall, err := p.ownedHostFirewall(ctx, hostCluster)
	if errors.Is(err, ErrHostFirewallNotFound) {
		return nil
	}

	if err != nil {
		return err
	}

	firewallName := hostCluster + FirewallSuffix
	if len(withoutNestedAPIGrant(firewall.Rules, nestedCluster)) == len(firewall.Rules) {
		// A lock may protect a write whose result is not yet visible in the firewall rules.
		// Use the locked path whenever we cannot confirm that there is no reservation.
		lock, _, err := p.client.Firewall.GetByName(ctx, firewallRulesLockName(firewallName))
		if err == nil && lock == nil {
			return nil
		}
	}

	return p.mutateFirewallRules(
		ctx,
		firewallName,
		func(lock *firewallRulesLock) error {
			firewall, err := p.ownedHostFirewall(ctx, hostCluster)
			if errors.Is(err, ErrHostFirewallNotFound) {
				return nil
			}

			if err != nil {
				return err
			}

			rules := withoutNestedAPIGrant(firewall.Rules, nestedCluster)
			if len(rules) == len(firewall.Rules) {
				return nil
			}

			return p.setRulesIfChanged(ctx, lock, firewall, rules)
		},
	)
}

// HasNestedAPIGrant reports whether the KSail-owned firewall of hostCluster admits the API
// of nestedCluster. The firewall is the only record of a grant. A missing firewall holds none.
func (p *Provider) HasNestedAPIGrant(
	ctx context.Context,
	hostCluster string,
	nestedCluster string,
) (bool, error) {
	return p.hasNestedAPIGrant(ctx, hostCluster, nestedCluster, "")
}

// HasNestedAPIGrantForPort verifies that the existing grant is for this exact inbound TCP port.
func (p *Provider) HasNestedAPIGrantForPort(
	ctx context.Context,
	hostCluster string,
	nestedCluster string,
	port int,
) (bool, error) {
	return p.hasNestedAPIGrant(ctx, hostCluster, nestedCluster, strconv.Itoa(port))
}

func (p *Provider) hasNestedAPIGrant(
	ctx context.Context, hostCluster, nestedCluster, port string,
) (bool, error) {
	if nestedCluster == "" {
		return false, fmt.Errorf("%w: nested cluster name is required", ErrInvalidNestedAPIGrant)
	}

	firewall, err := p.ownedHostFirewall(ctx, hostCluster)
	if errors.Is(err, ErrHostFirewallNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	for _, rule := range firewall.Rules {
		if isNestedAPIRuleFor(rule, nestedCluster) &&
			(port == "" || matchesInboundTCPPort(rule, port)) {
			return true, nil
		}
	}

	return false, nil
}

// ownedHostFirewall returns the firewall of hostCluster, or ErrHostFirewallNotFound when it
// does not exist.
// A firewall with that name that KSail does not own for hostCluster is an error, so a
// manually managed firewall is never changed.
func (p *Provider) ownedHostFirewall(
	ctx context.Context,
	hostCluster string,
) (*hcloud.Firewall, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	firewallName := hostCluster + FirewallSuffix

	firewall, _, err := p.client.Firewall.GetByName(ctx, firewallName)
	if err != nil {
		return nil, fmt.Errorf("failed to get firewall %s: %w", firewallName, err)
	}

	if firewall == nil {
		return nil, fmt.Errorf("%w: %s", ErrHostFirewallNotFound, firewallName)
	}

	if firewall.Labels[LabelOwned] != LabelOwnedValue ||
		firewall.Labels[LabelClusterName] != hostCluster {
		return nil, fmt.Errorf(
			"%w: %s (cluster %s)",
			ErrFirewallNotOwned,
			firewallName,
			hostCluster,
		)
	}

	return firewall, nil
}

// withoutNestedAPIGrant returns a copy of rules without the API grant of nestedCluster.
func withoutNestedAPIGrant(
	rules []hcloud.FirewallRule,
	nestedCluster string,
) []hcloud.FirewallRule {
	kept := make([]hcloud.FirewallRule, 0, len(rules))

	for _, rule := range rules {
		if !isNestedAPIRuleFor(rule, nestedCluster) {
			kept = append(kept, rule)
		}
	}

	return kept
}
