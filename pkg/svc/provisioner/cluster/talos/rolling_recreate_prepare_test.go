package talosprovisioner_test

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

func TestRollingReplaceSingleNode_PreparationFailurePreservesNode(t *testing.T) {
	t.Parallel()

	for _, role := range []string{talosprovisioner.RoleControlPlane, talosprovisioner.RoleWorker} {
		for _, failure := range []string{
			"missing role config", "missing snapshot version", "missing boot source",
		} {
			t.Run(role+"/"+failure, func(t *testing.T) {
				t.Parallel()
				assertReplacementPreparationFailure(t, role, failure)
			})
		}
	}
}

func TestRollingReplaceSingleNode_UsesImagePreparedBeforeDeletion(t *testing.T) {
	t.Parallel()

	transport := &preparedReplacementTransport{}
	cloudClient := hcloud.NewClient(
		hcloud.WithToken("test-token"), hcloud.WithEndpoint("https://prepare.invalid"),
		hcloud.WithHTTPClient(&http.Client{Transport: transport}),
	)
	provisioner := newClientErrProvisioner(t).
		WithTalosConfigsForTest(loadConfigs(t)).
		WithTalosOptions(v1alpha1.OptionsTalos{SchematicID: "test-schematic", Version: "v1.13.3"}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{Location: "fsn1", ControlPlaneServerType: "cx23"}).
		WithSnapshotManager(hetzner.NewSnapshotManager(cloudClient, io.Discard)).
		WithEtcdClientFactoryForTest(func(
			context.Context, string,
		) (talosprovisioner.EtcdMembershipClientForTest, error) {
			return &membershipClient{}, nil
		})
	server := &hcloud.Server{ID: 1, Name: poolServerOne}
	server.PublicNet.IPv4.IP = net.ParseIP("10.0.1.1")
	harness := newPoolServerHarness(append(threeCopies(),
		guardVolumeObject("attached", "healthy"), guardCopy(poolServerOne))...)

	err := provisioner.RollingReplaceSingleNodeForTest(
		t.Context(), harness.clientset, harness.storage, hetzner.NewProvider(cloudClient),
		"scale-cluster", talosprovisioner.RoleControlPlane, server,
	)

	require.ErrorContains(t, err, "fixture stops after observing prepared image")
	assert.Equal(t, []string{
		"GET /images", "GET /networks", "GET /networks", "DELETE /servers/1",
		"GET /servers", "POST /servers",
	}, transport.events, "image resolution and both inventory reads must precede deletion")
	assert.Equal(t, int64(42), transport.createdImageID)

	reads := 0

	for _, action := range harness.storage.Actions() {
		if action.Matches("list", "volumes") {
			reads++
		}
	}

	assert.Equal(t, 2, reads, "the volume check must run before and after the drain")
}

type replacementStorageCase struct {
	name         string
	copies       []runtime.Object
	failAfter    int
	closedBefore bool
	want         error
}

func TestRollingReplaceSingleNode_StorageFailurePreservesNode(t *testing.T) {
	t.Parallel()

	cases := []replacementStorageCase{
		{
			name: "needed copy", copies: threeCopies()[:2],
			want: talosprovisioner.ErrPoolServerHoldsStorage,
		},
		{
			name: "storage unreadable before draining", copies: threeCopies(), failAfter: 1,
			want: talosprovisioner.ErrPoolServerStorageUnconfirmed,
		},
		{
			name: "storage unreadable after draining", copies: threeCopies(), failAfter: 2,
			want: talosprovisioner.ErrPoolServerStorageUnconfirmed,
		},
		{
			name:   "storage unreadable after draining an already cordoned node",
			copies: threeCopies(), failAfter: 2, closedBefore: true,
			want: talosprovisioner.ErrPoolServerStorageUnconfirmed,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			assertReplacementStorageFailure(t, testCase)
		})
	}
}

func assertReplacementStorageFailure(t *testing.T, testCase replacementStorageCase) {
	t.Helper()

	harness := newReplacementStorageHarness(t, testCase)
	membership := &membershipClient{}
	transport := &membershipCloudTransport{address: "10.0.1.1"}
	provisioner := talosprovisioner.NewProvisioner(nil,
		talosprovisioner.NewOptions().WithDrainTimeout(guardShortWait)).
		WithLogWriter(io.Discard).
		WithTalosConfigsForTest(loadConfigs(t)).
		WithTalosOptions(v1alpha1.OptionsTalos{ISO: v1alpha1.DefaultTalosISO}).
		WithEtcdClientFactoryForTest(func(
			context.Context, string,
		) (talosprovisioner.EtcdMembershipClientForTest, error) {
			return membership, nil
		})
	server := &hcloud.Server{ID: 1, Name: poolServerOne}
	server.PublicNet.IPv4.IP = net.ParseIP(transport.address)

	err := provisioner.RollingReplaceSingleNodeForTest(
		t.Context(), harness.clientset, harness.storage, newMembershipCloud(transport),
		"scale-cluster", talosprovisioner.RoleControlPlane, server,
	)
	require.ErrorIs(t, err, testCase.want)
	assert.Empty(t, membership.calls, "storage failure must precede membership changes")
	assert.Empty(t, transport.writes, "storage failure must prevent server deletion")

	if testCase.failAfter < 2 {
		for _, action := range harness.clientset.Actions() {
			assert.Contains(t, []string{"get", "list"}, action.GetVerb())
		}
	}

	node, err := harness.clientset.CoreV1().
		Nodes().
		Get(t.Context(), poolServerOne, metav1.GetOptions{})
	require.NoError(t, err)
	assert.Equal(t, testCase.closedBefore, node.Spec.Unschedulable)
}

func newReplacementStorageHarness(
	t *testing.T,
	testCase replacementStorageCase,
) *poolServerHarness {
	t.Helper()

	objects := slices.Clone(testCase.copies)
	objects = append(objects, guardVolumeObject("attached", "healthy"), guardCopy(poolServerOne))
	harness := newPoolServerHarness(objects...)

	if testCase.closedBefore {
		nodes := harness.clientset.CoreV1().Nodes()
		node, err := nodes.Get(t.Context(), poolServerOne, metav1.GetOptions{})
		require.NoError(t, err)

		node.Spec.Unschedulable = true
		_, err = nodes.Update(t.Context(), node, metav1.UpdateOptions{})
		require.NoError(t, err)
	}

	harness.clientset.ClearActions()

	reads := 0

	harness.storage.PrependReactor(
		"list",
		"volumes",
		func(k8stesting.Action) (bool, runtime.Object, error) {
			reads++
			if testCase.failAfter > 0 && reads >= testCase.failAfter {
				return true, nil, errStorageUnreadable
			}

			return false, nil, nil
		},
	)

	return harness
}

const rollingStorageNetwork = "scale-cluster" + hetzner.NetworkSuffix

const rollingStorageNetworkJSON = `{"networks":[{
	"id":100,"name":"` + rollingStorageNetwork + `","servers":[1,2,3,4,5]
}]}`

// preparedReplacementTransport permits only the offline provider sequence up
// to the replacement POST, where it rejects creation after recording the image.
type preparedReplacementTransport struct {
	events         []string
	createdImageID int64
	createdName    string
}

func (transport *preparedReplacementTransport) RoundTrip(
	request *http.Request,
) (*http.Response, error) {
	event := request.Method + " " + request.URL.Path
	transport.events = append(transport.events, event)
	statusCode := http.StatusOK

	var response string

	switch event {
	case "GET /images":
		response = `{"images":[{"id":42,"status":"available","type":"snapshot"}]}`
	case "GET /networks":
		response = `{"networks":[]}`
		if request.URL.Query().Get("name") == rollingStorageNetwork {
			response = rollingStorageNetworkJSON
		}
	case "GET /servers":
		response = `{"servers":[]}`
	case "DELETE /servers/1":
		response = `{"action":{"id":1,"status":"success"}}`
	case "POST /servers":
		var payload struct {
			Image int64  `json:"image"`
			Name  string `json:"name"`
		}

		err := json.NewDecoder(request.Body).Decode(&payload)
		if err != nil {
			return nil, fmt.Errorf("decode replacement request: %w", err)
		}

		transport.createdImageID = payload.Image
		transport.createdName = payload.Name
		statusCode = http.StatusForbidden
		response = `{"error":{"code":"forbidden","message":"fixture stops after observing prepared image"}}`
	default:
		statusCode = http.StatusForbidden
		response = `{"error":{"code":"forbidden","message":"unexpected preparation request"}}`
	}

	return &http.Response{
		StatusCode: statusCode, Body: io.NopCloser(strings.NewReader(response)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: request,
	}, nil
}

func assertReplacementPreparationFailure(t *testing.T, role, failure string) {
	t.Helper()

	transport := &membershipCloudTransport{address: "192.0.2.1"}
	membership := &membershipClient{leaveErr: errMembershipUnavailable}
	provisioner := newClientErrProvisioner(t).
		WithSnapshotManager(hetzner.NewSnapshotManager(nil, io.Discard)).
		WithTalosOptions(v1alpha1.OptionsTalos{SchematicID: "test-schematic"}).
		WithEtcdClientFactoryForTest(func(
			context.Context, string,
		) (talosprovisioner.EtcdMembershipClientForTest, error) {
			return membership, nil
		})
	expectedErr := talosprovisioner.ErrNoConfigForRole

	if failure != "missing role config" {
		provisioner.WithTalosConfigsForTest(loadConfigs(t))

		expectedErr = talosprovisioner.ErrSchematicRequiresVersion
	}

	if failure == "missing boot source" {
		provisioner.WithSnapshotManager(nil).WithTalosOptions(v1alpha1.OptionsTalos{})

		expectedErr = hetzner.ErrImageOrISORequired
	}

	server := &hcloud.Server{ID: 1, Name: "scale-cluster-" + role + "-1"}
	server.PublicNet.IPv4.IP = net.ParseIP(transport.address)
	clientset := fake.NewClientset(&corev1.Node{
		Name: server.Name, UID: "original-node",
		Status: corev1.NodeStatus{Addresses: []corev1.NodeAddress{
			{Type: corev1.NodeInternalIP, Address: transport.address},
		}},
	})

	err := provisioner.RollingReplaceSingleNodeForTest(
		t.Context(), clientset, newPoolServerHarness().storage,
		newMembershipCloud(transport), "scale-cluster", role, server,
	)

	require.ErrorIs(t, err, expectedErr)
	assert.Empty(t, clientset.Actions(), "preparation must finish before cordon or drain")
	assert.Empty(t, membership.calls, "preparation must finish before membership mutation")
	assert.Empty(t, transport.writes, "preparation failure must retain the server")
}
