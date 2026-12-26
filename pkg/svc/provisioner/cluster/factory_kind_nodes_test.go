package clusterprovisioner_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// TestApplyKindNodeCounts_KeepsNodeSettings reproduces #9277: the port mappings, mounts and labels
// of the nodes in kind.yaml were replaced by plain nodes. Without keepImage, as for a nested cluster,
// all nodes run the image KSail is tested with.
func TestApplyKindNodeCounts_KeepsNodeSettings(t *testing.T) {
	t.Parallel()

	controlPlane := v1alpha4.Node{
		Image:             "kindest/node:v1.35.0",
		ExtraPortMappings: []v1alpha4.PortMapping{{ContainerPort: 30000, HostPort: 30000}},
	}
	worker := v1alpha4.Node{
		Role:   v1alpha4.WorkerRole,
		Image:  "kindest/node:v1.35.0",
		Labels: map[string]string{"tier": "web"},
	}

	config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{worker, controlPlane}}
	clusterprovisioner.ExportApplyKindNodeCounts(config, 1, 2, false)

	require.Len(t, config.Nodes, 3)
	assert.Equal(t, v1alpha4.ControlPlaneRole, config.Nodes[0].Role, "no role means control plane")
	assert.Equal(t, controlPlane.ExtraPortMappings, config.Nodes[0].ExtraPortMappings)
	assert.Equal(t, worker.Labels, config.Nodes[1].Labels)

	image := kindconfigmanager.DefaultKindNodeImage
	assert.Equal(t, v1alpha4.Node{Role: v1alpha4.WorkerRole, Image: image}, config.Nodes[2])

	for _, node := range config.Nodes {
		assert.Equal(t, image, node.Image)
	}

	clusterprovisioner.ExportApplyKindNodeCounts(config, 1, -1, false)
	require.Len(t, config.Nodes, 1, "a negative number of workers means none")
	assert.Equal(t, controlPlane.ExtraPortMappings, config.Nodes[0].ExtraPortMappings)
}

// TestKindNodeCountLimit checks that a mistyped number of nodes is an error, for either kind of node.
func TestKindNodeCountLimit(t *testing.T) {
	t.Parallel()

	for _, spec := range []v1alpha1.ClusterSpec{
		{Distribution: v1alpha1.DistributionVanilla, ControlPlanes: 1001},
		{Distribution: v1alpha1.DistributionVanilla, Workers: 1001},
	} {
		factory := clusterprovisioner.DefaultFactory{
			DistributionConfig: &clusterprovisioner.DistributionConfig{Kind: &v1alpha4.Cluster{}},
		}

		_, _, err := factory.Create(
			t.Context(), &v1alpha1.Cluster{Spec: v1alpha1.Spec{Cluster: spec}},
		)

		require.ErrorIs(t, err, clusterprovisioner.ErrTooManyKindNodes)
	}
}

// TestKindMounts checks that the mirror mounts "ksail project init" wrote are dropped, so that KSail
// configures those mirrors itself, and that an added node gets the user's mounts it cannot do without.
func TestKindMounts(t *testing.T) {
	t.Parallel()

	scaffolded := v1alpha4.Mount{
		HostPath:      "/home/someone/project/kind/mirrors/docker.io",
		ContainerPath: "/etc/containerd/certs.d/docker.io",
		Readonly:      true,
	}
	own := v1alpha4.Mount{
		HostPath:      "/home/someone/registry",
		ContainerPath: "/etc/containerd/certs.d/registry.example.com",
	}
	issuer := v1alpha4.Mount{
		HostPath: "/home/someone/ca.crt", ContainerPath: v1alpha1.OIDCCAContainerPath,
	}
	data := v1alpha4.Mount{HostPath: "/data", ContainerPath: "/data"}

	config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{
		{Role: v1alpha4.ControlPlaneRole, ExtraMounts: []v1alpha4.Mount{scaffolded, issuer, data}},
		{Role: v1alpha4.WorkerRole, ExtraMounts: []v1alpha4.Mount{scaffolded, own}},
	}}
	clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, "registries/moved-later")
	clusterprovisioner.ExportApplyKindNodeCounts(config, 2, 2, false)

	require.Len(t, config.Nodes, 4)
	assert.Equal(t, []v1alpha4.Mount{issuer, data, own}, config.Nodes[0].ExtraMounts)
	assert.Equal(t, []v1alpha4.Mount{issuer, own}, config.Nodes[1].ExtraMounts)
	assert.Equal(t, []v1alpha4.Mount{own}, config.Nodes[2].ExtraMounts)
	assert.Equal(t, []v1alpha4.Mount{own}, config.Nodes[3].ExtraMounts)
}

// TestKindMirrorMounts_FolderOutsideTheProject checks the forms in which the mirrors folder can be
// set: init writes the resolved path.
func TestKindMirrorMounts_FolderOutsideTheProject(t *testing.T) {
	t.Parallel()

	for _, dir := range []string{
		"../shared/.mirrors", "./shared/.mirrors/", "/home/someone/shared/.mirrors", "../../.mirrors", ".mirrors",
	} {
		config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{{ExtraMounts: []v1alpha4.Mount{{
			HostPath:      "/home/someone/shared/.mirrors/docker.io",
			ContainerPath: "/etc/containerd/certs.d/docker.io",
		}}}}}
		clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, dir)
		assert.Empty(t, config.Nodes[0].ExtraMounts, dir)
	}
}
