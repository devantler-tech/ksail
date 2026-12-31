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
          protocol: UDP
  provider:
    hetzner:
      placementGroupStrategy: None
      ingressFirewall: false
  workload:
    flux:
      verify:
        provider: cosign
`

	var cluster v1alpha1.Cluster

	require.NoError(t, yaml.Unmarshal([]byte(config), &cluster))
	assert.Equal(t, v1alpha1.PlacementGroupStrategyNone,
		cluster.Spec.Provider.Hetzner.PlacementGroupStrategy)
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
		"workload":{"flux":{"verify":{"provider":"notation"}}}
	}`

	var spec v1alpha1.Spec

	require.NoError(t, json.Unmarshal([]byte(legacy), &spec))
	require.Len(t, spec.Cluster.Talos.ExtraPortMappings, 2)
	assert.Equal(t, "UDP", spec.Cluster.Talos.ExtraPortMappings[0].Protocol)
	assert.Equal(t, "TCP", spec.Cluster.Talos.ExtraPortMappings[1].Protocol)
	assert.Equal(
		t,
		v1alpha1.PlacementGroupStrategyNone,
		spec.Provider.Hetzner.PlacementGroupStrategy,
	)
	assert.Equal(t, "notation", spec.Workload.Flux.Verify.Provider)

	data, err := json.Marshal(spec)
	require.NoError(t, err)
	assert.Contains(t, string(data), `"certManager":true`)
	assert.Contains(t, string(data), `"ingressFirewall":false`)
	assert.Contains(t, string(data), `"provider":"notation"`)
	assert.Contains(t, string(data), `"placementGroupStrategy":"None"`)
}

func TestInvalidBinaryChoices(t *testing.T) {
	t.Parallel()

	for _, input := range []string{
		`{"cluster":{"certManager":"Default"}}`,
		`{"cluster":{"talos":{"extraPortMappings":[{"protocol":true}]}}}`,
		`{"provider":{"hetzner":{"placementGroupStrategy":false}}}`,
		`{"workload":{"flux":{"verify":{"provider":true}}}}`,
	} {
		var spec v1alpha1.Spec

		require.Error(t, json.Unmarshal([]byte(input), &spec), input)
	}
}
