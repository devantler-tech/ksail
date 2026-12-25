package clusterprovisioner_test

import (
	"testing"

	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/defaults"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// TestApplyKindNodeCounts_KeepsNodeSettings reproduces #9277: the port mappings, mounts and image of
// the nodes in kind.yaml were replaced by plain nodes.
func TestApplyKindNodeCounts_KeepsNodeSettings(t *testing.T) {
	t.Parallel()

	const pinned = "kindest/node:v1.35.0"

	controlPlane := v1alpha4.Node{
		Image:             pinned,
		ExtraPortMappings: []v1alpha4.PortMapping{{ContainerPort: 30000, HostPort: 30000}},
	}
	worker := v1alpha4.Node{
		Role:   v1alpha4.WorkerRole,
		Image:  pinned,
		Labels: map[string]string{"tier": "web"},
	}

	config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{worker, controlPlane}}
	clusterprovisioner.ExportApplyKindNodeCounts(config, 1, 2)

	require.Len(t, config.Nodes, 3)
	assert.Equal(t, v1alpha4.ControlPlaneRole, config.Nodes[0].Role, "no role means control plane")
	assert.Equal(t, controlPlane.ExtraPortMappings, config.Nodes[0].ExtraPortMappings)
	assert.Equal(t, worker, config.Nodes[1])
	assert.Equal(
		t,
		v1alpha4.Node{Role: v1alpha4.WorkerRole, Image: pinned},
		config.Nodes[2],
		"an added node is plain but runs the pinned version",
	)

	clusterprovisioner.ExportApplyKindNodeCounts(config, 1, 0)
	require.Len(t, config.Nodes, 1)
	assert.Equal(t, controlPlane.ExtraPortMappings, config.Nodes[0].ExtraPortMappings)
}

// TestApplyKindNodeCounts_DefaultImage checks that a node without an image of its own, or with the
// one Kind fills in while loading the file, runs the image KSail is tested with.
func TestApplyKindNodeCounts_DefaultImage(t *testing.T) {
	t.Parallel()

	for _, image := range []string{"", defaults.Image} {
		config := &v1alpha4.Cluster{
			Nodes: []v1alpha4.Node{{Role: v1alpha4.ControlPlaneRole, Image: image}},
		}
		clusterprovisioner.ExportApplyKindNodeCounts(config, 2, 0)

		require.Len(t, config.Nodes, 2)

		for _, node := range config.Nodes {
			assert.Equal(t, kindconfigmanager.DefaultKindNodeImage, node.Image)
		}
	}
}
