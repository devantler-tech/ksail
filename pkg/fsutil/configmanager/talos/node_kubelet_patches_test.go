package talos_test

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// containerMode is the Talos validation mode for nodes that run as containers,
// which is how KSail's Docker provider runs them.
type containerMode struct{}

func (containerMode) String() string        { return "container" }
func (containerMode) RequiresInstall() bool { return false }
func (containerMode) InContainer() bool     { return true }

const controlPlaneRoleLabel = "node-role.kubernetes.io/control-plane"

// nodeAndKubeletPatches are the v1alpha1 shapes KSail and its users write:
// the kubelet cert-rotation patch, a cluster-wide node label and annotation,
// and a worker-only taint plus node IP selection.
func nodeAndKubeletPatches() []talos.Patch {
	return []talos.Patch{
		{
			Path:  "kubelet-cert-rotation",
			Scope: talos.PatchScopeCluster,
			Content: []byte("machine:\n  kubelet:\n    extraArgs:\n" +
				"      rotate-server-certificates: \"true\"\n"),
		},
		{
			Path:  "node-metadata",
			Scope: talos.PatchScopeCluster,
			Content: []byte("machine:\n  nodeLabels:\n    example.test/zone: a\n" +
				"  nodeAnnotations:\n    example.test/rack: r1\n"),
		},
		{
			Path:  "worker-taint",
			Scope: talos.PatchScopeWorker,
			Content: []byte(
				"machine:\n  nodeTaints:\n    example.test/dedicated: gpu:NoSchedule\n" +
					"  kubelet:\n    nodeIP:\n      validSubnets: [10.5.0.0/24]\n",
			),
		},
	}
}

// TestNodeAndKubeletPatchesValidateUnderEveryContract renders the default
// bundle with KSail's node and kubelet patches and checks that Talos's own
// validation accepts both roles and that every setting reaches the node.
func TestNodeAndKubeletPatchesValidateUnderEveryContract(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name     string
		contract *talosconfig.VersionContract
	}{
		{name: "Talos 1.15 documents", contract: talosconfig.TalosVersion1_15},
		{name: "Talos 1.14 documents", contract: talosconfig.TalosVersion1_14},
		{name: "Talos 1.12 v1alpha1", contract: talosconfig.TalosVersion1_12},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
				"", testCase.contract, nodeAndKubeletPatches(),
			)
			require.NoError(t, err)

			// Regenerating from the stored patches migrates them again.
			configs, err = configs.WithName("renamed")
			require.NoError(t, err)

			for role, config := range map[string]talosconfig.Provider{
				"control plane": configs.ControlPlane(),
				"worker":        configs.Worker(),
			} {
				_, err := config.ValidateAsClient(containerMode{})
				require.NoError(t, err, role)

				node := config.K8sNodeConfig()
				assert.Equal(t, "a", node.Labels()["example.test/zone"], role)
				assert.Equal(t, "r1", node.Annotations()["example.test/rack"], role)
				assert.Equal(t,
					[]string{"true"},
					config.K8sKubeletConfig().ExtraArgs()["rotate-server-certificates"],
					role,
				)
			}

			controlPlane := configs.ControlPlane().K8sNodeConfig()
			assert.NotContains(t, controlPlane.Taints(), controlPlaneRoleLabel,
				"the default bundle allows scheduling on control planes")
			assert.NotContains(t, controlPlane.Taints(), "example.test/dedicated")

			worker := configs.Worker().K8sNodeConfig()
			assert.Equal(t, "gpu:NoSchedule", worker.Taints()["example.test/dedicated"])
			assert.Equal(t, []string{"10.5.0.0/24"}, worker.NodeIP().ValidSubnets())
		})
	}
}

// TestAllowSchedulingFalseKeepsTheControlPlaneTaint checks that a patch that
// turns scheduling off is honoured under the 1.14 contract.
func TestAllowSchedulingFalseKeepsTheControlPlaneTaint(t *testing.T) {
	t.Parallel()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, []talos.Patch{{
			Path:    "no-control-plane-workloads",
			Scope:   talos.PatchScopeCluster,
			Content: []byte("cluster:\n  allowSchedulingOnControlPlanes: false\n"),
		}},
	)
	require.NoError(t, err)

	_, err = configs.ControlPlane().ValidateAsClient(containerMode{})
	require.NoError(t, err)
	assert.Equal(t, "NoSchedule",
		configs.ControlPlane().K8sNodeConfig().Taints()[controlPlaneRoleLabel])
}

type unsupportedKubeletCase struct {
	name    string
	fields  string
	want    []string
	without []string
}

func unsupportedKubeletCases() []unsupportedKubeletCase {
	const (
		ownDocument = "into its own Talos 1.14 configuration document"
		mounts      = "    extraMounts:\n      - destination: /var/lib/secret-value\n" +
			"        source: /var/lib/secret-value\n        type: bind\n"
		provider  = "    credentialProviderConfig:\n      apiVersion: secret-value\n"
		manifests = "    disableManifestsDirectory: true\n"
	)

	return []unsupportedKubeletCase{
		{
			name:   "removed mounts",
			fields: mounts,
			want: []string{
				"machine.kubelet.extraMounts was removed",
				"Retain kubelet mounts on Talos 1.14",
			},
			without: []string{ownDocument, "move machine.kubelet.extraMounts"},
		},
		{
			name:   "credential provider has a new place",
			fields: provider,
			want: []string{
				"move machine.kubelet.credentialProviderConfig to KubeCredentialProviderConfig.configuration",
			},
			without: []string{ownDocument},
		},
		{
			name:   "any other field keeps the general advice",
			fields: manifests,
			want:   []string{"; move it " + ownDocument},
		},
		{
			name:   "each field gets its own advice",
			fields: provider + manifests + mounts,
			want: []string{
				"to KubeCredentialProviderConfig.configuration",
				"machine.kubelet.extraMounts was removed",
				"move machine.kubelet.disableManifestsDirectory " + ownDocument,
			},
		},
	}
}

// TestUnsupportedKubeletFieldNamesTheField checks that a kubelet field with no
// 1.14 document equivalent fails with advice the user can act on, naming the
// field but never its value.
func TestUnsupportedKubeletFieldNamesTheField(t *testing.T) {
	t.Parallel()

	for _, testCase := range unsupportedKubeletCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
				"", talosconfig.TalosVersion1_14, []talos.Patch{{
					Path:    "kubelet-patch",
					Scope:   talos.PatchScopeCluster,
					Content: []byte("machine:\n  kubelet:\n" + testCase.fields),
				}},
			)
			require.ErrorIs(t, err, talos.ErrLegacyKubeletFieldUnsupported)
			assert.Contains(t, err.Error(), "kubelet-patch")
			assert.NotContains(t, err.Error(), "secret-value")

			for _, want := range testCase.want {
				assert.Contains(t, err.Error(), want)
			}

			for _, without := range testCase.without {
				assert.NotContains(t, err.Error(), without)
			}
		})
	}
}

// TestCredentialProviderDocumentIsAccepted checks that the place the error names
// for machine.kubelet.credentialProviderConfig works as a patch.
func TestCredentialProviderDocumentIsAccepted(t *testing.T) {
	t.Parallel()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, []talos.Patch{{
			Path:  "credential-provider",
			Scope: talos.PatchScopeCluster,
			Content: []byte("apiVersion: v1alpha1\nkind: KubeCredentialProviderConfig\n" +
				"configuration:\n  apiVersion: kubelet.config.k8s.io/v1\n" +
				"  kind: CredentialProviderConfig\n  providers: []\n"),
		}},
	)
	require.NoError(t, err)

	for _, config := range []talosconfig.Provider{configs.ControlPlane(), configs.Worker()} {
		_, err := config.ValidateAsClient(containerMode{})
		require.NoError(t, err)

		encoded, err := config.EncodeString()
		require.NoError(t, err)
		assert.Contains(t, encoded, "kind: KubeCredentialProviderConfig")
	}
}

const (
	removeKubeletDocument = "apiVersion: v1alpha1\nkind: KubeletConfig\n$patch: delete\n"
	legacyKubeletMount    = "machine:\n  kubelet:\n    extraMounts:\n" +
		"      - destination: /var/lib/example\n        source: /var/lib/example\n" +
		"        type: bind\n        options: [bind, rw]\n"
	legacyKubeletPin = "machine:\n  kubelet:\n    image: ghcr.io/siderolabs/kubelet:v1.36.4\n"
)

func TestLegacyKubeletMountsPreserveRoleAndImagePin(t *testing.T) {
	t.Parallel()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"1.36.4", talosconfig.TalosVersion1_14, []talos.Patch{
			{
				Path:    "worker-layout",
				Scope:   talos.PatchScopeWorker,
				Content: []byte(removeKubeletDocument),
			},
			{
				Path:    "worker-mount",
				Scope:   talos.PatchScopeWorker,
				Content: []byte(legacyKubeletMount),
			},
			{Path: "image-pin", Scope: talos.PatchScopeCluster, Content: []byte(legacyKubeletPin)},
		},
	)
	require.NoError(t, err)

	_, err = configs.ControlPlane().ValidateAsClient(containerMode{})
	require.NoError(t, err)
	_, err = configs.Worker().ValidateAsClient(containerMode{})
	require.NoError(t, err)

	_, legacyControlPlane, err := talos.LegacyKubeletImagePin(configs.ControlPlane())
	require.NoError(t, err)
	assert.False(t, legacyControlPlane)
	assert.Equal(
		t,
		"ghcr.io/siderolabs/kubelet:v1.36.4",
		configs.ControlPlane().K8sKubeletConfig().Image(),
	)

	workerImage, legacyWorker, err := talos.LegacyKubeletImagePin(configs.Worker())
	require.NoError(t, err)
	assert.True(t, legacyWorker)
	assert.Equal(t, "ghcr.io/siderolabs/kubelet:v1.36.4", workerImage)

	mounts := configs.Worker().K8sKubeletConfig().ExtraMounts()
	require.Len(t, mounts, 1)
	assert.Equal(t, "/var/lib/example", mounts[0].Destination)
}

func TestLegacyKubeletRejectsMissingPinMismatchAndMixedLayout(t *testing.T) {
	t.Parallel()

	for _, testCase := range []struct {
		name  string
		patch string
		want  string
	}{
		{name: "missing", patch: legacyKubeletMount, want: "explicit kubelet image pin"},
		{
			name:  "mismatch",
			patch: "machine:\n  kubelet:\n    image: private.example.invalid/kubelet:v1.37.1\n",
			want:  "must match the Kubernetes version",
		},
		{
			name:  "mixed",
			patch: "apiVersion: v1alpha1\nkind: KubeletConfig\nextraArgs:\n  v: '2'\n",
			want:  "cannot combine KubeletConfig",
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			_, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
				"1.36.4", talosconfig.TalosVersion1_14, []talos.Patch{
					{
						Path:    "worker-layout",
						Scope:   talos.PatchScopeWorker,
						Content: []byte(removeKubeletDocument),
					},
					{
						Path:    "worker-input",
						Scope:   talos.PatchScopeWorker,
						Content: []byte(testCase.patch),
					},
				},
			)
			require.ErrorContains(t, err, testCase.want)
			assert.NotContains(t, err.Error(), "private.example.invalid")
		})
	}
}

// TestAllowSchedulingHonoursPatchScope checks that the control-plane taint is
// resolved the way Talos patches a control-plane node: cluster patches first,
// then control-plane patches, whatever their input order, and never from a
// worker patch.
func TestAllowSchedulingHonoursPatchScope(t *testing.T) {
	t.Parallel()

	for _, testCase := range allowSchedulingScopeCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
				"", talosconfig.TalosVersion1_14, testCase.patches,
			)
			require.NoError(t, err)

			_, err = configs.ControlPlane().ValidateAsClient(containerMode{})
			require.NoError(t, err)

			taints := configs.ControlPlane().K8sNodeConfig().Taints()
			if testCase.tainted {
				assert.Equal(t, "NoSchedule", taints[controlPlaneRoleLabel])
			} else {
				assert.NotContains(t, taints, controlPlaneRoleLabel)
			}
		})
	}
}

type allowSchedulingScopeCase struct {
	name    string
	patches []talos.Patch
	tainted bool
}

func allowSchedulingPatch(path string, scope talos.PatchScope, value string) talos.Patch {
	return talos.Patch{
		Path:    path,
		Scope:   scope,
		Content: []byte("cluster:\n  allowSchedulingOnControlPlanes: " + value + "\n"),
	}
}

func allowSchedulingScopeCases() []allowSchedulingScopeCase {
	allow := allowSchedulingPatch

	return []allowSchedulingScopeCase{
		{
			name: "worker patch does not reach control planes",
			patches: []talos.Patch{
				allow("cluster-allow", talos.PatchScopeCluster, "true"),
				allow("worker-deny", talos.PatchScopeWorker, "false"),
			},
			tainted: false,
		},
		{
			name: "worker patch alone keeps the default",
			patches: []talos.Patch{
				allow("worker-deny", talos.PatchScopeWorker, "false"),
			},
			tainted: false,
		},
		{
			name: "control-plane patch overrides an earlier cluster patch",
			patches: []talos.Patch{
				allow("cluster-allow", talos.PatchScopeCluster, "true"),
				allow("control-plane-deny", talos.PatchScopeControlPlane, "false"),
			},
			tainted: true,
		},
		{
			name: "control-plane patch overrides a later cluster patch",
			patches: []talos.Patch{
				allow("control-plane-deny", talos.PatchScopeControlPlane, "false"),
				allow("cluster-allow", talos.PatchScopeCluster, "true"),
			},
			tainted: true,
		},
		{
			name: "interleaved scopes resolve to the last control-plane value",
			patches: []talos.Patch{
				allow("control-plane-allow", talos.PatchScopeControlPlane, "true"),
				allow("cluster-deny", talos.PatchScopeCluster, "false"),
				allow("worker-deny", talos.PatchScopeWorker, "false"),
			},
			tainted: false,
		},
	}
}

// TestEmptyLegacyKubeletObjectIsRemoved checks that a patch carrying only an
// empty machine.kubelet object is migrated rather than restored verbatim,
// because Talos rejects any legacy kubelet object beside a KubeletConfig.
func TestEmptyLegacyKubeletObjectIsRemoved(t *testing.T) {
	t.Parallel()

	configs, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, []talos.Patch{{
			Path:    "empty-kubelet",
			Scope:   talos.PatchScopeCluster,
			Content: []byte("machine:\n  kubelet: {}\n"),
		}},
	)
	require.NoError(t, err)

	_, err = configs.ControlPlane().ValidateAsClient(containerMode{})
	require.NoError(t, err)
	_, err = configs.Worker().ValidateAsClient(containerMode{})
	require.NoError(t, err)
}

// TestMigratedPatchRejectsMultiKeyListDeletion checks that a node-field
// migration refuses to re-encode a list deletion whose selector key order a
// decoded map cannot keep, instead of risking deletion of the wrong entry.
func TestMigratedPatchRejectsMultiKeyListDeletion(t *testing.T) {
	t.Parallel()

	_, err := talos.NewDefaultConfigsWithVersionContractAndPatches(
		"", talosconfig.TalosVersion1_14, []talos.Patch{{
			Path:  "labels-and-file-deletion",
			Scope: talos.PatchScopeCluster,
			Content: []byte("machine:\n  nodeLabels:\n    example.test/zone: a\n" +
				"  files:\n    - path: /var/example\n      op: overwrite\n" +
				"      $patch: delete\n"),
		}},
	)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "multi-key list deletion")
	assert.Contains(t, err.Error(), "labels-and-file-deletion")
}
