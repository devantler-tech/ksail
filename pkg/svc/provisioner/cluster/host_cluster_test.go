package clusterprovisioner_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const hostKubeconfigYAML = `apiVersion: v1
kind: Config
clusters:
- {name: current, cluster: {server: "https://current.invalid"}}
- {name: chosen, cluster: {server: "https://chosen.invalid"}}
contexts:
- {name: current, context: {cluster: current, user: test}}
- {name: chosen, context: {cluster: chosen, user: test}}
users:
- {name: test, user: {}}
current-context: current
`

// Without a ksail.yaml the options are empty, and creating a nested cluster must still use the
// host cluster the documented variables choose (#9017).
func TestHostClusterClientsHonourVariablesWithoutConfiguration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config")
	require.NoError(t, os.WriteFile(path, []byte(hostKubeconfigYAML), 0o600))
	t.Setenv(k8s.HostKubeconfigEnvVar, path)
	t.Setenv(k8s.HostContextEnvVar, "")

	server, err := clusterprovisioner.ExportHostClusterServer(v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)
	assert.Equal(t, "https://current.invalid", server)

	t.Setenv(k8s.HostContextEnvVar, "chosen")

	server, err = clusterprovisioner.ExportHostClusterServer(v1alpha1.OptionsKubernetes{})
	require.NoError(t, err)
	assert.Equal(t, "https://chosen.invalid", server)
}
