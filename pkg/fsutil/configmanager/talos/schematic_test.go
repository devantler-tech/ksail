package talos_test

import (
	"encoding/hex"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNewSchematic(t *testing.T) {
	t.Parallel()

	t.Run("sorts extensions for deterministic IDs", func(t *testing.T) {
		t.Parallel()
		assertSameID(t,
			[]string{"siderolabs/util-linux-tools", "siderolabs/iscsi-tools"},
			[]string{"siderolabs/iscsi-tools", "siderolabs/util-linux-tools"},
		)
	})
	t.Run("different extensions produce different IDs", func(t *testing.T) {
		t.Parallel()
		assertDifferentIDs(t, []string{"siderolabs/iscsi-tools"}, []string{"siderolabs/gvisor"})
	})
	t.Run("single extension produces a valid hex ID", func(t *testing.T) {
		t.Parallel()
		assertValidHexID(t, []string{"siderolabs/iscsi-tools"})
	})
	t.Run("empty extensions produce a deterministic ID", func(t *testing.T) {
		t.Parallel()
		assertValidHexID(t, nil)
	})
	t.Run("normalizes whitespace in extensions", func(t *testing.T) {
		t.Parallel()
		assertSameID(t, []string{"siderolabs/iscsi-tools"}, []string{"  siderolabs/iscsi-tools  "})
	})
	t.Run("drops empty strings", func(t *testing.T) {
		t.Parallel()
		assertSameID(
			t,
			[]string{"siderolabs/iscsi-tools"},
			[]string{"", "siderolabs/iscsi-tools", ""},
		)
	})
	t.Run("deduplicates extensions", func(t *testing.T) {
		t.Parallel()
		assertSameID(
			t,
			[]string{"siderolabs/iscsi-tools"},
			[]string{"siderolabs/iscsi-tools", "siderolabs/iscsi-tools"},
		)
	})
}

func TestNewSchematicKernelArgs(t *testing.T) {
	t.Parallel()

	exts := []string{"siderolabs/iscsi-tools"}

	t.Run("kernel args change the schematic ID", func(t *testing.T) {
		t.Parallel()
		without := mustID(t, talos.NewSchematic(exts, nil))
		with := mustID(t, talos.NewSchematic(exts, []string{"security=apparmor"}))
		assert.NotEqual(t, without, with)
	})
	t.Run("same kernel args produce the same ID", func(t *testing.T) {
		t.Parallel()
		first := mustID(t, talos.NewSchematic(exts, []string{"security=apparmor"}))
		second := mustID(t, talos.NewSchematic(exts, []string{"security=apparmor"}))
		assert.Equal(t, first, second)
	})
	t.Run("kernel arg order is significant", func(t *testing.T) {
		t.Parallel()
		// Unlike extensions, kernel args are order-preserving (not sorted), so a
		// different declared order is a different schematic.
		forward := mustID(t, talos.NewSchematic(exts, []string{"a=1", "b=2"}))
		reverse := mustID(t, talos.NewSchematic(exts, []string{"b=2", "a=1"}))
		assert.NotEqual(t, forward, reverse)
	})
	t.Run("normalizes whitespace and drops empty kernel args", func(t *testing.T) {
		t.Parallel()
		clean := mustID(t, talos.NewSchematic(exts, []string{"security=apparmor"}))
		messy := mustID(t, talos.NewSchematic(exts, []string{"", "  security=apparmor  ", ""}))
		assert.Equal(t, clean, messy)
	})
	t.Run("kernel-args-only produces a valid hex ID", func(t *testing.T) {
		t.Parallel()
		id := mustID(t, talos.NewSchematic(nil, []string{"security=apparmor"}))
		assert.Len(t, id, 64, "SHA256 hex encoding should be 64 chars")
		_, decodeErr := hex.DecodeString(id)
		assert.NoError(t, decodeErr, "ID should contain only valid hex characters")
	})
}

func mustID(t *testing.T, schematic *talos.Schematic) string {
	t.Helper()

	id, err := schematic.ID()
	require.NoError(t, err)

	return id
}

func assertSameID(t *testing.T, first, second []string) {
	t.Helper()

	id1, err := talos.NewSchematic(first, nil).ID()
	require.NoError(t, err)

	id2, err := talos.NewSchematic(second, nil).ID()
	require.NoError(t, err)

	assert.Equal(t, id1, id2)
}

func assertDifferentIDs(t *testing.T, first, second []string) {
	t.Helper()

	id1, err := talos.NewSchematic(first, nil).ID()
	require.NoError(t, err)

	id2, err := talos.NewSchematic(second, nil).ID()
	require.NoError(t, err)

	assert.NotEqual(t, id1, id2)
}

func assertValidHexID(t *testing.T, extensions []string) {
	t.Helper()

	id, err := talos.NewSchematic(extensions, nil).ID()
	require.NoError(t, err)
	assert.Len(t, id, 64, "SHA256 hex encoding should be 64 chars")
	_, decodeErr := hex.DecodeString(id)
	assert.NoError(t, decodeErr, "ID should contain only valid hex characters")
}

func TestSchematicInstallerImage(t *testing.T) {
	t.Parallel()

	t.Run("Talos 1.13 uses legacy factory installer", func(t *testing.T) {
		t.Parallel()

		image := talos.SchematicInstallerImage("abc123def456", "v1.13.3")
		assert.Equal(t, "factory.talos.dev/installer/abc123def456:v1.13.3", image)
	})

	t.Run("Talos 1.14 uses platform-specific metal installer", func(t *testing.T) {
		t.Parallel()

		image := talos.SchematicInstallerImage("abc123def456", "v1.14.0-alpha.2")
		assert.Equal(t, "factory.talos.dev/metal-installer/abc123def456:v1.14.0-alpha.2", image)
	})
}

func TestConfigsWithExtensions(t *testing.T) {
	t.Parallel()

	t.Run("SchematicID is empty when no extensions", func(t *testing.T) {
		t.Parallel()
		configs := loadWithExtensions(t, nil)
		assert.Empty(t, configs.SchematicID())
		assert.Nil(t, configs.Extensions())
	})
	t.Run("SchematicID is set when extensions configured", func(t *testing.T) {
		t.Parallel()
		configs := loadWithExtensions(
			t,
			[]string{"siderolabs/iscsi-tools", "siderolabs/util-linux-tools"},
		)
		assert.Len(t, configs.SchematicID(), 64)
	})
	t.Run("unpinned installers follow the default Talos release", func(t *testing.T) {
		t.Parallel()
		configs := loadWithExtensions(t, []string{"siderolabs/iscsi-tools"})
		wantImage := talos.SchematicInstallerImage(
			configs.SchematicID(),
			v1alpha1.DefaultHetznerTalosVersion,
		)

		for _, cfg := range []talosconfig.Provider{configs.ControlPlane(), configs.Worker()} {
			assert.Nil(t, cfg.UnattendedInstallConfig())
			assert.Equal(t, wantImage, cfg.Machine().Install().Image())
		}
	})
	t.Run("schematic preserved across WithName", func(t *testing.T) {
		t.Parallel()
		configs := loadWithExtensions(t, []string{"siderolabs/iscsi-tools"})
		renamed, err := configs.WithName("new-name")
		require.NoError(t, err)
		assert.Equal(t, configs.SchematicID(), renamed.SchematicID())
	})
	t.Run("schematic preserved across WithEndpoint", func(t *testing.T) {
		t.Parallel()
		configs := loadWithExtensions(t, []string{"siderolabs/iscsi-tools"})
		updated, err := configs.WithEndpoint("1.2.3.4")
		require.NoError(t, err)
		assert.Equal(t, configs.SchematicID(), updated.SchematicID())
	})
}

func TestTalos14FactoryInstallerPreservesNativeProvisioning(t *testing.T) {
	t.Parallel()

	const nativeOverride = `apiVersion: v1alpha1
kind: UnattendedInstallConfig
installer:
  image: registry.example.com/installer:v1.14.4
provisioning:
  diskSelector:
    match: 'disk.dev_path == "/dev/nvme0n1"'
  wipe: true
`

	extensions := []string{"siderolabs/iscsi-tools"}
	manager := talos.NewConfigManager(t.TempDir(), "talos-14", "1.36.4", "").
		WithVersionContract(talosconfig.TalosVersion1_14).
		WithExtensions(extensions).
		WithAdditionalPatches([]talos.Patch{
			{
				Scope:   talos.PatchScopeControlPlane,
				Content: []byte(nativeOverride),
			},
			{
				Scope:   talos.PatchScopeCluster,
				Content: []byte("machine:\n  install:\n    extraKernelArgs: [apparmor=1]\n"),
			},
		})

	configs, err := manager.Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	wantID := mustID(t, talos.NewSchematic(extensions, []string{"apparmor=1"}))
	assert.Equal(t, wantID, configs.SchematicID())

	wantImage := talos.SchematicInstallerImage(wantID, "v1.14.4")

	for _, cfg := range []talosconfig.Provider{configs.ControlPlane(), configs.Worker()} {
		install := cfg.UnattendedInstallConfig()
		require.NotNil(t, install)
		assert.Equal(t, wantImage, install.InstallerImage())
		//nolint:staticcheck // verifying the absence of the legacy section
		assert.Nil(t, cfg.RawV1Alpha1().MachineConfig.MachineInstall)
	}

	controlPlane := configs.ControlPlane().UnattendedInstallConfig()
	worker := configs.Worker().UnattendedInstallConfig()

	assert.Equal(t, `disk.dev_path == "/dev/nvme0n1"`, controlPlane.VolumeSelector().String())
	assert.Equal(t, `disk.dev_path == "/dev/sda"`, worker.VolumeSelector().String())
	assert.True(t, controlPlane.VolumeWipe())
	assert.False(t, worker.VolumeWipe())

	override, found := configs.InstallImagePatch()
	require.True(t, found)
	assert.Equal(t, "registry.example.com/installer:v1.14.4", override)
}

func TestTalos14FactoryInstallerRetainsVersionOnRegeneration(t *testing.T) {
	t.Parallel()

	pinned, err := talos.NewConfigManager(t.TempDir(), "talos-14", "1.36.4", "").
		WithVersionContract(talosconfig.TalosVersion1_14).
		WithExtensions([]string{"siderolabs/iscsi-tools"}).
		WithInstallerVersion("1.14.6").
		Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	regenerated, err := pinned.WithEndpoint("192.0.2.1")
	require.NoError(t, err)
	assert.Equal(t, pinned.SchematicID(), regenerated.SchematicID())
	assert.Equal(
		t,
		talos.SchematicInstallerImage(pinned.SchematicID(), "v1.14.6"),
		regenerated.Worker().UnattendedInstallConfig().InstallerImage(),
	)
}

type installerCompatibilityCase struct {
	name            string
	content         string
	errorText       string
	withExtensions  bool
	wantLegacy      bool
	wantNoInstaller bool
}

func talos14InstallerCompatibilityCases(installerImage string) []installerCompatibilityCase {
	const deleteNativeInstaller = "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\n$patch: delete\n"

	replaceNativeInstaller := deleteNativeInstaller + "---\nmachine:\n  install:\n    image: " +
		installerImage + "\n    disk: /dev/nvme0n1\n"

	return []installerCompatibilityCase{
		{
			name:    "legacy image moves to native document without extensions",
			content: "machine:\n  install:\n    image: " + installerImage + "\n",
		},
		{
			name:      "ambiguous legacy provisioning must be migrated explicitly",
			content:   "machine:\n  install:\n    disk: /dev/nvme0n1\n    wipe: true\n",
			errorText: "UnattendedInstallConfig.provisioning",
		},
		{
			name:      "kernel arguments may not be discarded",
			content:   "machine:\n  install:\n    extraKernelArgs: [apparmor=1]\n",
			errorText: "UKI kernel command line",
		},
		{
			name:       "legacy install works after deleting the native document",
			content:    replaceNativeInstaller,
			wantLegacy: true,
		},
		{
			name:            "deleting the native document leaves installation unset without extensions",
			content:         deleteNativeInstaller,
			wantNoInstaller: true,
		},
		{
			name:           "extension image uses the legacy disk after deleting the native document",
			content:        replaceNativeInstaller,
			withExtensions: true,
			wantLegacy:     true,
		},
		{
			name:           "extensions need installer configuration after deleting the native document",
			content:        deleteNativeInstaller,
			withExtensions: true,
			errorText:      "no installer configuration",
		},
	}
}

func TestTalos14InstallerCompatibility(t *testing.T) {
	t.Parallel()

	const (
		installerVersion = "v1.14.4"
		installerImage   = "registry.example.com/installer:" + installerVersion
	)

	for _, test := range talos14InstallerCompatibilityCases(installerImage) {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			manager := talos.NewConfigManager(t.TempDir(), "talos-14", "1.36.4", "").
				WithVersionContract(talosconfig.TalosVersion1_14).
				WithAdditionalPatches([]talos.Patch{{Scope: talos.PatchScopeCluster, Content: []byte(test.content)}})
			if test.withExtensions {
				manager.WithExtensions([]string{"siderolabs/iscsi-tools"}).
					WithInstallerVersion(installerVersion)
			}

			configs, err := manager.Load(configmanager.LoadOptions{})
			if test.errorText != "" {
				require.ErrorContains(t, err, test.errorText)

				return
			}

			require.NoError(t, err)

			cfg := configs.ControlPlane()
			if test.wantNoInstaller {
				assert.Nil(t, cfg.UnattendedInstallConfig())
				//nolint:staticcheck // verifying the absence of the legacy section
				assert.Nil(t, cfg.RawV1Alpha1().MachineConfig.MachineInstall)

				return
			}

			if test.wantLegacy {
				require.Nil(t, cfg.UnattendedInstallConfig())

				wantImage := installerImage
				if test.withExtensions {
					wantImage = talos.SchematicInstallerImage(
						configs.SchematicID(),
						installerVersion,
					)
				}

				assert.Equal(t, wantImage, cfg.Machine().Install().Image())
				assert.Equal(t, "/dev/nvme0n1", cfg.Machine().Install().Disk())

				return
			}

			require.NotNil(t, cfg.UnattendedInstallConfig())
			assert.Equal(t, installerImage, cfg.UnattendedInstallConfig().InstallerImage())
		})
	}
}

func loadWithExtensions(t *testing.T, extensions []string) *talos.Configs {
	t.Helper()

	manager := talos.NewConfigManager("", "ext-test", "1.32.0", "10.5.0.0/24")
	if len(extensions) > 0 {
		manager = manager.WithExtensions(extensions)
	}

	configs, err := manager.Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	return configs
}

func TestConfigsFoldsKernelArgsIntoSchematic(t *testing.T) {
	t.Parallel()

	exts := []string{"siderolabs/iscsi-tools"}

	t.Run("kernel-args patch changes the SchematicID vs extensions-only", func(t *testing.T) {
		t.Parallel()
		base := loadWithExtensions(t, exts)
		folded := loadWithExtensionsAndKernelArgs(t, exts, []string{"security=apparmor"})
		assert.NotEqual(t, base.SchematicID(), folded.SchematicID())
	})
	t.Run("SchematicID matches NewSchematic(extensions, kernelArgs)", func(t *testing.T) {
		t.Parallel()
		folded := loadWithExtensionsAndKernelArgs(t, exts, []string{"security=apparmor"})
		want := mustID(t, talos.NewSchematic(exts, []string{"security=apparmor"}))
		assert.Equal(t, want, folded.SchematicID())
	})
	t.Run(
		"deprecated extraKernelArgs cleared and grubUseUKICmdline pinned true",
		func(t *testing.T) {
			t.Parallel()
			folded := loadWithExtensionsAndKernelArgs(t, exts, []string{"security=apparmor"})

			for _, cfg := range []talosconfig.Provider{folded.ControlPlane(), folded.Worker()} {
				install := cfg.Machine().Install()
				assert.Empty(t, install.ExtraKernelArgs(),
					"install.extraKernelArgs should be folded into the schematic and cleared")
				assert.True(t, install.GrubUseUKICmdline(),
					"grubUseUKICmdline must be true so the UKI-embedded folded args apply")
			}
		},
	)
	t.Run("pins grubUseUKICmdline true even when a patch set it false", func(t *testing.T) {
		t.Parallel()
		// Mirrors platform's pre-fold stopgap (extraKernelArgs + grubUseUKICmdline:false).
		// After folding into the UKI cmdline, false would silently drop the args, so KSail
		// must flip it to true — this is what makes the migration safe with no platform change.
		folded := loadWithExtensionsAndPatch(t, exts,
			"machine:\n  install:\n    extraKernelArgs:\n      - security=apparmor\n"+
				"    grubUseUKICmdline: false\n")

		for _, cfg := range []talosconfig.Provider{folded.ControlPlane(), folded.Worker()} {
			install := cfg.Machine().Install()
			assert.Empty(t, install.ExtraKernelArgs())
			assert.True(t, install.GrubUseUKICmdline(),
				"grubUseUKICmdline:false from the patch must be overridden to true after folding")
		}
	})
	t.Run("not folded without extensions (Docker/container-mode safe)", func(t *testing.T) {
		t.Parallel()
		// No extensions => no factory installer => kernel args are left untouched on
		// the config rather than baked into (and cleared for) a schematic that would
		// never be pulled by a container-mode cluster.
		configs := loadWithExtensionsAndKernelArgs(t, nil, []string{"security=apparmor"})
		assert.Empty(t, configs.SchematicID())
		assert.Equal(t, []string{"security=apparmor"},
			configs.ControlPlane().Machine().Install().ExtraKernelArgs())
	})
}

func loadWithExtensionsAndKernelArgs(t *testing.T, extensions, kernelArgs []string) *talos.Configs {
	t.Helper()

	if len(kernelArgs) == 0 {
		return loadWithExtensionsAndPatch(t, extensions, "")
	}

	var content strings.Builder

	content.WriteString("machine:\n  install:\n    extraKernelArgs:\n")

	for _, arg := range kernelArgs {
		content.WriteString("      - " + arg + "\n")
	}

	return loadWithExtensionsAndPatch(t, extensions, content.String())
}

func loadWithExtensionsAndPatch(
	t *testing.T,
	extensions []string,
	patchYAML string,
) *talos.Configs {
	t.Helper()

	manager := talos.NewConfigManager("", "ext-test", "1.32.0", "10.5.0.0/24")
	if len(extensions) > 0 {
		manager = manager.WithExtensions(extensions)
	}

	if patchYAML != "" {
		manager = manager.WithAdditionalPatches([]talos.Patch{{
			Path:    "extra-kernel-args",
			Scope:   talos.PatchScopeCluster,
			Content: []byte(patchYAML),
		}})
	}

	configs, err := manager.Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	return configs
}
