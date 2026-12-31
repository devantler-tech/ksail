package talos_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pinnedTalos112 is a Talos version whose supported Kubernetes window
// (<= 1.35) is older than the built-in default, used to exercise capping.
const pinnedTalos112 = "v1.12.4"

// TestResolveClusterVersionContract preserves explicit version pins and the
// existing defaults for providers other than Docker.
func TestResolveClusterVersionContract(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		provider v1alpha1.Provider
		iso      int64
		version  string
	}{
		{name: "implicit default", provider: v1alpha1.ProviderHetzner},
		{
			name:     "tracked default",
			provider: v1alpha1.ProviderHetzner,
			iso:      v1alpha1.DefaultTalosISO,
		},
		{
			name:     "older custom ISO",
			provider: v1alpha1.ProviderHetzner,
			iso:      123456,
			version:  "1.11.2",
		},
		{
			name:     "newer custom ISO",
			provider: v1alpha1.ProviderHetzner,
			iso:      123456,
			version:  "v1.14.0-alpha.2",
		},
		{
			name:     "pinned Docker ignores ISO",
			provider: v1alpha1.ProviderDocker,
			iso:      123456,
			version:  "1.13.2",
		},
		{name: "Omni ignores ISO", provider: v1alpha1.ProviderOmni, iso: 123456},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cluster := v1alpha1.NewCluster()
			cluster.Spec.Cluster.Provider = testCase.provider
			cluster.Spec.Cluster.Talos.ISO = testCase.iso
			cluster.Spec.Cluster.Talos.Version = testCase.version

			contract, err := talos.ResolveClusterVersionContract(cluster)
			require.NoError(t, err)
			expected, err := talos.ParseVersionContract(testCase.version)
			require.NoError(t, err)
			assert.Equal(t, expected.String(), contract.String())
		})
	}
}

func TestResolveClusterVersionContractUnpinnedDocker(t *testing.T) {
	t.Parallel()

	tagged, ok := strings.CutPrefix(talos.DefaultTalosImage, "ghcr.io/siderolabs/talos:")
	require.True(t, ok, "the embedded Docker image must specify a tag")

	tag, _, _ := strings.Cut(tagged, "@")
	require.NotEmpty(t, tag)
	want, err := talos.ParseVersionContract(tag)
	require.NoError(t, err)

	cluster := v1alpha1.NewCluster()
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderDocker

	got, err := talos.ResolveClusterVersionContract(cluster)
	require.NoError(t, err)
	assert.Equal(t, want.String(), got.String())

	cluster.Spec.Cluster.Talos.Version = " \t"
	cluster.Spec.Cluster.Talos.ISO = 123456
	got, err = talos.ResolveClusterVersionContract(cluster)
	require.NoError(t, err)
	assert.Equal(t, want.String(), got.String())
}

func TestResolveClusterVersionContractRejectsUnpinnedCustomHetznerISO(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.NewCluster()
	cluster.Spec.Cluster.Provider = v1alpha1.ProviderHetzner
	cluster.Spec.Cluster.Talos.ISO = 123456
	cluster.Spec.Cluster.Talos.Version = " \t"

	_, err := talos.ResolveClusterVersionContract(cluster)
	require.ErrorIs(t, err, v1alpha1.ErrTalosCustomISOVersionRequired)
}

func TestParseVersionContract(t *testing.T) {
	t.Parallel()

	defaultContract, err := talos.ParseVersionContract("")
	require.NoError(t, err)
	expectedDefault, err := talos.ParseVersionContract(v1alpha1.DefaultHetznerTalosVersion)
	require.NoError(t, err)
	assert.Equal(t, expectedDefault.String(), defaultContract.String())

	multiDocumentContract, err := talos.ParseVersionContract("1.14.0-alpha.2")
	require.NoError(t, err)
	assert.True(t, multiDocumentContract.MultidocKubernetesConfigSupported())

	_, err = talos.ParseVersionContract("not-a-version")
	require.Error(t, err)
}

//nolint:gochecknoglobals // table-driven test cases shared by the resolver test.
var resolveKubernetesVersionCases = []struct {
	name        string
	pinnedTalos string
	pinnedK8s   string
	want        string
}{
	{
		name:      "explicit pin honoured",
		pinnedK8s: "1.31.4",
		want:      "1.31.4",
	},
	{
		name:        "explicit pin normalises v prefix",
		pinnedTalos: pinnedTalos112,
		pinnedK8s:   "v1.33.0",
		want:        "1.33.0",
	},
	{
		name:        "explicit pin wins even when incompatible with talos",
		pinnedTalos: pinnedTalos112,
		pinnedK8s:   "1.36.0",
		want:        "1.36.0",
	},
	{
		name: "no pins returns built-in default",
		want: talos.DefaultKubernetesVersion,
	},
	{
		// Talos 1.12 supports Kubernetes <= 1.35, so the default is capped.
		name:        "default capped for older pinned talos",
		pinnedTalos: pinnedTalos112,
		want:        "1.35.0",
	},
	{
		name:        "default capped accepts talos version without v prefix",
		pinnedTalos: "1.12.4",
		want:        "1.35.0",
	},
	{
		// Talos 1.13 supports Kubernetes <= 1.36, so the default is capped.
		name:        "default capped for Talos 1.13",
		pinnedTalos: "v1.13.2",
		want:        "1.36.0",
	},
	{
		// Talos 1.14 supports Kubernetes <= 1.37, so the default is capped.
		name:        "default capped for Talos 1.14",
		pinnedTalos: "v1.14.9",
		want:        "1.37.0",
	},
	{
		name:        "default kept when pinned talos supports it",
		pinnedTalos: "v1.15.0",
		want:        talos.DefaultKubernetesVersion,
	},
	{
		name:        "unparseable talos version falls back to default",
		pinnedTalos: "not-a-version",
		want:        talos.DefaultKubernetesVersion,
	},
}

func TestResolveKubernetesVersion(t *testing.T) {
	t.Parallel()

	for _, testCase := range resolveKubernetesVersionCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := talos.ResolveKubernetesVersion(testCase.pinnedTalos, testCase.pinnedK8s)
			assert.Equal(t, testCase.want, got)
		})
	}
}

// TestResolveKubernetesVersion_CappedIsTalosCompatible guards the invariant that
// the capped default is always one the pinned Talos release can actually run.
func TestResolveKubernetesVersion_CappedIsTalosCompatible(t *testing.T) {
	t.Parallel()

	// Default (1.36.x) is too new for Talos 1.12; the resolved version must be lower.
	resolved := talos.ResolveKubernetesVersion(pinnedTalos112, "")
	assert.NotEqual(t, talos.DefaultKubernetesVersion, resolved,
		"default should be capped for Talos 1.12")
	assert.Equal(t, "1.35.0", resolved)
}

func TestNewDefaultConfigsWithVersionAndPatches(t *testing.T) {
	t.Parallel()

	t.Run("targets the given version", func(t *testing.T) {
		t.Parallel()

		configs, err := talos.NewDefaultConfigsWithVersionAndPatches("1.35.0", nil)
		require.NoError(t, err)
		assert.Equal(t, "1.35.0", configs.KubernetesVersion())
	})

	t.Run("empty version falls back to the default", func(t *testing.T) {
		t.Parallel()

		configs, err := talos.NewDefaultConfigsWithVersionAndPatches("", nil)
		require.NoError(t, err)
		assert.Equal(t, talos.DefaultKubernetesVersion, configs.KubernetesVersion())
	})
}

func TestKubernetesVersionFromProvider(t *testing.T) {
	t.Parallel()

	t.Run("reads version from a generated config", func(t *testing.T) {
		t.Parallel()

		configs, err := talos.NewDefaultConfigsWithPatches(nil)
		require.NoError(t, err)

		configs, err = configs.WithKubernetesVersion("1.32.0")
		require.NoError(t, err)

		got := talos.KubernetesVersionFromProvider(configs.ControlPlane())
		assert.Equal(t, "1.32.0", got)
	})

	t.Run("returns empty for nil provider", func(t *testing.T) {
		t.Parallel()

		assert.Empty(t, talos.KubernetesVersionFromProvider(nil))
	})
}
