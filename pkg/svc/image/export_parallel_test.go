package image_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/image"
	dockertypes "github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const (
	slowNodeArchive = "/root/images.tar"
	slowNodeExport  = time.Second
)

// slowNode is a node whose every image export takes slowNodeExport. An export of
// the image named broken fails.
type slowNode struct {
	mutex    sync.Mutex
	broken   string
	archives []string
	removed  []string
	onExport func()
}

func (n *slowNode) client(t *testing.T) *docker.MockAPIClient {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerExecCreate(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			_ context.Context, _ string, opts container.ExecOptions,
		) (container.ExecCreateResponse, error) {
			return container.ExecCreateResponse{ID: strings.Join(opts.Cmd, " ")}, nil
		})
	client.EXPECT().ContainerExecAttach(mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(
			_ context.Context, command string, _ container.ExecStartOptions,
		) (dockertypes.HijackedResponse, error) {
			n.run(command)

			return mockDockerStreamResponse("", ""), nil
		})
	client.EXPECT().ContainerExecInspect(mock.Anything, mock.Anything).
		RunAndReturn(func(_ context.Context, command string) (container.ExecInspect, error) {
			if n.broken != "" && strings.HasSuffix(command, " "+n.broken) {
				return container.ExecInspect{ExitCode: 1}, nil
			}

			return container.ExecInspect{}, nil
		})

	return client
}

func (n *slowNode) run(command string) {
	fields := strings.Fields(command)

	if fields[0] == "rm" {
		n.mutex.Lock()
		defer n.mutex.Unlock()

		n.removed = append(n.removed, fields[len(fields)-1])

		return
	}

	time.Sleep(slowNodeExport)

	if n.onExport != nil {
		n.onExport()
	}

	n.mutex.Lock()
	defer n.mutex.Unlock()

	n.archives = append(n.archives, fields[len(fields)-2])
}

func exportOneByOne(
	ctx context.Context,
	t *testing.T,
	node *slowNode,
	images []string,
) ([]string, []string, time.Duration) {
	t.Helper()

	started := time.Now()
	successful, failed, failures := image.ExportImagesOneByOneForTest(
		image.NewExporter(node.client(t)),
		ctx, kindExporterNodeName, slowNodeArchive, "linux/amd64", images,
	)

	require.Len(t, failures, len(failed))

	return successful, failed, time.Since(started)
}

// Different images are handled a few at a time, each in its own archive, and the
// result keeps the order of the images.
func TestExportOneByOneHandlesDifferentImagesTogether(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		images := []string{
			"docker.io/library/a:v1", "docker.io/library/b:v1", "docker.io/library/c:v1",
			"docker.io/library/d:v1", "docker.io/library/e:v1", "docker.io/library/f:v1",
			"docker.io/library/g:v1", "docker.io/library/h:v1", "docker.io/library/i:v1",
		}
		node := &slowNode{broken: images[2]}

		successful, failed, elapsed := exportOneByOne(t.Context(), t, node, images)

		assert.Equal(t, 3*slowNodeExport, elapsed, "nine images need three rounds of four")
		assert.Equal(t, slices.Concat(images[:2], images[3:]), successful)
		assert.Equal(t, images[2:3], failed)

		slices.Sort(node.archives)
		assert.Len(
			t,
			slices.Compact(node.archives),
			len(images),
			"every image needs its own archive",
		)
		assert.ElementsMatch(t, node.archives, node.removed, "no archive may stay on the node")
	})
}

// Repairing one name of an image removes and pulls references that its other
// names can be using, so names of one repository are never handled together.
func TestExportOneByOneKeepsNamesOfOneRepositoryInOrder(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		images := []string{
			"docker.io/library/a:v1@sha256:abc",
			"a:v1",
			"docker.io/library/a@sha256:abc",
		}

		successful, failed, elapsed := exportOneByOne(t.Context(), t, &slowNode{}, images)

		assert.Equal(t, 3*slowNodeExport, elapsed)
		assert.Equal(t, images, successful)
		assert.Empty(t, failed)
	})
}

// Every removal of an archive has its own time limit, so one for each waiting
// image would keep a cancelled export busy for minutes when Docker is stuck.
func TestExportOneByOneStartsNothingAfterACancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		images := []string{
			"docker.io/library/a:v1", "docker.io/library/b:v1", "docker.io/library/c:v1",
			"docker.io/library/d:v1", "docker.io/library/e:v1", "docker.io/library/f:v1",
		}

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		node := &slowNode{onExport: cancel}

		successful, failed, elapsed := exportOneByOne(ctx, t, node, images)

		assert.Equal(t, slowNodeExport, elapsed)
		assert.Empty(t, successful)
		assert.Equal(t, images, failed)
		assert.NotContains(t, node.removed, slowNodeArchive+".4", "a waiting image must not start")
		assert.NotContains(t, node.removed, slowNodeArchive+".5", "a waiting image must not start")
	})
}
