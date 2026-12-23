package cluster_test

import (
	"bytes"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnnounceHostClusterNamesTheContext(t *testing.T) {
	t.Setenv(k8s.HostContextEnvVar, "kind-host")

	announce := func(provider v1alpha1.Provider) string {
		var output bytes.Buffer

		cmd := &cobra.Command{}
		cmd.SetOut(&output)

		cfg := &v1alpha1.Cluster{}
		cfg.Spec.Cluster.Provider = provider
		cluster.ExportAnnounceHostCluster(cmd, cfg)

		return output.String()
	}

	assert.Contains(
		t,
		announce(v1alpha1.ProviderKubernetes),
		"using host cluster context 'kind-host'",
	)
	assert.Empty(t, announce(v1alpha1.ProviderDocker))
}

// A folder without a ksail.yaml must still use the documented host variables (#9017).
func TestCreateConfigurationHonoursHostVariablesWithoutKsailYAML(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv(k8s.HostKubeconfigEnvVar, "/env/config")
	t.Setenv(k8s.HostContextEnvVar, "env")

	cfg, err := cluster.ExportLoadMutationConfig(&cobra.Command{Use: "create"})
	require.NoError(t, err)

	host := clusterprovisioner.HostOptions(cfg.Spec.Provider.Kubernetes)
	assert.Equal(t, "/env/config", host.ConfiguredKubeconfig())
	assert.Equal(t, "env", host.ConfiguredContext())
}
