package kubernetes_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/devantler-tech/ksail/v7/internal/testutil/firewalllocktest"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubeprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/uuid"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestManagedExposureRequiresLifecycleLease(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	busyLease := &coordinationv1.Lease{}
	busyLease.Name = "ksail-nested-api.ksail-demo"

	_, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).Create(
		t.Context(), busyLease, metav1.CreateOptions{},
	)
	require.NoError(t, err)

	client.ClearActions()

	_, err = provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.ErrorContains(t, err, "nested API lifecycle is busy")

	err = provider.DeleteAPIExposure(t.Context(), nil, "demo")
	require.ErrorContains(t, err, "nested API lifecycle is busy")

	assert.Zero(t, cloud.snapshot().writes, "the current operation owns all exposure changes")

	for _, action := range client.Actions() {
		assert.NotEqual(t, "services", action.GetResource().Resource)
	}
}

func TestNestedAPILifecycleRecoversCreatedLeaseAfterTimeout(t *testing.T) {
	t.Parallel()

	provider, client := newAPIGrantProviderWithClient(t, newAPIGrantCloud(t), "hcloud://42")
	client.PrependReactor(
		"create",
		"leases",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			created, ok := create.GetObject().(*coordinationv1.Lease)
			require.True(t, ok)

			created.UID = uuid.NewUUID()
			created.ResourceVersion = "1"
			created.Namespace = action.GetNamespace()
			require.NoError(
				t,
				client.Tracker().Create(action.GetResource(), created, created.Namespace),
			)

			return true, nil, apierrors.NewTimeoutError("fixture lost the create response", 0)
		},
	)

	readAttempts := 0

	client.PrependReactor("get", "leases", func(k8stesting.Action) (bool, runtime.Object, error) {
		readAttempts++
		if readAttempts == 1 {
			return true, nil, apierrors.NewTimeoutError("fixture lost the first lease read", 0)
		}

		return false, nil, nil
	})

	called := 0
	err := provider.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(context.Context) error {
		called++

		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 1, called)
	assert.Equal(t, 2, readAttempts)

	leases, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).List(
		t.Context(), metav1.ListOptions{},
	)
	require.NoError(t, err)
	assert.Empty(t, leases.Items)
}

func TestNestedAPILifecycleRetriesTransientLeaseRelease(t *testing.T) {
	t.Parallel()

	provider, client := newAPIGrantProviderWithClient(t, newAPIGrantCloud(t), "hcloud://42")

	attempts := 0

	client.PrependReactor(
		"delete",
		"leases",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			attempts++
			if attempts == 1 {
				return true, nil, apierrors.NewTimeoutError("fixture interrupted release", 0)
			}

			return false, nil, nil
		},
	)

	err := provider.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(context.Context) error {
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, 2, attempts)

	leases, err := client.CoordinationV1().Leases(metav1.NamespaceSystem).List(
		t.Context(), metav1.ListOptions{},
	)
	require.NoError(t, err)
	assert.Empty(t, leases.Items)
}

// The retry of client-go returns no error when an attempt times out.
func TestNestedAPILifecycleReportsLeaseReleaseThatTimedOut(t *testing.T) {
	t.Parallel()

	provider, client := newAPIGrantProviderWithClient(t, newAPIGrantCloud(t), "hcloud://42")

	client.PrependReactor(
		"delete",
		"leases",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, context.DeadlineExceeded
		},
	)

	err := provider.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(context.Context) error {
		return nil
	})
	require.ErrorIs(t, err, kubeprovider.ErrNestedAPILeaseRetained)
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestNestedAPILifecycleRecoversCompletedLeaseAfterDeletePermissionReturns(t *testing.T) {
	t.Parallel()

	provider, client := newAPIGrantProviderWithClient(t, newAPIGrantCloud(t), "hcloud://42")
	denyDelete := true

	client.PrependReactor(
		"delete",
		"leases",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			if !denyDelete {
				return false, nil, nil
			}

			return true, nil, apierrors.NewForbidden(
				schema.GroupResource{Group: "coordination.k8s.io", Resource: "leases"},
				"ksail-nested-api.ksail-demo",
				assert.AnError,
			)
		},
	)

	calls := 0
	operation := func(context.Context) error {
		calls++

		return nil
	}

	err := provider.WithNestedAPILifecycle(t.Context(), "ksail-demo", operation)
	require.ErrorIs(t, err, kubeprovider.ErrNestedAPILeaseRetained)
	assert.True(t, apierrors.IsForbidden(err))
	assert.Equal(t, 1, calls)

	denyDelete = false

	require.NoError(t, provider.WithNestedAPILifecycle(t.Context(), "ksail-demo", operation))
	assert.Equal(t, 2, calls)
}

func TestNestedAPINodePortUsesConfiguredHostWhenNodeListTimesOut(t *testing.T) {
	t.Parallel()

	for _, withCredential := range []bool{false, true} {
		cloud := newAPIGrantCloud(t)

		provider, client := newAPIGrantProviderWithClient(t, cloud, "aws:///zone/i-123")
		if !withCredential {
			provider.WithHetznerAPIFirewall(nil)
		}

		client.PrependReactor(
			"list",
			"nodes",
			func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewTimeoutError("fixture interrupted list", 0)
			},
		)

		spec := apiGrantSpec()
		spec.HostAddress = "https://192.0.2.29:6443"
		exposure, err := provider.ResolveExposure(t.Context(), nil, spec)
		require.NoError(t, err, "with Hetzner credential: %t", withCredential)
		assert.Equal(t, kubeprovider.ExposureNodePort, exposure.Kind)
		assert.Equal(t, "192.0.2.29", exposure.Address)
		assert.Zero(t, cloud.snapshot().writes)
	}
}

func TestHetznerNodePortClearsFreshHoldAfterRejectedReservation(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	cloud.configure(func(state *apiGrantCloudState) { state.rejectFirewallReservation = true })
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")

	_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.Error(t, err)
	assert.Contains(t, err.Error(), "resource_limit_exceeded")
	assert.Zero(t, cloud.snapshot().writes)

	service, err := client.CoreV1().Services("ksail-demo").Get(
		t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{},
	)
	require.NoError(t, err)
	assert.Empty(t, service.Finalizers, "a rejected reservation must not leave a new hold")
}

// Removing the grant or using the service's target port instead of its allocated
// NodePort must fail this test. The real Hetzner rule writer talks only to httptest.
func TestHetznerNodePortGrantLifecycle(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	result, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Equal(t, int32(31234), result.Port)
	require.Len(t, cloud.snapshot().rules, 3)
	grant := cloud.snapshot().rules[2]
	assert.Equal(t, "31234", grant["port"])
	assert.Equal(t, []any{"192.0.2.7/32"}, grant["source_ips"])
	assert.Equal(t, "in", grant["direction"])

	// A successful create retains the grant; a later process can rediscover and
	// remove it without relying on in-memory state from creation.
	var createErr error

	createErr = result.CleanupOnFailure(t.Context(), createErr)
	require.NoError(t, createErr)
	require.Len(t, cloud.snapshot().rules, 3)
	otherProcess := newAPIGrantProvider(t, cloud, "hcloud://42")
	cloud.configure(func(state *apiGrantCloudState) { state.unattached = true })

	require.NoError(t, otherProcess.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2)
	assert.Equal(t, "6443", cloud.snapshot().rules[0]["port"])
	assert.Equal(t, "31235", cloud.snapshot().rules[1]["port"], "keep the sibling cluster's grant")
	require.NoError(t, otherProcess.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
}

func TestHetznerNodePortFailedCreateRevokesWithCancelledContext(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	failure := context.DeadlineExceeded
	err := prov.WithNestedAPILifecycle(ctx, "ksail-demo", func(ctx context.Context) error {
		result, err := prov.ResolveExposure(ctx, nil, apiGrantSpec())
		require.NoError(t, err)
		cancel()

		return result.CleanupOnFailure(ctx, failure)
	})
	require.ErrorIs(t, err, failure)
	require.Equal(t, failure, err, "only the original readiness failure should remain")
	require.Len(t, cloud.snapshot().rules, 2, "cancelled readiness must not strand the port grant")
}

func TestOverlappingNestedAPICreateKeepsTheSuccessfulGrant(t *testing.T) {
	t.Parallel()

	const namespace = "ksail-demo"

	cloud := newAPIGrantCloud(t)
	first, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	second, err := kubeprovider.NewProvider(client, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)
	second.WithHetznerAPIFirewall(cloud.client)

	ctx := t.Context()
	failure := context.DeadlineExceeded
	err = first.WithNestedAPILifecycle(ctx, namespace, func(firstCtx context.Context) error {
		grant, err := first.ResolveExposure(firstCtx, nil, apiGrantSpec())
		require.NoError(t, err)

		held := cloud.snapshot()
		require.Len(t, held.rules, 3)
		assert.Equal(t, "31234", held.rules[2]["port"])

		// Start an independent attempt while the first still owns its lease and grant.
		var secondEntered bool

		overlapErr := second.WithNestedAPILifecycle(ctx, namespace, func(context.Context) error {
			secondEntered = true

			return nil
		})
		require.ErrorContains(t, overlapErr, "nested API lifecycle is busy")
		assert.False(t, secondEntered, "the overlapping create must not reach its callback")
		assert.Equal(t, held, cloud.snapshot(), "the overlapping create must not change the grant")

		return grant.CleanupOnFailure(firstCtx, failure)
	})
	require.Equal(t, failure, err)

	cleaned := cloud.snapshot()
	require.Len(t, cleaned.rules, 2)
	assert.Equal(t, "6443", cleaned.rules[0]["port"])
	assert.Equal(t, "31235", cleaned.rules[1]["port"], "the sibling grant stays")

	err = second.WithNestedAPILifecycle(ctx, namespace, func(secondCtx context.Context) error {
		_, err := second.ResolveExposure(secondCtx, nil, apiGrantSpec())
		require.NoError(t, err)

		return nil
	})
	require.NoError(t, err)

	retained := cloud.snapshot()
	require.Len(t, retained.rules, 3)
	assert.Equal(t, cleaned.rules, retained.rules[:2])
	assert.Equal(t, "KSail nested API: "+namespace, retained.rules[2]["description"])
	assert.Equal(t, "31234", retained.rules[2]["port"])
}

var errClusterCheckFailed = errors.New("no answer")

// A create can report an error after it made the cluster, and nothing opens that port again.
func TestHetznerNodePortFailedCreateKeepsGrantOfCreatedCluster(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		created   bool
		checkErr  error
		wantRules int
	}{
		"no cluster":      {wantRules: 2},
		"cluster created": {created: true, wantRules: 3},
		"no answer":       {checkErr: errClusterCheckFailed, wantRules: 3},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			cloud := newAPIGrantCloud(t)
			prov := newAPIGrantProvider(t, cloud, "hcloud://42")

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			err := prov.WithNestedAPILifecycle(ctx, "ksail-demo", func(ctx context.Context) error {
				result, err := prov.ResolveExposure(ctx, nil, apiGrantSpec())
				require.NoError(t, err)
				cancel()

				return result.CleanupUnlessCreated(
					ctx, context.DeadlineExceeded, func(ctx context.Context) (bool, error) {
						require.NoError(t, ctx.Err(), "the check must outlive the create")

						return testCase.created, testCase.checkErr
					},
				)
			})
			require.ErrorIs(t, err, context.DeadlineExceeded)

			if testCase.checkErr != nil {
				require.ErrorIs(t, err, testCase.checkErr)
			}

			assert.Len(t, cloud.snapshot().rules, testCase.wantRules)
		})
	}
}

func TestHetznerNodePortOwnershipBoundary(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name       string
		providerID string
		unowned    bool
		unattached bool
		wantError  bool
	}{
		{name: "other provider", providerID: "aws:///zone/i-123"},
		{name: "unidentified host", providerID: ""},
		{name: "malformed Hetzner identity", providerID: "hcloud://42/other", wantError: true},
		{name: "unowned server", providerID: "hcloud://42", unowned: true},
		{name: "firewall not attached", providerID: "hcloud://42", unattached: true},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cloud := newAPIGrantCloud(t)
			cloud.configure(func(state *apiGrantCloudState) {
				state.unowned = testCase.unowned
				state.unattached = testCase.unattached
			})
			prov := newAPIGrantProvider(t, cloud, testCase.providerID)

			result, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
			if testCase.wantError {
				require.Error(t, err)
				assert.Nil(t, result)
			} else {
				require.NoError(t, err)
				require.NotNil(t, result)
				assert.Equal(t, int32(31234), result.Port)
			}

			assert.Zero(
				t,
				cloud.snapshot().writes,
				"unproven ownership never authorizes a firewall write",
			)
		})
	}
}

type apiGrantCloud struct {
	client *hcloud.Client
	mu     sync.Mutex
	state  apiGrantCloudState
}

type apiGrantCloudState struct {
	rules          []map[string]any
	writes         int
	unowned        bool
	unattached     bool
	foreignProject bool
	// failFirewallReads makes every firewall read fail, as an unreadable host firewall would.
	failFirewallReads         bool
	rejectFirewallReservation bool
}

func (cloud *apiGrantCloud) snapshot() apiGrantCloudState {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()

	// The handler replaces the rules as a unit. Published rule maps are immutable.
	return cloud.state
}

func (cloud *apiGrantCloud) configure(change func(*apiGrantCloudState)) {
	cloud.mu.Lock()
	defer cloud.mu.Unlock()

	change(&cloud.state)
}

func newAPIGrantCloud(t *testing.T) *apiGrantCloud {
	t.Helper()

	cloud := &apiGrantCloud{}
	cloud.state.rules = []map[string]any{
		{
			"direction": "in", "protocol": "tcp", "port": "6443",
			"source_ips": []string{"192.0.2.7/32"}, "description": "Kubernetes API",
		},
		{
			"direction": "in", "protocol": "tcp", "port": "31235",
			"source_ips": []string{"192.0.2.7/32"}, "description": "KSail nested API: sibling",
		},
	}
	locks := new(firewalllocktest.Store)
	firewalls := locks.Wrap(
		http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			switch {
			case request.Method == http.MethodGet && strings.HasPrefix(request.URL.Path, "/servers/"):
				cloud.writeServer(t, writer, strings.TrimPrefix(request.URL.Path, "/servers/"))
			case request.Method == http.MethodGet && request.URL.Path == "/firewalls":
				cloud.writeFirewalls(t, writer)
			case request.Method == http.MethodPost && request.URL.Path == "/firewalls/7/actions/set_rules":
				var payload map[string][]map[string]any

				err := json.NewDecoder(request.Body).Decode(&payload)
				if err != nil {
					http.Error(writer, "invalid rules", http.StatusBadRequest)

					return
				}

				cloud.state.rules = payload["rules"]
				cloud.state.writes++

				assert.NoError(
					t,
					json.NewEncoder(writer).Encode(map[string]any{"actions": []any{}}),
				)
			default:
				http.Error(writer, "unexpected cloud request", http.StatusBadRequest)
			}
		}),
	)
	server := httptest.NewServer(cloud.withReservationQuota(firewalls))
	t.Cleanup(server.Close)

	cloud.client = hcloud.NewClient(
		hcloud.WithToken(
			"fixture",
		),
		hcloud.WithEndpoint(server.URL),
		hcloud.WithHTTPClient(server.Client()),
	)

	return cloud
}

func (cloud *apiGrantCloud) withReservationQuota(next http.Handler) http.Handler {
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		cloud.mu.Lock()
		defer cloud.mu.Unlock()

		if cloud.state.rejectFirewallReservation && request.Method == http.MethodPost &&
			request.URL.Path == "/firewalls" {
			writer.Header().Set("Content-Type", "application/json")
			writer.WriteHeader(http.StatusForbidden)
			_, _ = writer.Write(
				[]byte(`{"error":{"code":"resource_limit_exceeded","message":"fixture quota"}}`),
			)

			return
		}

		next.ServeHTTP(writer, request)
	})
}

func (cloud *apiGrantCloud) writeFirewalls(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	if cloud.state.failFirewallReads {
		http.Error(writer, "forbidden", http.StatusForbidden)

		return
	}

	assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{"firewalls": []map[string]any{{
		"id": 7, "name": "host-firewall",
		"labels": map[string]string{"ksail.owned": "true", "ksail.cluster.name": "host"},
		"rules":  cloud.state.rules,
	}}}))
}

func (cloud *apiGrantCloud) writeHostServer(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	if cloud.state.foreignProject {
		writeMissingServer(t, writer)

		return
	}

	labels := map[string]string{"ksail.owned": "true", "ksail.cluster.name": "host"}
	if cloud.state.unowned {
		delete(labels, "ksail.owned")
	}

	firewalls := []map[string]any{{"id": 7, "status": "applied"}}
	if cloud.state.unattached {
		firewalls = nil
	}

	assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{"server": map[string]any{
		"id": 42, "name": "host-node", "labels": labels,
		"public_net": map[string]any{"firewalls": firewalls},
	}}))
}

func (cloud *apiGrantCloud) writeServer(t *testing.T, writer http.ResponseWriter, id string) {
	t.Helper()

	switch id {
	case "42":
		cloud.writeHostServer(t, writer)
	case "43":
		writeAutoscaledServer(t, writer)
	case "45":
		writeForeignServer(t, writer)
	default:
		writeMissingServer(t, writer)
	}
}

// The Cluster Autoscaler labels its servers with their pool only, and KSail attaches no
// firewall to them.
func writeAutoscaledServer(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{"server": map[string]any{
		"id": 43, "name": "pool-node", "labels": map[string]string{"hcloud/node-group": "pool"},
		"public_net": map[string]any{"firewalls": nil},
	}}))
}

func writeForeignServer(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{"server": map[string]any{
		"id": 45, "name": "foreign-node", "labels": map[string]string{},
		"public_net": map[string]any{"firewalls": nil},
	}}))
}

func writeMissingServer(t *testing.T, writer http.ResponseWriter) {
	t.Helper()

	writer.WriteHeader(http.StatusNotFound)
	assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{
		"error": map[string]string{"code": "not_found", "message": "fixture missing server"},
	}))
}

func newAPIGrantProvider(
	t *testing.T,
	cloud *apiGrantCloud,
	providerIDs ...string,
) *kubeprovider.Provider {
	t.Helper()

	prov, _ := newAPIGrantProviderWithClient(t, cloud, providerIDs...)

	return prov
}

func newAPIGrantProviderWithClient(
	t *testing.T,
	cloud *apiGrantCloud,
	providerIDs ...string,
) (*kubeprovider.Provider, *fake.Clientset) {
	t.Helper()

	objects := make([]runtime.Object, 0, len(providerIDs)+1)

	for index, providerID := range providerIDs {
		node := nodeWithAddresses(
			corev1.NodeAddress{Type: corev1.NodeExternalIP, Address: "198.51.100.9"},
		)
		node.Name = "n" + strconv.Itoa(index+1)
		node.Spec.ProviderID = providerID
		objects = append(objects, node)
	}

	objects = append(objects, &corev1.Service{
		Name:            kubeprovider.APIServiceName,
		Namespace:       "ksail-demo",
		UID:             uuid.NewUUID(),
		ResourceVersion: "1",
		Labels:          kubeprovider.CommonLabels("demo"),
		Spec: corev1.ServiceSpec{
			Ports: []corev1.ServicePort{{Name: "https", Port: 6443, NodePort: 31234}},
		},
	})
	client := fake.NewClientset(objects...)
	client.PrependReactor(
		"create",
		"leases",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			created, ok := create.GetObject().(*coordinationv1.Lease)
			require.True(t, ok)

			created.UID = uuid.NewUUID()
			created.ResourceVersion = "1"

			return false, nil, nil
		},
	)

	prov, err := kubeprovider.NewProvider(client, v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)

	return prov.WithHetznerAPIFirewall(cloud.client), client
}

func apiGrantSpec() kubeprovider.APIExposureSpec {
	return kubeprovider.APIExposureSpec{
		ClusterName: "demo", APIPort: 6443, SkipLoadBalancer: true,
		HostAddress: "https://198.51.100.9:6443",
	}
}

// A node that joined after the grant and has no Hetzner identity yet must not
// turn revocation into a silent no-op that leaves the nested API port open.
func TestHetznerNodePortRevokeIgnoresUnidentifiedJoiningNode(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)

	afterJoin := newAPIGrantProvider(t, cloud, "hcloud://42", "")
	require.NoError(t, afterJoin.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2, "revoke must remove the grant despite a joining node")
	assert.Equal(t, "31235", cloud.snapshot().rules[1]["port"], "keep the sibling cluster's grant")
}

func TestRevocationRequiresDeclaredHetznerHost(t *testing.T) {
	t.Parallel()

	handler := http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusNotFound)
		assert.NoError(t, json.NewEncoder(writer).Encode(map[string]any{
			"error": map[string]string{"code": "not_found", "message": "server unavailable"},
		}))
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	cloud := &apiGrantCloud{client: hcloud.NewClient(hcloud.WithEndpoint(server.URL))}
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	require.NoError(t, client.CoreV1().Services("ksail-demo").Delete(
		t.Context(), kubeprovider.APIServiceName, metav1.DeleteOptions{},
	))

	// Without the Service nothing shows whether its port was ever granted.
	require.ErrorIs(t, provider.RevokeNestedAPIGrant(t.Context(), "ksail-demo"),
		kubeprovider.ErrInvalidHetznerHost)
}

// A grant still needs every node to be a proven Hetzner server.
func TestHetznerNodePortGrantRefusesMixedNodes(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42", "")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	assert.Zero(
		t,
		cloud.snapshot().writes,
		"a node without a Hetzner identity never authorizes a grant",
	)
}

// At the project's firewall limit no lock can be reserved, so a cleanup without a grant must not
// need one. A grant that an older version left without a hold is still removed under the lock.
func TestHetznerNodePortRevokeReservesALockOnlyForAGrant(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	cloud.configure(func(state *apiGrantCloudState) { state.rejectFirewallReservation = true })
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	require.NoError(t, prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))

	cloud.configure(func(state *apiGrantCloudState) {
		state.rules = append(slices.Clone(state.rules), map[string]any{
			"direction": "in", "protocol": "tcp", "port": "31443",
			"source_ips": []string{"0.0.0.0/0"}, "description": "KSail nested API: ksail-demo",
		})
	})
	require.ErrorContains(
		t, prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo"), "resource_limit_exceeded",
	)

	cloud.configure(func(state *apiGrantCloudState) { state.rejectFirewallReservation = false })
	require.NoError(t, prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	assert.Len(t, cloud.snapshot().rules, 2)
}

// The grant is keyed by the namespace, which is unique on the host, so a same-named
// cluster of another distribution keeps its own grant.
func TestHetznerNodePortGrantIsKeyedByNamespace(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)
	assert.Equal(t, "KSail nested API: ksail-demo", cloud.snapshot().rules[2]["description"])

	require.NoError(t, prov.RevokeNestedAPIGrant(t.Context(), "k3k-demo"))
	require.Len(t, cloud.snapshot().rules, 3, "another namespace's revoke keeps this grant")
}

// A failed create of a cluster that already holds a grant must not revoke it: the attempt
// did not create that grant, and the running cluster still needs it.
func TestHetznerNodePortFailedDuplicateCreateKeepsExistingGrant(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	failure := context.DeadlineExceeded
	err = prov.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(ctx context.Context) error {
		duplicate, err := prov.ResolveExposure(ctx, nil, apiGrantSpec())
		require.NoError(t, err)

		return duplicate.CleanupOnFailure(ctx, failure)
	})
	require.Equal(t, failure, err)
	require.Len(t, cloud.snapshot().rules, 3, "the existing cluster's grant is kept")
}

func TestHetznerNodePortRevokeWithoutCredentialPreservesHeldPort(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	prov.WithHetznerAPIFirewall(nil)
	err = prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo")
	require.ErrorIs(t, err, kubeprovider.ErrHetznerGrantCredentials)
	require.Len(t, cloud.snapshot().rules, 3)

	require.ErrorIs(
		t,
		prov.RevokeNestedAPIGrant(t.Context(), "k3k-demo"),
		kubeprovider.ErrHetznerGrantCredentials,
		"a missing Service cannot prove its previous rule is absent",
	)

	other := newAPIGrantProvider(t, cloud, "aws:///zone/i-123", "").WithHetznerAPIFirewall(nil)
	require.NoError(t, other.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
}

func TestTeardownDinDRequiresGrantRevocationBeforeInnerCleanup(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	_, err := provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	provider.WithHetznerAPIFirewall(nil)

	err = provider.TeardownDinDWithCleanup(t.Context(), nil, "demo", func(context.Context) {
		t.Error("inner cleanup ran after grant revocation was refused")
	})
	require.ErrorIs(t, err, kubeprovider.ErrHetznerGrantCredentials)

	for _, action := range client.Actions() {
		assert.False(t, action.Matches("delete", "services"))
		assert.False(t, action.Matches("delete", "pods"))
		assert.False(t, action.Matches("delete", "namespaces"))
	}
}

func TestTeardownDinDRunsInnerCleanupBeforeDeletingHostResources(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "aws:///zone/i-123")
	called := false
	err := provider.TeardownDinDWithCleanup(t.Context(), nil, "demo", func(context.Context) {
		called = true
		apiServiceRemoved := false

		for _, action := range client.Actions() {
			apiServiceRemoved = apiServiceRemoved || action.Matches("delete", "services")
			assert.False(t, action.Matches("delete", "pods"))
			assert.False(t, action.Matches("delete", "namespaces"))
		}

		assert.True(t, apiServiceRemoved)
	})
	require.NoError(t, err)
	assert.True(t, called)
}

// The firewall alone records a grant: rebuilding the API Service without a credential
// leaves the grant in place, and a later credentialed delete still removes it.
func TestHetznerNodePortServiceRebuildKeepsGrantRevocable(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	prov.WithHetznerAPIFirewall(nil)
	_, err = prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)

	prov.WithHetznerAPIFirewall(cloud.client)
	require.NoError(t, prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	require.Len(t, cloud.snapshot().rules, 2)
}

var (
	errGatewayUnavailable      = errors.New("gateway unavailable")
	errNodePortFallbackRefused = errors.New("node port fallback refused")
)

// After compensation removed a failed attempt's grant, a retry's new grant is its own, so
// a failed retry removes it too.
func TestHetznerNodePortFailedRetryRemovesItsOwnGrant(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")

	failure := context.DeadlineExceeded

	for range 2 {
		err := prov.WithNestedAPILifecycle(
			t.Context(),
			"ksail-demo",
			func(ctx context.Context) error {
				result, err := prov.ResolveExposure(ctx, nil, apiGrantSpec())
				require.NoError(t, err)
				require.Len(t, cloud.snapshot().rules, 3)

				return result.CleanupOnFailure(ctx, failure)
			},
		)
		require.Equal(t, failure, err)
		require.Len(t, cloud.snapshot().rules, 2, "each failed attempt removes its own grant")
	}
}

func TestManagedExposureCleanupRequiresOriginalScope(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	result, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	failure := context.DeadlineExceeded
	err = prov.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(ctx context.Context) error {
		return result.CleanupOnFailure(ctx, failure)
	})
	require.ErrorIs(t, err, failure)
	require.ErrorContains(t, err, "require the active lifecycle lease")
	assert.Len(t, cloud.snapshot().rules, 3)

	released := 0

	for _, action := range client.Actions() {
		deletion, ok := action.(k8stesting.DeleteAction)
		if !ok || action.GetResource().Resource != "leases" {
			continue
		}

		released++
		preconditions := deletion.GetDeleteOptions().Preconditions
		require.NotNil(t, preconditions)
		require.NotNil(t, preconditions.UID)
		require.NotEmpty(t, *preconditions.UID)
		require.NotNil(t, preconditions.ResourceVersion)
		require.Equal(t, "1", *preconditions.ResourceVersion)
	}

	require.Equal(t, 2, released, "both scopes release their exact lease")
}

// An unreadable host firewall stops exposure before any grant, so no rule is written
// without knowing whether it predates the attempt.
func TestHetznerNodePortUnreadableFirewallStopsExposure(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	cloud.configure(func(state *apiGrantCloudState) { state.failFirewallReads = true })
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")

	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.Error(t, err)
	assert.Zero(t, cloud.snapshot().writes)
}

// Moving the API to a load balancer removes the NodePort grant once clients reach the
// load balancer, so the port is not left admitted after another Service takes it.
func TestHetznerNodePortGrantRemovedWhenLoadBalancerTakesOver(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Len(t, cloud.snapshot().rules, 3)

	client.PrependReactor("update", "services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, _ := action.(k8stesting.UpdateAction)
			svc, _ := update.GetObject().(*corev1.Service)
			svc.Status.LoadBalancer.Ingress = []corev1.LoadBalancerIngress{{IP: "203.0.113.5"}}

			return false, nil, nil
		})

	spec := apiGrantSpec()
	spec.SkipLoadBalancer = false
	result, err := prov.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)
	assert.Equal(t, kubeprovider.ExposureLoadBalancer, result.Kind)
	require.Len(t, cloud.snapshot().rules, 2, "the NodePort grant is removed")
}

// A failed Gateway attempt must retain the running cluster's allocated port.
func TestHetznerNodePortGatewayFallbackKeepsRunningClusterGrant(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	original, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	// A real API server can allocate a different port after the first is released.
	portReleased := false

	client.PrependReactor("update", "services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, _ := action.(k8stesting.UpdateAction)

			svc, _ := update.GetObject().(*corev1.Service)
			if svc.Spec.Type == corev1.ServiceTypeClusterIP {
				portReleased = true
			}

			if svc.Spec.Type == corev1.ServiceTypeNodePort && portReleased {
				svc.Spec.Ports[0].NodePort = 31236
			}

			return false, nil, nil
		})

	gateway := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	gateway.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, errGatewayUnavailable
	})

	spec := apiGrantSpec()
	spec.GatewayClassName = "unavailable"
	failure := context.DeadlineExceeded
	err = prov.WithNestedAPILifecycle(t.Context(), "ksail-demo", func(ctx context.Context) error {
		duplicate, err := prov.ResolveExposure(ctx, gateway, spec)
		require.NoError(t, err)
		require.Equal(t, kubeprovider.ExposureNodePort, duplicate.Kind)
		require.Equal(t, original.Port, duplicate.Port)

		return duplicate.CleanupOnFailure(ctx, failure)
	})
	require.Equal(t, failure, err)
	require.False(t, portReleased)
	require.Len(t, cloud.snapshot().rules, 3, "the running cluster keeps its grant")
	assert.Equal(t, strconv.Itoa(int(original.Port)), cloud.snapshot().rules[2]["port"])
}

func TestHetznerNodePortRemainsWhenAnAddressedGatewayCannotVerifyTheRoute(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider := newAPIGrantProvider(t, cloud, "hcloud://42")
	spec := apiGrantSpec()
	original, err := provider.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)

	gateway := programmedAPIGateway(t)
	gateway.PrependReactor(
		"get",
		"tcproutes",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errGatewayUnavailable
		},
	)

	spec.GatewayClassName = "fixture"
	result, err := provider.ResolveExposure(t.Context(), gateway, spec)
	require.NoError(t, err)
	assert.Equal(t, kubeprovider.ExposureNodePort, result.Kind)
	assert.Equal(t, original.Port, result.Port)
	assert.Len(t, cloud.snapshot().rules, 3, "keep the working API grant")
}

func TestHetznerNodePortRetiresAfterTheCurrentGatewayRouteIsAccepted(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	spec := apiGrantSpec()
	_, err := provider.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)

	client.PrependReactor(
		"update",
		"services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			require.True(t, ok)

			service, ok := update.GetObject().(*corev1.Service)
			require.True(t, ok)

			if service.Spec.Type == corev1.ServiceTypeClusterIP {
				assert.Len(
					t,
					cloud.snapshot().rules,
					2,
					"revoke the grant before releasing its port",
				)
			}

			return false, nil, nil
		},
	)

	gateway := acceptingAPIGateway(t)
	spec.GatewayClassName = "fixture"
	result, err := provider.ResolveExposure(t.Context(), gateway, spec)
	require.NoError(t, err)
	assert.Equal(t, kubeprovider.ExposureGateway, result.Kind)
	assert.Len(t, cloud.snapshot().rules, 2, "keep the host and sibling API grants")
}

func TestHetznerNodePortGrantRestorationAfterFailedGatewayRetirement(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name   string
		change func(*corev1.Service) *corev1.Service
	}{
		{name: "same Service"},
		{name: "missing Service", change: func(*corev1.Service) *corev1.Service { return nil }},
		{name: "different port", change: func(service *corev1.Service) *corev1.Service {
			service.Spec.Ports[0].NodePort = 31236

			return service
		}},
		{name: "replacement Service", change: func(service *corev1.Service) *corev1.Service {
			service.UID = uuid.NewUUID()

			return service
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			checkFailedGatewayRetirement(t, test.change)
		})
	}
}

func checkFailedGatewayRetirement(
	t *testing.T,
	change func(*corev1.Service) *corev1.Service,
) {
	t.Helper()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	spec := apiGrantSpec()
	original, err := provider.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)
	require.Equal(t, kubeprovider.ExposureNodePort, original.Kind)

	before := cloud.snapshot().rules
	require.Len(t, before, 3)
	require.Equal(t, strconv.Itoa(int(original.Port)), before[2]["port"])
	require.Equal(t, "tcp", before[2]["protocol"])

	rejectAPIGatewayServiceChanges(t, client, cloud, change)

	spec.GatewayClassName = "fixture"
	result, err := provider.ResolveExposure(t.Context(), acceptingAPIGateway(t), spec)
	require.ErrorIs(t, err, errNodePortFallbackRefused)
	assert.Nil(t, result)

	if change != nil {
		assert.Equal(t, before[:2], cloud.snapshot().rules, "keep only the host and sibling grants")

		return
	}

	assert.Equal(t, before, cloud.snapshot().rules, "restore the original source-restricted rule")

	service, err := client.CoreV1().Services("ksail-demo").Get(
		t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{},
	)
	require.NoError(t, err)
	require.Len(t, service.Spec.Ports, 1)
	assert.Equal(t, corev1.ServiceTypeNodePort, service.Spec.Type)
	assert.Equal(t, original.Port, service.Spec.Ports[0].NodePort)
	assert.Contains(t, service.Finalizers, "ksail.io/nested-api-grant")
}

func rejectAPIGatewayServiceChanges(
	t *testing.T,
	client *fake.Clientset,
	cloud *apiGrantCloud,
	change func(*corev1.Service) *corev1.Service,
) {
	t.Helper()

	client.PrependReactor("update", "services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			require.True(t, ok)

			service, ok := update.GetObject().(*corev1.Service)
			require.True(t, ok)

			if service.Spec.Type != corev1.ServiceTypeClusterIP {
				return false, nil, nil
			}

			assert.Len(t, cloud.snapshot().rules, 2, "the release was attempted after revocation")

			if change != nil {
				changeAPIServiceDuringRetirement(t, client.Tracker(), action, change)
			}

			return true, nil, errGatewayUnavailable
		},
	)
	// Refuse fallback reconciliation at Create so finalizer updates remain possible.
	client.PrependReactor("create", "services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			service, ok := create.GetObject().(*corev1.Service)
			require.True(t, ok)

			if service.Spec.Type == corev1.ServiceTypeNodePort {
				return true, nil, errNodePortFallbackRefused
			}

			return false, nil, nil
		},
	)
}

func changeAPIServiceDuringRetirement(
	t *testing.T,
	tracker k8stesting.ObjectTracker,
	action k8stesting.Action,
	change func(*corev1.Service) *corev1.Service,
) {
	t.Helper()

	resource, namespace := action.GetResource(), action.GetNamespace()
	object, err := tracker.Get(resource, namespace, kubeprovider.APIServiceName)
	require.NoError(t, err)

	service, ok := object.(*corev1.Service)
	require.True(t, ok)

	updated := change(service.DeepCopy())
	if updated != nil && updated.UID == service.UID {
		require.NoError(t, tracker.Update(resource, updated, namespace))

		return
	}

	require.NoError(t, tracker.Delete(resource, namespace, service.Name))

	if updated != nil {
		require.NoError(t, tracker.Create(resource, updated, namespace))
	}
}

func acceptingAPIGateway(t *testing.T) *dynamicfake.FakeDynamicClient {
	t.Helper()

	gateway := programmedAPIGateway(t)
	gateway.PrependReactor(
		"create",
		"tcproutes",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			route, ok := create.GetObject().(*unstructured.Unstructured)
			require.True(t, ok)
			route.SetGeneration(2)
			require.NoError(t, unstructured.SetNestedSlice(route.Object, []any{
				map[string]any{
					"parentRef": map[string]any{
						"name":      kubeprovider.GatewayName,
						"namespace": action.GetNamespace(),
					},
					"conditions": []any{
						map[string]any{
							"type":               "Accepted",
							"status":             "True",
							"observedGeneration": int64(2),
						},
						map[string]any{
							"type":               "ResolvedRefs",
							"status":             "True",
							"observedGeneration": int64(2),
						},
					},
				},
			}, "status", "parents"))

			return false, nil, nil
		},
	)

	return gateway
}

func programmedAPIGateway(t *testing.T) *dynamicfake.FakeDynamicClient {
	t.Helper()

	pub := readyAPIGateway(t)
	programmed := map[string]any{
		"type":               "Programmed",
		"status":             "True",
		"observedGeneration": int64(1),
	}

	pub.PrependReactor(
		"create",
		"gateways",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, ok := action.(k8stesting.CreateAction)
			require.True(t, ok)

			gateway, ok := create.GetObject().(*unstructured.Unstructured)
			require.True(t, ok)
			gateway.SetGeneration(1)
			require.NoError(
				t,
				unstructured.SetNestedSlice(
					gateway.Object,
					[]any{programmed},
					"status",
					"conditions",
				),
			)
			require.NoError(t, unstructured.SetNestedSlice(gateway.Object, []any{map[string]any{
				"name": kubeprovider.APIServiceName, "conditions": []any{programmed},
			}}, "status", "listeners"))

			return false, nil, nil
		},
	)

	return pub
}

func TestNamespaceOnlyTeardownAllowsServiceWithoutGrant(t *testing.T) {
	t.Parallel()

	for _, withCredential := range []bool{false, true} {
		cloud := newAPIGrantCloud(t)
		prov, client := newAPIGrantProviderWithClient(t, cloud, "aws:///zone/i-123")

		if !withCredential {
			prov.WithHetznerAPIFirewall(nil)
		}

		client.PrependReactor("list", "nodes",
			func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, nil, apierrors.NewForbidden(
					schema.GroupResource{Resource: "nodes"}, "", errGatewayUnavailable)
			})

		exposure, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
		require.NoError(t, err)
		assert.Equal(t, kubeprovider.ExposureNodePort, exposure.Kind)

		require.NoError(t, prov.DeleteAPIExposure(t.Context(), nil, "demo"))
		_, err = client.CoreV1().Services("ksail-demo").Get(
			t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{},
		)
		assert.True(t, apierrors.IsNotFound(err))
		require.True(t, apierrors.IsForbidden(prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo")))
		require.Error(t, prov.DeleteAPIExposure(t.Context(), nil, "demo"),
			"absent Service and no verified Namespace cannot authorize cleanup")

		namespace := &corev1.Namespace{}
		namespace.Name = "ksail-demo"
		namespace.UID = "owned-namespace"
		namespace.Labels = kubeprovider.CommonLabels("demo")
		_, err = client.CoreV1().Namespaces().Create(t.Context(), namespace, metav1.CreateOptions{})
		require.NoError(t, err)

		require.NoError(t, prov.DeleteAPIExposure(t.Context(), nil, "demo"),
			"resume only with an independently verified live Namespace")
		assert.Zero(t, cloud.snapshot().writes)
	}
}

func TestNamespaceOnlyTeardownKeepsGrantedServiceUntilVerified(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)

	services := client.CoreV1().Services("ksail-demo")
	service, err := services.Get(t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	require.Contains(t, service.Finalizers, "ksail.io/nested-api-grant")

	denied := true

	client.PrependReactor("list", "nodes", func(k8stesting.Action) (bool, runtime.Object, error) {
		if !denied {
			return false, nil, nil
		}

		return true, nil, apierrors.NewForbidden(
			schema.GroupResource{Resource: "nodes"}, "", errGatewayUnavailable,
		)
	})

	require.Error(t, prov.DeleteAPIExposure(t.Context(), nil, "demo"))
	service, err = services.Get(t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, int32(31234), service.Spec.Ports[0].NodePort)
	assert.Len(t, cloud.snapshot().rules, 3)

	denied = false

	require.NoError(t, prov.RevokeNestedAPIGrant(t.Context(), "ksail-demo"))
	service, err = services.Get(t.Context(), kubeprovider.APIServiceName, metav1.GetOptions{})
	require.NoError(t, err)
	assert.NotContains(t, service.Finalizers, "ksail.io/nested-api-grant")
	assert.Len(t, cloud.snapshot().rules, 2)
}

func TestRecoverOrphanedNestedAPIGrantRequiresTheExactNamespaceToBeAbsent(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	namespace := &corev1.Namespace{}
	namespace.Name = "ksail-demo"

	_, err := client.CoreV1().Namespaces().Create(t.Context(), namespace, metav1.CreateOptions{})
	require.NoError(t, err)

	_, err = provider.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.ErrorContains(
		t,
		provider.RecoverOrphanedNestedAPIGrant(t.Context(), namespace.Name),
		"still exists",
	)
	assert.Len(t, cloud.snapshot().rules, 3)

	require.NoError(
		t,
		client.CoreV1().Namespaces().Delete(t.Context(), namespace.Name, metav1.DeleteOptions{}),
	)
	require.NoError(t, client.CoreV1().Services(namespace.Name).Delete(
		t.Context(), kubeprovider.APIServiceName, metav1.DeleteOptions{},
	))

	require.NoError(t, provider.RecoverOrphanedNestedAPIGrant(t.Context(), namespace.Name))
	require.NoError(t, provider.RecoverOrphanedNestedAPIGrant(t.Context(), namespace.Name))
	assert.Len(t, cloud.snapshot().rules, 2, "retain the host and sibling grants")
	assert.Equal(t, 2, cloud.snapshot().writes, "apply only the create and first recovery")
}

func TestManagedGrantRequiresPersistedServiceReservation(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	client.PrependReactor(
		"update",
		"services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			require.True(t, ok)

			service, ok := update.GetObject().(*corev1.Service)
			require.True(t, ok)

			if !slices.Contains(service.Finalizers, "ksail.io/nested-api-grant") {
				return false, nil, nil
			}

			assert.NotEmpty(t, service.UID)
			assert.NotEmpty(t, service.ResourceVersion)

			return true, nil, apierrors.NewConflict(
				schema.GroupResource{Resource: "services"}, service.Name, errGatewayUnavailable,
			)
		},
	)

	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.True(t, apierrors.IsConflict(err))
	assert.Zero(t, cloud.snapshot().writes, "a failed reservation never reaches the firewall")
}

func TestHetznerGatewayWithoutCredentialPreservesHeldNodePort(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	prov := newAPIGrantProvider(t, cloud, "hcloud://42")
	_, err := prov.ResolveExposure(t.Context(), nil, apiGrantSpec())
	require.NoError(t, err)
	require.Equal(t, 1, cloud.snapshot().writes)

	prov.WithHetznerAPIFirewall(nil)

	gatewayCalls := 0
	gateway := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	gateway.PrependReactor("*", "*", func(k8stesting.Action) (bool, runtime.Object, error) {
		gatewayCalls++

		return true, nil, errGatewayUnavailable
	})

	spec := apiGrantSpec()
	spec.GatewayClassName = "cilium"
	result, err := prov.ResolveExposure(t.Context(), gateway, spec)
	require.NoError(t, err)
	assert.Equal(t, kubeprovider.ExposureNodePort, result.Kind)
	assert.Zero(t, gatewayCalls, "the Gateway tier stops before creating Gateway resources")
	assert.Equal(t, 1, cloud.snapshot().writes, "no credential means no additional firewall change")
}

func TestFreshGatewayWorksWithCredentialForOtherProject(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	cloud.configure(func(state *apiGrantCloudState) { state.foreignProject = true })
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	require.NoError(t, client.CoreV1().Services("ksail-demo").Delete(
		t.Context(), kubeprovider.APIServiceName, metav1.DeleteOptions{},
	))

	spec := apiGrantSpec()
	spec.GatewayClassName = "fixture"
	result, err := provider.ResolveExposure(t.Context(), readyAPIGateway(t), spec)
	require.NoError(t, err)
	assert.Equal(t, kubeprovider.ExposureGateway, result.Kind)
	assert.Equal(t, "203.0.113.42", result.Address)
	assert.Zero(t, cloud.snapshot().writes)

	result, err = provider.ResolveExposure(t.Context(), readyAPIGateway(t), spec)
	require.NoError(t, err, "reconcile the existing Gateway without touching the firewall")
	assert.Equal(t, kubeprovider.ExposureGateway, result.Kind)
	assert.Zero(t, cloud.snapshot().writes)

	err = provider.RevokeNestedAPIGrant(t.Context(), "ksail-orphan")
	require.ErrorIs(t, err, kubeprovider.ErrInvalidHetznerHost)
	assert.Zero(
		t,
		cloud.snapshot().writes,
		"unverified orphan cleanup must not change the firewall",
	)
}

func TestLoadBalancerFallbackKeepsHeldNodePortWithoutCredential(t *testing.T) {
	t.Parallel()

	cloud := newAPIGrantCloud(t)
	provider, client := newAPIGrantProviderWithClient(t, cloud, "hcloud://42")
	spec := apiGrantSpec()
	original, err := provider.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)
	provider.WithHetznerAPIFirewall(nil)

	client.PrependReactor(
		"update",
		"services",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			update, ok := action.(k8stesting.UpdateAction)
			require.True(t, ok)

			service, ok := update.GetObject().(*corev1.Service)
			require.True(t, ok)
			assert.Equal(t, corev1.ServiceTypeNodePort, service.Spec.Type)

			return false, nil, nil
		},
	)

	spec.SkipLoadBalancer = false
	result, err := provider.ResolveExposure(t.Context(), nil, spec)
	require.NoError(t, err)
	assert.Equal(t, original.Port, result.Port)
	assert.Equal(t, kubeprovider.ExposureNodePort, result.Kind)
	assert.Equal(t, 1, cloud.snapshot().writes)
}

func readyAPIGateway(t *testing.T) *dynamicfake.FakeDynamicClient {
	t.Helper()

	gateway := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	gateway.PrependReactor(
		"create",
		"gateways",
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			create, _ := action.(k8stesting.CreateAction)
			object, _ := create.GetObject().(*unstructured.Unstructured)
			assert.NoError(t, unstructured.SetNestedSlice(
				object.Object,
				[]any{map[string]any{"value": "203.0.113.42"}},
				"status",
				"addresses",
			))

			return false, nil, nil
		},
	)

	return gateway
}
