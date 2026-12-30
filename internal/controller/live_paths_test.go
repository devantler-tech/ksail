package controller_test

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/controller"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type observedProvisioner struct {
	*fakeUpdaterProvisioner

	calls       int
	existsCalls int
	observe     func(context.Context, string, *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error)
}

func (p *observedProvisioner) Exists(ctx context.Context, name string) (bool, error) {
	p.existsCalls++

	return p.fakeUpdaterProvisioner.Exists(ctx, name)
}

func (p *observedProvisioner) ObserveNodes(
	ctx context.Context, name string, desired *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	p.calls++

	return p.observe(ctx, name, desired)
}

func liveObserver(t *testing.T, nodes *clusterupdate.NodeObservation) *observedProvisioner {
	t.Helper()

	return &observedProvisioner{
		fakeUpdaterProvisioner: existingCluster(),
		observe: func(
			ctx context.Context, name string, _ *v1alpha1.ClusterSpec,
		) (*clusterupdate.NodeObservation, error) {
			_, bounded := ctx.Deadline()
			assert.True(t, bounded)
			assert.Equal(t, "default-c1", name)

			return nodes, nil
		},
	}
}

func liveCluster() *v1alpha1.Cluster {
	cluster := newCluster(true)
	cluster.Spec.Cluster = v1alpha1.ClusterSpec{
		Distribution:          v1alpha1.DistributionTalos,
		Provider:              v1alpha1.ProviderDocker,
		ControlPlanes:         1,
		Workers:               1,
		ExperimentalLiveDrift: true,
	}
	cluster.Status.Phase = v1alpha1.ClusterPhaseReady
	cluster.Annotations = map[string]string{
		controller.LastAppliedSpecAnnotation: `{"distribution":"Talos","provider":"Docker",` +
			`"controlPlanes":1,"workers":1,"experimentalLiveDrift":true}`,
	}

	return cluster
}

func pollLive(t *testing.T, reconciler *controller.ClusterReconciler) *v1alpha1.Cluster {
	t.Helper()

	result, err := reconciler.Reconcile(t.Context(), request())
	require.NoError(t, err)
	assert.Positive(t, result.RequeueAfter)

	return storedCluster(t, reconciler.Client)
}

type livePath struct {
	distribution v1alpha1.Distribution
	provider     v1alpha1.Provider
	nodes        clusterupdate.NodeObservation
	want         string
}

func TestLiveDriftReportsProviderChanges(t *testing.T) {
	t.Parallel()

	servers := clusterupdate.NodeObservation{
		ControlPlanes: 1, Workers: 1, ControlPlaneServerType: "cx22", WorkerServerType: "cx32",
	}

	const serverChange = `provider.hetzner.workerServerType wanted "cx33", found "cx32"`

	for _, path := range []livePath{
		{
			v1alpha1.DistributionTalos, v1alpha1.ProviderDocker,
			clusterupdate.NodeObservation{ControlPlanes: 1},
			`cluster.workers wanted "1", found "0"`,
		},
		{
			v1alpha1.DistributionTalos, v1alpha1.ProviderDocker,
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, TalosVersion: "v1.14.6"},
			`cluster.talos.version wanted "1.14.9", found "1.14.6"`,
		},
		{
			v1alpha1.DistributionTalos, v1alpha1.ProviderOmni,
			clusterupdate.NodeObservation{ControlPlanes: 3, Workers: 1},
			`cluster.controlPlanes wanted "1", found "3"`,
		},
		{v1alpha1.DistributionTalos, v1alpha1.ProviderHetzner, servers, serverChange},
		{v1alpha1.DistributionVanilla, v1alpha1.ProviderHetzner, servers, serverChange},
		{v1alpha1.DistributionK3s, v1alpha1.ProviderHetzner, servers, serverChange},
		{
			v1alpha1.DistributionVanilla, v1alpha1.ProviderDocker,
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1},
			`stoppedNodes wanted "0", found "1"`,
		},
		{
			v1alpha1.DistributionK3s, v1alpha1.ProviderDocker,
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 2},
			`cluster.workers wanted "1", found "2"`,
		},
		{
			v1alpha1.DistributionVCluster, v1alpha1.ProviderDocker,
			clusterupdate.NodeObservation{SkipCounts: true, ControlPlanes: 1, Stopped: 1},
			`stoppedNodes wanted "0", found "1"`,
		},
		{
			v1alpha1.DistributionEKS, v1alpha1.ProviderAWS,
			clusterupdate.NodeObservation{SkipCounts: true, KubernetesVersion: "v1.34.0"},
			`cluster.kubernetesVersion wanted "v1.35.0", found "v1.34.0"`,
		},
	} {
		t.Run(string(path.distribution)+"/"+string(path.provider), func(t *testing.T) {
			t.Parallel()
			checkLivePath(t, path)
		})
	}
}

func checkLivePath(t *testing.T, path livePath) {
	t.Helper()

	cluster := liveCluster()
	spec := &cluster.Spec.Cluster
	spec.Distribution, spec.Provider = path.distribution, path.provider

	if path.nodes.TalosVersion != "" {
		spec.Talos.Version = "v1.14.9"
	}

	if spec.Provider == v1alpha1.ProviderHetzner {
		cluster.Spec.Provider.Hetzner.ControlPlaneServerType = "cx22"
		cluster.Spec.Provider.Hetzner.WorkerServerType = "cx33"
	}

	if spec.Distribution == v1alpha1.DistributionEKS {
		spec.KubernetesVersion = "1.35"
	}

	applied, err := json.Marshal(spec)
	require.NoError(t, err)

	cluster.Annotations[controller.LastAppliedSpecAnnotation] = string(applied)

	prov := liveObserver(t, &path.nodes)
	scheme := newScheme(t)
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)

	got := pollLive(t, reconciler)
	assert.Equal(t, 1, prov.calls)

	drift := apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift")
	require.NotNil(t, drift)
	assert.Equal(t, cluster.Generation, drift.ObservedGeneration)
	assert.Equal(t, metav1.ConditionTrue, drift.Status)
	assert.Equal(t, "ObservedDifference", drift.Reason)
	assert.Contains(t, drift.Message, path.want)

	if path.nodes.SkipCounts {
		assert.NotContains(t, drift.Message, "cluster.workers")
	}

	assert.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, v1alpha1.ConditionReady))
	assert.Equal(t, string(applied), got.Annotations[controller.LastAppliedSpecAnnotation])

	again := pollLive(t, reconciler)
	assert.Equal(t, 2, prov.calls)
	assert.Zero(t, prov.existsCalls)
	assert.Equal(t, got.ResourceVersion, again.ResourceVersion, "no write on unchanged drift")
	assert.Zero(t, prov.createCalls)
	assert.Zero(t, prov.deleteCalls)
	assert.Zero(t, prov.updateCalls)
}

func TestLiveDriftDisabledUsesExistingUpdater(t *testing.T) {
	t.Parallel()

	cluster := liveCluster()
	cluster.Spec.Cluster.ExperimentalLiveDrift = false
	cluster.Spec.Cluster.Workers++
	prov := liveObserver(t, nil)
	scheme := newScheme(t)
	got := pollLive(t, newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov))

	assert.Zero(t, prov.calls)
	assert.Equal(t, 1, prov.updateCalls)
	assert.Nil(t, apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift"))
}

func TestLiveDriftFirstPollAfterCreate(t *testing.T) {
	t.Parallel()

	cluster := newUnrecordedCluster()
	cluster.Spec.Cluster = liveCluster().Spec.Cluster
	nodes := &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1}
	prov := liveObserver(t, nodes)
	prov.exists = false
	scheme := newScheme(t)
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)

	got := pollLive(t, reconciler)
	drift := apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift")
	require.NotNil(t, drift)
	assert.Equal(t, metav1.ConditionUnknown, drift.Status)
	assert.Equal(t, "Created", drift.Reason)
	assert.NotEmpty(t, got.Annotations[controller.LastAppliedSpecAnnotation])
	assert.Zero(t, prov.calls)

	prov.exists = true
	got = pollLive(t, reconciler)
	assert.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, "LiveDrift"))
	assert.Equal(t, 1, prov.calls)

	// Only the provider inventory changes before the next reconcile.
	nodes.Workers = 0
	changed := pollLive(t, reconciler)
	assert.Equal(t, got.Generation, changed.Generation)
	assert.Equal(t, got.Annotations, changed.Annotations)
	assert.True(t, apimeta.IsStatusConditionTrue(changed.Status.Conditions, "LiveDrift"))
	assert.Equal(t, 2, prov.calls)
	assert.Equal(t, 1, prov.existsCalls)
	assert.Equal(t, 1, prov.createCalls)
	assert.Zero(t, prov.updateCalls)
}

func TestLiveDriftUnsupportedUsesAnnotation(t *testing.T) {
	t.Parallel()

	cluster := liveCluster()
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderKubernetes
	applied, err := json.Marshal(cluster.Spec.Cluster)
	require.NoError(t, err)

	cluster.Annotations[controller.LastAppliedSpecAnnotation] = string(applied)
	cluster.Spec.Cluster.Workers++
	cluster.Generation++

	prov := existingCluster()
	scheme := newScheme(t)
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)
	updated := pollLive(t, reconciler)
	assertEditPending(t, updated)
	assert.Equal(t, 1, prov.updateCalls)

	want, err := json.Marshal(updated.Spec.Cluster)
	require.NoError(t, err)
	assert.JSONEq(t, string(want), updated.Annotations[controller.LastAppliedSpecAnnotation])

	got := pollLive(t, reconciler)
	drift := apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift")
	require.NotNil(t, drift)
	assert.Equal(t, metav1.ConditionUnknown, drift.Status)
	assert.Equal(t, "AnnotationOnly", drift.Reason)
	assert.Equal(t, updated.Annotations, got.Annotations)
	assert.Equal(t, 1, prov.updateCalls)
}
