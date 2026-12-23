package image_test

import (
	"bytes"
	"context"
	"io"
	"path/filepath"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/image"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestHostsDirIsWhereTheNodeKeepsItsMirrors(t *testing.T) {
	t.Parallel()

	assert.Equal(t, "/etc/containerd/certs.d",
		image.GetHostsDirForTest(v1alpha1.DistributionVanilla))
	assert.Equal(t, "/var/lib/rancher/k3s/agent/etc/containerd/certs.d",
		image.GetHostsDirForTest(v1alpha1.DistributionK3s))
}

func TestExportRepairsThroughTheMirrorsOfK3s(t *testing.T) {
	t.Parallel()

	const node = "k3d-my-cluster-server-0"

	ctx := context.Background()
	mockClient := docker.NewMockAPIClient(t)

	mockClient.EXPECT().ContainerList(callerOrDetachedContext(ctx), mock.Anything).
		Return([]container.Summary{
			{Names: []string{"/" + node}, Labels: map[string]string{"k3d.role": "server"}},
		}, nil)
	allowAnyExec(ctx, mockClient)

	for _, archive := range [][]byte{corruptOCITar(t), validOCITar(t)} {
		mockClient.EXPECT().CopyFromContainer(ctx, node, "/tmp/ksail-images-export.tar").
			Return(io.NopCloser(bytes.NewReader(wrapInDockerCopyTar(t, archive))),
				container.PathStat{}, nil).Once()
	}

	err := image.NewExporter(mockClient).Export(ctx, "my-cluster", v1alpha1.DistributionK3s,
		v1alpha1.ProviderDocker, image.ExportOptions{
			OutputPath: filepath.Join(t.TempDir(), "images.tar"), Images: []string{"nginx:latest"},
		})
	require.NoError(t, err)

	var repairs []string

	for _, call := range mockClient.Calls {
		if call.Method != "ContainerExecCreate" {
			continue
		}

		options, ok := call.Arguments.Get(2).(container.ExecOptions)
		require.True(t, ok)

		if slices.Contains(options.Cmd, "pull") || slices.Contains(options.Cmd, "fetch") {
			repairs = append(repairs, options.Cmd[3])

			index := slices.Index(options.Cmd, "--hosts-dir")
			require.GreaterOrEqual(t, index, 0)
			assert.Equal(
				t,
				"/var/lib/rancher/k3s/agent/etc/containerd/certs.d",
				options.Cmd[index+1],
			)
		}
	}

	assert.Equal(t, []string{"pull", "fetch"}, repairs)
}
