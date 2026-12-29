package talosprovisioner_test

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	clientconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// floatingIPDisableFixture is a running Hetzner cluster whose nodes still carry
// the floating-IP endpoint and HCloud VIP while ksail.yaml now sets
// `floatingIPEnabled: false` — the state the disable transition starts from.
type floatingIPDisableFixture struct {
	provisioner     *talosprovisioner.Provisioner
	calls           *fipUpdateCalls
	running         talosconfig.Provider
	diff            *clusterupdate.UpdateResult
	enabledConfigs  *talosconfigmanager.Configs
	kubeconfigPath  string
	talosconfigPath string
}

// newFloatingIPDisableFixture renders the running control-plane config with
// the floating IP enabled, then builds the disabled provisioner that updates
// it and detects the disable change through the real detector.
func newFloatingIPDisableFixture(t *testing.T) *floatingIPDisableFixture {
	t.Helper()

	return newFloatingIPDisableFixtureFor(t, true)
}

// newFloatingIPDisableFixtureFor is newFloatingIPDisableFixture with the cloud
// address present or already released outside KSail.
func newFloatingIPDisableFixtureFor(
	t *testing.T,
	floatingIPPresent bool,
) *floatingIPDisableFixture {
	t.Helper()

	return newFloatingIPDisableFixtureForContract(t, floatingIPPresent, nil)
}

// newFloatingIPDisableFixtureForContract is newFloatingIPDisableFixtureFor under
// a chosen version contract.
func newFloatingIPDisableFixtureForContract(
	t *testing.T,
	floatingIPPresent bool,
	contract *talosconfig.VersionContract,
) *floatingIPDisableFixture {
	t.Helper()

	t.Setenv(testFloatingIPTokenEnvVar, "vip-test-token")

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServer(t, true, calls)
	hzProvider := newFipUpdateProvider(server.URL)
	cloud := newFipUpdateProvider(fipUpdateTestServer(t, floatingIPPresent, calls).URL)

	enabled := newFloatingIPTestProvisionerForContract(t, contract, v1alpha1.OptionsHetzner{
		FloatingIPEnabled:  true,
		FloatingIPLocation: "fsn1",
		TokenEnvVar:        testFloatingIPTokenEnvVar,
	}, nil).WithInfraProvider(hzProvider)
	require.NoError(t, enabled.UpdateConfigsWithEndpointForTest(
		t.Context(), hzProvider, "fip-cluster",
		[]*hcloud.Server{controlPlaneServer(11, "fip-cluster-cp-0", "203.0.113.5")},
	))

	running := enabled.TalosConfigsForTest().ControlPlane()
	require.True(t, hasHCloudVIP(running), "fixture must start from a VIP-carrying node")

	kubeconfigPath := t.TempDir() + "/kubeconfig"
	talosconfigPath := writeFloatingIPTalosconfig(t)
	provisioner := newFloatingIPTestProvisionerForContract(t, contract, v1alpha1.OptionsHetzner{
		FloatingIPLocation: "fsn1",
		TokenEnvVar:        testFloatingIPTokenEnvVar,
	}, talosprovisioner.NewOptions().
		WithKubeconfigPath(kubeconfigPath).
		WithTalosconfigPath(talosconfigPath)).
		WithInfraProvider(cloud).
		WithNodeConfigFetcherForTest(
			func(context.Context, string) (talosconfig.Provider, error) {
				return running, nil
			},
		)
	provisioner.WithTalosClientFactoryForTest(
		func(context.Context, string) (talosprovisioner.KubeconfigFetcherForTest, error) {
			return &mockKubeconfigFetcher{kubeconfig: minimalKubeconfigBytes()}, nil
		},
	)

	diff := clusterupdate.NewEmptyUpdateResult()
	require.NoError(t,
		provisioner.MergeFloatingIPChangesForTest(t.Context(), "fip-cluster", diff))
	require.Len(t, diff.InPlaceChanges, 1, "the disable transition must be detected")

	return &floatingIPDisableFixture{
		provisioner:     provisioner,
		calls:           calls,
		running:         running,
		diff:            diff,
		enabledConfigs:  enabled.TalosConfigsForTest(),
		kubeconfigPath:  kubeconfigPath,
		talosconfigPath: talosconfigPath,
	}
}

// runStep runs one named update apply step against the fixture.
func (f *floatingIPDisableFixture) runStep(
	t *testing.T,
	name string,
	result *clusterupdate.UpdateResult,
) {
	t.Helper()

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1}
	require.NoError(t, f.provisioner.RunUpdateApplyStepForTest(
		t.Context(), name, "fip-cluster", spec, spec, f.diff, result,
	))
}

// writeFloatingIPTalosconfig saves a talosconfig whose cluster context, and the
// `-1` copy Talos's Merge creates on a name collision, dial the floating IP,
// next to unrelated contexts that list the same address and must be left alone.
func writeFloatingIPTalosconfig(t *testing.T) string {
	t.Helper()

	path := t.TempDir() + "/talosconfig"
	config := &clientconfig.Config{
		Context: "fip-cluster",
		Contexts: map[string]*clientconfig.Context{
			"fip-cluster": {
				Endpoints: []string{"192.0.2.10", "203.0.113.5"},
				Nodes:     []string{"203.0.113.5"},
			},
			"fip-cluster-1": {
				Endpoints: []string{"192.0.2.10"},
			},
			"fip-cluster-old": {
				Endpoints: []string{"192.0.2.10"},
			},
			"other-cluster": {
				Endpoints: []string{"192.0.2.10"},
			},
		},
	}
	require.NoError(t, config.Save(path))

	return path
}

// hasHCloudVIP reports whether any network device in config carries an HCloud
// VIP declaration.
func hasHCloudVIP(config talosconfig.Provider) bool {
	for _, device := range config.Machine().Network().Devices() {
		if vip := device.VIPConfig(); vip != nil && vip.HCloud() != nil {
			return true
		}
	}

	return false
}

// TestUpdateApplySteps_FloatingIPDisableRevertsNodesThenReleases walks the
// disable transition through the real update steps (#6032): the pushed node
// config drops the VIP and returns to the direct control-plane endpoint instead
// of grafting the running floating-IP state back, the kubeconfig moves off the
// address, and only then is the ksail-owned floating IP released.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableRevertsNodesThenReleases(t *testing.T) {
	for name, contract := range floatingIPContracts() {
		t.Run(name, func(t *testing.T) {
			assertFloatingIPDisableRevertsThenReleases(
				t, newFloatingIPDisableFixtureForContract(t, true, contract),
			)
		})
	}
}

// assertFloatingIPDisableRevertsThenReleases runs the disable steps and checks
// the pushed config, the saved kubeconfig and talosconfig, and the release.
func assertFloatingIPDisableRevertsThenReleases(t *testing.T, fixture *floatingIPDisableFixture) {
	t.Helper()

	result := clusterupdate.NewEmptyUpdateResult()

	fixture.runStep(t, "reconcile floating IP endpoint", result)

	desired, err := fixture.provisioner.BuildDesiredNodeConfigForTest(
		fixture.running, fixture.running, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.5", desired.K8sClusterConfig().ClusterEndpoint().Hostname(),
		"the pushed config must use the direct control-plane endpoint")
	assert.False(t, hasHCloudVIP(desired),
		"the pushed config must not graft the running HCloud VIP back")
	assert.Equal(t, int32(0), fixture.calls.del.Load(),
		"nothing may be released before nodes have left the address")

	fixture.runStep(t, "refresh floating IP kubeconfig", result)

	written, err := os.ReadFile(fixture.kubeconfigPath)
	require.NoError(t, err)
	assert.Contains(t, string(written), "https://203.0.113.5:6443")
	assert.NotContains(t, string(written), "192.0.2.10")

	fixture.runStep(t, "release disabled floating IP", result)

	assert.Equal(t, int32(1), fixture.calls.del.Load(),
		"the ksail-owned floating IP must be released once clients have moved")

	saved, err := clientconfig.Open(fixture.talosconfigPath)
	require.NoError(t, err)
	assert.Equal(t, []string{"203.0.113.5"}, saved.Contexts["fip-cluster"].Endpoints,
		"talosctl must stop dialing the released address")
	assert.Equal(t, []string{"203.0.113.5"}, saved.Contexts["fip-cluster-1"].Endpoints,
		"the context Talos renamed on a merge collision must move too")
	assert.Equal(t, []string{"192.0.2.10"}, saved.Contexts["other-cluster"].Endpoints,
		"another cluster's context must not be rewritten")
	assert.Equal(t, []string{"192.0.2.10"}, saved.Contexts["fip-cluster-old"].Endpoints,
		"only a numeric merge suffix marks a renamed copy")
}

// TestUpdateApplySteps_FloatingIPDisableKeepsAddressAfterFailedChanges proves
// the release is withheld when any change failed: a release cannot be undone,
// and keeping the address lets the next update retry the whole transition.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableKeepsAddressAfterFailedChanges(t *testing.T) {
	fixture := newFloatingIPDisableFixture(t)
	result := clusterupdate.NewEmptyUpdateResult()
	result.FailedChanges = append(result.FailedChanges, clusterupdate.Change{
		Field: talosprovisioner.MachineConfigField,
	})

	fixture.runStep(t, "release disabled floating IP", result)

	assert.Equal(t, int32(0), fixture.calls.del.Load())
}

// TestUpdateApplySteps_FloatingIPReleaseSkipsWhenEnabled proves the release
// step never touches an address the configuration still wants.
func TestUpdateApplySteps_FloatingIPReleaseSkipsWhenEnabled(t *testing.T) {
	t.Parallel()

	calls := &fipUpdateCalls{}
	server := fipUpdateTestServer(t, true, calls)
	provisioner := newFloatingIPTestProvisioner(t, v1alpha1.OptionsHetzner{
		FloatingIPEnabled:  true,
		FloatingIPLocation: "fsn1",
	}).WithInfraProvider(newFipUpdateProvider(server.URL))

	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field:    floatingIPEnabledField,
		Category: clusterupdate.ChangeCategoryInPlace,
	})
	spec := &v1alpha1.ClusterSpec{ControlPlanes: 1}

	require.NoError(t, provisioner.RunUpdateApplyStepForTest(
		t.Context(), "release disabled floating IP", "fip-cluster",
		spec, spec, diff, clusterupdate.NewEmptyUpdateResult(),
	))

	assert.Equal(t, int32(0), calls.del.Load())
}

// TestUpdateApplySteps_FloatingIPDisableCleansUpAfterExternalRelease covers a
// floating IP already released outside KSail while nodes still carry its VIP:
// the stale VIP is still detected as the disable transition, the pushed config
// drops it, the talosconfig moves off the dead address, and nothing is deleted.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableCleansUpAfterExternalRelease(t *testing.T) {
	fixture := newFloatingIPDisableFixtureFor(t, false)
	result := clusterupdate.NewEmptyUpdateResult()

	fixture.runStep(t, "reconcile floating IP endpoint", result)

	desired, err := fixture.provisioner.BuildDesiredNodeConfigForTest(
		fixture.running, fixture.running, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)
	assert.Equal(t, "203.0.113.5", desired.K8sClusterConfig().ClusterEndpoint().Hostname())
	assert.False(t, hasHCloudVIP(desired), "the stale HCloud VIP must be dropped")

	fixture.runStep(t, "refresh floating IP kubeconfig", result)
	fixture.runStep(t, "release disabled floating IP", result)

	assert.Equal(t, int32(0), fixture.calls.del.Load(), "there is no address left to delete")

	saved, err := clientconfig.Open(fixture.talosconfigPath)
	require.NoError(t, err)
	assert.Equal(t, []string{"203.0.113.5"}, saved.Contexts["fip-cluster"].Endpoints,
		"talosctl must stop dialing the released address")
}

// TestUpdateApplySteps_FloatingIPDisableReleasesWithoutTalosconfigDir proves a
// talosconfig whose directory was deleted is nothing to rewrite, not a failure
// that would keep the address on every retry.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableReleasesWithoutTalosconfigDir(t *testing.T) {
	fixture := newFloatingIPDisableFixture(t)
	require.NoError(t, os.RemoveAll(filepath.Dir(fixture.talosconfigPath)))

	fixture.runStep(t, "release disabled floating IP", clusterupdate.NewEmptyUpdateResult())

	assert.Equal(t, int32(1), fixture.calls.del.Load())
}

// TestMergeFloatingIPChanges_KeepsUserManagedHCloudVIP proves a running HCloud
// VIP the desired configuration still declares (a user's own Talos patch) is
// not mistaken for KSail residue once KSail's floating IP is gone.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestMergeFloatingIPChanges_KeepsUserManagedHCloudVIP(t *testing.T) {
	fixture := newFloatingIPDisableFixtureFor(t, false)
	fixture.provisioner.WithTalosConfigsForTest(fixture.enabledConfigs)

	diff := clusterupdate.NewEmptyUpdateResult()
	require.NoError(t,
		fixture.provisioner.MergeFloatingIPChangesForTest(t.Context(), "fip-cluster", diff))

	assert.Empty(t, diff.InPlaceChanges, "a VIP the desired config declares is the user's")
}

// TestUpdateApplySteps_FloatingIPDisableRepointsAfterMidUpdateRelease proves
// the address detected when the disable transition was planned is kept for the
// talosconfig rewrite: when the floating IP is released outside KSail while the
// update runs, the release step's lookup finds nothing, yet talosctl must still
// stop dialing the address the plan named.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableRepointsAfterMidUpdateRelease(t *testing.T) {
	fixture := newFloatingIPDisableFixture(t)
	result := clusterupdate.NewEmptyUpdateResult()

	fixture.runStep(t, "reconcile floating IP endpoint", result)
	fixture.runStep(t, "refresh floating IP kubeconfig", result)

	gone := newFipUpdateProvider(fipUpdateTestServer(t, false, fixture.calls).URL)
	fixture.provisioner.WithInfraProvider(gone)

	fixture.runStep(t, "release disabled floating IP", result)

	assert.Equal(t, int32(0), fixture.calls.del.Load(), "there is no address left to delete")

	saved, err := clientconfig.Open(fixture.talosconfigPath)
	require.NoError(t, err)
	assert.Equal(t, []string{"203.0.113.5"}, saved.Contexts["fip-cluster"].Endpoints,
		"talosctl must stop dialing the address released mid-update")
}

// TestUpdateApplySteps_FloatingIPDisableMovesKubeconfigBeforeNodeChanges proves
// the kubeconfig leaves the floating IP before any node is touched: a partly
// failed push skips the later refresh, and a rerun must still reach the API to
// finish the transition instead of dialing an address no node answers on.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_FloatingIPDisableMovesKubeconfigBeforeNodeChanges(t *testing.T) {
	fixture := newFloatingIPDisableFixture(t)
	result := clusterupdate.NewEmptyUpdateResult()

	fixture.runStep(t, "move kubeconfig off disabled floating IP", result)

	written, err := os.ReadFile(fixture.kubeconfigPath)
	require.NoError(t, err, "the kubeconfig must be rewritten before node changes")
	assert.Contains(t, string(written), "https://203.0.113.5:6443")
	assert.NotContains(t, string(written), "192.0.2.10")

	result.FailedChanges = append(result.FailedChanges, clusterupdate.Change{
		Field: talosprovisioner.MachineConfigField,
	})
	fixture.runStep(t, "refresh floating IP kubeconfig", result)
	fixture.runStep(t, "release disabled floating IP", result)

	written, err = os.ReadFile(fixture.kubeconfigPath)
	require.NoError(t, err)
	assert.Contains(t, string(written), "https://203.0.113.5:6443",
		"a failed push must leave the kubeconfig on the node endpoint")
	assert.Equal(t, int32(0), fixture.calls.del.Load(),
		"the address is kept after failed changes")
}

// TestUpdateApplySteps_FloatingIPDisableMovesKubeconfigBeforeWipe pins the
// kubeconfig move ahead of the first Kubernetes API consumer. A wipe-required
// change builds its client from the saved kubeconfig, so a rerun started from a
// kubeconfig that still names an address no node answers on (another machine, a
// CI runner) could otherwise never get past the wipe to finish the transition.
func TestUpdateApplySteps_FloatingIPDisableMovesKubeconfigBeforeWipe(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)
	names := provisioner.UpdateApplyStepNamesForTest()

	moveIdx := slices.Index(names, "move kubeconfig off disabled floating IP")
	secretsIdx := slices.Index(names, "sync cluster secrets")
	wipeIdx := slices.Index(names, "apply wipe-required changes")

	require.NotEqual(t, -1, moveIdx, "the kubeconfig move step must be present")
	assert.Less(t, moveIdx, wipeIdx,
		"the kubeconfig must leave the floating IP before the wipe dials the Kubernetes API")
	assert.Equal(t, secretsIdx+1, moveIdx,
		"nothing between secret sync and the move may need the Kubernetes API")
}

// TestUpdateApplySteps_KubeconfigMoveSkippedWithoutDisableTransition proves the
// early move only acts on the disable transition: an update with no floating-IP
// change leaves the saved kubeconfig alone.
//
//nolint:paralleltest // the fixture sets the Hetzner token with t.Setenv.
func TestUpdateApplySteps_KubeconfigMoveSkippedWithoutDisableTransition(t *testing.T) {
	fixture := newFloatingIPDisableFixture(t)
	fixture.diff = clusterupdate.NewEmptyUpdateResult()

	fixture.runStep(t, "move kubeconfig off disabled floating IP",
		clusterupdate.NewEmptyUpdateResult())

	_, err := os.Stat(fixture.kubeconfigPath)
	require.ErrorIs(t, err, os.ErrNotExist,
		"an update without the disable transition must not rewrite the kubeconfig")
}
