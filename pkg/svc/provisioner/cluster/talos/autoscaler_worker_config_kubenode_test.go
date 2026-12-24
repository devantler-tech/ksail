package talosprovisioner_test

import (
	"strings"
	"testing"

	ksailv1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/types/k8s"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/config/types/runtime"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

// metalClientMode is the runtime mode Talos validates a cloud server's
// configuration under: installed to disk, not in a container.
type metalClientMode struct{}

func (metalClientMode) String() string        { return "metal" }
func (metalClientMode) RequiresInstall() bool { return true }
func (metalClientMode) InContainer() bool     { return false }

const storageWorkerPatch = `machine:
  nodeLabels:
    node.longhorn.io/create-default-disk: "true"
    example.com/kept: "yes"
  kubelet:
    extraArgs:
      node-labels: node.longhorn.io/create-default-disk=true,example.com/role=storage
`

func autoscalerWorkerAt(
	t *testing.T,
	contract *talosconfig.VersionContract,
) talosconfig.Provider {
	t.Helper()

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", contract, []talosconfigmanager.Patch{sysctlPatch(storageWorkerPatch)},
	)
	require.NoError(t, err)

	cfgBytes, err := talosprovisioner.GenerateAutoscalerWorkerConfig(
		configs.Worker(),
		map[string]string{"workload": "gpu"},
		[]corev1.Taint{
			{Key: "dedicated", Value: "gpu", Effect: corev1.TaintEffectNoSchedule},
			{Key: "spot", Effect: corev1.TaintEffectNoExecute},
		},
	)
	require.NoError(t, err)

	loaded, err := configloader.NewFromBytes(cfgBytes)
	require.NoError(t, err)

	return loaded
}

func kubeletConfigDocument(provider talosconfig.Provider) *k8s.KubeletConfigV1Alpha1 {
	for _, document := range provider.Documents() {
		if kubelet, ok := document.(*k8s.KubeletConfigV1Alpha1); ok {
			return kubelet
		}
	}

	return nil
}

// TestGenerateAutoscalerWorkerConfig_KubeNodeConfigLabelsAndTaints guards #8366:
// under the Talos 1.14 contract the pool labels, the autoscaled marker and the
// pool taints belong in the KubeNodeConfig document, because Talos refuses a
// v1alpha1 machine.nodeLabels or machine.nodeTaints next to it. The install wipe
// likewise belongs in the UnattendedInstallConfig document.
func TestGenerateAutoscalerWorkerConfig_KubeNodeConfigLabelsAndTaints(t *testing.T) {
	t.Parallel()

	worker := autoscalerWorkerAt(t, talosconfig.TalosVersion1_14)

	var nodeConfig *k8s.KubeNodeConfigV1Alpha1

	for _, document := range worker.Documents() {
		if node, ok := document.(*k8s.KubeNodeConfigV1Alpha1); ok {
			nodeConfig = node
		}
	}

	require.NotNil(t, nodeConfig, "a Talos 1.14 worker carries a KubeNodeConfig document")

	labels := nodeConfig.Labels()
	assert.Equal(t, "gpu", labels["workload"])
	assert.Equal(t, "true", labels[talosprovisioner.LabelAutoscaled])
	assert.Equal(t, "yes", labels["example.com/kept"])
	assert.NotContains(t, labels, "node.longhorn.io/create-default-disk")

	taints := nodeConfig.Taints()
	assert.Equal(t, "gpu:NoSchedule", taints["dedicated"])
	assert.Equal(t, ":NoExecute", taints["spot"])

	raw := worker.RawV1Alpha1()
	require.NotNil(t, raw)
	require.NotNil(t, raw.MachineConfig)
	//nolint:staticcheck // asserting the legacy fields stay unset under the 1.14 contract
	assert.Nil(t, raw.MachineConfig.MachineNodeLabels)
	//nolint:staticcheck // asserting the legacy fields stay unset under the 1.14 contract
	assert.Nil(t, raw.MachineConfig.MachineNodeTaints)

	//nolint:staticcheck // asserting the legacy install field stays unset under the 1.14 contract
	assert.Nil(t, raw.MachineConfig.MachineInstall)

	var install *talosruntime.UnattendedInstallConfigV1Alpha1

	for _, document := range worker.Documents() {
		if candidate, ok := document.(*talosruntime.UnattendedInstallConfigV1Alpha1); ok {
			install = candidate
		}
	}

	require.NotNil(t, install, "a Talos 1.14 worker carries an UnattendedInstallConfig document")
	assert.True(t, install.VolumeWipe(), "autoscaler nodes wipe the install disk")

	kubelet := kubeletConfigDocument(worker)
	require.NotNil(t, kubelet, "a Talos 1.14 worker carries a KubeletConfig document")
	assert.Equal(t,
		[]string{"example.com/role=storage"},
		kubelet.KubeletArgs.ToMap()["node-labels"],
		"the Longhorn registration label is stripped from the KubeletConfig arguments",
	)

	_, err := worker.ValidateAsClient(metalClientMode{})
	require.NoError(t, err, "Talos must accept the autoscaler worker configuration")
}

// TestGenerateAutoscalerWorkerConfig_LegacyContractKeepsV1Alpha1Labels pins the
// pre-1.14 shape: no KubeNodeConfig document, labels and taints in v1alpha1.
func TestGenerateAutoscalerWorkerConfig_LegacyContractKeepsV1Alpha1Labels(t *testing.T) {
	t.Parallel()

	worker := autoscalerWorkerAt(t, talosconfig.TalosVersion1_13)

	for _, document := range worker.Documents() {
		_, isNodeConfig := document.(*k8s.KubeNodeConfigV1Alpha1)
		assert.False(t, isNodeConfig, "a Talos 1.13 worker has no KubeNodeConfig document")
	}

	raw := worker.RawV1Alpha1()
	require.NotNil(t, raw)
	//nolint:staticcheck // the legacy fields are the 1.13 contract's node labels and taints
	labels := raw.MachineConfig.MachineNodeLabels
	assert.Equal(t, "gpu", labels["workload"])
	assert.Equal(t, "true", labels[talosprovisioner.LabelAutoscaled])
	assert.NotContains(t, labels, "node.longhorn.io/create-default-disk")
	//nolint:staticcheck // the legacy fields are the 1.13 contract's node labels and taints
	assert.Equal(t, "gpu:NoSchedule", raw.MachineConfig.MachineNodeTaints["dedicated"])

	//nolint:staticcheck // the legacy kubelet arguments of the 1.13 contract
	assert.Equal(t,
		[]string{"example.com/role=storage"},
		raw.MachineConfig.MachineKubelet.KubeletExtraArgs.ToMap()["node-labels"],
	)

	_, err := worker.ValidateAsClient(metalClientMode{})
	require.NoError(t, err)
}

// TestAutoscalerPoolPatchesMigrateToKubeNodeConfig guards a pool patch that sets
// the legacy machine.nodeLabels on a Talos 1.14 worker: it is migrated into the
// KubeNodeConfig document like a shared patch, so the generated worker keeps
// the label and carries no v1alpha1 field Talos would refuse next to that document.
func TestAutoscalerPoolPatchesMigrateToKubeNodeConfig(t *testing.T) {
	t.Parallel()

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, nil,
	)
	require.NoError(t, err)

	pool := ksailv1alpha1.NodePool{
		Name:         autoscalerTestPool,
		TalosPatches: []string{"machine:\n  nodeLabels:\n    example.com/from-pool: \"yes\"\n"},
	}
	prov := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools:   []ksailv1alpha1.NodePool{pool},
		})

	templates, err := prov.BuildAutoscalerPoolConfigsForTest(configs.Bundle())
	require.NoError(t, err)
	require.Len(t, templates, 1)

	worker, err := configloader.NewFromBytes(templates[0].WorkerConfigYAML)
	require.NoError(t, err)

	var nodeConfig *k8s.KubeNodeConfigV1Alpha1

	for _, document := range worker.Documents() {
		if node, ok := document.(*k8s.KubeNodeConfigV1Alpha1); ok {
			nodeConfig = node
		}
	}

	require.NotNil(t, nodeConfig)
	assert.Equal(t, "yes", nodeConfig.Labels()["example.com/from-pool"])
	assert.Equal(t, "true", nodeConfig.Labels()[talosprovisioner.LabelAutoscaled])

	raw := worker.RawV1Alpha1()
	require.NotNil(t, raw)
	require.NotNil(t, raw.MachineConfig)
	//nolint:staticcheck // asserting the legacy field stays unset under the 1.14 contract
	assert.Nil(t, raw.MachineConfig.MachineNodeLabels)

	_, err = worker.ValidateAsClient(metalClientMode{})
	require.NoError(t, err, "Talos must accept the patched autoscaler worker configuration")
}

const legacyWorkerImagePin = "ghcr.io/siderolabs/kubelet:v1.36.4"

func legacyKubeletAutoscalerConfigs(t *testing.T) *talosconfigmanager.Configs {
	t.Helper()

	const removeDocumentAndKeepMount = "apiVersion: v1alpha1\nkind: KubeletConfig\n$patch: delete\n---\n" +
		"machine:\n  kubelet:\n    image: " + legacyWorkerImagePin + "\n" +
		"    extraMounts:\n      - destination: /var/lib/example\n" +
		"        source: /var/lib/example\n        type: bind\n        options: [bind, rw]\n"

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"1.36.4", talosconfig.TalosVersion1_14, []talosconfigmanager.Patch{{
			Path:    "worker-kubelet-layout",
			Scope:   talosconfigmanager.PatchScopeWorker,
			Content: []byte(removeDocumentAndKeepMount),
		}},
	)
	require.NoError(t, err)

	return configs
}

func TestAutoscalerPoolPreservesTalos114LegacyKubelet(t *testing.T) {
	t.Parallel()

	configs := legacyKubeletAutoscalerConfigs(t)

	for _, testCase := range []struct {
		name  string
		patch string
		want  string
	}{
		{
			name:  "legacy-pool-args",
			patch: "machine:\n  kubelet:\n    extraArgs:\n      event-qps: '20'\n",
		},
		{
			name:  "mismatched-image",
			patch: "machine:\n  kubelet:\n    image: ghcr.io/siderolabs/kubelet:v1.37.1\n",
			want:  "preserve the worker's explicit kubelet image pin",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			prov := talosprovisioner.NewProvisioner(configs, nil).
				WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
					NodeAutoscalerEnabled: true,
					AutoscalerNodePools: []ksailv1alpha1.NodePool{{
						Name:         autoscalerTestPool,
						TalosPatches: []string{testCase.patch},
					}},
				})

			templates, err := prov.BuildAutoscalerPoolConfigsForTest(configs.Bundle())
			if testCase.want != "" {
				require.ErrorContains(t, err, testCase.want)

				return
			}

			require.NoError(t, err)
			require.Len(t, templates, 1)

			worker, err := configloader.NewFromBytes(templates[0].WorkerConfigYAML)
			require.NoError(t, err)
			assert.Nil(t, kubeletConfigDocument(worker))
			assert.Equal(t, legacyWorkerImagePin, worker.K8sKubeletConfig().Image())
			assert.Equal(t, []string{"20"}, worker.K8sKubeletConfig().ExtraArgs()["event-qps"])
			mounts := worker.K8sKubeletConfig().ExtraMounts()
			require.Len(t, mounts, 1)
			assert.Equal(t, "/var/lib/example", mounts[0].Destination)

			_, err = worker.ValidateAsClient(metalClientMode{})
			require.NoError(t, err)
		})
	}
}

// TestAutoscalerTemplateDrift_IgnoresSplitDocumentIdentity guards the Talos 1.14
// worker, whose endpoint, accepted Kubernetes CA certificates and cluster ID live
// in the KubeClusterConfig, KubeAPIServerCAConfig and DiscoveryIdentityConfig
// documents: a fresh local bundle and the cluster-synced Secret differ in all
// three, and that must not read as template drift on every run.
func TestAutoscalerTemplateDrift_IgnoresSplitDocumentIdentity(t *testing.T) {
	t.Parallel()

	storedConfigs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, nil,
	)
	require.NoError(t, err)

	desiredConfigs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, nil,
	)
	require.NoError(t, err)

	storedYAML, err := talosprovisioner.GenerateAutoscalerWorkerConfig(
		storedConfigs.Worker(), nil, nil,
	)
	require.NoError(t, err)

	desiredYAML, err := talosprovisioner.GenerateAutoscalerWorkerConfig(
		desiredConfigs.Worker(), nil, nil,
	)
	require.NoError(t, err)

	syncedYAML := strings.Replace(
		string(storedYAML),
		"endpoint: https://10.5.0.2:6443",
		"endpoint: https://203.0.113.10:6443",
		1,
	)
	require.NotEqual(t, string(storedYAML), syncedYAML, "the stored endpoint must differ")

	stored, err := configloader.NewFromBytes([]byte(syncedYAML))
	require.NoError(t, err)
	require.True(t, hasKubeDocuments(stored), "the worker must use the 1.14 documents")

	changes, err := talosprovisioner.AutoscalerTemplateDriftForTest(
		autoscalerSecretFor(t, "1", singlePoolConfig([]byte(syncedYAML))),
		singlePoolConfig(desiredYAML),
	)
	require.NoError(t, err)
	assert.Empty(t, changes, "split-document endpoint and identity must not read as drift")
}

func hasKubeDocuments(provider talosconfig.Provider) bool {
	var hasCluster, hasCA bool

	for _, document := range provider.Documents() {
		switch document.(type) {
		case *k8s.KubeClusterConfigV1Alpha1:
			hasCluster = true
		case *k8s.KubeAPIServerCAConfigV1Alpha1:
			hasCA = true
		}
	}

	return hasCluster && hasCA
}

// TestAutoscalerPoolPatchNamesUnsupportedKubeletField guards the autoscaler path's error: a Talos
// 1.14 pool patch with a kubelet field that has no 1.14 document must say which field, like a
// shared patch does, without printing the value the patch set.
func TestAutoscalerPoolPatchNamesUnsupportedKubeletField(t *testing.T) {
	t.Parallel()

	const suppliedValue = "/fixture-private-mount"

	configs, err := talosconfigmanager.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, nil,
	)
	require.NoError(t, err)

	prov := talosprovisioner.NewProvisioner(configs, nil).
		WithHetznerOptions(ksailv1alpha1.OptionsHetzner{
			NodeAutoscalerEnabled: true,
			AutoscalerNodePools: []ksailv1alpha1.NodePool{{
				Name: autoscalerTestPool,
				TalosPatches: []string{
					"machine:\n  kubelet:\n    extraMounts:\n      - destination: " + suppliedValue + "\n",
				},
			}},
		})

	_, err = prov.BuildAutoscalerPoolConfigsForTest(configs.Bundle())
	require.ErrorIs(t, err, talosconfigmanager.ErrLegacyKubeletFieldUnsupported)
	require.ErrorContains(t, err, "migrating pool machine config patch 1")
	require.ErrorContains(t, err, "machine.kubelet.extraMounts")
	require.NotContains(t, err.Error(), suppliedValue)
}
