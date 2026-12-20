package talosprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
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

// controlPlaneRunningOldToken returns the config of a control plane that was
// configured while the old token was current. With endpointSANs it carries the
// certificate SANs written when the floating IP was enabled; without, the SANs an
// ordinary update leaves behind.
func controlPlaneRunningOldToken(
	t *testing.T,
	hzProvider *hetzner.Provider,
	hetznerOpts v1alpha1.OptionsHetzner,
	endpointSANs bool,
) talosconfig.Provider {
	t.Helper()

	configured := newFloatingIPTestProvisioner(t, hetznerOpts).WithInfraProvider(hzProvider)
	require.NoError(t, configured.UpdateConfigsWithEndpointForTest(
		t.Context(), hzProvider, "fip-cluster",
		[]*hcloud.Server{controlPlaneServer(11, "fip-cluster-cp-0", "203.0.113.5")},
	))

	running := configured.TalosConfigsForTest().ControlPlane()
	endpoint := running.K8sClusterConfig().ClusterEndpoint().Hostname()
	require.Contains(t, running.K8sAPIServerConfig().CertSANs(), endpoint,
		"fixture precondition: enabling the floating IP writes the endpoint SAN")

	if !endpointSANs {
		ordinary, err := newFloatingIPTestProvisioner(t, hetznerOpts).TalosConfigsForTest().
			WithEndpoint(endpoint)
		require.NoError(t, err)

		ordinary, err = ordinary.WithHetznerVIP(endpoint, revokedVIPToken)
		require.NoError(t, err)

		running = ordinary.ControlPlane()
		require.NotContains(t, running.K8sAPIServerConfig().CertSANs(), endpoint,
			"fixture precondition: an ordinary update leaves the endpoint SAN out")
	}

	require.Equal(t, []string{revokedVIPToken}, hcloudVIPTokens(t, running),
		"fixture precondition: the running control plane carries the old token")

	return running
}

// TestUpdate_RotatedHetznerTokenReachesControlPlaneVIP pins ksail#8885: after
// the Hetzner token is rotated, `cluster update` must push the current token into
// each control plane's VIP block, without a reboot and without changing the API
// server's certificate SANs, which would restart it.
//
// Before the fix the drift check only asked whether the VIP block existed, so a
// control plane still carrying the revoked token read as fully configured. No
// reconcile was planned, and the in-place push grafted the running block — old
// token included — back onto the desired config. The control planes then could
// not claim the floating IP at the next VIP election.
func TestUpdate_RotatedHetznerTokenReachesControlPlaneVIP(t *testing.T) {
	t.Setenv(testFloatingIPTokenEnvVar, revokedVIPToken)

	// The control plane runs the SANs written when the floating IP was enabled.
	requireRotationReplacesOnlyTheToken(t, true)
}

// TestUpdate_RotatedHetznerTokenKeepsOrdinaryCertSANs is the same rotation on a
// control plane that runs the SANs an ordinary update leaves behind, without the
// endpoint: the reconcile must not write the endpoint SANs back.
func TestUpdate_RotatedHetznerTokenKeepsOrdinaryCertSANs(t *testing.T) {
	t.Setenv(testFloatingIPTokenEnvVar, revokedVIPToken)

	requireRotationReplacesOnlyTheToken(t, false)
}

func requireRotationReplacesOnlyTheToken(t *testing.T, endpointSANs bool) {
	t.Helper()

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServer(t, true, calls)
	hzProvider := newFipUpdateProvider(server.URL)
	hetznerOpts := v1alpha1.OptionsHetzner{
		FloatingIPEnabled:  true,
		FloatingIPLocation: "fsn1",
		TokenEnvVar:        testFloatingIPTokenEnvVar,
	}

	running := controlPlaneRunningOldToken(t, hzProvider, hetznerOpts, endpointSANs)

	newUpdate := func(running talosconfig.Provider) *talosprovisioner.Provisioner {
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
		newUpdate(running).MergeFloatingIPChangesForTest(t.Context(), "fip-cluster", unchanged))
	require.Empty(t, unchanged.InPlaceChanges,
		"an unchanged token must not plan a reconcile")

	// The token is rotated; a fresh provisioner models the next CLI invocation.
	t.Setenv(testFloatingIPTokenEnvVar, rotatedVIPToken)

	provisioner := newUpdate(running)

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
	assert.Equal(t,
		running.K8sAPIServerConfig().CertSANs(), desired.K8sAPIServerConfig().CertSANs(),
		"a token-only reconcile must push the certificate SANs the node already runs")

	requireLatePlanChangesNoCertSANs(t, newUpdate(desired), desired, diff)
}

// requireLatePlanChangesNoCertSANs covers a second update that planned the same
// rotation and applies after the first one finished: converged is the config
// the control plane then runs, and the late reconcile must leave its SANs alone.
func requireLatePlanChangesNoCertSANs(
	t *testing.T,
	late *talosprovisioner.Provisioner,
	converged talosconfig.Provider,
	diff *clusterupdate.UpdateResult,
) {
	t.Helper()

	require.NoError(t,
		late.ReconcileFloatingIPEndpointForTest(t.Context(), "fip-cluster", diff))

	again, err := late.BuildDesiredNodeConfigForTest(
		converged, converged, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)
	assert.Equal(t,
		converged.K8sAPIServerConfig().CertSANs(), again.K8sAPIServerConfig().CertSANs(),
		"a plan that another update already applied must not change the certificate SANs")
}
