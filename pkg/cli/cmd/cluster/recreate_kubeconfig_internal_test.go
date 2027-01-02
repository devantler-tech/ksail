package cluster

import (
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/stretchr/testify/require"
)

func TestPrepareRecreationConnectionRestoresPersistentKubeconfig(t *testing.T) {
	t.Parallel()

	for name, path := range map[string]string{
		"custom path":  "/fixture/persistent-kubeconfig",
		"default path": "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			persistent := v1alpha1.Connection{Kubeconfig: path, Context: "old-cluster"}
			preview := &v1alpha1.Cluster{}
			preview.Spec.Cluster.Connection = v1alpha1.Connection{
				Kubeconfig: "/fixture/temporary-kubeconfig",
				Context:    "old-cluster",
			}
			orchestrator := &updateOrchestrator{
				ctx:                  &localregistry.Context{ClusterCfg: preview},
				persistentConnection: &persistent,
			}

			orchestrator.prepareRecreationConnection("new-cluster")

			want := v1alpha1.Connection{Kubeconfig: path, Context: "new-cluster"}
			require.Equal(t, want, preview.Spec.Cluster.Connection)
			require.Equal(t, want, persistent)
		})
	}
}
