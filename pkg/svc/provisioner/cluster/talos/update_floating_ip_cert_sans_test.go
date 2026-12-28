package talosprovisioner_test

import (
	"bytes"
	"context"
	"fmt"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosdocument "github.com/siderolabs/talos/pkg/machinery/config/config"
	taloscontainer "github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

// certSANsWorkerIP is the address of the worker in fipUpdateWorkerServerJSON.
const certSANsWorkerIP = "203.0.113.20"

// certSANsUpdate is a running floating-IP cluster with two control planes and a
// worker, and the options of the `cluster update` that runs against it.
type certSANsUpdate struct {
	contract     *talosconfig.VersionContract
	opts         v1alpha1.OptionsHetzner
	serverURL    string
	controlPlane talosconfig.Provider
	worker       talosconfig.Provider
}

// newCertSANsUpdate returns the cluster as it runs right after the floating IP
// was reconciled: every node carries the endpoint certificate SANs.
func newCertSANsUpdate(t *testing.T, contract *talosconfig.VersionContract) *certSANsUpdate {
	t.Helper()
	t.Setenv(testFloatingIPTokenEnvVar, "vip-test-token")

	server := fipUpdateTestServerWithServers(
		t, true, &fipUpdateCalls{},
		fipUpdateControlPlaneServerJSON,
		fipUpdateSecondControlPlaneServerJSON,
		fipUpdateWorkerServerJSON,
	)

	cluster := &certSANsUpdate{
		contract: contract,
		opts: v1alpha1.OptionsHetzner{
			FloatingIPEnabled:  true,
			FloatingIPLocation: "fsn1",
			TokenEnvVar:        testFloatingIPTokenEnvVar,
		},
		serverURL: server.URL,
	}

	hzProvider := newFipUpdateProvider(server.URL)
	reconciled := cluster.bundleProvisioner(t).WithInfraProvider(hzProvider)
	require.NoError(t, reconciled.UpdateConfigsWithEndpointForTest(
		t.Context(), hzProvider, "fip-cluster",
		[]*hcloud.Server{
			controlPlaneServer(11, "fip-cluster-cp-0", "203.0.113.5"),
			controlPlaneServer(12, "fip-cluster-cp-1", "203.0.113.6"),
		},
	))

	cluster.run(t, reconciled.TalosConfigsForTest())

	// Older clusters also stored the full inventory on workers. Exercise the
	// preservation path even though new workers no longer receive peer names.
	legacy, err := reconciled.TalosConfigsForTest().WithCertSANs(
		[]string{"192.0.2.10", "203.0.113.5", "203.0.113.6"},
	)
	require.NoError(t, err)
	cluster.worker = parseConfig(t, legacy.Worker())

	for _, address := range []string{"192.0.2.10", "203.0.113.5", "203.0.113.6"} {
		require.Contains(t, cluster.controlPlane.K8sAPIServerConfig().CertSANs(), address,
			"fixture precondition: the reconcile writes the endpoint SANs")
	}

	return cluster
}

// run makes configs the machine configs the cluster's nodes run.
func (c *certSANsUpdate) run(t *testing.T, configs *talosconfigmanager.Configs) {
	t.Helper()

	c.controlPlane = parseConfig(t, configs.ControlPlane())
	c.worker = parseConfig(t, configs.Worker())
}

// bundleProvisioner returns a provisioner with a bundle rendered from the config files.
func (c *certSANsUpdate) bundleProvisioner(t *testing.T) *talosprovisioner.Provisioner {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", c.contract, nil,
	)
	require.NoError(t, err)

	return newFloatingIPTestProvisioner(t, c.opts).WithTalosConfigsForTest(configs)
}

// provisioner returns a fresh provisioner, which models the next CLI invocation:
// its generated bundle knows nothing of the reconcile that ran before.
func (c *certSANsUpdate) provisioner(t *testing.T) *talosprovisioner.Provisioner {
	t.Helper()

	return c.bundleProvisioner(t).
		WithInfraProvider(newFipUpdateProvider(c.serverURL)).
		WithNodeConfigFetcherForTest(
			func(_ context.Context, nodeIP string) (talosconfig.Provider, error) {
				if nodeIP == certSANsWorkerIP {
					return c.worker, nil
				}

				return c.controlPlane, nil
			},
		)
}

// plan returns the changes an update with an unchanged spec plans, and its log.
func (c *certSANsUpdate) plan(t *testing.T) ([]clusterupdate.Change, string) {
	t.Helper()

	var log bytes.Buffer

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1}

	diff, err := c.provisioner(t).WithLogWriter(&log).
		DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)
	require.NotContains(t, log.String(), "Failed to",
		"a check that could not run would read as an unchanged cluster")

	return diff.InPlaceChanges, log.String()
}

// TestDiffConfig_UnchangedFloatingIPClusterPlansNothing pins ksail#8889: the
// floating-IP reconcile writes the endpoint and the control-plane addresses into
// the certificate SANs, and the next update planned to remove them again on every
// control plane, although nothing in ksail.yaml had changed.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestDiffConfig_UnchangedFloatingIPClusterPlansNothing(t *testing.T) {
	forEachConfigFormat(t, testUnchangedPlansNothing)
}

func testUnchangedPlansNothing(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	changes, log := cluster.plan(t)

	assert.Empty(t, changes, "an unchanged update must plan nothing:\n%s", log)
}

// TestDiffConfig_FloatingIPClusterWithoutEndpointSANsPlansNothing covers clusters
// an earlier KSail already took the endpoint SANs from. Writing them back would
// change the API server's configuration on every control plane, so an unchanged
// update must leave these clusters alone too.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestDiffConfig_FloatingIPClusterWithoutEndpointSANsPlansNothing(t *testing.T) {
	forEachConfigFormat(t, testWithoutEndpointSANsPlansNothing)
}

func testWithoutEndpointSANsPlansNothing(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	ordinary, err := cluster.bundleProvisioner(t).TalosConfigsForTest().
		WithEndpoint("192.0.2.10")
	require.NoError(t, err)

	ordinary, err = ordinary.WithHetznerVIP("192.0.2.10", "vip-test-token")
	require.NoError(t, err)

	cluster.run(t, ordinary)
	require.NotContains(t, cluster.controlPlane.K8sAPIServerConfig().CertSANs(), "192.0.2.10",
		"fixture precondition: the control planes run without the endpoint SANs")

	changes, log := cluster.plan(t)

	assert.Empty(t, changes, "an unchanged update must plan nothing:\n%s", log)
}

// TestDiffConfig_FloatingIPClusterStillDropsForeignCertSAN proves that only the
// SANs the reconcile writes are kept: a name that was taken out of a patch file is
// still removed from the nodes, and the endpoint SANs stay.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestDiffConfig_FloatingIPClusterStillDropsForeignCertSAN(t *testing.T) {
	forEachConfigFormat(t, testStillDropsForeignCertSAN)
}

func testStillDropsForeignCertSAN(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	const foreign = "removed.example.com"

	hzProvider := newFipUpdateProvider(cluster.serverURL)
	reconciled := cluster.bundleProvisioner(t).WithInfraProvider(hzProvider)

	withForeign, err := reconciled.TalosConfigsForTest().WithCertSANs([]string{foreign})
	require.NoError(t, err)
	require.NoError(t, reconciled.WithTalosConfigsForTest(withForeign).
		UpdateConfigsWithEndpointForTest(
			t.Context(), hzProvider, "fip-cluster",
			[]*hcloud.Server{
				controlPlaneServer(11, "fip-cluster-cp-0", "203.0.113.5"),
				controlPlaneServer(12, "fip-cluster-cp-1", "203.0.113.6"),
			},
		))

	cluster.run(t, reconciled.TalosConfigsForTest())
	require.Contains(t, cluster.controlPlane.K8sAPIServerConfig().CertSANs(), foreign,
		"fixture precondition: the control planes run the removed name")

	changes, _ := cluster.plan(t)
	require.NotEmpty(t, changes, "a name removed from the patches must still be drift")
	assert.Equal(t, talosprovisioner.MachineConfigField, changes[0].Field)

	provisioner := cluster.provisioner(t)
	_, err = provisioner.DiffConfig(t.Context(), "fip-cluster",
		&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1})
	require.NoError(t, err)

	desired, err := provisioner.BuildDesiredNodeConfigForTest(
		cluster.controlPlane, cluster.controlPlane, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)

	endpointSANs := []string{"192.0.2.10", "203.0.113.5", "203.0.113.6"}

	// What clients dial must verify throughout the update, so the config that is
	// pushed has to keep both the endpoint and its names.
	assert.Equal(t, "192.0.2.10",
		desired.K8sClusterConfig().ClusterEndpoint().Hostname())
	assert.Subset(t, desired.K8sAPIServerConfig().CertSANs(), endpointSANs)
	assert.Subset(t, desired.RawV1Alpha1().MachineConfig.MachineCertSANs, endpointSANs)
	assert.NotContains(t, desired.K8sAPIServerConfig().CertSANs(), foreign)
}

// TestStoredAutoscalerTemplate_KeepsEndpointSANs covers the same leftover in the worker
// template new autoscaler servers boot from: earlier versions stored it with endpoint
// SANs. A label change must still be reported.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestStoredAutoscalerTemplate_KeepsEndpointSANs(t *testing.T) {
	forEachConfigFormat(t, testStoredTemplateKeepsEndpointSANs)
}

func testStoredTemplateKeepsEndpointSANs(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	provisioner := cluster.provisioner(t)
	fresh := provisioner.TalosConfigsForTest().Worker()

	// Lists the nodes, as every update does before it compares the template.
	_, err := provisioner.DiffConfig(t.Context(), "fip-cluster",
		&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1},
		&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1})
	require.NoError(t, err)

	stored := autoscalerSecretFor(t, "123456789", labelledPool(t, cluster.worker, "a"))

	changes, err := provisioner.StoredAutoscalerTemplateDriftForTest(
		stored, labelledPool(t, fresh, "a"),
	)
	require.NoError(t, err)
	assert.Empty(t, changes, "the endpoint SANs alone must not read as a changed template")

	changes, err = provisioner.StoredAutoscalerTemplateDriftForTest(
		stored, labelledPool(t, fresh, "b"),
	)
	require.NoError(t, err)
	assert.Len(t, changes, 1, "another change must still be reported")

	clientset := fake.NewClientset(stored)

	changed, err := provisioner.StoreAutoscalerTemplatesForTest(
		t.Context(), clientset, "123456789", labelledPool(t, fresh, "b"),
	)
	require.NoError(t, err)
	assert.True(t, changed)

	written, err := clientset.CoreV1().Secrets(stored.Namespace).Get(
		t.Context(), stored.Name, metav1.GetOptions{},
	)
	require.NoError(t, err)

	changes, err = talosprovisioner.AutoscalerTemplateDriftForTest(
		written, labelledPool(t, cluster.worker, "b"),
	)
	require.NoError(t, err)
	assert.Empty(t, changes, "writing another change must keep the endpoint SANs")
}

// labelledPool returns one autoscaler pool with the given worker config and label.
func labelledPool(
	t *testing.T, worker talosconfig.Provider, label string,
) []talosprovisioner.AutoscalerPoolConfig {
	t.Helper()

	container, ok := worker.(*taloscontainer.Container)
	require.True(t, ok)

	return []talosprovisioner.AutoscalerPoolConfig{
		autoscalerPoolFor(t, "pool1", container, map[string]string{"workload": label}),
	}
}

// TestStoreAutoscalerTemplates_FollowsConcurrentWrite covers another update that takes the
// endpoint SANs out of the stored template while this one writes it. Names taken from the
// first read would bring them back.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestStoreAutoscalerTemplates_FollowsConcurrentWrite(t *testing.T) {
	forEachConfigFormat(t, testStoreFollowsConcurrentWrite)
}

func testStoreFollowsConcurrentWrite(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	provisioner := cluster.provisioner(t)
	fresh := provisioner.TalosConfigsForTest().Worker()

	clientset := fake.NewClientset(
		autoscalerSecretFor(t, "123456789", labelledPool(t, cluster.worker, "a")),
	)
	secrets := corev1.SchemeGroupVersion.WithResource("secrets")
	raced := false

	clientset.PrependReactor("update", "secrets",
		func(_ k8stesting.Action) (bool, runtime.Object, error) {
			if raced {
				return false, nil, nil
			}

			raced = true
			other := autoscalerSecretFor(t, "123456789", labelledPool(t, fresh, "a"))

			err := clientset.Tracker().Update(secrets, other, other.Namespace)
			if err != nil {
				return true, nil, fmt.Errorf("store the other write: %w", err)
			}

			return true, nil, apierrors.NewConflict(secrets.GroupResource(), other.Name, nil)
		})

	changed, err := provisioner.StoreAutoscalerTemplatesForTest(
		t.Context(), clientset, "123456789", labelledPool(t, fresh, "b"),
	)
	require.NoError(t, err)
	assert.True(t, changed)
	require.True(t, raced)

	want := autoscalerSecretFor(t, "123456789", labelledPool(t, fresh, "b"))
	written, err := clientset.CoreV1().Secrets(want.Namespace).Get(
		t.Context(), want.Name, metav1.GetOptions{},
	)
	require.NoError(t, err)

	changes, err := talosprovisioner.AutoscalerTemplateDriftForTest(
		written, labelledPool(t, fresh, "b"),
	)
	require.NoError(t, err)
	assert.Empty(t, changes, "the names the other update removed must stay removed")
}

// forEachConfigFormat runs test for the config format before Talos 1.14, which keeps the
// API server SANs in cluster.apiServer, and for the one that has a document for them.
func forEachConfigFormat(t *testing.T, test func(t *testing.T, cluster *certSANsUpdate)) {
	t.Helper()

	for name, contract := range map[string]*talosconfig.VersionContract{
		"Talos 1.13": talosconfig.TalosVersion1_13,
		"Talos 1.14": talosconfig.TalosVersion1_14,
	} {
		t.Run(name, func(t *testing.T) {
			test(t, newCertSANsUpdate(t, contract))
		})
	}
}

// TestReconciledFloatingIPConfigs_AreValid proves that nodes accept what the reconcile
// renders. Talos 1.14 refuses the API server's document on a worker.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestReconciledFloatingIPConfigs_AreValid(t *testing.T) {
	forEachConfigFormat(t, testReconciledConfigsAreValid)
}

func testReconciledConfigsAreValid(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	for role, config := range map[string]talosconfig.Provider{
		"control plane": cluster.controlPlane,
		"worker":        cluster.worker,
	} {
		_, err := config.ValidateAsClient(nodeRuntimeMode{})
		assert.NoError(t, err, role)
	}
}

// TestStoredAutoscalerTemplate_ReplacesInvalidDocument covers a template an earlier
// KSail stored for Talos 1.14 with the API server's document. No worker can boot from
// it, so the next update has to replace it.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestStoredAutoscalerTemplate_ReplacesInvalidDocument(t *testing.T) {
	cluster := newCertSANsUpdate(t, talosconfig.TalosVersion1_14)
	provisioner := cluster.provisioner(t)

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1}
	_, err := provisioner.DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)

	documents := make([]talosdocument.Document, 0)

	for _, document := range cluster.worker.Documents() {
		if _, isServer := document.(*k8s.KubeAPIServerConfigV1Alpha1); !isServer {
			documents = append(documents, document)
		}
	}

	server := k8s.NewKubeAPIServerConfigV1Alpha1()
	server.PodCertExtraSANs = []string{"192.0.2.10", "203.0.113.5", "203.0.113.6"}

	invalid, err := taloscontainer.New(append(documents, server)...)
	require.NoError(t, err)

	pool := func(worker talosconfig.Provider) []talosprovisioner.AutoscalerPoolConfig {
		container, isContainer := worker.(*taloscontainer.Container)
		require.True(t, isContainer)

		return []talosprovisioner.AutoscalerPoolConfig{
			autoscalerPoolFor(t, "pool1", container, nil),
		}
	}

	changes, err := provisioner.StoredAutoscalerTemplateDriftForTest(
		autoscalerSecretFor(t, "123456789", pool(invalid)),
		pool(provisioner.TalosConfigsForTest().Worker()),
	)
	require.NoError(t, err)
	assert.Len(t, changes, 1, "a template no worker can boot from must be replaced")
}

// TestBuildDesiredNodeConfig_MovesEndpointSANsBetweenFormats covers a cluster that runs
// one config format while the update renders the other. The names must end up where the
// rendered format keeps them: Talos refuses a config with both.
//
//nolint:paralleltest // the fixture sets the token's environment variable
func TestBuildDesiredNodeConfig_MovesEndpointSANsBetweenFormats(t *testing.T) {
	forEachConfigFormat(t, testMovesEndpointSANsBetweenFormats)
}

func testMovesEndpointSANsBetweenFormats(t *testing.T, cluster *certSANsUpdate) {
	t.Helper()

	if cluster.contract == talosconfig.TalosVersion1_13 {
		cluster.contract = talosconfig.TalosVersion1_14
	} else {
		cluster.contract = talosconfig.TalosVersion1_13
	}

	provisioner := cluster.provisioner(t)

	spec := &v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 1}
	_, err := provisioner.DiffConfig(t.Context(), "fip-cluster", spec, spec.DeepCopy())
	require.NoError(t, err)

	controlPlane, err := provisioner.BuildDesiredNodeConfigForTest(
		cluster.controlPlane, cluster.controlPlane, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)

	worker, err := provisioner.BuildDesiredNodeConfigForTest(
		cluster.worker, cluster.controlPlane, talosprovisioner.RoleWorker,
	)
	require.NoError(t, err)

	_, err = controlPlane.ValidateAsClient(nodeRuntimeMode{})
	require.NoError(t, err)

	_, err = worker.ValidateAsClient(nodeRuntimeMode{})
	require.NoError(t, err)

	assert.Subset(t, controlPlane.K8sAPIServerConfig().CertSANs(),
		[]string{"192.0.2.10", "203.0.113.5", "203.0.113.6"})
}
