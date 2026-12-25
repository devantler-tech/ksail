package configmanager_test

import (
	"io"
	"testing"

	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestLoad_NodeCountsFromDistributionConfig reproduces #9277: the default of one control plane and
// no workers won over the nodes in kind.yaml and k3d.yaml.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoad_NodeCountsFromDistributionConfig(t *testing.T) {
	const (
		kindYAML = "kind: Cluster\napiVersion: kind.x-k8s.io/v1alpha4\nnodes:\n" +
			"- role: control-plane\n- role: control-plane\n- role: control-plane\n" +
			"- role: worker\n- role: worker\n"
		k3dYAML = "apiVersion: k3d.io/v1alpha5\nkind: Simple\nservers: 3\nagents: 2\n"
		vanilla = "    distribution: Vanilla\n    distributionConfig: kind.yaml\n"
		k3s     = "    distribution: K3s\n    distributionConfig: k3d.yaml\n"
	)

	tests := map[string]struct {
		cluster       string
		controlPlanes int32
		workers       int32
	}{
		"Kind":                  {cluster: vanilla, controlPlanes: 3, workers: 2},
		"K3s":                   {cluster: k3s, controlPlanes: 3, workers: 2},
		"ksail.yaml decides":    {vanilla + "    controlPlanes: 1\n    workers: 4\n", 1, 4},
		"each count on its own": {k3s + "    controlPlanes: 1\n", 1, 2},
		"zero workers chosen":   {vanilla + "    workers: 0\n", 3, 0},
		"cloud servers":         {k3s + "    provider: Hetzner\n", 1, 0},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFile(t, "kind.yaml", kindYAML)
			writeFile(t, "k3d.yaml", k3dYAML)
			writeFile(
				t,
				"ksail.yaml",
				"apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n"+testCase.cluster,
			)

			manager := configmanager.NewConfigManager(
				io.Discard,
				"",
				configmanager.ControlPlanesFieldSelector(),
				configmanager.WorkersFieldSelector(),
			)
			config, err := manager.Load(configmanagerinterface.LoadOptions{SkipValidation: true})
			require.NoError(t, err)
			assert.Equal(t, testCase.controlPlanes, config.Spec.Cluster.ControlPlanes)
			assert.Equal(t, testCase.workers, config.Spec.Cluster.Workers)
		})
	}
}

// TestLoad_NodeCountsOfACommand checks a command that has the node count flags, as create has: their
// defaults do not count as a choice, and a flag wins over the file, also when it repeats the default.
func TestLoad_NodeCountsOfACommand(t *testing.T) {
	tests := map[string]struct {
		flags         map[string]string
		env           map[string]string
		controlPlanes int32
		workers       int32
	}{
		"no flags": {controlPlanes: 3, workers: 2},
		"flags": {
			flags:         map[string]string{"control-planes": "1", "workers": "0"},
			controlPlanes: 1,
		},
		"environment": {
			env: map[string]string{
				"KSAIL_SPEC_CLUSTER_CONTROLPLANES": "5", "KSAIL_SPEC_CLUSTER_WORKERS": "4",
			},
			controlPlanes: 5,
			workers:       4,
		},
		"environment, named like the flag": {
			env:           map[string]string{"KSAIL_CONTROL_PLANES": "5"},
			controlPlanes: 5,
			workers:       2,
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			writeFile(
				t, "k3d.yaml", "apiVersion: k3d.io/v1alpha5\nkind: Simple\nservers: 3\nagents: 2\n",
			)

			writeFile(
				t,
				"ksail.yaml",
				"apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  cluster:\n"+
					"    distribution: K3s\n    distributionConfig: k3d.yaml\n",
			)

			for key, value := range testCase.env {
				t.Setenv(key, value)
			}

			cmd := &cobra.Command{Use: "test"}
			manager := configmanager.NewCommandConfigManager(cmd, append(
				configmanager.DefaultClusterFieldSelectors(),
				configmanager.ControlPlanesFieldSelector(),
				configmanager.WorkersFieldSelector(),
			))

			for flag, value := range testCase.flags {
				require.NoError(t, cmd.Flags().Set(flag, value))
			}

			config, err := manager.Load(configmanagerinterface.LoadOptions{SkipValidation: true})
			require.NoError(t, err)
			assert.Equal(t, testCase.controlPlanes, config.Spec.Cluster.ControlPlanes)
			assert.Equal(t, testCase.workers, config.Spec.Cluster.Workers)
		})
	}
}
