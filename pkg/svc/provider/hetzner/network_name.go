package hetzner

import (
	"errors"
	"fmt"
)

// ErrNetworkNameNotUsed reports a network name that the servers would not join.
var ErrNetworkNameNotUsed = errors.New("spec.provider.hetzner.networkName names another network")

// CheckNetworkName refuses a configured network name that differs from the one KSail gives the cluster's
// network. The servers would not join it, while the cloud controller and the volume driver would look there.
func CheckNetworkName(configured, clusterName string) error {
	networkName := clusterName + NetworkSuffix
	if configured == "" || configured == networkName {
		return nil
	}

	return fmt.Errorf(
		"%w: KSail puts the servers in %q, not in %q; leave the setting out",
		ErrNetworkNameNotUsed, networkName, configured,
	)
}
