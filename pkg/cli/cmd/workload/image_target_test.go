package workload_test

import (
	"io"
	"os"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Export and import must reach the same cluster as "workload apply" with the same flags. The context in
// ksail.yaml belongs to its kubeconfig, not to one named on the command line (#9347).
//
//nolint:paralleltest // changes the process working directory
func TestImageCommandsLeaveTheContextWithItsKubeconfig(t *testing.T) {
	t.Chdir(t.TempDir())
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(`apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    connection:
      kubeconfig: own.config
      context: kind-own
`), 0o600))

	for args, want := range map[string]struct{ kubeconfig, context string }{
		"":                          {"own.config", "kind-own"},
		"--context kind-b":          {"own.config", "kind-b"},
		"--kubeconfig other.config": {"other.config", ""},
		"--kubeconfig other.config --context kind-b": {"other.config", "kind-b"},
	} {
		t.Run("flags "+args, func(t *testing.T) {
			cmd := &cobra.Command{}
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			connection, err := workload.ExportLoadImageTarget(cmd, strings.Fields(args))
			require.NoError(t, err)
			assert.Contains(t, connection.Kubeconfig, want.kubeconfig)
			assert.Equal(t, want.context, connection.Context)
		})
	}
}
