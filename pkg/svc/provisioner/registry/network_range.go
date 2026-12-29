package registry

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/netip"

	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/docker/docker/api/types/network"
)

// nodeNetworkBits is the size of every range KSail gives a cluster's Docker network.
const nodeNetworkBits = 24

var (
	// ErrNoFreeNetworkRange is returned when Docker networks already use every range KSail may pick.
	ErrNoFreeNetworkRange = errors.New(
		"no free address range for the cluster's Docker network",
	)
	// errNetworkRangeInvalid is returned when the first range is not an IPv4 /24.
	errNetworkRangeInvalid = errors.New("the first network range must be an IPv4 /24")
)

// ResolveNetworkCIDR returns the address range for a cluster's Docker network. A network that
// already exists under the name keeps its own range, so a cluster stays reachable after the range
// was chosen. Otherwise it is the first /24 that overlaps no other Docker network, starting at
// firstCIDR and counting up within its /16.
func ResolveNetworkCIDR(
	ctx context.Context,
	dockerClient dockerclient.Client,
	networkName string,
	firstCIDR string,
) (string, error) {
	networks, err := dockerClient.NetworkList(ctx, network.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("failed to list networks: %w", err)
	}

	var used []netip.Prefix

	for _, candidate := range networks {
		subnets := ipv4Subnets(candidate)
		if candidate.Name == networkName && len(subnets) > 0 {
			return subnets[0].String(), nil
		}

		used = append(used, subnets...)
	}

	return firstFreeCIDR(firstCIDR, used)
}

// ipv4Subnets returns the IPv4 ranges Docker reports for a network.
func ipv4Subnets(candidate network.Summary) []netip.Prefix {
	subnets := make([]netip.Prefix, 0, len(candidate.IPAM.Config))

	for _, config := range candidate.IPAM.Config {
		subnet, err := netip.ParsePrefix(config.Subnet)
		if err == nil && subnet.Addr().Is4() {
			subnets = append(subnets, subnet.Masked())
		}
	}

	return subnets
}

// firstFreeCIDR counts up from firstCIDR, one /24 at a time, to the end of its /16.
func firstFreeCIDR(firstCIDR string, used []netip.Prefix) (string, error) {
	first, err := netip.ParsePrefix(firstCIDR)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errNetworkRangeInvalid, err)
	}

	if !first.Addr().Is4() || first.Bits() != nodeNetworkBits {
		return "", fmt.Errorf("%w: %s", errNetworkRangeInvalid, firstCIDR)
	}

	octets := first.Masked().Addr().As4()

	for {
		candidate := netip.PrefixFrom(netip.AddrFrom4(octets), nodeNetworkBits)
		if !overlapsAny(candidate, used) {
			return candidate.String(), nil
		}

		if octets[2] == math.MaxUint8 {
			return "", fmt.Errorf(
				"%w: every range from %s to %s is in use; remove a cluster or Docker network "+
					"you no longer need (docker network ls) and try again",
				ErrNoFreeNetworkRange, first.Masked(), candidate,
			)
		}

		octets[2]++
	}
}

func overlapsAny(candidate netip.Prefix, used []netip.Prefix) bool {
	for _, subnet := range used {
		if candidate.Overlaps(subnet) {
			return true
		}
	}

	return false
}
