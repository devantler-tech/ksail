package talosprovisioner_test

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/rand/v2"
	"testing"

	ksailv1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/types/block"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAutoscalerPoolPatchesFollowWorkersFromBootstrapToReconcile(t *testing.T) {
	t.Parallel()

	sharedPatch := poolRawVolumePatch("scratch", "8GiB") + "---\n" +
		poolRawVolumePatch("retained", "4GiB") + "---\n" +
		poolEphemeralMaxPatch("-104GiB")
	configs, err := talosconfigmanager.NewDefaultConfigsWithPatches([]talosconfigmanager.Patch{{
		Path:    "workers/storage.yaml",
		Scope:   talosconfigmanager.PatchScopeWorker,
		Content: []byte(sharedPatch),
	}})
	require.NoError(t, err)

	lastPatch := poolRawVolumePatch("scratch", "16GiB") + "---\n" +
		poolRawVolumePatch("additional", "32GiB") + "---\n" +
		poolEphemeralMaxPatch("44GiB")
	pool := ksailv1alpha1.NodePool{
		Name:         autoscalerTestPool,
		TalosPatches: []string{poolRawVolumePatch("scratch", "12GiB"), lastPatch},
	}
	prov := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools:   []ksailv1alpha1.NodePool{pool, {Name: "other-pool"}},
		}).
		WithNodeConfigFetcherForTest(func(context.Context, string) (talosconfig.Provider, error) {
			return configs.Worker(), nil
		})

	_, err = prov.DiffConfig(t.Context(), "", nil, nil)
	require.NoError(t, err)

	templates, err := prov.BuildAutoscalerPoolConfigsForTest(configs.Bundle())
	require.NoError(t, err)
	require.Len(t, templates, 2)

	bootstrap, err := configloader.NewFromBytes(templates[0].WorkerConfigYAML)
	require.NoError(t, err)
	otherPool, err := configloader.NewFromBytes(templates[1].WorkerConfigYAML)
	require.NoError(t, err)

	sharedLayout := map[string]block.Size{
		"scratch":  block.MustSize("8GiB"),
		"retained": block.MustSize("4GiB"),
	}
	poolLayout := map[string]block.Size{
		"scratch":    block.MustSize("16GiB"),
		"retained":   block.MustSize("4GiB"),
		"additional": block.MustSize("32GiB"),
	}
	assertPoolLayout(t, bootstrap, poolLayout, "44GiB")
	assertPoolLayout(t, otherPool, sharedLayout, "-104GiB")
	assertPoolLayout(t, configs.Worker(), sharedLayout, "-104GiB")

	node, err := prov.AutoscalerNodeForTest(autoscalerServer(pool.Name), autoscalerTestNodeIP)
	require.NoError(t, err)
	reconciled, err := prov.FetchAndBuildDesiredNodeConfigForTest(
		t.Context(), node, configs.ControlPlane(),
	)
	require.NoError(t, err)
	assertPoolLayout(t, reconciled, poolLayout, "44GiB")
}

func poolEphemeralMaxPatch(size string) string {
	return "apiVersion: v1alpha1\nkind: VolumeConfig\nname: EPHEMERAL\n" +
		"provisioning:\n  diskSelector:\n    match: system_disk\n  minSize: 40GiB\n  maxSize: " + size + "\n"
}

func assertPoolLayout(
	t *testing.T,
	cfg talosconfig.Provider,
	rawLayout map[string]block.Size,
	maxEphemeral string,
) {
	t.Helper()
	assert.Equal(t, rawLayout, rawVolumeSizes(cfg))

	for _, document := range cfg.Documents() {
		volume, ok := document.(*block.VolumeConfigV1Alpha1)
		if ok && volume.Name() == "EPHEMERAL" {
			assert.Equal(
				t,
				block.MustSize(maxEphemeral),
				volume.ProvisioningSpec.ProvisioningMaxSize,
			)

			return
		}
	}

	t.Fatal("EPHEMERAL configuration missing")
}

func TestInvalidAutoscalerPoolPatchStopsBeforeProvisioning(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigs()
	require.NoError(t, err)

	prov := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools: []ksailv1alpha1.NodePool{{
				Name:         autoscalerTestPool,
				TalosPatches: []string{"machine: ["},
			}},
		})

	_, err = prov.BuildAutoscalerPoolConfigsForTest(configs.Bundle())
	require.ErrorContains(t, err, "parsing pool machine config patch 1")

	var wrapped interface{ Unwrap() []error }
	require.ErrorAs(t, err, &wrapped)
	require.Len(t, wrapped.Unwrap(), 2)
	require.ErrorContains(t, wrapped.Unwrap()[1], "did not find expected node content")
	require.ErrorContains(t, prov.Create(t.Context(), ""), "pool machine config patch 1")

	_, err = prov.DiffConfig(t.Context(), "", nil, nil)
	require.ErrorContains(t, err, "pool machine config patch 1")
	require.ErrorContains(t, prov.UpgradeDistribution(t.Context(), "", "v1.13.12", "v1.13.12"),
		"pool machine config patch 1")
}

func TestInvalidAutoscalerPoolPatchReportsJSONOffset(t *testing.T) {
	t.Parallel()

	prov := provisionerWithPoolPatch(t, `[{"op":`)
	_, err := prov.DiffConfig(t.Context(), "", nil, nil)
	require.ErrorContains(
		t, err, "pool machine config patch 1: invalid Talos machine configuration at byte",
	)

	var syntax *json.SyntaxError
	require.ErrorAs(t, err, &syntax)
}

func TestInvalidAutoscalerPoolPatchRedactsValidationDetails(t *testing.T) {
	t.Parallel()

	const suppliedValue = "fixture private volume"

	prov := provisionerWithPoolPatch(t, poolRawVolumePatch(suppliedValue, "16GiB"))

	_, err := prov.DiffConfig(t.Context(), "", nil, nil)
	require.ErrorContains(t, err, "validating patched pool machine config")
	require.NotContains(t, err.Error(), suppliedValue)

	var wrapped interface{ Unwrap() []error }
	require.ErrorAs(t, err, &wrapped)
	causes := wrapped.Unwrap()
	require.Len(t, causes, 2)
	require.EqualError(t, causes[0], "invalid Talos machine configuration")
	require.ErrorContains(t, causes[1], suppliedValue)
}

func TestDisruptiveAutoscalerPoolPatchStopsBeforeProvisioning(t *testing.T) {
	t.Parallel()

	prov := provisionerWithPoolPatch(t, "machine:\n  features:\n    diskQuotaSupport: false\n")

	require.ErrorContains(t, prov.Create(t.Context(), ""), "machine.features.diskQuotaSupport")

	_, err := prov.DiffConfig(t.Context(), "", nil, nil)
	require.ErrorContains(t, err, "machine.features.diskQuotaSupport")
}

func TestAutoscalerPoolPatchCannotChangeSystemVolumeEncryption(t *testing.T) {
	t.Parallel()

	for _, volume := range []string{"EPHEMERAL", "STATE"} {
		t.Run(volume, func(t *testing.T) {
			t.Parallel()

			patch := "apiVersion: v1alpha1\nkind: VolumeConfig\nname: " + volume + "\n" +
				"encryption:\n  provider: luks2\n  keys:\n    - slot: 0\n      nodeID: {}\n"
			prov := provisionerWithPoolPatch(t, patch)
			want := "VolumeConfig/" + volume + " encryption"

			_, err := prov.DiffConfig(t.Context(), "", nil, nil)
			require.ErrorContains(t, err, want)
			require.ErrorContains(t, prov.Create(t.Context(), ""), want)
			require.ErrorContains(
				t,
				prov.UpgradeDistribution(t.Context(), "", "v1.13.12", "v1.13.12"),
				want,
			)
		})
	}
}

func TestOversizedAutoscalerPoolPatchStopsBeforeProvisioning(t *testing.T) {
	t.Parallel()

	payload := make([]byte, 48_000)
	_, err := rand.NewChaCha8([32]byte{}).Read(payload)
	require.NoError(t, err)

	prov := provisionerWithPoolPatch(t, "machine:\n  files:\n    - path: /etc/ksail-test\n"+
		"      op: create\n      permissions: 0o644\n      content: "+hex.EncodeToString(payload)+"\n")

	require.ErrorIs(t, prov.Create(t.Context(), ""), talosprovisioner.ErrAutoscalerUserDataTooLarge)

	_, err = prov.DiffConfig(t.Context(), "", nil, nil)
	require.ErrorIs(t, err, talosprovisioner.ErrAutoscalerUserDataTooLarge)
}

func provisionerWithPoolPatch(t *testing.T, patch string) *talosprovisioner.Provisioner {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigs()
	require.NoError(t, err)

	return talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools: []ksailv1alpha1.NodePool{{
				Name:         autoscalerTestPool,
				TalosPatches: []string{patch},
			}},
		})
}

func poolRawVolumePatch(name, size string) string {
	return "apiVersion: v1alpha1\nkind: RawVolumeConfig\nname: " + name + "\n" +
		"provisioning:\n  diskSelector:\n    match: system_disk\n  maxSize: " + size + "\n"
}

func rawVolumeSizes(cfg talosconfig.Provider) map[string]block.Size {
	sizes := make(map[string]block.Size)

	for _, document := range cfg.Documents() {
		if raw, ok := document.(*block.RawVolumeConfigV1Alpha1); ok {
			sizes[raw.Name()] = raw.ProvisioningSpec.ProvisioningMaxSize
		}
	}

	return sizes
}

// A cluster on an older Talos can run a Kubernetes version that the Talos release KSail embeds no
// longer supports. Its pool patches must keep working.
func TestAutoscalerPoolPatchKeepsAnOlderPinnedKubernetes(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigs()
	require.NoError(t, err)

	configs, err = configs.WithKubernetesVersion("1.32.0")
	require.NoError(t, err)

	prov := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools: []ksailv1alpha1.NodePool{{
				Name:         autoscalerTestPool,
				TalosPatches: []string{poolRawVolumePatch("scratch", "12GiB")},
			}},
		}).
		WithNodeConfigFetcherForTest(func(context.Context, string) (talosconfig.Provider, error) {
			return configs.Worker(), nil
		})

	_, err = prov.DiffConfig(t.Context(), "", nil, nil)
	require.NoError(t, err)
}

// A server would refuse such an image only after it has been ordered.
func TestAutoscalerPoolPatchWithAnUnusableKubeletImageStopsBeforeProvisioning(t *testing.T) {
	t.Parallel()

	for _, image := range []string{"ghcr.io/siderolabs/kubelet:v1.20.0", "ghcr.io/siderolabs/kubelet:latest"} {
		prov := provisionerWithPoolPatch(t, "machine:\n  kubelet:\n    image: "+image+"\n")

		_, err := prov.DiffConfig(t.Context(), "", nil, nil)
		require.ErrorContains(t, err, "validating patched pool machine config")
	}
}
