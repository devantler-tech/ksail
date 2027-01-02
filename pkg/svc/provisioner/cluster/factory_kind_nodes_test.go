package clusterprovisioner_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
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
	clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(
		config,
		"registries/moved-later",
		io.Discard,
	)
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
		clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, dir, io.Discard)
		assert.Empty(t, config.Nodes[0].ExtraMounts, dir)
	}
}

// TestKindMirrorMounts_UserFolderWithTheSameEnding checks that a registry mount from outside the project
// stays when its path only ends like the mirrors folder (#9313).
func TestKindMirrorMounts_UserFolderWithTheSameEnding(t *testing.T) {
	t.Parallel()

	const host = "registry.corp"

	written := registry.GenerateScaffoldedHostsToml(registry.MirrorSpec{
		Host: host, Remote: "https://upstream.example.com",
	})

	for name, testCase := range map[string]struct {
		files map[string]string
		stays bool
	}{
		"own configuration":  {files: map[string]string{"hosts.toml": "server = \"https://a\"\n"}, stays: true},
		"certificate only":   {files: map[string]string{"ca.crt": "a certificate"}, stays: true},
		"extra certificate":  {files: map[string]string{"hosts.toml": written, "ca.crt": "a"}, stays: true},
		"written by init":    {files: map[string]string{"hosts.toml": written}},
		"empty, from Docker": {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			folder := filepath.Join(t.TempDir(), "mirrors", host)
			require.NoError(t, os.MkdirAll(folder, 0o700))

			for file, content := range testCase.files {
				require.NoError(
					t,
					os.WriteFile(filepath.Join(folder, file), []byte(content), 0o600),
				)
			}

			config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{{ExtraMounts: []v1alpha4.Mount{{
				HostPath: folder, ContainerPath: "/etc/containerd/certs.d/" + host,
			}}}}}
			clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, "mirrors", io.Discard)
			assert.Equal(t, testCase.stays, len(config.Nodes[0].ExtraMounts) == 1)
		})
	}
}

// TestKindMirrorMounts_ChangedFileInTheProject checks that a changed file in the project's own mirrors
// folder does not keep the mount: KSail reads the file and configures the mirror itself.
//
//nolint:paralleltest // Changes the working directory.
func TestKindMirrorMounts_ChangedFileInTheProject(t *testing.T) {
	t.Chdir(t.TempDir())

	folder, err := filepath.Abs(filepath.Join("mirrors", "registry.corp"))
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(folder, 0o700))
	require.NoError(t, os.WriteFile(
		filepath.Join(folder, "hosts.toml"), []byte("server = \"https://a\"\n"), 0o600,
	))

	for _, path := range []string{folder, "./mirrors/registry.corp"} {
		config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{{ExtraMounts: []v1alpha4.Mount{{
			HostPath: path, ContainerPath: "/etc/containerd/certs.d/registry.corp",
		}}}}}
		clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, "mirrors", io.Discard)
		assert.Empty(t, config.Nodes[0].ExtraMounts, path)
	}
}

//nolint:paralleltest // Changes the working directory.
func TestKindMirrorMounts_WarnsOncePerDroppedHostPath(t *testing.T) {
	project := t.TempDir()
	t.Chdir(project)

	mirrorMount := func(base, host string) v1alpha4.Mount {
		t.Helper()

		folder := filepath.Join(base, "mirrors", host)
		require.NoError(t, os.MkdirAll(folder, 0o700))
		require.NoError(t, os.WriteFile(
			filepath.Join(folder, "hosts.toml"), []byte("server = \"https://a\"\n"), 0o600,
		))

		return v1alpha4.Mount{HostPath: folder, ContainerPath: "/etc/containerd/certs.d/" + host}
	}

	first := mirrorMount(project, "registry.corp")
	second := mirrorMount(project, "docker.io")
	retained := mirrorMount(t.TempDir(), "registry.corp")
	config := &v1alpha4.Cluster{Nodes: []v1alpha4.Node{
		{Role: v1alpha4.ControlPlaneRole, ExtraMounts: []v1alpha4.Mount{first, second, retained}},
		{Role: v1alpha4.WorkerRole, ExtraMounts: []v1alpha4.Mount{first, retained}},
	}}

	var warnings bytes.Buffer

	clusterprovisioner.ExportRemoveScaffoldedMirrorMounts(config, "mirrors", &warnings)

	for _, node := range config.Nodes {
		assert.Equal(t, []v1alpha4.Mount{retained}, node.ExtraMounts)
	}

	output := warnings.String()
	assert.Len(t, strings.Split(strings.TrimSpace(output), "\n"), 2, "%s", output)

	for _, path := range []string{first.HostPath, second.HostPath} {
		message := fmt.Sprintf(
			"Replacing registry mount %q with KSail-managed registry configuration",
			path,
		)
		assert.Equal(t, 1, strings.Count(output, message), "%s", output)
	}

	assert.NotContains(t, output, retained.HostPath)
}
