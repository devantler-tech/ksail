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
}
