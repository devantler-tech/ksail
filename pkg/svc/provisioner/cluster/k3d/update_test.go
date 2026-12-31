package k3dprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestProvisioner_Update_NilSpecs(t *testing.T) {
	t.Parallel()

	provisioner := k3dprovisioner.NewProvisioner(nil, "")
	ctx := context.Background()

	tests := []struct {
		name    string
		oldSpec *v1alpha1.ClusterSpec
		newSpec *v1alpha1.ClusterSpec
	}{
		{
			name:    "both nil",
			oldSpec: nil,
			newSpec: nil,
		},
		{
			name:    "old nil",
			oldSpec: nil,
			newSpec: &v1alpha1.ClusterSpec{},
		},
		{
			name:    "new nil",
			oldSpec: &v1alpha1.ClusterSpec{},
			newSpec: nil,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			result, err := provisioner.Update(
				ctx,
				"test-cluster",
				testCase.oldSpec,
				testCase.newSpec,
				clusterupdate.UpdateOptions{},
			)

			require.NoError(t, err)
			assert.NotNil(t, result)
			assert.Empty(t, result.InPlaceChanges)
			assert.Empty(t, result.RecreateRequired)
		})
	}
}

func TestK3kSpecEditWithoutDocker(t *testing.T) {
	t.Parallel()

	// The operator builds nested K3s without an embedded Docker provisioner.
	nested := &k3dprovisioner.K3kProvisioner{}
	old := &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionK3s,
		Provider:     v1alpha1.ProviderKubernetes,
	}
	want := old.DeepCopy()
	want.Workers++

	plan, err := nested.DiffConfig(t.Context(), "orchard", old, want)
	require.NoError(t, err)
	assert.Zero(t, plan.TotalChanges())
}

func TestProvisioner_DiffConfig_NilSimpleConfig(t *testing.T) {
	t.Parallel()

	provisioner := k3dprovisioner.NewProvisioner(nil, "")
	ctx := context.Background()

	result, err := provisioner.DiffConfig(
		ctx,
		"test-cluster",
		&v1alpha1.ClusterSpec{},
		&v1alpha1.ClusterSpec{},
	)

	require.NoError(t, err)
	require.NotNil(t, result)
	assert.Empty(t, result.InPlaceChanges)
	assert.Empty(t, result.RecreateRequired)
}

// diffNodes returns what an update finds on a cluster that runs these nodes.
func diffNodes(
	t *testing.T, config k3dv1alpha5.SimpleConfig, servers, agents int,
) *clusterupdate.UpdateResult {
	t.Helper()

	result, err := k3dprovisioner.NewProvisioner(&config, "").
		WithNodesForTest(servers, agents).
		DiffConfig(t.Context(), "dev", &v1alpha1.ClusterSpec{}, &v1alpha1.ClusterSpec{})
	require.NoError(t, err)

	return result
}

// TestProvisioner_DiffConfig_ServerCount reproduces #9362: "cluster create --control-planes 3" is
// saved in no file, so a plain "cluster update --yes" deleted and recreated that cluster.
func TestProvisioner_DiffConfig_ServerCount(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configured, running int
		want                string // part of the notice, empty for none
	}{
		"same servers":                    {configured: 3, running: 3},
		"no servers in the config is one": {running: 1},
		"no cluster to compare with":      {configured: 3},
		"more servers than in the config": {
			running: 3,
			want:    "3 are running, but the project asks for 1.",
		},
		"fewer servers than in the config": {
			configured: 3,
			running:    1,
			want:       "1 are running, but the project asks for 3.",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			result := diffNodes(
				t,
				k3dv1alpha5.SimpleConfig{Servers: test.configured},
				test.running,
				0,
			)

			assert.Empty(t, result.AllChanges())
			assert.False(t, result.NeedsUserConfirmation())

			if test.want == "" {
				assert.Empty(t, result.Notices)

				return
			}

			require.Len(t, result.Notices, 1)
			assert.Contains(t, result.Notices[0], test.want)
		})
	}
}

// Workers can be changed in place, also on a cluster with other control planes than the config. Removing
// them needs the user's consent, because they may come from "cluster create --workers".
func TestProvisioner_DiffConfig_AgentCount(t *testing.T) {
	t.Parallel()

	more := diffNodes(t, k3dv1alpha5.SimpleConfig{Agents: 2}, 3, 1)
	require.Len(t, more.InPlaceChanges, 1)
	assert.Equal(t, "1", more.InPlaceChanges[0].OldValue)
	assert.Equal(t, "2", more.InPlaceChanges[0].NewValue)
	assert.False(t, more.NeedsUserConfirmation())

	fewer := diffNodes(t, k3dv1alpha5.SimpleConfig{}, 1, 2)
	assert.Len(t, fewer.NodeRemovals(), 1)
	assert.True(t, fewer.NeedsUserConfirmation())
	assert.Empty(t, fewer.RecreateRequired)
}

func TestProvisioner_GetCurrentConfig_NoDetector(t *testing.T) {
	t.Parallel()

	provisioner := k3dprovisioner.NewProvisioner(nil, "")
	ctx := context.Background()

	spec, _, err := provisioner.GetCurrentConfig(ctx, "test-cluster")
	require.NoError(t, err)
	require.NotNil(t, spec)
	assert.Equal(t, v1alpha1.DistributionK3s, spec.Distribution)
	assert.Equal(t, v1alpha1.ProviderDocker, spec.Provider)
}

func TestProvisioner_Update_DefaultServerCount(t *testing.T) {
	t.Parallel()

	// Test that zero servers defaults to 1 in the logic
	simpleCfg := &k3dv1alpha5.SimpleConfig{
		Servers: 0, // Should default to 1
		Agents:  2,
	}

	provisioner := k3dprovisioner.NewProvisioner(simpleCfg, "")
	assert.NotNil(t, provisioner)

	// The actual defaulting happens in DiffConfig when comparing
	// desiredServers == 0 → defaults to 1
}

func TestProvisioner_Update_WithImage(t *testing.T) {
	t.Parallel()

	simpleCfg := &k3dv1alpha5.SimpleConfig{
		Servers: 1,
		Agents:  2,
		Image:   "rancher/k3s:v1.30.0-k3s1",
	}

	provisioner := k3dprovisioner.NewProvisioner(simpleCfg, "")
	assert.NotNil(t, provisioner)

	// Verify that image is set in config
	// The image will be used when creating new nodes
}

func TestCreateProvisioner_WithConfig(t *testing.T) {
	t.Parallel()

	simpleCfg := &k3dv1alpha5.SimpleConfig{
		Servers: 1,
		Agents:  3,
		Image:   "rancher/k3s:v1.30.0-k3s1",
	}

	configPath := "/tmp/k3d-config.yaml"
	provisioner := k3dprovisioner.CreateProvisioner(simpleCfg, configPath)

	require.NotNil(t, provisioner)
}

func TestCreateProvisioner_NilConfig(t *testing.T) {
	t.Parallel()

	provisioner := k3dprovisioner.CreateProvisioner(nil, "")
	require.NotNil(t, provisioner)
}

//nolint:funlen // Table-driven allocation cases are clearest enumerated inline.
func TestAgentNodeNames(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		existing []string
		count    int
		want     []string
	}{
		{
			name:     "empty cluster starts at agent-0",
			existing: nil,
			count:    1,
			want:     []string{"k3d-mycluster-agent-0"},
		},
		{
			name:     "empty cluster, multiple nodes are contiguous from 0",
			existing: nil,
			count:    3,
			want: []string{
				"k3d-mycluster-agent-0",
				"k3d-mycluster-agent-1",
				"k3d-mycluster-agent-2",
			},
		},
		{
			name:     "contiguous series extends past the highest index",
			existing: []string{"k3d-mycluster-agent-0", "k3d-mycluster-agent-1"},
			count:    1,
			want:     []string{"k3d-mycluster-agent-2"},
		},
		{
			// Core #5312 behaviour: a freed middle index is reclaimed, not max+1.
			name:     "reclaims a freed middle index",
			existing: []string{"k3d-mycluster-agent-0", "k3d-mycluster-agent-2"},
			count:    1,
			want:     []string{"k3d-mycluster-agent-1"},
		},
		{
			name:     "fills the gap then extends for a multi-node scale-up",
			existing: []string{"k3d-mycluster-agent-0", "k3d-mycluster-agent-2"},
			count:    2,
			want:     []string{"k3d-mycluster-agent-1", "k3d-mycluster-agent-3"},
		},
		{
			name:     "reclaims a leading gap at index 0",
			existing: []string{"k3d-mycluster-agent-1", "k3d-mycluster-agent-2"},
			count:    1,
			want:     []string{"k3d-mycluster-agent-0"},
		},
		{
			name:     "ignores names that do not match the cluster prefix",
			existing: []string{"k3d-other-agent-0", "k3d-mycluster-server-0"},
			count:    1,
			want:     []string{"k3d-mycluster-agent-0"},
		},
		{
			// What k3d makes of the name "k3d-mycluster-agent-1".
			name:     "counts a node that an update added",
			existing: []string{"k3d-mycluster-agent-0", "k3d-k3d-mycluster-agent-1-0"},
			count:    1,
			want:     []string{"k3d-mycluster-agent-2"},
		},
		{
			name:     "zero count yields no names",
			existing: []string{"k3d-mycluster-agent-0"},
			count:    0,
			want:     []string{},
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			got := k3dprovisioner.AgentNodeNamesForTest(
				testCase.existing, "mycluster", testCase.count,
			)
			assert.Equal(t, testCase.want, got)
		})
	}
}

// An update removes agents from the end of this list, so another cluster's nodes must never be in it.
func TestAgentNames(t *testing.T) {
	t.Parallel()

	const nodeList = `[
		{"name": "k3d-dev-lab-agent-0", "role": "agent", "runtimeLabels": {"k3d.cluster": "dev-lab"}},
		{"name": "k3d-dev-agent-10", "role": "agent", "runtimeLabels": {"k3d.cluster": "dev"}},
		{"name": "k3d-k3d-dev-agent-11-0", "role": "agent", "runtimeLabels": {"k3d.cluster": "dev"}},
		{"name": "/k3d-dev-agent-2", "role": "agent", "runtimeLabels": {"k3d.cluster": "dev"}},
		{"name": "k3d-own-name-0", "role": "agent", "runtimeLabels": {"k3d.cluster": "dev"}},
		{"name": "k3d-dev-server-0", "role": "server", "runtimeLabels": {"k3d.cluster": "dev"}},
		{"name": "k3d-dev-registry", "role": "registry"}
	]`

	for cluster, want := range map[string][]string{
		"dev": {
			"k3d-own-name-0", "k3d-dev-agent-2", "k3d-dev-agent-10", "k3d-k3d-dev-agent-11-0",
		},
		"dev-lab": {"k3d-dev-lab-agent-0"},
		"de":      nil,
	} {
		agents, err := k3dprovisioner.AgentNamesForTest(nodeList, cluster)
		require.NoError(t, err)
		assert.Equal(t, want, agents, cluster)
	}
}
