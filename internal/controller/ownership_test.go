package controller_test

import (
	"context"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/controller"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newUnrecordedCluster is a resource for which the operator has not recorded any ownership.
func newUnrecordedCluster() *v1alpha1.Cluster {
	cluster := newCluster(true)
	cluster.CreationTimestamp = metav1.NewTime(time.Now().Add(-time.Hour).Truncate(time.Second))
	cluster.Status = v1alpha1.ClusterStatus{}

	return cluster
}

// reconcileTwice runs two passes, because a refusal must also hold once it is in the status.
func reconcileTwice(
	t *testing.T,
	cluster *v1alpha1.Cluster,
	prov *fakeUpdaterProvisioner,
) (client.Client, *v1alpha1.Cluster) {
	t.Helper()

	scheme := newScheme(t)
	fakeClient := newFakeClient(scheme, cluster)
	reconciler := newReconcilerWith(scheme, fakeClient, prov)

	for range 2 {
		_, err := reconciler.Reconcile(context.Background(), request())
		require.NoError(t, err)
	}

	got := &v1alpha1.Cluster{}
	require.NoError(t, fakeClient.Get(context.Background(), request().NamespacedName, got))

	return fakeClient, got
}

// deleteResource deletes the resource and lets the operator finish.
func deleteResource(
	t *testing.T,
	fakeClient client.Client,
	cluster *v1alpha1.Cluster,
	prov *fakeUpdaterProvisioner,
) {
	t.Helper()

	require.NoError(t, fakeClient.Delete(context.Background(), cluster))

	_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
		Reconcile(context.Background(), request())
	require.NoError(t, err)

	err = fakeClient.Get(context.Background(), request().NamespacedName, &v1alpha1.Cluster{})
	assert.True(t, apierrors.IsNotFound(err), "the resource should be gone")
}

func existingCluster() *fakeUpdaterProvisioner {
	return &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{exists: true}, changes: 1}
}

func assertOwned(
	t *testing.T,
	cluster *v1alpha1.Cluster,
	status metav1.ConditionStatus,
	reason string,
) {
	t.Helper()

	owned := apimeta.FindStatusCondition(cluster.Status.Conditions, v1alpha1.ConditionOwned)
	require.NotNil(t, owned)
	assert.Equal(t, status, owned.Status)
	assert.Equal(t, reason, owned.Reason)
}

// The operator must neither change nor delete a cluster it did not create, also when the resource
// was restored from a backup.
func TestReconcile_LeavesAForeignClusterAlone(t *testing.T) {
	t.Parallel()

	beforeCreation := metav1.NewTime(time.Now().Add(-2 * time.Hour).Truncate(time.Second))

	for name, change := range map[string]func(*v1alpha1.Cluster){
		"new resource": func(*v1alpha1.Cluster) {},
		"restored without its status": func(cluster *v1alpha1.Cluster) {
			cluster.Annotations = map[string]string{controller.LastAppliedSpecAnnotation: "{}"}
		},
		"restored with its status": func(cluster *v1alpha1.Cluster) {
			cluster.Status.Phase = v1alpha1.ClusterPhaseReady
			cluster.Status.LastReconcileTime = &beforeCreation
			cluster.Status.Conditions = []metav1.Condition{{
				Type: v1alpha1.ConditionOwned, Status: metav1.ConditionTrue,
				Reason: "CreatedByOperator", LastTransitionTime: beforeCreation,
			}}
		},
		"restored with the status of an earlier version": func(cluster *v1alpha1.Cluster) {
			cluster.Status.Phase = v1alpha1.ClusterPhaseReady
			cluster.Status.LastReconcileTime = &beforeCreation
		},
		"never reached by an earlier version": func(cluster *v1alpha1.Cluster) {
			cluster.Status.Phase = v1alpha1.ClusterPhaseFailed
			cluster.Status.Conditions = []metav1.Condition{{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse,
				Reason: "ExistsCheckFailed",
			}}
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := newUnrecordedCluster()
			change(cluster)

			annotations := cluster.Annotations
			prov := existingCluster()
			fakeClient, got := reconcileTwice(t, cluster, prov)

			assert.Equal(t, v1alpha1.ClusterPhaseFailed, got.Status.Phase)
			assert.Equal(t, annotations, got.Annotations, "nothing is recorded as applied")
			assertOwned(t, got, metav1.ConditionFalse, "NotOwned")

			ready := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReady)
			require.NotNil(t, ready)
			assert.Equal(t, "NotOwned", ready.Reason)
			assert.Contains(t, ready.Message, `"default-c1"`)
			assert.Contains(t, ready.Message, v1alpha1.AdoptAnnotation+"=true")

			deleteResource(t, fakeClient, got, prov)
			assert.Zero(
				t,
				prov.createCalls+prov.updateCalls+prov.deleteCalls,
				"calls to the cluster",
			)
		})
	}
}

func TestReconcile_AdoptsOnRequest(t *testing.T) {
	t.Parallel()

	cluster := newUnrecordedCluster()
	cluster.Annotations = map[string]string{v1alpha1.AdoptAnnotation: "true"}
	prov := existingCluster()
	fakeClient, got := reconcileTwice(t, cluster, prov)

	assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
	assertOwned(t, got, metav1.ConditionTrue, "Adopted")

	deleteResource(t, fakeClient, got, prov)
	assert.Equal(t, 1, prov.deleteCalls)
}

// An operator that stops during a create must still recognise its cluster.
func TestReconcile_RecordsOwnershipBeforeTheCreate(t *testing.T) {
	t.Parallel()

	prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{createErr: errBoom}}
	fakeClient, got := reconcileTwice(t, newUnrecordedCluster(), prov)

	assertOwned(t, got, metav1.ConditionTrue, "CreatedByOperator")

	prov.exists = true

	_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
		Reconcile(context.Background(), request())
	require.NoError(t, err)
	require.NoError(t, fakeClient.Get(context.Background(), request().NamespacedName, got))
	assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
}

// Clusters of an operator without the Owned condition keep working after the upgrade.
func TestReconcile_KeepsClustersOfAnEarlierVersion(t *testing.T) {
	t.Parallel()

	failed := func(reason string) v1alpha1.ClusterStatus {
		return v1alpha1.ClusterStatus{
			Phase: v1alpha1.ClusterPhaseFailed,
			Conditions: []metav1.Condition{{
				Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: reason,
			}},
		}
	}

	for name, test := range map[string]struct {
		status      v1alpha1.ClusterStatus
		annotations map[string]string
	}{
		"ready":         {status: v1alpha1.ClusterStatus{Phase: v1alpha1.ClusterPhaseReady}},
		"being created": {status: v1alpha1.ClusterStatus{Phase: v1alpha1.ClusterPhaseProvisioning}},
		"create failed": {status: failed("CreateFailed")},
		"provider was away": {
			status:      failed("ExistsCheckFailed"),
			annotations: map[string]string{controller.LastAppliedSpecAnnotation: "{}"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cluster := newUnrecordedCluster()
			cluster.Status = test.status
			cluster.Annotations = test.annotations

			// The first pass of the new version cannot reach the provider.
			prov := existingCluster()
			prov.existsErr = errBoom
			fakeClient, _ := reconcileTwice(t, cluster, prov)
			prov.existsErr = nil

			_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
				Reconcile(context.Background(), request())
			require.NoError(t, err)

			var got v1alpha1.Cluster

			require.NoError(t, fakeClient.Get(context.Background(), request().NamespacedName, &got))
			assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
			assertOwned(t, &got, metav1.ConditionTrue, "ManagedBefore")

			deleteResource(t, fakeClient, &got, prov)
			assert.Equal(t, 1, prov.deleteCalls)
		})
	}
}

func TestReconcile_ReportsAnUnreadableBaseline(t *testing.T) {
	t.Parallel()

	cluster := newCluster(true)
	cluster.Annotations = map[string]string{controller.LastAppliedSpecAnnotation: "{broken"}
	prov := existingCluster()
	_, got := reconcileTwice(t, cluster, prov)

	assert.Equal(t, v1alpha1.ClusterPhaseFailed, got.Status.Phase)
	assert.Equal(t, "{broken", got.Annotations[controller.LastAppliedSpecAnnotation])
	assert.Zero(t, prov.updateCalls)

	ready := apimeta.FindStatusCondition(got.Status.Conditions, v1alpha1.ConditionReady)
	require.NotNil(t, ready)
	assert.Contains(t, ready.Message, controller.LastAppliedSpecAnnotation)
}

// The API server's clock may be ahead of the operator's.
func TestReconcile_KeepsItsClusterWhenItsClockIsBehind(t *testing.T) {
	t.Parallel()

	cluster := newUnrecordedCluster()
	cluster.CreationTimestamp = metav1.NewTime(time.Now().Add(time.Minute).Truncate(time.Second))
	prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{}}
	fakeClient, _ := reconcileTwice(t, cluster, prov)

	prov.exists = true

	_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
		Reconcile(context.Background(), request())
	require.NoError(t, err)

	var got v1alpha1.Cluster

	require.NoError(t, fakeClient.Get(context.Background(), request().NamespacedName, &got))
	assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
}
