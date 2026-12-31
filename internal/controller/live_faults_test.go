package controller_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/internal/controller"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

type addOnly struct {
	*observedProvisioner

	adds      atomic.Int32
	result    error
	beforeAdd func()
}

func (prov *addOnly) AddMissingWorkers(
	ctx context.Context,
	_ string,
	_, _ *v1alpha1.ClusterSpec,
	current func(context.Context) error,
) error {
	if prov.beforeAdd != nil {
		prov.beforeAdd()
	}

	err := current(ctx)
	if err != nil {
		return err
	}

	prov.adds.Add(1)

	return prov.result
}

func workerFixture(t *testing.T) (*v1alpha1.Cluster, *addOnly) {
	t.Helper()

	cluster := liveCluster()
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionK3s
	data, err := json.Marshal(cluster.Spec.Cluster)
	require.NoError(t, err)

	cluster.Annotations[controller.LastAppliedSpecAnnotation] = string(data)

	provider := liveObserver(t, &clusterupdate.NodeObservation{ControlPlanes: 1})

	return cluster, &addOnly{observedProvisioner: provider}
}

func TestLiveWorkerAttemptSurvivesRestart(t *testing.T) {
	t.Parallel()

	for _, result := range []error{nil, errBoom} {
		t.Run(
			map[bool]string{true: "uncertain", false: "requested"}[result != nil],
			func(t *testing.T) {
				t.Parallel()
				cluster, prov := workerFixture(t)
				prov.result = result
				scheme := newScheme(t)

				hub := newFakeClient(scheme, cluster)
				for range 3 {
					reconciler := newReconcilerWith(scheme, hub, prov)
					_, err := reconciler.Reconcile(t.Context(), request())
					require.NoError(t, err)
					got := storedCluster(t, hub)
					assert.True(
						t,
						apimeta.IsStatusConditionTrue(got.Status.Conditions, "LiveDrift"),
					)
					assert.False(
						t,
						apimeta.IsStatusConditionTrue(
							got.Status.Conditions,
							v1alpha1.ConditionReady,
						),
					)
				}

				assert.EqualValues(t, 1, prov.adds.Load())
				assert.Equal(t, 3, prov.calls)
				assert.Zero(t, prov.updateCalls)

				prov.observe = func(context.Context, string, *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error) {
					return &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1}, nil
				}
				_, err := newReconcilerWith(scheme, hub, prov).Reconcile(t.Context(), request())
				require.NoError(t, err)
				got := storedCluster(t, hub)
				assert.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, "LiveDrift"))
				assert.True(
					t,
					apimeta.IsStatusConditionTrue(got.Status.Conditions, v1alpha1.ConditionReady),
				)
			},
		)
	}
}

func TestNoLiveCorrectionDuringTransitions(t *testing.T) {
	t.Parallel()

	for _, phase := range []v1alpha1.ClusterPhase{
		v1alpha1.ClusterPhaseProvisioning, v1alpha1.ClusterPhaseUpdating,
		v1alpha1.ClusterPhaseDeleting, v1alpha1.ClusterPhaseStopped,
	} {
		t.Run(string(phase), func(t *testing.T) {
			t.Parallel()
			cluster, prov := workerFixture(t)
			cluster.Status.Phase = phase
			scheme := newScheme(t)
			hub := newFakeClient(scheme, cluster)
			version := storedCluster(t, hub).ResourceVersion

			reconciler := newReconcilerWith(scheme, hub, prov)
			for range 2 {
				got := pollLive(t, reconciler)
				assert.Equal(t, version, got.ResourceVersion)
			}

			assert.Zero(t, prov.calls)
			assert.Zero(t, prov.existsCalls)
			assert.Zero(t, prov.adds.Load())
			assert.Zero(t, prov.updateCalls)
		})
	}
}

func TestNoCorrectionOnIncompleteRead(t *testing.T) {
	t.Parallel()

	for name, nodes := range map[string]*clusterupdate.NodeObservation{
		"incomplete": {}, "refused": nil, "stopped": {ControlPlanes: 1, Stopped: 1},
		"surplus": {ControlPlanes: 1, Workers: 2}, "control plane": {ControlPlanes: 2},
		"partial with error": {ControlPlanes: 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cluster, prov := workerFixture(t)
			prov.observe = func(ctx context.Context, _ string, _ *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error) {
				deadline, ok := ctx.Deadline()
				assert.True(t, ok)
				assert.LessOrEqual(t, time.Until(deadline), 10*time.Second)

				if nodes == nil || name == "partial with error" {
					return nodes, errBoom
				}

				return nodes, nil
			}
			scheme := newScheme(t)
			hub := newFakeClient(scheme, cluster)
			_, err := newReconcilerWith(scheme, hub, prov).Reconcile(t.Context(), request())
			require.NoError(t, err)
			got := storedCluster(t, hub)
			assert.Zero(t, prov.adds.Load())
			assert.Zero(t, prov.updateCalls)
			assert.Equal(t, 1, prov.calls)

			condition := apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift")
			require.NotNil(t, condition)

			if nodes == nil || name == "partial with error" || nodes.ControlPlanes == 0 {
				assert.Equal(t, metav1.ConditionUnknown, condition.Status)
			} else {
				assert.Equal(t, metav1.ConditionTrue, condition.Status)
			}
		})
	}
}

func TestLiveDriftCannotTrustBrokenBaseline(t *testing.T) {
	t.Parallel()

	cluster, prov := workerFixture(t)
	cluster.Annotations[controller.LastAppliedSpecAnnotation] = "{"
	scheme := newScheme(t)
	hub := newFakeClient(scheme, cluster)
	reconciler := newReconcilerWith(scheme, hub, prov)

	got := pollLive(t, reconciler)
	drift := apimeta.FindStatusCondition(got.Status.Conditions, "LiveDrift")
	require.NotNil(t, drift)
	assert.Equal(t, "InvalidBaseline", drift.Reason)
	assert.Equal(t, metav1.ConditionUnknown, drift.Status)
	assert.Equal(t, "{", got.Annotations[controller.LastAppliedSpecAnnotation])
	assert.Zero(t, prov.adds.Load())
	assert.Zero(t, prov.updateCalls)
}

func TestNoRecreationWhenInventoryDisappears(t *testing.T) {
	t.Parallel()

	cluster, prov := liveCluster(), existingCluster()
	prov.exists = false
	scheme := newScheme(t)
	hub := newFakeClient(scheme, cluster)
	_, err := newReconcilerWith(scheme, hub, prov).Reconcile(t.Context(), request())
	require.NoError(t, err)
	assert.Zero(t, prov.createCalls)
	assert.True(
		t,
		apimeta.IsStatusConditionTrue(storedCluster(t, hub).Status.Conditions, "LiveDrift"),
	)
}

func TestStaleWorkerObservation(t *testing.T) {
	t.Parallel()

	for _, stage := range []string{"during read", "before add"} {
		t.Run(stage, func(t *testing.T) {
			t.Parallel()
			cluster, prov := workerFixture(t)
			scheme := newScheme(t)
			hub := newFakeClient(scheme, cluster)

			edit := func() {
				current := storedCluster(t, hub)
				current.Generation++
				current.Spec.Cluster.Workers = 0
				require.NoError(t, hub.Update(t.Context(), current))
			}
			if stage == "before add" {
				prov.beforeAdd = edit
			} else {
				prov.observe = func(
					ctx context.Context,
					_ string,
					_ *v1alpha1.ClusterSpec,
				) (*clusterupdate.NodeObservation, error) {
					current := cluster.DeepCopy()

					err := hub.Get(ctx, request().NamespacedName, current)
					if err != nil {
						return nil, fmt.Errorf("get Cluster for simulated edit: %w", err)
					}

					current.Generation++
					current.Spec.Cluster.Workers = 0

					return &clusterupdate.NodeObservation{
						ControlPlanes: 1,
					}, hub.Update(
						ctx,
						current,
					)
				}
			}

			_, err := newReconcilerWith(scheme, hub, prov).Reconcile(t.Context(), request())
			if stage == "during read" {
				require.NoError(t, err)
			}

			assert.Zero(t, prov.adds.Load())
			assert.Zero(t, prov.updateCalls)
			got := storedCluster(t, hub)
			assert.Zero(t, got.Spec.Cluster.Workers)

			if condition := apimeta.FindStatusCondition(
				got.Status.Conditions,
				"LiveDrift",
			); condition != nil {
				assert.Less(t, condition.ObservedGeneration, got.Generation)
			}
		})
	}
}

func TestStalledReadIsBounded(t *testing.T) {
	t.Parallel()
	cluster, prov := workerFixture(t)
	scheme := newScheme(t)
	hub := newFakeClient(scheme, cluster)
	reconciler := newReconcilerWith(scheme, hub, prov)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	wait := make(chan struct{})
	exited := make(chan struct{})
	prov.observe = func(context.Context, string, *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error) {
		cancel()
		<-wait

		defer close(exited)

		return &clusterupdate.NodeObservation{ControlPlanes: 1}, nil
	}
	_, _ = reconciler.Reconcile(ctx, request())

	defer func() { close(wait); <-exited }()

	_, err := reconciler.Reconcile(t.Context(), request())
	require.NoError(t, err)
	assert.Equal(t, 1, prov.calls)
	assert.Zero(t, prov.adds.Load())
}

func TestOnlyOneReplicaCanClaimWorker(t *testing.T) {
	t.Parallel()
	cluster, first := workerFixture(t)
	_, second := workerFixture(t)
	scheme := newScheme(t)
	hub := newFakeClient(scheme, cluster)
	// Install the full ownership record before racing independent controllers.
	initial := liveObserver(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1})
	pollLive(t, newReconcilerWith(scheme, hub, initial))

	started := make(chan struct{}, 2)
	release := make(chan struct{})
	done := make(chan error, 2)

	for _, prov := range []*addOnly{first, second} {
		prov.observe = func(context.Context, string, *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error) {
			started <- struct{}{}

			<-release

			return &clusterupdate.NodeObservation{ControlPlanes: 1}, nil
		}
		go func() {
			_, err := newReconcilerWith(scheme, hub, prov).Reconcile(t.Context(), request())
			done <- err
		}()
	}

	<-started
	<-started
	close(release)

	err1, err2 := <-done, <-done
	assert.True(t, err1 == nil || err2 == nil)
	assert.EqualValues(t, 1, first.adds.Load()+second.adds.Load())
}

func TestFailedObservationDoesNotGrantOwnership(t *testing.T) {
	t.Parallel()

	cluster := newUnrecordedCluster()
	cluster.Spec.Cluster = liveCluster().Spec.Cluster
	cluster.Status.Phase = v1alpha1.ClusterPhaseFailed
	cluster.Status.Conditions = []metav1.Condition{
		{Type: v1alpha1.ConditionReady, Status: metav1.ConditionFalse, Reason: "ExistsCheckFailed"},
	}
	scheme := newScheme(t)
	prov := liveObserver(t, nil)
	prov.existsErr = errBoom
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)
	got := pollLive(t, reconciler)
	assert.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, v1alpha1.ConditionOwned))

	prov.existsErr = nil
	got = pollLive(t, reconciler)
	assert.True(t, apimeta.IsStatusConditionFalse(got.Status.Conditions, v1alpha1.ConditionOwned))
	assert.Zero(t, prov.calls)
	assert.Zero(t, prov.updateCalls)
	assert.Equal(t, 2, prov.existsCalls)
}

func TestWorkerCorrectionAfterReadRecovery(t *testing.T) {
	t.Parallel()
	cluster, prov := workerFixture(t)
	scheme := newScheme(t)
	reconciler := newReconcilerWith(scheme, newFakeClient(scheme, cluster), prov)
	observe := prov.observe
	prov.observe = func(context.Context, string, *v1alpha1.ClusterSpec) (*clusterupdate.NodeObservation, error) {
		return nil, errBoom
	}
	got := pollLive(t, reconciler)
	assert.Equal(t, v1alpha1.ClusterPhaseFailed, got.Status.Phase)
	assert.Zero(t, prov.adds.Load())

	prov.observe = observe

	pollLive(t, reconciler)
	assert.EqualValues(t, 1, prov.adds.Load())
}
