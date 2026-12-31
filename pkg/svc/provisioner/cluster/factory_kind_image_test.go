package clusterprovisioner_test

import (
	"testing"

	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"sigs.k8s.io/kind/pkg/apis/config/defaults"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// TestApplyKindNodeCountsImage checks which image the nodes get when the node counts replace them.
// Update sets the running image in the config, and the factory then runs again for the recreation.
func TestApplyKindNodeCountsImage(t *testing.T) {
	t.Parallel()

	const running = "kindest/node:v1.30.0"

	cases := []struct {
		name      string
		image     string
		keepImage bool
		want      string
	}{
		{"the running image is kept", running, true, running},
		{"no image", "", true, kindconfigmanager.DefaultKindNodeImage},
		{"kind's own default", defaults.Image, true, kindconfigmanager.DefaultKindNodeImage},
		{"nested cluster", running, false, kindconfigmanager.DefaultKindNodeImage},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			config := &v1alpha4.Cluster{
				Nodes: []v1alpha4.Node{{Role: v1alpha4.ControlPlaneRole, Image: testCase.image}},
			}

			// Update runs the factory once for the delete and once for the create.
			for range 2 {
				clusterprovisioner.ExportApplyKindNodeCounts(config, 1, 2, testCase.keepImage)
			}

			require.Len(t, config.Nodes, 3)

			for _, node := range config.Nodes {
				assert.Equal(t, testCase.want, node.Image)
			}
		})
	}
}
