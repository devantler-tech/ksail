package workload_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestValidateNamesTypesWithoutASchema proves that a passing run says what it did not check.
func TestValidateNamesTypesWithoutASchema(t *testing.T) {
	t.Parallel()

	manifest := []byte("apiVersion: example.com/v1\nkind: Widget\nmetadata:\n  name: demo\n")

	for name, scenario := range map[string]struct {
		schema string
		args   []string
		want   string
	}{
		"no schema": {
			want: "Not checked, because no schema was found (resources: 1, types: 1):\n" +
				"  example.com/v1: Widget (1)\n",
		},
		"with a schema":       {schema: `{"type": "object"}`},
		"the user chose this": {args: []string{"--skip-kinds", "Widget"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			manifests, schemas := t.TempDir(), t.TempDir()
			require.NoError(
				t, os.WriteFile(filepath.Join(manifests, "widget.yaml"), manifest, 0o600),
			)

			if scenario.schema != "" {
				require.NoError(t, os.WriteFile(
					filepath.Join(schemas, "widget_v1.json"), []byte(scenario.schema), 0o600,
				))
			}

			var stdout, stderr bytes.Buffer

			cmd := workload.NewValidateCmd()
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.SetArgs(append([]string{
				manifests, "--schema-location-mode", "only", "--schema-location",
				filepath.Join(schemas, "{{.ResourceKind}}_{{.ResourceAPIVersion}}.json"),
			}, scenario.args...))

			require.NoError(t, cmd.ExecuteContext(t.Context()))

			if scenario.want == "" {
				assert.NotContains(t, stderr.String(), "Not checked")
			} else {
				assert.Contains(t, stderr.String(), scenario.want)
			}
		})
	}
}
