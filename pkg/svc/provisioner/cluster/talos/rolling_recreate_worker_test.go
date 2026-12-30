package talosprovisioner_test

import (
	"io"
	"net"
	"net/http"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// replaceWorker replaces the first pool server as a worker and returns what the fake Hetzner
// saw. Creating the new server always fails there.
func replaceWorker(
	t *testing.T, harness *poolServerHarness,
) (*preparedReplacementTransport, error) {
	t.Helper()

	transport := &preparedReplacementTransport{}
	cloudClient := hcloud.NewClient(
		hcloud.WithToken("test-token"), hcloud.WithEndpoint("https://prepare.invalid"),
		hcloud.WithHTTPClient(&http.Client{Transport: transport}),
	)
	provisioner := newClientErrProvisioner(t).
		WithTalosConfigsForTest(loadConfigs(t)).
		WithTalosOptions(v1alpha1.OptionsTalos{SchematicID: "test-schematic", Version: "v1.13.3"}).
		WithHetznerOptions(v1alpha1.OptionsHetzner{Location: "fsn1", WorkerServerType: "cx33"}).
		WithSnapshotManager(hetzner.NewSnapshotManager(cloudClient, io.Discard))
	server := &hcloud.Server{ID: 1, Name: poolServerOne}
	server.PublicNet.IPv4.IP = net.ParseIP("10.0.1.1")

	harness.clientset.ClearActions()

	err := provisioner.RollingReplaceSingleNodeForTest(
		t.Context(), harness.clientset, harness.storage, hetzner.NewProvider(cloudClient),
		"scale-cluster", talosprovisioner.RoleWorker, server,
	)

	return transport, err //nolint:wrapcheck // the caller checks the exact error
}

// A worker type that sells out must not cost the cluster a worker.
func TestRollingReplaceSingleNode_WorkerStaysWhenReplacementCannotBeCreated(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(append(threeCopies(),
		guardVolumeObject("attached", "healthy"), guardCopy(poolServerOne))...)
	transport, err := replaceWorker(t, harness)

	require.ErrorContains(t, err, "fixture stops after observing prepared image")
	assert.Equal(t, []string{"GET /images", "GET /servers", "POST /servers"}, transport.events,
		"the new worker must be created before the outgoing one is deleted")
	assert.Equal(t, "scale-cluster-worker-1", transport.createdName)

	for _, action := range harness.clientset.Actions() {
		assert.Contains(t, []string{"get", "list"}, action.GetVerb(),
			"the outgoing worker must stay in service")
	}
}

// Longhorn keeps the record of a deleted server while scheduling is on for it. An empty disk
// under that name is never used.
func TestRollingReplaceSingleNode_WorkerSkipsNamesLonghornStillKnows(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness(
		guardLonghornNode("scale-cluster-worker-1", "gone-1", "False", "False"),
		guardLonghornNode("scale-cluster-worker-2", "gone-2", "False", "False"),
		guardLonghornNode("scale-cluster-worker-4", "disk-4", "True", "True"),
	)
	transport, err := replaceWorker(t, harness)

	require.ErrorContains(t, err, "fixture stops after observing prepared image")
	assert.Equal(t, "scale-cluster-worker-3", transport.createdName)
}

func TestRollingReplaceSingleNode_WorkerNeedsReadableStorageNames(t *testing.T) {
	t.Parallel()

	harness := newPoolServerHarness()
	harness.failStorageList("nodes", errStorageUnreadable)

	transport, err := replaceWorker(t, harness)

	require.ErrorIs(t, err, errStorageUnreadable)
	assert.Equal(t, []string{"GET /images"}, transport.events, "no server may be rented")
}

type outgoingWorkersCase struct {
	name     string
	existing []*hcloud.Server
	desired  string
	ready    map[string]bool
	count    int
	want     []*hcloud.Server
}

func typedWorker(name, serverType string) *hcloud.Server {
	return &hcloud.Server{Name: name, ServerType: &hcloud.ServerType{Name: serverType}}
}

func assertOutgoingWorkers(t *testing.T, testCases []outgoingWorkersCase) {
	t.Helper()

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, testCase.want, talosprovisioner.OutgoingWorkersForTest(
				testCase.existing, testCase.desired, testCase.ready, testCase.count,
			))
		})
	}
}

func TestOutgoingWorkers(t *testing.T) {
	t.Parallel()

	old1, old2 := typedWorker("w-1", "old"), typedWorker("w-2", "old")
	old3 := typedWorker("w-3", "old")
	new4 := typedWorker("w-4", "new")
	allReady := map[string]bool{"w-1": true, "w-2": true, "w-3": true, "w-4": true}

	assertOutgoingWorkers(t, []outgoingWorkersCase{
		{
			name: "one type: the last names go", existing: []*hcloud.Server{old1, old2, old3},
			desired: "old", ready: allReady, count: 2, want: []*hcloud.Server{old3, old2},
		},
		{
			name:     "a stopped replacement: the old type goes",
			existing: []*hcloud.Server{old1, old2, old3, new4},
			desired:  "new", ready: allReady, count: 1, want: []*hcloud.Server{old3},
		},
		{
			name:     "the new worker is not Ready: it goes",
			existing: []*hcloud.Server{old1, old2, old3, new4},
			desired:  "new", ready: map[string]bool{"w-1": true, "w-2": true, "w-3": true},
			count: 1, want: []*hcloud.Server{new4},
		},
		{
			name:     "more than the old ones go: the new type follows",
			existing: []*hcloud.Server{old1, new4},
			desired:  "new", ready: allReady, count: 2, want: []*hcloud.Server{old1, new4},
		},
	})
}

// The names say nothing about health: a replacement can get the lowest free name.
func TestOutgoingWorkersLeavesHealthyOnesInService(t *testing.T) {
	t.Parallel()

	old1, old2 := typedWorker("w-1", "old"), typedWorker("w-2", "old")
	old3 := typedWorker("w-3", "old")
	new1, new4 := typedWorker("w-1", "new"), typedWorker("w-4", "new")

	assertOutgoingWorkers(t, []outgoingWorkersCase{
		{
			// The second replacement got the name of the first worker that left.
			name:     "a later replacement with a lower name is not Ready: it goes, not a healthy one",
			existing: []*hcloud.Server{new1, old2, old3, new4},
			desired:  "new",
			ready:    map[string]bool{"w-2": true, "w-3": true, "w-4": true},
			count:    1,
			want:     []*hcloud.Server{new1},
		},
		{
			name:     "an old and a new worker are not Ready: the failed replacement goes first",
			existing: []*hcloud.Server{new1, old2, old3, new4},
			desired:  "new", ready: map[string]bool{"w-2": true, "w-4": true},
			count: 2, want: []*hcloud.Server{new1, old3},
		},
		{
			name:     "one type: a worker that is not Ready goes before a healthy one",
			existing: []*hcloud.Server{old1, old2, old3},
			desired:  "old", ready: map[string]bool{"w-2": true, "w-3": true},
			count: 1, want: []*hcloud.Server{old1},
		},
	})
}
