package talos_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/compatibility"
	talosconstants "github.com/siderolabs/talos/pkg/machinery/constants"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/mod/semver"
)

// TestDefaultKubernetesVersionRunsOnDefaultTalos fails when only one of the two versions in the
// Dockerfile moves to a release that the other one cannot run with.
func TestDefaultKubernetesVersionRunsOnDefaultTalos(t *testing.T) {
	t.Parallel()

	image, _, _ := strings.Cut(talos.DefaultTalosImage, "@")
	_, tag, found := strings.Cut(image, ":")
	require.True(t, found, "no tag in %s", talos.DefaultTalosImage)

	talosVersion, err := compatibility.ParseTalosVersion(&machine.VersionInfo{Tag: tag})
	require.NoError(t, err)

	kubernetesVersion, err := compatibility.ParseKubernetesVersion(talos.DefaultKubernetesVersion)
	require.NoError(t, err)

	require.NoError(t, kubernetesVersion.SupportedWith(talosVersion))
}

// TestDefaultKubernetesVersionIsNotOlderThanTalosDefault fails when a Talos update leaves new
// clusters behind the version that Talos itself would choose.
func TestDefaultKubernetesVersionIsNotOlderThanTalosDefault(t *testing.T) {
	t.Parallel()

	assert.GreaterOrEqual(t, semver.Compare(
		"v"+talos.DefaultKubernetesVersion, "v"+talosconstants.DefaultKubernetesVersion,
	), 0, "raise the kubelet image in the Dockerfile of this package to v%s or newer",
		talosconstants.DefaultKubernetesVersion)
}
