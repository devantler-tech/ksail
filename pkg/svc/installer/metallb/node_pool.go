package metallbinstaller

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

const (
	// nodeNetworkBits is the size of the network that KSail gives a cluster on Docker.
	nodeNetworkBits = 24
	// firstPoolHost and lastPoolHost bound the pool within that network. Docker and the nodes count up from
	// .2, and KSail's registries count down from .250.
	firstPoolHost = 200
	lastPoolHost  = 229
)

// errNoNodeAddress is returned when no node has an internal IPv4 address.
var errNoNodeAddress = errors.New("no node has an internal IPv4 address")

// nodeNetworkPool returns the addresses for load balancers on the network of the cluster's own nodes. MetalLB
// answers only there, so the Docker host reaches no other address.
func nodeNetworkPool(ctx context.Context, client kubernetes.Interface) (string, error) {
	nodes, err := client.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list nodes: %w", err)
	}

	addresses := internalIPv4s(nodes.Items)
	if len(addresses) == 0 {
		return "", errNoNodeAddress
	}

	lowest := slices.MinFunc(addresses, netip.Addr.Compare)
	first := netip.PrefixFrom(lowest, nodeNetworkBits).Masked().Addr().As4()
	last := first
	first[3] = firstPoolHost
	last[3] = lastPoolHost

	return netip.AddrFrom4(first).String() + "-" + netip.AddrFrom4(last).String(), nil
}

func internalIPv4s(nodes []corev1.Node) []netip.Addr {
	var addresses []netip.Addr

	for i := range nodes {
		for _, address := range nodes[i].Status.Addresses {
			parsed, err := netip.ParseAddr(address.Address)
			if address.Type == corev1.NodeInternalIP && err == nil && parsed.Is4() {
				addresses = append(addresses, parsed)
			}
		}
	}

	return addresses
}
