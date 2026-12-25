package controller_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// newClusterAt is a Talos resource on the given provider.
func newClusterAt(provider v1alpha1.Provider) *v1alpha1.Cluster {
	cluster := newUnrecordedCluster()
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cluster.Spec.Cluster.Provider = provider

	return cluster
}

func storedCluster(t *testing.T, fakeClient client.Client) *v1alpha1.Cluster {
	t.Helper()

	got := &v1alpha1.Cluster{}
	require.NoError(t, fakeClient.Get(context.Background(), request().NamespacedName, got))

	return got
}

type placeChange struct {
	provider v1alpha1.Provider
	change   func(*v1alpha1.ProviderSpec)
}

// placeChanges are the changes that lead to another account or host cluster.
func placeChanges() map[string]placeChange {
	return map[string]placeChange{
		"Hetzner token": {v1alpha1.ProviderHetzner, func(spec *v1alpha1.ProviderSpec) {
			spec.Hetzner.TokenEnvVar = "OTHER"
		}},
		"Omni endpoint": {v1alpha1.ProviderOmni, func(spec *v1alpha1.ProviderSpec) {
			spec.Omni.Endpoint = "https://other.example.com"
		}},
		"Omni endpoint variable": {v1alpha1.ProviderOmni, func(spec *v1alpha1.ProviderSpec) {
			spec.Omni.EndpointEnvVar = "OTHER"
		}},
		"AWS region": {v1alpha1.ProviderAWS, func(spec *v1alpha1.ProviderSpec) {
			spec.AWS.RegionEnvVar = "OTHER"
		}},
		"AWS profile": {v1alpha1.ProviderAWS, func(spec *v1alpha1.ProviderSpec) {
			spec.AWS.ProfileEnvVar = "OTHER"
		}},
		"AWS access key": {v1alpha1.ProviderAWS, func(spec *v1alpha1.ProviderSpec) {
			spec.AWS.AccessKeyIDEnvVar = "OTHER"
		}},
		"host kubeconfig": {v1alpha1.ProviderKubernetes, func(spec *v1alpha1.ProviderSpec) {
			spec.Kubernetes.Kubeconfig = "/other"
		}},
		"host kubeconfig variable": {
			v1alpha1.ProviderKubernetes, func(spec *v1alpha1.ProviderSpec) {
				spec.Kubernetes.KubeconfigEnvVar = "OTHER"
			},
		},
		"host context": {v1alpha1.ProviderKubernetes, func(spec *v1alpha1.ProviderSpec) {
			spec.Kubernetes.Context = "other"
		}},
		"host context variable": {
			v1alpha1.ProviderKubernetes, func(spec *v1alpha1.ProviderSpec) {
				spec.Kubernetes.ContextEnvVar = "OTHER"
			},
		},
	}
}

// A field that leads to another account or host cluster names another cluster.
func TestReconcile_RefusesAnotherPlace(t *testing.T) {
	t.Parallel()

	for name, test := range placeChanges() {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{}, changes: 1}
			prov.onCreate = func() { prov.exists = true }
			fakeClient, got := reconcileTwice(t, newClusterAt(test.provider), prov)
			assertOwned(t, got, metav1.ConditionTrue, "CreatedByOperator")

			creates, updates := prov.createCalls, prov.updateCalls
			prov.exists = false

			test.change(&got.Spec.Provider)
			require.NoError(t, fakeClient.Update(context.Background(), got))
			require.NoError(t, fakeClient.Delete(context.Background(), got))

			_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
				Reconcile(context.Background(), request())
			require.NoError(t, err)

			ready := apimeta.FindStatusCondition(
				storedCluster(t, fakeClient).Status.Conditions, v1alpha1.ConditionReady,
			)
			require.NotNil(t, ready)
			assert.Equal(t, "OtherCluster", ready.Reason)
			assert.Equal(t, creates, prov.createCalls)
			assert.Equal(t, updates, prov.updateCalls)
			assert.Zero(t, prov.deleteCalls)
		})
	}
}

// A value may hold the character that separates the parts of the record.
func TestReconcile_TellsPlacesWithASeparatorApart(t *testing.T) {
	t.Parallel()

	cluster := newClusterAt(v1alpha1.ProviderKubernetes)
	cluster.Spec.Provider.Kubernetes.Kubeconfig = "/a"
	cluster.Spec.Provider.Kubernetes.Context = "b/c"

	prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{}}
	prov.onCreate = func() { prov.exists = true }
	fakeClient, got := reconcileTwice(t, cluster, prov)

	got.Spec.Provider.Kubernetes.Kubeconfig = "/a/b"
	got.Spec.Provider.Kubernetes.Context = "c"
	require.NoError(t, fakeClient.Update(context.Background(), got))

	_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
		Reconcile(context.Background(), request())
	require.NoError(t, err)

	ready := apimeta.FindStatusCondition(
		storedCluster(t, fakeClient).Status.Conditions, v1alpha1.ConditionReady,
	)
	require.NotNil(t, ready)
	assert.Equal(t, "OtherCluster", ready.Reason)
}

// The record of an earlier version names no place, or nothing with an outdated Cluster definition. It
// must keep working, and is completed.
func TestReconcile_CompletesAnEarlierRecord(t *testing.T) {
	t.Parallel()

	for name, earlier := range map[string]string{
		"without the place": "Talos/Hetzner",
		"empty":             "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{}}
			prov.onCreate = func() { prov.exists = true }
			fakeClient, got := reconcileTwice(t, newClusterAt(v1alpha1.ProviderHetzner), prov)
			assert.Equal(t, "Talos/Hetzner", got.Status.OwnedCluster, "the text must not change")
			assert.Equal(t, "HCLOUD_TOKEN", got.Status.OwnedPlace)

			got.Status.OwnedCluster, got.Status.OwnedPlace = earlier, ""
			require.NoError(t, fakeClient.Status().Update(context.Background(), got))

			_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
				Reconcile(context.Background(), request())
			require.NoError(t, err)

			got = storedCluster(t, fakeClient)
			assert.Equal(t, "Talos/Hetzner", got.Status.OwnedCluster)
			assert.Equal(t, "HCLOUD_TOKEN", got.Status.OwnedPlace)
			assert.Equal(t, v1alpha1.ClusterPhaseReady, got.Status.Phase)
			assert.Equal(t, 1, prov.createCalls)
		})
	}
}

// A create takes minutes. When the resource changes meanwhile, a failed create that left no cluster
// must still give up the record.
func TestReconcile_AFailedCreateWithdrawsAfterAChange(t *testing.T) {
	t.Parallel()

	scheme := newScheme(t)
	fakeClient := newFakeClient(scheme, newUnrecordedCluster())
	prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{createErr: errBoom}}
	prov.onCreate = func() {
		changed := storedCluster(t, fakeClient)
		changed.Labels = map[string]string{"changed": "meanwhile"}
		require.NoError(t, fakeClient.Update(context.Background(), changed))

		apimeta.SetStatusCondition(&changed.Status.Conditions, metav1.Condition{
			Type: "SetByOthers", Status: metav1.ConditionTrue, Reason: "Test",
		})
		require.NoError(t, fakeClient.Status().Update(context.Background(), changed))
	}

	_, err := newReconcilerWith(scheme, fakeClient, prov).Reconcile(context.Background(), request())
	require.NoError(t, err)

	got := storedCluster(t, fakeClient)
	assert.Equal(t, 1, prov.createCalls)
	assert.Equal(t, "meanwhile", got.Labels["changed"], "the change is kept")
	assert.Equal(t, v1alpha1.ClusterPhaseFailed, got.Status.Phase)
	assertOwned(t, got, metav1.ConditionFalse, "NotCreated")
	assert.True(t, apimeta.IsStatusConditionTrue(got.Status.Conditions, "SetByOthers"),
		"the status of others is kept")
}

// After a failed create, an earlier version left no place. A changed spec then gives no right to
// delete what is in the new place.
func TestReconcile_AFailedCreateWithoutAPlace(t *testing.T) {
	t.Parallel()

	for name, changed := range map[string]bool{"same spec": false, "changed spec": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{createErr: errBoom}}
			_, got := reconcileTwice(t, newClusterAt(v1alpha1.ProviderHetzner), prov)
			assertOwned(t, got, metav1.ConditionFalse, "NotCreated")

			got.Status.OwnedPlace = ""
			got.ResourceVersion = ""

			if changed {
				got.Spec.Provider.Hetzner.TokenEnvVar = "OTHER"
				got.Generation++
			}

			deleteResource(t, newFakeClient(newScheme(t), got), got, prov)
			assert.Equal(t, !changed, prov.deleteCalls == 1)
		})
	}
}

// A cluster that was removed by hand must not keep its resource from being deleted. Any other
// failure must, or the cluster would keep running unnoticed. That includes a delete that misses only
// a part, such as the network, while the servers still run.
func TestReconcile_DeletesTheResourceOfAMissingCluster(t *testing.T) {
	t.Parallel()

	notFound := fmt.Errorf("delete: %w", clustererr.ErrClusterNotFound)

	for name, test := range map[string]struct {
		deleteErr error
		exists    bool
		existsErr error
		gone      bool
	}{
		"already gone":   {deleteErr: notFound, gone: true},
		"partly gone":    {deleteErr: notFound, exists: true},
		"lookup failed":  {deleteErr: notFound, existsErr: errBoom},
		"another error":  {deleteErr: errBoom},
		"plain deletion": {exists: true, gone: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := &fakeUpdaterProvisioner{fakeProvisioner: &fakeProvisioner{}}
			prov.onCreate = func() { prov.exists = true }
			fakeClient, got := reconcileTwice(t, newUnrecordedCluster(), prov)
			assertOwned(t, got, metav1.ConditionTrue, "CreatedByOperator")

			prov.deleteErr, prov.exists, prov.existsErr = test.deleteErr, test.exists, test.existsErr

			require.NoError(t, fakeClient.Delete(context.Background(), got))

			_, err := newReconcilerWith(newScheme(t), fakeClient, prov).
				Reconcile(context.Background(), request())
			assert.Equal(t, test.gone, err == nil)
			assert.Equal(t, 1, prov.deleteCalls)

			err = fakeClient.Get(
				context.Background(), request().NamespacedName, &v1alpha1.Cluster{},
			)
			assert.Equal(t, test.gone, apierrors.IsNotFound(err))
		})
	}
}
