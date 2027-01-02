package talosprovisioner_test

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// scaleCountCloud is a Hetzner project with a fixed number of servers. It records and refuses
// every write.
type scaleCountCloud struct {
	controlPlanes, workers int
	writes                 []string
}

func (cloud *scaleCountCloud) RoundTrip(request *http.Request) (*http.Response, error) {
	status, body := http.StatusOK, cloud.servers(request.URL.Query().Get("name"))

	if request.Method != http.MethodGet {
		cloud.writes = append(cloud.writes, request.Method+" "+request.URL.Path)
		status = http.StatusForbidden
		body = `{"error":{"code":"forbidden","message":"unexpected write"}}`
	}

	return &http.Response{
		StatusCode: status, Body: io.NopCloser(strings.NewReader(body)),
		Header: http.Header{"Content-Type": []string{"application/json"}}, Request: request,
	}, nil
}

func (cloud *scaleCountCloud) servers(name string) string {
	var servers []string

	add := func(count int, prefix, role string) {
		for number := 1; number <= count; number++ {
			serverName := fmt.Sprintf("scale-cluster-%s-%d", prefix, number)
			if name != "" && name != serverName {
				continue
			}

			servers = append(servers, fmt.Sprintf(
				`{"id":%d,"name":%q,"status":"running","public_net":{"ipv4":{"ip":"192.0.2.1"}},
				"labels":{"ksail.owned":"true","ksail.cluster.name":"scale-cluster","ksail.node.type":%q}}`,
				len(servers)+1, serverName, role,
			))
		}
	}
	add(cloud.controlPlanes, "control-plane", "controlplane")
	add(cloud.workers, "worker", "worker")

	return `{"servers":[` + strings.Join(servers, ",") + `]}`
}

// scale runs the node scaling that was planned for a cluster with the given numbers of nodes.
func (cloud *scaleCountCloud) scale(t *testing.T, planned, wanted [2]int32) error {
	t.Helper()

	provisioner := newClientErrProvisioner(t).
		WithHetznerOptions(v1alpha1.OptionsHetzner{}).
		WithInfraProvider(hetzner.NewProvider(hcloud.NewClient(
			hcloud.WithToken("test-token"),
			hcloud.WithEndpoint("https://scale.invalid"),
			hcloud.WithHTTPClient(&http.Client{Transport: cloud}),
		)))

	err := provisioner.ApplyNodeScalingChangesForTest(
		t.Context(), "scale-cluster",
		&v1alpha1.ClusterSpec{ControlPlanes: planned[0], Workers: planned[1]},
		&v1alpha1.ClusterSpec{ControlPlanes: wanted[0], Workers: wanted[1]},
		clusterupdate.NewEmptyUpdateResult(),
	)
	if err != nil {
		return fmt.Errorf("scale nodes: %w", err)
	}

	return nil
}

// TestScalingRefusesAChangedNodeCount covers two updates at the same time: the first one has
// finished, and the second one still has the plan it made before that.
func TestScalingRefusesAChangedNodeCount(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name            string
		live            [2]int
		planned, wanted [2]int32
		message         string
	}{
		{
			name: "remove a control plane", live: [2]int{4, 0},
			planned: [2]int32{5, 0}, wanted: [2]int32{4, 0},
			message: "the cluster has 4 control-plane node(s), but this update was planned for 5",
		},
		{
			name: "add control planes", live: [2]int{3, 0},
			planned: [2]int32{1, 0}, wanted: [2]int32{3, 0},
			message: "the cluster has 3 control-plane node(s), but this update was planned for 1",
		},
		{
			name: "remove a worker", live: [2]int{1, 2},
			planned: [2]int32{1, 3}, wanted: [2]int32{1, 2},
			message: "the cluster has 2 worker node(s), but this update was planned for 3",
		},
		{
			name: "add a worker", live: [2]int{1, 2},
			planned: [2]int32{1, 1}, wanted: [2]int32{1, 2},
			message: "the cluster has 2 worker node(s), but this update was planned for 1",
		},
		{
			name: "only the workers changed", live: [2]int{5, 2},
			planned: [2]int32{5, 3}, wanted: [2]int32{3, 2},
			message: "the cluster has 2 worker node(s), but this update was planned for 3",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cloud := &scaleCountCloud{controlPlanes: testCase.live[0], workers: testCase.live[1]}

			err := cloud.scale(t, testCase.planned, testCase.wanted)

			require.ErrorIs(t, err, talosprovisioner.ErrNodeCountChanged)
			require.ErrorContains(t, err, testCase.message)
			assert.Empty(t, cloud.writes)
		})
	}
}

// TestScalingContinuesWithThePlannedNodeCount shows that a matching plan reaches the storage
// safety check even when the fixture cannot provide a Kubernetes client.
func TestScalingContinuesWithThePlannedNodeCount(t *testing.T) {
	t.Parallel()

	cloud := &scaleCountCloud{controlPlanes: 5}

	err := cloud.scale(t, [2]int32{5, 0}, [2]int32{4, 0})

	require.ErrorIs(t, err, talosprovisioner.ErrPoolServerStorageUnconfirmed)
	require.NotErrorIs(t, err, talosprovisioner.ErrNodeCountChanged)
	assert.Empty(t, cloud.writes)
}
