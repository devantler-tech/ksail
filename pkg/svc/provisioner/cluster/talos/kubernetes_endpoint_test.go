package talosprovisioner_test

import (
	"context"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestKubernetesEndpoint_FloatingIP covers the address the version check and the
// Kubernetes upgrade use. An empty one leaves the floating IP from the cluster's own
// kubeconfig in place. Both run before an update can repair an offline floating IP, so
// they must not need that address (ksail#8890). That is also true for an update that
// turns the floating IP off (ksail#9236).
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestKubernetesEndpoint_FloatingIP(t *testing.T) {
	const floatingIP, first, second = "192.0.2.10", "203.0.113.5", "203.0.113.6"

	cluster := newCertSANsUpdate(t, talosconfig.TalosVersion1_13)
	spec := &v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1}

	for name, test := range map[string]struct {
		answering []string
		want      string
	}{
		"floating IP answers":         {answering: []string{floatingIP, first, second}, want: ""},
		"floating IP is offline":      {answering: []string{first, second}, want: first + ":6443"},
		"first control plane is down": {answering: []string{floatingIP, second}, want: ""},
		"only the second one is left": {answering: []string{second}, want: second + ":6443"},
		"nothing answers at all":      {answering: nil, want: ""},
	} {
		for _, enabled := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, enabled %t", name, enabled), func(t *testing.T) {
				cluster.opts.FloatingIPEnabled = enabled
				provisioner := cluster.provisioner(t)

				// Lists the nodes, as the version check and the upgrade do first.
				_, err := provisioner.DiffConfig(
					t.Context(), "fip-cluster", spec, spec.DeepCopy(),
				)
				require.NoError(t, err)

				provisioner.WithAPIEndpointReachabilityCheckForTest(
					func(_ context.Context, ip string, _ time.Duration) error {
						if slices.Contains(test.answering, ip) {
							return nil
						}

						return errEndpointProbeFailed
					},
				)

				assert.Equal(t, test.want,
					provisioner.UpgradeKubernetesEndpointForTest(t.Context()))
			})
		}
	}
}
