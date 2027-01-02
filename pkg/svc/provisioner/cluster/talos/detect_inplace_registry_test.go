package talosprovisioner_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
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
	runningMirrorPatch = `machine:
  registries:
    mirrors:
      mirrored.example.com:
        endpoints:
          - http://mirror:5000
`
	declaredMirrorsPatch = `machine:
  registries:
    mirrors:
      registry.example.com:
        endpoints:
          - https://mirror.example.com
      mirrored.example.com:
        endpoints:
          - https://replacement.example.com
`
)

func registryTestProvisioner(
	t *testing.T,
	patches ...talosconfigmanager.Patch,
) *talosprovisioner.Provisioner {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches(patches)
	require.NoError(t, err)

	return talosprovisioner.NewProvisioner(configs, nil)
}

// desiredFor rebuilds the config KSail wants on a node that runs the given config,
// from the given patch files.
func desiredFor(
	t *testing.T,
	running talosconfig.Provider,
	patches ...talosconfigmanager.Patch,
) talosconfig.Provider {
	t.Helper()

	desired, err := registryTestProvisioner(t, patches...).BuildDesiredNodeConfigForTest(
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
// whose patch file is still there causes no drift.
func TestBuildDesiredNodeConfig_KeepsAPatchedRegistrySignIn(t *testing.T) {
	t.Parallel()

	running := runningFromPatches(t, sysctlPatch(registryAuthBlockPatch))

	desired := desiredFor(t, running, sysctlPatch(registryAuthBlockPatch))
	diff, err := talosprovisioner.MachineConfigDiffForTest(running, desired)
	require.NoError(t, err)
	assert.Empty(t, diff)
}

// TestBuildDesiredNodeConfig_ReportsAChangedRegistrySecret verifies that a sign-in of
// which only a secret changed is used and reported, without printing the secret. The
// redacted diff alone would be empty.
func TestBuildDesiredNodeConfig_ReportsAChangedRegistrySecret(t *testing.T) {
	t.Parallel()

	block := func(auth string) string {
		return "machine:\n  registries:\n    config:\n      registry.example.com:\n" +
			"        auth:\n          " + auth + "\n"
	}

	for name, patch := range map[string]string{
		"password in the block":       registryAuthBlockPatch,
		"auth in the block":           block("auth: first-password"),
		"identity token in the block": block("identityToken: first-password"),
		"password in the document":    registryAuthDocumentPatch,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			running := runningFromPatches(t, sysctlPatch(patch))
			desired := desiredFor(t, running,
				sysctlPatch(strings.ReplaceAll(patch, "first-password", "second-password")))

			signIn := desired.RegistryAuthConfigs()[patchedRegistryHost]
			require.NotNil(t, signIn)
			assert.Contains(t,
				[]string{signIn.Password(), signIn.Auth(), signIn.IdentityToken()},
				"second-password")

			diff, err := talosprovisioner.MachineConfigDiffForTest(running, desired)
			require.NoError(t, err)
			assert.Equal(t,
				"registry sign-in for registry.example.com changed (values not shown)\n", diff)
		})
	}
}

// TestBuildDesiredNodeConfig_HetznerKeepsNewMirror verifies that a new mirror and
// its sign-in reach the desired config while an existing mirror keeps its running
// configuration.
func TestBuildDesiredNodeConfig_HetznerKeepsNewMirror(t *testing.T) {
	t.Parallel()

	runningMirror := sysctlPatch(runningMirrorPatch)

	for name, running := range map[string]talosconfig.Provider{
		"node has the sign-in": runningFromPatches(t, runningMirror,
			sysctlPatch(registryAuthBlockPatch)),
		"node has no sign-in": runningFromPatches(t, runningMirror),
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			runningMirrors := running.RegistryMirrorConfigs()
			require.Contains(t, runningMirrors, mirroredRegistryHost)
			require.NotContains(t, runningMirrors, patchedRegistryHost)

			provisioner := registryTestProvisioner(
				t, sysctlPatch(registryAuthBlockPatch), sysctlPatch(declaredMirrorsPatch),
			).WithHetznerOptions(v1alpha1.OptionsHetzner{})
			desired, err := provisioner.BuildDesiredNodeConfigForTest(
				running, running, talosprovisioner.RoleControlPlane,
			)
			require.NoError(t, err)
			assert.Contains(t, desired.RegistryAuthConfigs(), patchedRegistryHost)

			desiredMirrors := desired.RegistryMirrorConfigs()
			assert.Contains(t, desiredMirrors, patchedRegistryHost)
			assert.Equal(
				t,
				runningMirrors[mirroredRegistryHost],
				desiredMirrors[mirroredRegistryHost],
			)

			diff, err := talosprovisioner.MachineConfigDiffForTest(running, desired)
			require.NoError(t, err)
			assert.Contains(t, diff, patchedRegistryHost)
			assert.Contains(t, diff, "https://mirror.example.com")
			assert.NotContains(t, diff, "https://replacement.example.com")
		})
	}
}

func TestBuildDesiredNodeConfig_DockerKeepsRunningMirrors(t *testing.T) {
	t.Parallel()

	running := runningFromPatches(t, sysctlPatch(runningMirrorPatch))
	runningMirrors := running.RegistryMirrorConfigs()
	require.Contains(t, runningMirrors, mirroredRegistryHost)
	require.NotContains(t, runningMirrors, patchedRegistryHost)

	desired := desiredFor(t, running,
		sysctlPatch(registryAuthBlockPatch), sysctlPatch(declaredMirrorsPatch))

	assert.Contains(t, desired.RegistryAuthConfigs(), patchedRegistryHost)
	assert.Equal(t, runningMirrors, desired.RegistryMirrorConfigs())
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

	patched := desiredFor(t, running,
		sysctlPatch(registryAuthBlockPatch), sysctlPatch(`machine:
  registries:
    config:
      mirrored.example.com:
        auth:
          username: mirror-user
          password: patched-password
`))
	diff, err := talosprovisioner.MachineConfigDiffForTest(running, patched)
	require.NoError(t, err)
	assert.Equal(t,
		"registry sign-in for mirrored.example.com changed (values not shown)\n", diff)
}
