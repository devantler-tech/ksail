package configmanager_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const missingDistributionConfigWarning = "does not exist, so its settings are not used"

// projectWithSubfolder writes ksail.yaml with the given cluster settings and moves to a subfolder.
func projectWithSubfolder(t *testing.T, cluster string) string {
	t.Helper()

	project, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Join(project, "k8s", "apps"), 0o750))
	writeFile(
		t,
		filepath.Join(project, "ksail.yaml"),
		"apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n"+cluster,
	)
	t.Chdir(filepath.Join(project, "k8s", "apps"))

	return project
}

// TestLoad_DistributionConfigFromSubfolder reproduces #9240: from a subfolder, KSail did not find
// kind.yaml and went on with the default cluster name.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoad_DistributionConfigFromSubfolder(t *testing.T) {
	tests := map[string]struct {
		cluster, file, content string
		seen                   func(*configmanager.ConfigManager) any
		want                   any
	}{
		"Vanilla": {
			cluster: "    distribution: Vanilla\n    distributionConfig: kind.yaml\n",
			file:    "kind.yaml",
			content: "kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nname: local\n",
			seen: func(m *configmanager.ConfigManager) any {
				return m.DistributionConfig.Kind.Name
			},
			want: "local",
		},
		"K3s with the default file": {
			cluster: "    distribution: K3s\n",
			file:    "k3d.yaml",
			content: "apiVersion: k3d.io/v1alpha5\nkind: Simple\nmetadata:\n  name: local\n",
			seen: func(m *configmanager.ConfigManager) any {
				return m.DistributionConfig.K3d.Name
			},
			want: "local",
		},
		"Talos": {
			cluster: "    distribution: Talos\n    distributionConfig: talos\n",
			file:    "talos/cluster/cni.yaml",
			content: "cluster:\n  network:\n    cni:\n      name: none\n",
			seen: func(m *configmanager.ConfigManager) any {
				return m.DistributionConfig.Talos.IsCNIDisabled()
			},
			want: true,
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			project := projectWithSubfolder(t, testCase.cluster)
			writeFileWithParents(t, filepath.Join(project, testCase.file), testCase.content)

			var output bytes.Buffer

			manager := configmanager.NewConfigManager(&output, "")
			_, err := manager.Load(configmanagerinterface.LoadOptions{SkipValidation: true})
			require.NoError(t, err)
			assert.Equal(t, testCase.want, testCase.seen(manager))
			assert.NotContains(t, output.String(), missingDistributionConfigWarning)
		})
	}
}

// TestLoad_NamesMissingDistributionConfig checks that a file the project names but does not have is
// reported, and that the optional default file is not.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoad_NamesMissingDistributionConfig(t *testing.T) {
	tests := map[string]struct {
		cluster string
		warns   string
	}{
		"Vanilla": {
			"    distribution: Vanilla\n    distributionConfig: clusters/kind.yaml\n",
			"clusters/kind.yaml",
		},
		"K3s":          {"    distribution: K3s\n    distributionConfig: k3d.yaml\n", "k3d.yaml"},
		"Talos":        {"    distribution: Talos\n    distributionConfig: patches\n", "patches"},
		"default file": {cluster: "    distribution: Vanilla\n"},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			project := projectWithSubfolder(t, testCase.cluster)

			var output bytes.Buffer

			manager := configmanager.NewConfigManager(&output, "")
			_, err := manager.Load(configmanagerinterface.LoadOptions{SkipValidation: true})
			require.NoError(t, err)

			if testCase.warns == "" {
				assert.NotContains(t, output.String(), missingDistributionConfigWarning)

				return
			}

			assert.Contains(
				t,
				output.String(),
				"'"+filepath.Join(project, testCase.warns)+"' "+missingDistributionConfigWarning,
			)
		})
	}
}

// TestLoad_TypedDistributionConfigIsRelativeToTheWorkingDirectory keeps the usual meaning of a path on
// the command line.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoad_TypedDistributionConfigIsRelativeToTheWorkingDirectory(t *testing.T) {
	projectWithSubfolder(t, "    distribution: Vanilla\n")
	writeFile(
		t,
		"other.yaml",
		"kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nname: typed\n",
	)

	cmd := &cobra.Command{Use: "test"}
	manager := configmanager.NewCommandConfigManager(
		cmd,
		configmanager.DefaultClusterFieldSelectors(),
	)
	require.NoError(t, cmd.Flags().Set("distribution-config", "other.yaml"))

	_, err := manager.Load(configmanagerinterface.LoadOptions{Silent: true, SkipValidation: true})
	require.NoError(t, err)
	assert.Equal(t, "typed", manager.DistributionConfig.Kind.Name)
}
