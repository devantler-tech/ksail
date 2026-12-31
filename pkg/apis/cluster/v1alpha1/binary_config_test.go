package v1alpha1_test

import (
	"encoding/json"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/yaml"
)

func TestBooleanConfigRoundTrip(t *testing.T) {
	t.Parallel()

	const config = `spec:
  cluster:
    certManager: true
    imageVerification: true
    csi: Enabled
    autoscaler:
      node:
        enabled: true
      pod:
        horizontal: true
        vertical: true
    talos:
      extraPortMappings:
        - containerPort: 53
          udp: true
  provider:
    hetzner:
      spreadPlacementGroups: false
      ingressFirewall: false
  workload:
    flux:
      verify:
        useNotation: false
`

	var cluster v1alpha1.Cluster

	require.NoError(t, yaml.Unmarshal([]byte(config), &cluster))
	assert.Equal(t, "None", cluster.Spec.Provider.Hetzner.PlacementStrategy())
	assert.True(t, cluster.Spec.Workload.Flux.Verify.Enabled())
	assert.True(t, cluster.Spec.Cluster.Autoscaler.Node.Enabled.IsEnabled())

	expected, err := yaml.YAMLToJSON([]byte(config))
	require.NoError(t, err)

	raw, err := json.Marshal(cluster)
	require.NoError(t, err)
	assert.JSONEq(t, string(expected), string(raw))

	encoded, err := yaml.Marshal(cluster)
	require.NoError(t, err)
	assert.YAMLEq(t, config, string(encoded))

	var restored v1alpha1.Cluster

	require.NoError(t, json.Unmarshal(raw, &restored))
	assert.Equal(t, cluster, restored)
}

func TestBooleanConfigLegacyState(t *testing.T) {
	t.Parallel()

	const legacy = `{
		"cluster":{"certManager":"Enabled","talos":{"extraPortMappings":[
			{"containerPort":53,"protocol":"UDP"},{"containerPort":80,"protocol":"TCP"}
		]}},
		"provider":{"hetzner":{"placementGroupStrategy":"None","ingressFirewall":"Disabled"}},
		"workload":{"flux":{"verify":{"provider":"  notation  "}}}
	}`

	var spec v1alpha1.Spec

	require.NoError(t, json.Unmarshal([]byte(legacy), &spec))
	assert.True(t, spec.Cluster.Talos.ExtraPortMappings[0].UDP)
	assert.False(t, spec.Cluster.Talos.ExtraPortMappings[1].UDP)
	assert.Equal(t, new(false), spec.Provider.Hetzner.SpreadPlacementGroups)
	assert.Equal(t, new(true), spec.Workload.Flux.Verify.UseNotation)

	data, err := json.Marshal(spec)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"certManager":true`)
	assert.Contains(t, string(data), `"ingressFirewall":false`)
	assert.Contains(t, string(data), `"useNotation":true`)
	assert.NotContains(t, string(data), "placementGroupStrategy")

	var defaults v1alpha1.Spec

	assert.Equal(t, "Spread", defaults.Provider.Hetzner.PlacementStrategy())
	assert.False(t, defaults.Workload.Flux.Verify.Enabled())
}

func TestInvalidBinaryChoices(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		`{"cluster":{"certManager":"Default"}}`,
		`{"cluster":{"talos":{"extraPortMappings":[{"protocol":"SCTP"}]}}}`,
		`{"provider":{"hetzner":{"placementGroupStrategy":"None","spreadPlacementGroups":true}}}`,
		`{"workload":{"flux":{"verify":{"provider":"unknown"}}}}`,
		`{"workload":{"flux":{"verify":{"provider":"cosign","useNotation":true}}}}`,
	} {
		var spec v1alpha1.Spec

		require.Error(t, json.Unmarshal([]byte(input), &spec), input)
	}
}
