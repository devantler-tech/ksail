package talosprovisioner

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func longMachineConfig(t *testing.T, value, cni string) talosconfig.Provider {
	t.Helper()

	var config strings.Builder
	config.WriteString("version: v1alpha1\nmachine:\n  sysctls:\n")

	for index := range 70 {
		fmt.Fprintf(&config, "    net.test.synthetic%03d: %q\n", index, value)
	}

	fmt.Fprintf(&config, "cluster:\n  network:\n    cni:\n      name: %s\n", cni)

	provider, err := configloader.NewFromBytes([]byte(config.String()))
	require.NoError(t, err)

	return provider
}

func TestLongMachineConfigDiffKeepsLateSettingVisible(t *testing.T) {
	t.Parallel()

	running := longMachineConfig(t, "1", "flannel")
	desired := longMachineConfig(t, "2", "none")

	diff, err := machineConfigDiff(running, desired)
	require.NoError(t, err)
	require.Greater(t, strings.Count(diff, "\n"), maxDriftDiffLines)
	require.NotContains(
		t,
		strings.Join(strings.Split(diff, "\n")[:maxDriftDiffLines], "\n"),
		"name: none",
	)

	settings, err := machineConfigChangedSettings(running, desired)
	require.NoError(t, err)
	require.Len(t, settings, 71)
	assert.Contains(t, settings, "cluster.network.cni.name")
	assert.Contains(t, settings, `machine.sysctls["net.test.synthetic069"]`)

	var output bytes.Buffer

	provisioner := NewProvisioner(nil, nil).WithLogWriter(&output)
	provisioner.logMachineConfigDrift(diff, settings)
	assert.Contains(t, output.String(), "more diff lines")
	assert.Contains(t, output.String(), "  - cluster.network.cni.name")
	assert.NotContains(t, output.String(), registryRestartNotice)
}

const registryRestartNotice = "Registry changes may restart containerd " +
	"on Talos 1.14 and newer, one node after the other"

// The printed plan shows no reason column, so the notice has to stand beside the diff.
func TestMachineConfigDriftShowsRegistryRestartNotice(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer

	provisioner := NewProvisioner(nil, nil).WithLogWriter(&output)
	provisioner.logMachineConfigDrift(
		"+  url: https://mirror.example.com\n",
		[]string{`RegistryMirrorConfig["registry.example.com"].endpoints`},
	)
	assert.Contains(t, output.String(), "  ⚠ "+registryRestartNotice+"\n")
}

func TestMachineConfigChangeReason(t *testing.T) {
	t.Parallel()

	const (
		baseReason = "Talos machine config (patches) differs from running worker nodes; " +
			"will be re-applied without reboot"
		registryReason = baseReason + ". " + registryRestartNotice
	)

	t.Run("unrelated settings", func(t *testing.T) {
		t.Parallel()

		settings := []string{"cluster.network.cni.name", "machine.registriesOther"}
		assert.Equal(t, baseReason, machineConfigChangeReason(RoleWorker, settings))
	})

	for _, path := range []string{
		"machine.registries",
		`machine.registries.mirrors["registry.example.com"].endpoints`,
		`RegistryAuthConfig["registry.example.com"].username`,
		`RegistryMirrorConfig["registry.example.com"].endpoints`,
		`RegistryTLSConfig["registry.example.com"].insecureSkipVerify`,
	} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()

			settings := []string{"cluster.network.cni.name", path}
			assert.Equal(t, registryReason, machineConfigChangeReason(RoleWorker, settings))
		})
	}
}

func TestMachineConfigChangeReasonForRegistryPasswordRotation(t *testing.T) {
	t.Parallel()

	const config = `version: v1alpha1
machine:
  registries:
    config:
      registry.example.com:
        auth:
          username: robot
          password: first-password
`

	running, err := configloader.NewFromBytes([]byte(config))
	require.NoError(t, err)

	rotated := strings.Replace(config, "first-password", "second-password", 1)
	desired, err := configloader.NewFromBytes([]byte(rotated))
	require.NoError(t, err)

	settings, err := machineConfigChangedSettings(running, desired)
	require.NoError(t, err)
	require.Equal(t, []string{"machine.registries.config"}, settings)
	assert.Contains(t, machineConfigChangeReason(RoleWorker, settings), registryRestartNotice)
}
