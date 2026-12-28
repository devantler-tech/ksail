package talosprovisioner_test

import (
	"testing"

	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
)

func nodeWithOSImage(name, osImage string) *corev1.Node {
	return &corev1.Node{
		Name:   name,
		Status: corev1.NodeStatus{NodeInfo: corev1.NodeSystemInfo{OSImage: osImage}},
	}
}

func renamedNodeOfPoolA2(osImage string) *corev1.Node {
	node := nodeWithOSImage("renamed", osImage)
	node.Spec.ProviderID = "hcloud://2"

	return node
}

// The Kubernetes upgrade checks every node that has joined, so the lowest Talos version among the
// autoscaler nodes counts. Nodes KSail upgrades itself are read elsewhere.
func TestLowestJoinedTalosVersion(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		nodes []runtime.Object
		want  string
	}{
		{
			name: "lowest autoscaler node counts",
			nodes: []runtime.Object{
				nodeWithOSImage("static-1", "Talos (v1.12.0)"),
				nodeWithOSImage("pool-a-1", "Talos (v1.14.6)"),
				nodeWithOSImage("pool-a-2", "Talos (v1.13.10)"),
			},
			want: "v1.13.10",
		},
		{
			name: "node has another name than its server",
			nodes: []runtime.Object{
				nodeWithOSImage("pool-a-1", "Talos (v1.14.6)"),
				renamedNodeOfPoolA2("Talos (v1.13.10)"),
			},
			want: "v1.13.10",
		},
		{
			name:  "server has not joined",
			nodes: []runtime.Object{nodeWithOSImage("static-1", "Talos (v1.13.10)")},
		},
		{
			name:  "another operating system",
			nodes: []runtime.Object{nodeWithOSImage("pool-a-1", "Ubuntu 24.04.1 LTS")},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got, err := talosprovisioner.LowestJoinedTalosVersionForTest(
				t.Context(),
				fake.NewClientset(testCase.nodes...),
				[]*hcloud.Server{{ID: 1, Name: "pool-a-1"}, {ID: 2, Name: "pool-a-2"}},
			)
			require.NoError(t, err)
			assert.Equal(t, testCase.want, got)
		})
	}
}
