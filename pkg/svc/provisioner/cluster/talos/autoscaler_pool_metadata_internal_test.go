package talosprovisioner

import (
	"encoding/base64"
	"encoding/json"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	clusterautoscalerinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/clusterautoscaler"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
)

func TestInstalledAutoscalerPoolMetadataDiff(t *testing.T) {
	t.Parallel()

	labels := map[string]string{"role": "batch"}
	taints := []v1alpha1.NodePoolTaint{{Key: "role", Value: "batch", Effect: "NoSchedule"}}
	encoded := poolMetadataTemplate(t, map[string]string{"role": "batch", LabelAutoscaled: "true"})

	tests := []struct {
		name       string
		installed  string
		labels     map[string]string
		taints     []v1alpha1.NodePoolTaint
		wantFields []string
	}{
		{name: "unchanged", installed: encoded, labels: labels, taints: taints},
		{
			name: "edited label", installed: encoded, taints: taints,
			labels:     map[string]string{"role": "changed"},
			wantFields: []string{"cluster.autoscaler.node.pools[worker].labels"},
		},
		{
			name: "removed taint", installed: encoded, labels: labels,
			wantFields: []string{"cluster.autoscaler.node.pools[worker].taints"},
		},
		{
			name: "removed label", installed: encoded, taints: taints,
			wantFields: []string{"cluster.autoscaler.node.pools[worker].labels"},
		},
		{
			name:      "unreadable template",
			installed: "invalid base64",
			labels:    labels,
			taints:    taints,
			wantFields: []string{
				"cluster.autoscaler.node.pools[worker].labels",
				"cluster.autoscaler.node.pools[worker].taints",
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			assert.ElementsMatch(t, test.wantFields,
				autoscalerPoolDiffFields(test.installed, test.labels, test.taints),
			)
		})
	}
}

func TestInstalledAutoscalerManagedPoolLabels(t *testing.T) {
	t.Parallel()

	taints := []v1alpha1.NodePoolTaint{{Key: "role", Value: "batch", Effect: "NoSchedule"}}
	encoded := poolMetadataTemplate(t, map[string]string{"role": "batch", LabelAutoscaled: "true"})
	withStorage := poolMetadataTemplate(t, map[string]string{
		"role": "batch", LabelAutoscaled: "true", longhornDefaultDiskLabel: "true",
	})
	desiredLabels := map[string]string{
		"role": "batch", LabelAutoscaled: "false", longhornDefaultDiskLabel: "true",
	}

	assert.Empty(t, autoscalerPoolDiffFields(encoded, desiredLabels, taints))
	assert.Equal(t, []string{"cluster.autoscaler.node.pools[worker].labels"},
		autoscalerPoolDiffFields(withStorage, desiredLabels, taints),
	)
}

func poolMetadataTemplate(t *testing.T, labels map[string]string) string {
	t.Helper()

	raw, err := json.Marshal(hcloudClusterConfig{NodeConfigs: map[string]hcloudNodeConfig{
		"worker": {Labels: labels, Taints: []corev1.Taint{
			{Key: "role", Value: "batch", Effect: corev1.TaintEffectNoSchedule},
		}},
	}})
	require.NoError(t, err)

	return base64.StdEncoding.EncodeToString(raw)
}

func autoscalerPoolDiffFields(
	installed string,
	labels map[string]string,
	taints []v1alpha1.NodePoolTaint,
) []string {
	group := v1alpha1.NodePool{Name: "worker", Min: 1, Max: 3}
	current := clusterupdate.DefaultCurrentSpec(
		v1alpha1.DistributionTalos,
		v1alpha1.ProviderHetzner,
	)
	current.Autoscaler.Node.Enabled = v1alpha1.NodeAutoscalerEnabledEnabled
	current.Autoscaler.Node.Pools = []v1alpha1.NodePool{group}

	desired := *current
	group.Labels = labels
	group.Taints = taints
	desired.Autoscaler.Node.Pools = []v1alpha1.NodePool{group}
	secret := &corev1.Secret{Data: map[string][]byte{
		clusterautoscalerinstaller.AutoscalerConfigHcloudClusterConfigKey: []byte(installed),
	}}

	applyAutoscalerPoolMetadata(
		current.Autoscaler.Node.Pools,
		desired.Autoscaler.Node.Pools,
		installedAutoscalerNodeConfigs(secret),
	)

	diff := specdiff.NewEngine(v1alpha1.DistributionTalos, v1alpha1.ProviderHetzner)
	result := diff.ComputeDiff(current, &desired, nil, nil)

	fields := make([]string, 0, len(result.InPlaceChanges))
	for _, change := range result.InPlaceChanges {
		fields = append(fields, change.Field)
	}

	return fields
}
