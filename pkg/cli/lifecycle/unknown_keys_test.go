package lifecycle_test

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveClusterInfo_WarnsAboutIgnoredKeys covers commands such as cluster delete, which find their
// cluster in ksail.yaml. They report a misspelled key once, however often they read the file.
func TestResolveClusterInfo_WarnsAboutIgnoredKeys(t *testing.T) {
	t.Chdir(t.TempDir())
	t.Setenv("KUBECONFIG", "/other/cluster")
	require.NoError(t, os.WriteFile(
		"ksail.yaml",
		[]byte("spec:\n  cluster:\n    connection:\n      contxt: kind-mine\n"),
		0o600,
	))

	var output, errorOutput bytes.Buffer

	cmd := &cobra.Command{Use: "delete"}
	cmd.SetOut(&output)
	cmd.SetErr(&errorOutput)

	for range 2 {
		// Only the warning matters here, not whether a cluster is found.
		_, _ = lifecycle.ResolveClusterInfoStrict(cmd, "mine", "", "")
	}

	assert.Empty(t, output.String())
	assert.Equal(t, 1, strings.Count(errorOutput.String(), "field: spec.cluster.connection.contxt"))
}
