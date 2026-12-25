package talosprovisioner_test

import (
	"testing"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	patchedRegistryHost  = "registry.example.com"
	mirroredRegistryHost = "mirrored.example.com"

	// registryAuthBlockPatch signs in to a registry through the v1alpha1 block.
	registryAuthBlockPatch = `machine:
  registries:
    config:
      registry.example.com:
        auth:
          username: robot
          password: first-password
`
	// registryAuthDocumentPatch is the same sign-in as a separate document.
	registryAuthDocumentPatch = `apiVersion: v1alpha1
kind: RegistryAuthConfig
name: registry.example.com
username: robot
password: first-password
`
)

// desiredFor rebuilds the config KSail wants on a node that runs the given config,
// from the given patch files.
func desiredFor(
	t *testing.T,
	running talosconfig.Provider,
	patches ...talosconfigmanager.Patch,
) talosconfig.Provider {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(patches)
	require.NoError(t, err)

	desired, err := talosprovisioner.NewProvisioner(configs, nil).BuildDesiredNodeConfigForTest(
		running, running, talosprovisioner.RoleControlPlane,
	)
	require.NoError(t, err)

	return desired
}

// TestBuildDesiredNodeConfig_RemovesARegistrySignInWithItsPatch covers both ways to
// write a sign-in: when its patch file is gone, the plan must show the removal and
// the applied config must not hold the sign-in.
func TestBuildDesiredNodeConfig_RemovesARegistrySignInWithItsPatch(t *testing.T) {
	t.Parallel()

	for name, patch := range map[string]string{
		"machine.registries block":    registryAuthBlockPatch,
		"RegistryAuthConfig document": registryAuthDocumentPatch,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running := runningFromPatches(t, sysctlPatch(patch))
			require.Contains(t, running.RegistryAuthConfigs(), patchedRegistryHost)

			desired := desiredFor(t, running)
			assert.Empty(t, desired.RegistryAuthConfigs())

			diff, err := talosprovisioner.MachineConfigDiffForTest(running, desired)
			require.NoError(t, err)
			assert.Contains(t, diff, patchedRegistryHost)
			assert.NotContains(t, diff, "first-password")

			assert.Contains(t, running.RegistryAuthConfigs(), patchedRegistryHost,
				"the running config must not be changed")
		})
	}
}

// TestBuildDesiredNodeConfig_KeepsAPatchedRegistrySignIn verifies that a sign-in
// whose patch file is still there causes no drift, and that its current value wins.
func TestBuildDesiredNodeConfig_KeepsAPatchedRegistrySignIn(t *testing.T) {
	t.Parallel()

	running := runningFromPatches(t, sysctlPatch(registryAuthBlockPatch))

	desired := desiredFor(t, running, sysctlPatch(registryAuthBlockPatch))
	diff, err := talosprovisioner.MachineConfigDiffForTest(running, desired)
	require.NoError(t, err)
	assert.Empty(t, diff)

	rotated := desiredFor(t, running, sysctlPatch(`machine:
  registries:
    config:
      registry.example.com:
        auth:
          username: robot
          password: second-password
`))
	require.Contains(t, rotated.RegistryAuthConfigs(), patchedRegistryHost)
	assert.Equal(t, "second-password",
		rotated.RegistryAuthConfigs()[patchedRegistryHost].Password())
}

// TestBuildDesiredNodeConfig_KeepsTheSignInOfAMirror verifies that the sign-in KSail
// injects with a mirror at create stays, while a patched one without a mirror goes.
func TestBuildDesiredNodeConfig_KeepsTheSignInOfAMirror(t *testing.T) {
	t.Parallel()

	runningConfigs, err := talosconfigmanager.NewDefaultConfigsWithPatches(
		[]talosconfigmanager.Patch{sysctlPatch(registryAuthBlockPatch)},
	)
	require.NoError(t, err)

	err = runningConfigs.ApplyMirrorRegistries([]talosconfigmanager.MirrorRegistry{{
		Host:      mirroredRegistryHost,
		Endpoints: []string{"http://mirror:5000"},
		Username:  "mirror-user",
		Password:  "mirror-password",
	}})
	require.NoError(t, err)

	runningBytes, err := runningConfigs.ControlPlane().Bytes()
	require.NoError(t, err)

	running, err := configloader.NewFromBytes(runningBytes)
	require.NoError(t, err)

	desired := desiredFor(t, running)

	assert.Contains(t, desired.RegistryMirrorConfigs(), mirroredRegistryHost)
	require.Contains(t, desired.RegistryAuthConfigs(), mirroredRegistryHost)
	assert.Equal(t, "mirror-password",
		desired.RegistryAuthConfigs()[mirroredRegistryHost].Password())
	assert.NotContains(t, desired.RegistryAuthConfigs(), patchedRegistryHost)
}
