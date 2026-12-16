package talosprovisioner_test

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestRollingReplaceSingleNode_CleanupFailurePreservesServer(t *testing.T) {
	t.Parallel()

	for _, leaveFailure := range []bool{false, true} {
		name := "connection failure"
		if leaveFailure {
			name = "leave failure"
		}

		t.Run(name, func(t *testing.T) {
			t.Parallel()

			transport := &membershipCloudTransport{address: "192.0.2.1"}

			provisioner := newClientErrProvisioner(t).
				WithTalosConfigsForTest(loadConfigs(t)).
				WithTalosOptions(v1alpha1.OptionsTalos{ISO: v1alpha1.DefaultTalosISO})
			if leaveFailure {
				provisioner.WithEtcdClientFactoryForTest(
					func(context.Context, string) (talosprovisioner.EtcdMembershipClientForTest, error) {
						return &membershipClient{leaveErr: errMembershipUnavailable}, nil
					},
				)
			}

			server := &hcloud.Server{ID: 1, Name: "scale-cluster-control-plane-1"}
			server.PublicNet.IPv4.IP = net.ParseIP(transport.address)
			clientset := fake.NewClientset(&corev1.Node{
				Name: server.Name, UID: "original-node",
				Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
					{Type: corev1.NodeInternalIP, Address: transport.address},
				}},
			})

			err := provisioner.RollingReplaceSingleNodeForTest(
				t.Context(), clientset, newMembershipCloud(transport), "scale-cluster",
				talosprovisioner.RoleControlPlane, server,
			)

			require.Error(t, err)
			assert.Empty(t, transport.writes, "failed cleanup must prevent server replacement")

			for _, action := range clientset.Actions() {
				assert.NotEqual(
					t,
					"delete",
					action.GetVerb(),
					"must preserve the Kubernetes node object",
				)
			}

			assertOriginalNodeRemainsCordoned(t, clientset, server.Name)

			if leaveFailure {
				assert.ErrorIs(t, err, errMembershipUnavailable)
			}
		})
	}
}

func assertOriginalNodeRemainsCordoned(t *testing.T, clientset *fake.Clientset, name string) {
	t.Helper()

	node, err := clientset.CoreV1().Nodes().Get(t.Context(), name, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, "original-node", string(node.UID))
	assert.True(t, node.Spec.Unschedulable,
		"uncertain membership must not automatically uncordon the node")
}

const (
	testTypeCX22                 = "cx22"
	testTypeCX23                 = "cx23"
	testTypeCX33                 = "cx33"
	testRollingServerType        = "cpx41"
	testRollingNodeCP0           = "cp-0"
	testRollingNodeCP1           = "cp-1"
	testFieldHetznerCPServerType = "provider.hetzner.controlPlaneServerType"
)

// TestRolesFromRollingChanges verifies that the rolling-change field names map
// independently to control-plane and worker replacement requests.
func TestRolesFromRollingChanges(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name       string
		fields     []string
		wantCP     bool
		wantWorker bool
	}{
		{name: "no fields", fields: nil, wantCP: false, wantWorker: false},
		{
			name:   "control plane only",
			fields: []string{testFieldHetznerCPServerType},
			wantCP: true,
		},
		{
			name:       "worker only",
			fields:     []string{"provider.hetzner.workerServerType"},
			wantWorker: true,
		},
		{
			name: "both",
			fields: []string{
				testFieldHetznerCPServerType,
				"provider.hetzner.workerServerType",
			},
			wantCP:     true,
			wantWorker: true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			changes := make([]clusterupdate.Change, 0, len(testCase.fields))
			for _, field := range testCase.fields {
				changes = append(changes, clusterupdate.Change{Field: field})
			}

			gotCP, gotWorker := talosprovisioner.RolesFromRollingChangesForTest(changes)
			assert.Equal(t, testCase.wantCP, gotCP)
			assert.Equal(t, testCase.wantWorker, gotWorker)
		})
	}
}

// TestServersNeedingReplacement verifies that matching servers are retained,
// while wrong or unknown server types are selected and nil entries are ignored.
func TestServersNeedingReplacement(t *testing.T) {
	t.Parallel()

	server := func(name, serverType string) *hcloud.Server {
		srv := &hcloud.Server{Name: name}
		if serverType != "" {
			srv.ServerType = &hcloud.ServerType{Name: serverType}
		}

		return srv
	}

	servers := []*hcloud.Server{
		server(testRollingNodeCP1, testTypeCX23),
		server("cp-2", testRollingServerType),
		server("cp-3", ""),
		nil,
	}

	out := talosprovisioner.ServersNeedingReplacementForTest(servers, testRollingServerType)

	// cp-1 (wrong type), cp-3 (unknown type) need replacement; cp-2 matches; nil skipped.
	names := make([]string, 0, len(out))
	for _, srv := range out {
		names = append(names, srv.Name)
	}

	assert.ElementsMatch(t, []string{testRollingNodeCP1, "cp-3"}, names)
}

// TestServersNeedingReplacement_CaseInsensitive verifies that provider type
// names differing only by case do not trigger destructive replacement.
func TestServersNeedingReplacement_CaseInsensitive(t *testing.T) {
	t.Parallel()

	servers := []*hcloud.Server{
		{Name: testRollingNodeCP1, ServerType: &hcloud.ServerType{Name: "CPX41"}},
	}

	out := talosprovisioner.ServersNeedingReplacementForTest(servers, testRollingServerType)
	assert.Empty(t, out, "matching type (case-insensitive) should not need replacement")
}

// TestAppendServerTypeChange verifies that server-type drift enters the
// requested update category and that unchanged or unknown baselines are skipped.
func TestAppendServerTypeChange(t *testing.T) { //nolint:funlen // table-driven tests
	t.Parallel()

	tests := []struct {
		name         string
		role         string
		current      string
		desired      string
		category     clusterupdate.ChangeCategory
		blocker      string
		wantRolling  int
		wantRecreate int
		wantRescale  int
		wantReason   string
	}{
		{
			name:        "rolling control plane",
			role:        talosprovisioner.RoleControlPlane,
			current:     testTypeCX23,
			desired:     testRollingServerType,
			category:    clusterupdate.ChangeCategoryRollingRecreate,
			wantRolling: 1,
		},
		{
			name:        "in-place rescale control plane",
			role:        talosprovisioner.RoleControlPlane,
			current:     testTypeCX23,
			desired:     testRollingServerType,
			category:    clusterupdate.ChangeCategoryInPlaceRescale,
			wantRescale: 1,
			wantReason:  "resized in place",
		},
		{
			name:        "rolling worker names why it is not rescaled",
			role:        talosprovisioner.RoleWorker,
			current:     testTypeCX23,
			desired:     testRollingServerType,
			category:    clusterupdate.ChangeCategoryRollingRecreate,
			blocker:     "worker-1: the CPU architecture changes",
			wantRolling: 1,
			wantReason:  "not resized in place: worker-1: the CPU architecture changes",
		},
		{
			name:         "recreate below quorum",
			role:         talosprovisioner.RoleControlPlane,
			current:      testTypeCX23,
			desired:      testRollingServerType,
			category:     clusterupdate.ChangeCategoryRecreateRequired,
			wantRecreate: 1,
		},
		{
			name:     "in-place worker no existing nodes is dropped",
			role:     talosprovisioner.RoleWorker,
			current:  testTypeCX23,
			desired:  testRollingServerType,
			category: clusterupdate.ChangeCategoryInPlace,
		},
		{
			name:     "no change when types match",
			role:     talosprovisioner.RoleWorker,
			current:  testTypeCX23,
			desired:  testTypeCX23,
			category: clusterupdate.ChangeCategoryRollingRecreate,
		},
		{
			name:     "no change when current unknown",
			role:     talosprovisioner.RoleWorker,
			current:  "",
			desired:  testRollingServerType,
			category: clusterupdate.ChangeCategoryRollingRecreate,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			diff := clusterupdate.NewEmptyUpdateResult()
			talosprovisioner.AppendServerTypeChangeForTest(
				diff, testCase.role, testCase.current, testCase.desired, testCase.category,
				testCase.blocker,
			)

			assert.Len(t, diff.RollingRecreate, testCase.wantRolling)
			assert.Len(t, diff.RecreateRequired, testCase.wantRecreate)
			assert.Len(t, diff.InPlaceRescale, testCase.wantRescale)

			if testCase.wantReason != "" {
				require.Len(t, diff.AllChanges(), 1)
				assert.Contains(t, diff.AllChanges()[0].Reason, testCase.wantReason)
			}
		})
	}
}

// TestCountServerNodesByRole verifies that only recognized control-plane and
// worker nodes contribute to the quorum and scaling counts.
func TestCountServerNodesByRole(t *testing.T) {
	t.Parallel()

	nodes := []provider.NodeInfo{
		{Name: testRollingNodeCP0, Role: talosprovisioner.RoleControlPlane},
		{Name: testRollingNodeCP1, Role: talosprovisioner.RoleControlPlane},
		{Name: "cp-2", Role: talosprovisioner.RoleControlPlane},
		{Name: "worker-0", Role: talosprovisioner.RoleWorker},
		{Name: "unknown-0", Role: "unknown"},
	}

	cp, worker := talosprovisioner.CountServerNodesByRoleForTest(nodes)
	assert.Equal(t, 3, cp)
	assert.Equal(t, 1, worker)

	cpEmpty, workerEmpty := talosprovisioner.CountServerNodesByRoleForTest(nil)
	assert.Equal(t, 0, cpEmpty)
	assert.Equal(t, 0, workerEmpty)
}

// TestApplyRollingRecreateChanges_NoOp verifies that an empty diff or a
// non-Hetzner provisioner cannot start replacement work.
func TestApplyRollingRecreateChanges_NoOp(t *testing.T) {
	t.Parallel()

	t.Run("no rolling changes is a no-op", func(t *testing.T) {
		t.Parallel()

		provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

		err := provisioner.ApplyServerTypeChangesForTest(
			context.Background(), "demo", clusterupdate.NewEmptyUpdateResult(),
		)
		require.NoError(t, err)
	})

	t.Run("rolling changes without a Hetzner provider is a no-op", func(t *testing.T) {
		t.Parallel()

		provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)

		result := clusterupdate.NewEmptyUpdateResult()
		result.RollingRecreate = append(result.RollingRecreate, clusterupdate.Change{
			Field: "provider.hetzner.controlPlaneServerType",
		})

		err := provisioner.ApplyServerTypeChangesForTest(context.Background(), "demo", result)
		require.NoError(t, err)
	})
}

// TestApplyRollingRecreateChanges_BlocksAbsentFloatingIP verifies that endpoint
// enablement or drift is reconciled in a separate update before any destructive
// control-plane replacement begins.
func TestApplyRollingRecreateChanges_BlocksAbsentFloatingIP(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{FloatingIPEnabled: true}).
		WithInfraProvider(newFipUpdateProvider("http://127.0.0.1")).
		WithLogWriter(io.Discard)

	result := clusterupdate.NewEmptyUpdateResult()
	result.RollingRecreate = append(result.RollingRecreate, clusterupdate.Change{
		Field: testFieldHetznerCPServerType,
	})
	result.InPlaceChanges = append(result.InPlaceChanges, clusterupdate.Change{
		Field: floatingIPEnabledField,
	})

	err := provisioner.ApplyServerTypeChangesForTest(t.Context(), "fip-cluster", result)
	require.ErrorIs(t, err, talosprovisioner.ErrFloatingIPReconcileBeforeControlPlaneRoll)
}

// TestValidateUpdatePlan_BlocksFloatingIPReconcileBeforeMutation verifies the
// incompatible endpoint-repair/control-plane-roll combination is rejected by
// the first apply step, before endpoint reconciliation can mutate cloud state.
func TestValidateUpdatePlan_BlocksFloatingIPReconcileBeforeMutation(t *testing.T) {
	t.Parallel()

	provisioner := talosprovisioner.NewProvisioner(nil, nil).WithLogWriter(io.Discard)
	result := clusterupdate.NewEmptyUpdateResult()
	result.RollingRecreate = append(result.RollingRecreate, clusterupdate.Change{
		Field: testFieldHetznerCPServerType,
	})
	result.InPlaceChanges = append(result.InPlaceChanges, clusterupdate.Change{
		Field: floatingIPEnabledField,
	})

	err := provisioner.ValidateUpdatePlanForTest(result)

	require.ErrorIs(t, err, talosprovisioner.ErrFloatingIPReconcileBeforeControlPlaneRoll)
	assert.Equal(t, "validate update plan", provisioner.UpdateApplyStepNamesForTest()[0])
}

// TestReattachFloatingIPAfterControlPlaneReplacement_Unassigned verifies that
// deleting the control plane that owned the endpoint cannot leave its floating
// IP detached from the replacement server during a rolling recreate.
func TestReattachFloatingIPAfterControlPlaneReplacement_Unassigned(t *testing.T) {
	t.Parallel()

	var assignCalls atomic.Int32

	server := floatingIPEndpointTestServer(t, &assignCalls)

	provisioner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			FloatingIPEnabled:  true,
			FloatingIPLocation: "fsn1",
		}).
		WithLogWriter(io.Discard)

	err := provisioner.ReattachFloatingIPAfterControlPlaneReplacementForTest(
		t.Context(),
		newFipUpdateProvider(server.URL),
		"fip-cluster",
		&hcloud.Server{ID: 11, Name: "fip-cluster-cp-0"},
		&hcloud.Server{ID: 12, Name: "fip-cluster-cp-0"},
		0,
	)
	require.NoError(t, err)
	assert.Equal(t, int32(1), assignCalls.Load())
}

// TestReattachFloatingIPAfterControlPlaneReplacement_DoesNotCreate verifies
// that rolling replacement only preserves an existing endpoint; enablement
// drift remains the later reconciliation step's responsibility.
func TestReattachFloatingIPAfterControlPlaneReplacement_DoesNotCreate(t *testing.T) {
	t.Parallel()

	calls := new(fipUpdateCalls)
	server := fipUpdateTestServer(t, false, calls)

	provisioner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			FloatingIPEnabled:  true,
			FloatingIPLocation: "fsn1",
		}).
		WithLogWriter(io.Discard)

	err := provisioner.ReattachFloatingIPAfterControlPlaneReplacementForTest(
		t.Context(),
		newFipUpdateProvider(server.URL),
		"fip-cluster",
		&hcloud.Server{ID: 11, Name: "fip-cluster-cp-0"},
		&hcloud.Server{ID: 12, Name: "fip-cluster-cp-0"},
		0,
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), calls.create.Load())
	assert.Equal(t, int32(0), calls.assign.Load())
}

// TestReattachFloatingIPAfterControlPlaneReplacement_PreservesSurvivor verifies
// that a surviving control plane which already claimed the endpoint keeps it;
// rolling replacement must not cause a needless second assignment.
func TestReattachFloatingIPAfterControlPlaneReplacement_PreservesSurvivor(t *testing.T) {
	t.Parallel()

	var assignCalls atomic.Int32

	server := httptest.NewServer(http.HandlerFunc(
		func(responseWriter http.ResponseWriter, request *http.Request) {
			responseWriter.Header().Set("Content-Type", "application/json")

			switch request.URL.Path {
			case "/floating_ips":
				ownedBySurvivor := strings.Replace(
					fipUpdateOwnedFloatingIPJSON, `"server":null`, `"server":13`, 1,
				)
				_, _ = responseWriter.Write([]byte(`{"floating_ips":[` + ownedBySurvivor + `]}`))
			case "/floating_ips/7/actions/assign":
				assignCalls.Add(1)
				fipUpdateAssignActionResponse(responseWriter)
			default:
				http.NotFound(responseWriter, request)
			}
		},
	))
	t.Cleanup(server.Close)

	provisioner := talosprovisioner.NewProvisioner(nil, nil).
		WithHetznerOptions(v1alpha1.OptionsHetzner{
			FloatingIPEnabled:  true,
			FloatingIPLocation: "fsn1",
		}).
		WithLogWriter(io.Discard)

	err := provisioner.ReattachFloatingIPAfterControlPlaneReplacementForTest(
		t.Context(),
		newFipUpdateProvider(server.URL),
		"fip-cluster",
		&hcloud.Server{ID: 11, Name: "fip-cluster-cp-0"},
		&hcloud.Server{ID: 12, Name: "fip-cluster-cp-0"},
		0,
	)
	require.NoError(t, err)
	assert.Equal(t, int32(0), assignCalls.Load())
}

// TestFinishControlPlaneReplacement_WaitsAfterReattachError verifies that a
// failed endpoint operation is retried before the endpoint-dependent Kubernetes
// Ready gate, which must still run after the retry.
func TestFinishControlPlaneReplacement_WaitsAfterReattachError(t *testing.T) {
	t.Parallel()

	events := make([]string, 0, 3)
	attachAttempts := 0

	err := talosprovisioner.FinishControlPlaneReplacementForTest(
		func() error {
			attachAttempts++

			events = append(events, "attach")

			if attachAttempts == 1 {
				return context.DeadlineExceeded
			}

			return nil
		},
		func() error {
			events = append(events, "ready")

			return nil
		},
	)
	require.NoError(t, err)
	assert.Equal(t, []string{"attach", "attach", "ready"}, events)
}

// TestNodeMatchesServer verifies replacement readiness can associate a
// Kubernetes node with its server by case-insensitive name or external address.
func TestNodeMatchesServer(t *testing.T) {
	t.Parallel()

	node := &corev1.Node{}
	node.Name = "ksail-control-plane-4"
	node.Status.Addresses = []corev1.NodeAddress{
		{Type: corev1.NodeInternalIP, Address: "10.0.0.5"},
		{Type: corev1.NodeExternalIP, Address: "203.0.113.7"},
	}

	assert.True(
		t,
		talosprovisioner.NodeMatchesServerForTest(node, "ksail-control-plane-4", "1.2.3.4"),
		"should match by name",
	)
	assert.True(
		t,
		talosprovisioner.NodeMatchesServerForTest(node, "KSAIL-CONTROL-PLANE-4", "1.2.3.4"),
		"name match should be case-insensitive",
	)
	assert.True(t, talosprovisioner.NodeMatchesServerForTest(node, "other", "203.0.113.7"),
		"should match by external IP")
	assert.False(t, talosprovisioner.NodeMatchesServerForTest(node, "other", "9.9.9.9"),
		"should not match unrelated node")
}

// TestNodeIsReady verifies that only an explicit Ready=True node condition
// satisfies the replacement readiness gate.
func TestNodeIsReady(t *testing.T) {
	t.Parallel()

	ready := &corev1.Node{}
	ready.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
	}
	assert.True(t, talosprovisioner.NodeIsReadyForTest(ready))

	notReady := &corev1.Node{}
	notReady.Status.Conditions = []corev1.NodeCondition{
		{Type: corev1.NodeReady, Status: corev1.ConditionFalse},
	}
	assert.False(t, talosprovisioner.NodeIsReadyForTest(notReady))

	assert.False(t, talosprovisioner.NodeIsReadyForTest(&corev1.Node{}),
		"node with no conditions is not ready")
}

func TestReplacementFloatingIPIdentityDriftPreventsReassignment(t *testing.T) {
	t.Parallel()

	for _, exists := range []bool{false, true} {
		t.Run(fmt.Sprintf("exists=%t", exists), func(t *testing.T) {
			t.Parallel()

			calls := &fipUpdateCalls{}
			server := fipUpdateTestServer(t, exists, calls)
			provisioner := talosprovisioner.NewProvisioner(nil, nil).
				WithHetznerOptions(v1alpha1.OptionsHetzner{FloatingIPEnabled: true}).
				WithLogWriter(io.Discard)
			err := provisioner.ReattachFloatingIPAfterControlPlaneReplacementForTest(
				t.Context(), newFipUpdateProvider(server.URL), "fip-cluster",
				&hcloud.Server{ID: 11}, &hcloud.Server{ID: 12}, 8,
			)
			require.ErrorIs(t, err, talosprovisioner.ErrFloatingIPMissingForControlPlaneConfig)
			assert.Zero(t, calls.assign.Load())
			assert.Zero(t, calls.create.Load())
		})
	}
}
