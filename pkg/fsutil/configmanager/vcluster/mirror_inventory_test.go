package vcluster_test

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/vcluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/loft-sh/vcluster/pkg/constants"
	"github.com/loft-sh/vcluster/pkg/coredns"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The system tests pull these two images from inside a vCluster. Any that the shared mirror cache
// lacks comes from Docker Hub without a sign-in, which refuses busy runners.
func TestMirrorInventory_HoldsTheImagesAVClusterPulls(t *testing.T) {
	t.Parallel()

	command := exec.CommandContext(
		t.Context(),
		"bash",
		".github/actions/warm-mirror-cache/image-inventory.sh",
		"additional-images",
	)
	command.Dir = filepath.Join("..", "..", "..", "..")

	output, err := command.Output()
	require.NoError(t, err)

	minor := strings.Join(
		strings.Split(strings.TrimPrefix(vcluster.KubernetesVersion(), "v"), ".")[:2], ".",
	)

	dns, found := constants.CoreDNSVersionMap[minor]
	if !found {
		dns = coredns.DefaultImage
	}

	images := strings.Fields(string(output))
	assert.Contains(t, images, "docker.io/"+dns)
	assert.Contains(t, images, "docker.io/library/"+kubernetes.DinDImage)
}
