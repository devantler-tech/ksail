package kubernetes_test

import (
	"os"
	"path/filepath"
	"testing"

	kubeprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	ownedNode      = "hcloud://42"
	autoscaledNode = "hcloud://43"
	missingNode    = "hcloud://44"
	foreignNode    = "hcloud://45"
)

func TestAutoscaledHostNodeKeepsGrantLifecycle(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider := newAPIGrantProvider(t, cloud, ownedNode, autoscaledNode)

	_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3, "an autoscaled node must not prevent the grant")
	assert.Equal(t, "31234", cloud.snapshot().rules[2]["port"])

	require.NoError(t, provider.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2)
}

// The Service can disappear first, for example with its namespace. The rule must not stay open
// behind a cleanup that reports success.
func TestAutoscaledHostNodeDoesNotHideOrphanedGrant(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	_, err := newAPIGrantProvider(t, cloud, ownedNode).
		ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)

	provider, client := newAPIGrantProviderWithClient(t, cloud, autoscaledNode, ownedNode)
	deleteAPIService(t, client)
	require.NoError(t, provider.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2)
}

// An autoscaled server alone does not show which KSail cluster is the host.
func TestAutoscaledHostNodesAloneAuthorizeNothing(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	_, err := newAPIGrantProvider(t, cloud, autoscaledNode).
		ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	assert.Zero(t, cloud.snapshot().writes)
}

// A server that neither KSail nor the Cluster Autoscaler created is outside KSail's control.
func TestForeignHostServerPreventsGrantButNotRevoke(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	foreign := newAPIGrantProvider(t, cloud, ownedNode, foreignNode)

	_, err := foreign.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	assert.Zero(t, cloud.snapshot().writes)

	_, err = newAPIGrantProvider(t, cloud, ownedNode).
		ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)

	require.NoError(t, foreign.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2)
}

// A dead Node can stay behind after its server is gone. The remaining owned servers still prove
// the host, so the opened port can be closed, whether or not the Service still exists.
func TestMissingHostServerDoesNotPreventRevoke(t *testing.T) {
	t.Parallel()

	for name, serviceGone := range map[string]bool{"held Service": false, "Service is gone": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cloud := newAPIGrantCloud(t)
			provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)
			_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
			require.NoError(t, err)
			require.Len(t, cloud.snapshot().rules, 3)

			node := &corev1.Node{Spec: corev1.NodeSpec{ProviderID: missingNode}}
			node.Name = "dead-node"
			_, err = client.CoreV1().Nodes().Create(t.Context(), node, metav1.CreateOptions{})
			require.NoError(t, err)

			if serviceGone {
				deleteAPIService(t, client)
			}

			require.NoError(t, provider.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
			require.Len(t, cloud.snapshot().rules, 2)
		})
	}
}

// The note tells the user what to change, so it must name the actual reason.
//
//nolint:paralleltest // The note goes to the process-global stderr.
func TestUnopenedPortNoteNamesItsReason(t *testing.T) {
	const unmanaged = "KSail does not manage every host server"

	for name, testCase := range map[string]struct {
		withoutToken    bool
		reason, another string
	}{
		"token is not set": {
			withoutToken: true, reason: "HCLOUD_TOKEN is not set", another: unmanaged,
		},
		"foreign server": {reason: unmanaged, another: "HCLOUD_TOKEN is not set"},
	} {
		t.Run(name, func(t *testing.T) {
			provider := newAPIGrantProvider(t, newAPIGrantCloud(t), ownedNode, foreignNode)
			if testCase.withoutToken {
				provider.WithHetznerAPIFirewall(nil)
			}

			output := captureStderr(t, func() {
				_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
				require.NoError(t, err)
			})
			assert.Contains(t, output, testCase.reason)
			assert.NotContains(t, output, testCase.another)
		})
	}
}

func captureStderr(t *testing.T, run func()) string {
	t.Helper()

	file, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
	require.NoError(t, err)

	original := os.Stderr
	os.Stderr = file

	defer func() { os.Stderr = original }()

	run()

	require.NoError(t, file.Close())

	output, err := os.ReadFile(file.Name())
	require.NoError(t, err)

	return string(output)
}

// The Service reserves its port before the firewall changes, so a Service without that
// reservation never had a grant and can be deleted whatever project the token belongs to.
func TestUnidentifiedHostServersAllowUnheldService(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		foreignProject bool
		nodes          []string
	}{
		"token for another project": {foreignProject: true, nodes: []string{ownedNode}},
		"one server is gone":        {nodes: []string{ownedNode, missingNode}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cloud := newAPIGrantCloud(t)
			cloud.configure(func(state *apiGrantCloudState) {
				state.foreignProject = testCase.foreignProject
			})
			provider, client := newAPIGrantProviderWithClient(t, cloud, testCase.nodes...)

			for range 2 {
				result, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
				require.NoError(t, err, "create, then create again")
				assert.Equal(t, kubeprovider.ExposureNodePort, result.Kind)
			}

			require.NoError(t, provider.DeleteAPIExposure(t.Context(), nil, "demo"))
			_, err := client.CoreV1().Services("ksail-demo").Get(
				t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{},
			)
			assert.True(t, apierrors.IsNotFound(err))
			assert.Zero(t, cloud.snapshot().writes)
		})
	}
}

func TestUnidentifiedHostServersKeepHeldService(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider := newAPIGrantProvider(t, cloud, ownedNode)
	_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	cloud.configure(func(state *apiGrantCloudState) { state.foreignProject = true })

	err = provider.DeleteAPIExposure(t.Context(), nil, "demo")
	require.ErrorIs(t, err, kubeprovider.ErrInvalidHetznerHost)
	require.ErrorContains(t, err, "HCLOUD_TOKEN")
	require.Len(t, cloud.snapshot().rules, 3)
}

func TestLifecycleWithoutLeasePermission(t *testing.T) {
	t.Parallel()

	t.Run("no token and no reserved port", func(t *testing.T) {
		t.Parallel()

		cloud := newAPIGrantCloud(t)
		provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)
		provider.WithHetznerAPIFirewall(nil)
		forbidLeases(client)

		_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
		require.NoError(t, err)
		require.NoError(t, provider.DeleteAPIExposure(t.Context(), nil, "demo"))
	})

	t.Run("no token but a reserved port", func(t *testing.T) {
		t.Parallel()

		cloud := newAPIGrantCloud(t)
		provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)
		_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
		require.NoError(t, err)

		provider.WithHetznerAPIFirewall(nil)
		forbidLeases(client)

		require.True(t, apierrors.IsForbidden(provider.DeleteAPIExposure(t.Context(), nil, "demo")))
		require.Len(t, cloud.snapshot().rules, 3)
	})

	t.Run("token can change the firewall", func(t *testing.T) {
		t.Parallel()

		cloud := newAPIGrantCloud(t)
		provider, client := newAPIGrantProviderWithClient(t, cloud, ownedNode)
		forbidLeases(client)

		_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
		require.True(t, apierrors.IsForbidden(err))
		assert.Zero(t, cloud.snapshot().writes)
	})
}

func forbidLeases(client *fake.Clientset) {
	client.PrependReactor("create", "leases",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				coordinationv1.Resource("leases"), "", errGatewayUnavailable,
			)
		})
	client.PrependReactor("get", "leases",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, apierrors.NewForbidden(
				coordinationv1.Resource("leases"), "", errGatewayUnavailable,
			)
		})
}

func deleteAPIService(t *testing.T, client *fake.Clientset) {
	t.Helper()

	require.NoError(t, client.CoreV1().Services("ksail-demo").Delete(
		t.Context(), kubeprovider.APIServiceName, metav1.DeleteOptions{},
	))
}
