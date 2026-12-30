package controller_test

import (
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

func assertEditPending(t *testing.T, cluster *v1alpha1.Cluster) {
	t.Helper()

	drift := apimeta.FindStatusCondition(cluster.Status.Conditions, "LiveDrift")
	require.NotNil(t, drift)
	assert.Equal(t, metav1.ConditionUnknown, drift.Status)
	assert.Equal(t, cluster.Generation, drift.ObservedGeneration)
}

func TestLiveDriftSpecEditBeforeInventory(t *testing.T) {
	t.Parallel()

	for name, edit := range map[string]func(*v1alpha1.ClusterSpec){
		"measured workers":      func(spec *v1alpha1.ClusterSpec) { spec.Workers++ },
		"unmeasured CNI":        func(spec *v1alpha1.ClusterSpec) { spec.CNI = v1alpha1.CNICilium },
		"unmeasured Kubernetes": func(spec *v1alpha1.ClusterSpec) { spec.KubernetesVersion = "v1.35.0" },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			nodes := &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1}
			prov := liveObserver(t, nodes)
			scheme := newScheme(t)
			hub := newFakeClient(scheme, liveCluster())
			reconciler := newReconcilerWith(scheme, hub, prov)
			cluster := pollLive(t, reconciler)
			require.True(t, apimeta.IsStatusConditionFalse(cluster.Status.Conditions, "LiveDrift"))

			edit(&cluster.Spec.Cluster)
			cluster.Generation++
			require.NoError(t, hub.Update(t.Context(), cluster))

			prov.updateOutcome = func() (*clusterupdate.UpdateResult, error) {
				assertEditPending(t, storedCluster(t, hub))

				return clusterupdate.NewEmptyUpdateResult(), nil
			}

			updated := pollLive(t, reconciler)
			assertEditPending(t, updated)
			assert.Equal(t, 1, prov.existsCalls)
			assert.Equal(t, 1, prov.calls, "only the initial poll read the inventory")
			assert.Equal(t, 1, prov.updateCalls)

			want, err := json.Marshal(cluster.Spec.Cluster)
			require.NoError(t, err)
			assert.JSONEq(
				t,
				string(want),
				updated.Annotations[controller.LastAppliedSpecAnnotation],
			)

			nodes.Workers = cluster.Spec.Cluster.Workers
			matched := pollLive(t, reconciler)
			assert.True(t, apimeta.IsStatusConditionFalse(matched.Status.Conditions, "LiveDrift"))
			assert.Equal(t, 2, prov.calls)

			nodes.Workers--
			changed := pollLive(t, reconciler)
			assert.True(t, apimeta.IsStatusConditionTrue(changed.Status.Conditions, "LiveDrift"))
			assert.Equal(t, updated.Generation, changed.Generation)
			assert.Equal(t, updated.Annotations, changed.Annotations)
			assert.Equal(t, 3, prov.calls)
			assert.Equal(t, 1, prov.updateCalls)
		})
	}
}

func TestLiveDriftSwitchAndExplicitDefaultsDoNotRequestAnUpdate(t *testing.T) {
	t.Parallel()

	const baseline = `{"distribution":"Talos","provider":"Docker","workers":1,"controlPlanes":1,"cni":"Default"}`

	cluster := liveCluster()
	cluster.Generation++
	cluster.Annotations[controller.LastAppliedSpecAnnotation] = baseline
	prov := liveObserver(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1})
	scheme := newScheme(t)
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)

	first := pollLive(t, reconciler)
	second := pollLive(t, reconciler)
	assert.JSONEq(t, baseline, second.Annotations[controller.LastAppliedSpecAnnotation])
	assert.Equal(t, first.ResourceVersion, second.ResourceVersion)
	assert.True(t, apimeta.IsStatusConditionFalse(second.Status.Conditions, "LiveDrift"))
	assert.Equal(t, 2, prov.calls)
	assert.Zero(t, prov.existsCalls)
	assert.Zero(t, prov.updateCalls)
}

func TestLiveDriftFailedEditKeepsBaseline(t *testing.T) {
	t.Parallel()

	for name, enabled := range map[string]bool{"off": false, "on": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := liveCluster()
			cluster.Spec.Cluster.ExperimentalLiveDrift = enabled
			baseline, err := json.Marshal(cluster.Spec.Cluster)
			require.NoError(t, err)

			cluster.Annotations[controller.LastAppliedSpecAnnotation] = string(baseline)
			cluster.Spec.Cluster.Workers++
			cluster.Generation++

			prov := liveObserver(t, nil)
			prov.updateOutcome = func() (*clusterupdate.UpdateResult, error) { return nil, errBoom }
			scheme := newScheme(t)
			reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)

			for attempt := 1; attempt <= 2; attempt++ {
				got := pollLive(t, reconciler)
				assert.Equal(t, attempt, prov.existsCalls)
				assert.Equal(t, attempt, prov.updateCalls)
				assert.Zero(t, prov.calls)
				assert.Equal(
					t,
					string(baseline),
					got.Annotations[controller.LastAppliedSpecAnnotation],
				)
				assert.Equal(t, v1alpha1.ClusterPhaseFailed, got.Status.Phase)

				ready := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReady)
				require.NotNil(t, ready)
				assert.Equal(t, metav1.ConditionFalse, ready.Status)
				assert.Equal(t, "UpdateFailed", ready.Reason)

				if enabled {
					assertEditPending(t, got)
				} else {
					assert.Nil(t, apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift"))
				}
			}
		})
	}
}

// Not every edit needs work on the nodes. Reading the nodes must resume after one that doesn't.
func TestLiveDriftResumesAfterEditWithoutInfrastructureChanges(t *testing.T) {
	t.Parallel()

	nodes := &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1}
	prov := liveObserver(t, nodes)
	prov.changes = 0
	scheme := newScheme(t)
	hub := newFakeClient(scheme, liveCluster())
	reconciler := newReconcilerWith(scheme, hub, prov)
	cluster := pollLive(t, reconciler)

	cluster.Spec.Cluster.MetricsServer = v1alpha1.MetricsServerEnabled
	cluster.Generation++
	require.NoError(t, hub.Update(t.Context(), cluster))

	edited := pollLive(t, reconciler)
	assertEditPending(t, edited)
	assert.Zero(t, prov.updateCalls)
	assert.Equal(t, 1, prov.calls)

	nodes.Workers--
	stopped := pollLive(t, reconciler)
	assert.Equal(t, 2, prov.calls)
	assert.True(t, apimeta.IsStatusConditionTrue(stopped.Status.Conditions, "LiveDrift"))
}
