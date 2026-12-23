package talos_test

import (
	"testing"

	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// installImagePatch builds a cluster-scope strategic-merge patch setting machine.install.image.
func installImagePatch(name, image string) talos.Patch {
	return talos.Patch{
		Path:    "talos/cluster/" + name,
		Scope:   talos.PatchScopeCluster,
		Content: []byte("machine:\n  install:\n    image: " + image + "\n"),
	}
}

// loadWithPatch builds a Talos Configs carrying the given additional patch content (if any).
func loadWithPatch(t *testing.T, content string) *talos.Configs {
	t.Helper()

	manager := talos.NewConfigManager("", "patch-test", "1.32.0", "10.5.0.0/24")
	if content != "" {
		manager = manager.WithAdditionalPatches([]talos.Patch{{
			Path:    "talos/cluster/patch.yaml",
			Scope:   talos.PatchScopeCluster,
			Content: []byte(content),
		}})
	}

	configs, err := manager.Load(configmanager.LoadOptions{})
	require.NoError(t, err)

	return configs
}

func TestConfigsInstallImagePatch(t *testing.T) {
	t.Parallel()

	t.Run("returns image and true for a strategic-merge install-image patch", func(t *testing.T) {
		t.Parallel()

		configs := loadWithPatch(
			t,
			"machine:\n  install:\n    image: factory.talos.dev/installer/deadbeef:v1.13.4\n",
		)

		image, ok := configs.InstallImagePatch()
		assert.True(t, ok)
		assert.Equal(t, "factory.talos.dev/installer/deadbeef:v1.13.4", image)
	})

	t.Run("returns false for a strategic-merge patch without install image", func(t *testing.T) {
		t.Parallel()

		configs := loadWithPatch(t, "machine:\n  network:\n    hostname: node-1\n")

		image, ok := configs.InstallImagePatch()
		assert.False(t, ok)
		assert.Empty(t, image)
	})

	t.Run("returns false when there are no additional patches", func(t *testing.T) {
		t.Parallel()

		configs := loadWithPatch(t, "")

		image, ok := configs.InstallImagePatch()
		assert.False(t, ok)
		assert.Empty(t, image)
	})
}

func TestConfigsInstallImagePatchLastWins(t *testing.T) {
	t.Parallel()

	t.Run("returns the effective (last) image when multiple patches set it", func(t *testing.T) {
		t.Parallel()

		manager := talos.NewConfigManager("", "patch-test", "1.32.0", "10.5.0.0/24").
			WithAdditionalPatches([]talos.Patch{
				installImagePatch(
					"install-image-a.yaml",
					"factory.talos.dev/installer/aaa:v1.13.4",
				),
				installImagePatch(
					"install-image-b.yaml",
					"factory.talos.dev/installer/bbb:v1.13.4",
				),
			})

		configs, err := manager.Load(configmanager.LoadOptions{})
		require.NoError(t, err)

		image, ok := configs.InstallImagePatch()
		assert.True(t, ok)
		assert.Equal(t, "factory.talos.dev/installer/bbb:v1.13.4", image)
	})

	t.Run("a later explicit clear wins (no effective pin)", func(t *testing.T) {
		t.Parallel()

		manager := talos.NewConfigManager("", "patch-test", "1.32.0", "10.5.0.0/24").
			WithAdditionalPatches([]talos.Patch{
				installImagePatch(
					"install-image-a.yaml",
					"factory.talos.dev/installer/aaa:v1.13.4",
				),
				{
					Path:    "talos/cluster/install-image-clear.yaml",
					Scope:   talos.PatchScopeCluster,
					Content: []byte("machine:\n  install:\n    image: \"\"\n"),
				},
			})

		configs, err := manager.Load(configmanager.LoadOptions{})
		require.NoError(t, err)

		image, ok := configs.InstallImagePatch()
		assert.False(t, ok, "an explicit clear leaves no effective pin")
		assert.Empty(t, image)
	})
}

func TestConfigsInstallImagePatchKeepsLegacyImageWhenNativeDocumentIsDeleted(t *testing.T) {
	t.Parallel()

	const (
		legacyImage = "registry.example.com/legacy:v1.14.4"
		nativeImage = "registry.example.com/native:v1.14.4"
	)

	nativeDocument := "apiVersion: v1alpha1\nkind: UnattendedInstallConfig\n"
	deletion := talos.Patch{
		Path:    "talos/cluster/delete-native.yaml",
		Scope:   talos.PatchScopeCluster,
		Content: []byte(nativeDocument + "$patch: delete\n"),
	}
	native := talos.Patch{
		Path:    "talos/cluster/native.yaml",
		Scope:   talos.PatchScopeCluster,
		Content: []byte(nativeDocument + "installer:\n  image: " + nativeImage + "\n"),
	}

	for _, test := range []struct {
		name    string
		patches []talos.Patch
		want    string
	}{
		{
			name:    "legacy image survives the deletion",
			patches: []talos.Patch{installImagePatch("legacy.yaml", legacyImage), native, deletion},
			want:    legacyImage,
		},
		{
			name:    "native image is removed by the deletion",
			patches: []talos.Patch{native, deletion},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			configs, err := talos.NewConfigManager(t.TempDir(), "talos-14", "1.36.4", "").
				WithVersionContract(talosconfig.TalosVersion1_14).
				WithExtensions([]string{"siderolabs/iscsi-tools"}).
				WithAdditionalPatches(test.patches).
				Load(configmanager.LoadOptions{})
			require.NoError(t, err)

			image, ok := configs.InstallImagePatch()
			assert.Equal(t, test.want != "", ok)
			assert.Equal(t, test.want, image)
		})
	}
}
