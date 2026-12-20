package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	// revokedVIPToken is the token the running control plane was configured with.
	revokedVIPToken = "vip-token-before-rotation"
	// rotatedVIPToken is the token the next `cluster update` runs with.
	rotatedVIPToken = "vip-token-after-rotation"
)

// hcloudVIPTokens returns the API token of every HCloud VIP block in config.
func hcloudVIPTokens(t *testing.T, config talosconfig.Provider) []string {
	t.Helper()

	var tokens []string

	for _, device := range config.Machine().Network().Devices() {
		vip := device.VIPConfig()
		if vip != nil && vip.HCloud() != nil {
			tokens = append(tokens, vip.HCloud().APIToken())
		}
	}

	return tokens
}

// requireInPlaceTokenReconcile asserts that diff plans exactly one in-place
// floating-IP reconcile, with no reboot or node replacement, and prints no token.
func requireInPlaceTokenReconcile(t *testing.T, diff *clusterupdate.UpdateResult) {
	t.Helper()

	require.Len(t, diff.InPlaceChanges, 1,
		"a control plane carrying a different VIP token must be reconciled")
	assert.Equal(t, floatingIPEnabledField, diff.InPlaceChanges[0].Field)
	assert.Equal(t, clusterupdate.ChangeCategoryInPlace, diff.InPlaceChanges[0].Category,
		"a token rotation is applied in place, never by reboot or recreate")
	assert.Empty(t, diff.RebootRequired)
	assert.Empty(t, diff.RecreateRequired)
	assert.Empty(t, diff.RollingRecreate)

	for _, text := range []string{
		diff.InPlaceChanges[0].OldValue,
		diff.InPlaceChanges[0].NewValue,
		diff.InPlaceChanges[0].Reason,
	} {
		assert.NotContains(t, text, revokedVIPToken, "the plan must not print a token")
		assert.NotContains(t, text, rotatedVIPToken, "the plan must not print a token")
	}
}

// requireCertSANsLeftAlone asserts that a token-only reconcile did not write the
// endpoint into the API server's certificate SANs, as a full endpoint reconcile
// does. A SAN change restarts the API server; a rotation must not.
func requireCertSANsLeftAlone(
	t *testing.T,
	running talosconfig.Provider,
	provisioner *talosprovisioner.Provisioner,
) {
	t.Helper()

	endpoint := running.K8sClusterConfig().ClusterEndpoint().Hostname()
	require.Contains(t, running.K8sAPIServerConfig().CertSANs(), endpoint,
		"fixture precondition: a full reconcile sets the endpoint SAN")
	assert.NotContains(t,
		provisioner.TalosConfigsForTest().ControlPlane().K8sAPIServerConfig().CertSANs(), endpoint,
		"a token-only reconcile must leave the certificate SANs to the ordinary update")
}

// TestUpdate_RotatedHetznerTokenReachesControlPlaneVIP pins ksail#8885: after
// the Hetzner token is rotated, `cluster update` must push the current token into
// each control plane's VIP block, without a reboot.
//
// Before the fix the drift check only asked whether the VIP block existed, so a
// control plane still carrying the revoked token read as fully configured. No
// reconcile was planned, and the in-place push grafted the running block — old
// token included — back onto the desired config. The control planes then could
// not claim the floating IP at the next VIP election.
func TestUpdate_RotatedHetznerTokenReachesControlPlaneVIP(t *testing.T) {
	t.Setenv(testFloatingIPTokenEnvVar, revokedVIPToken)

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServer(t, true, calls)
	hzProvider := newFipUpdateProvider(server.URL)
	hetznerOpts := v1alpha1.OptionsHetzner{
		FloatingIPEnabled:  true,
		FloatingIPLocation: "fsn1",
		TokenEnvVar:        testFloatingIPTokenEnvVar,
	}

	// The running control plane: configured while the old token was current.
	configuredProvisioner := newFloatingIPTestProvisioner(t, hetznerOpts).
		WithInfraProvider(hzProvider)
	require.NoError(t, configuredProvisioner.UpdateConfigsWithEndpointForTest(
		t.Context(), hzProvider, "fip-cluster",
		[]*hcloud.Server{controlPlaneServer(11, "fip-cluster-cp-0", "203.0.113.5")},
	))

	running := configuredProvisioner.TalosConfigsForTest().ControlPlane()
	require.Equal(t, []string{revokedVIPToken}, hcloudVIPTokens(t, running),
		"fixture precondition: the running control plane carries the old token")

	newUpdate := func() *talosprovisioner.Provisioner {
		return newFloatingIPTestProvisioner(t, hetznerOpts).
			WithInfraProvider(hzProvider).
			WithNodeConfigFetcherForTest(
				func(context.Context, string) (talosconfig.Provider, error) {
					return running, nil
				},
			)
	}

	// Control: with the token unchanged the same cluster plans nothing, so the
	// change below is caused by the rotation and by nothing else in the fixture.
	unchanged := &clusterupdate.UpdateResult{}
	require.NoError(t,
		newUpdate().MergeFloatingIPChangesForTest(t.Context(), "fip-cluster", unchanged))
	require.Empty(t, unchanged.InPlaceChanges,
		"an unchanged token must not plan a reconcile")

	// The token is rotated; a fresh provisioner models the next CLI invocation.
	t.Setenv(testFloatingIPTokenEnvVar, rotatedVIPToken)

	provisioner := newUpdate()

	diff := &clusterupdate.UpdateResult{}
	require.NoError(t,
		provisioner.MergeFloatingIPChangesForTest(t.Context(), "fip-cluster", diff))

	requireInPlaceTokenReconcile(t, diff)

	// Apply: the reconcile step renders the desired bundle, and the in-place push
	// sends each control plane the config built here.
	require.NoError(t,
		provisioner.ReconcileFloatingIPEndpointForTest(t.Context(), "fip-cluster", diff))

	desired, err := provisioner.BuildDesiredNodeConfigForTest(
		running, running, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)

	assert.Equal(t, []string{rotatedVIPToken}, hcloudVIPTokens(t, desired),
		"the config pushed to the control plane must carry the rotated token")

	requireCertSANsLeftAlone(t, running, provisioner)
}
