package workload_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/kubeconform"
	"github.com/stretchr/testify/require"
)

// TestValidateRefreshForgetsMissingSchemas runs the real command on a type that has no
// schema. The refresh fails, as documented, and must still clear the record that would
// keep later runs from asking for the schema.
//
//nolint:paralleltest // The cache directory comes from environment variables.
func TestValidateRefreshForgetsMissingSchemas(t *testing.T) {
	home := t.TempDir()
	for _, key := range []string{"HOME", "USERPROFILE", "XDG_CACHE_HOME", "LocalAppData"} {
		t.Setenv(key, home)
	}

	cache := kubeconform.DefaultSchemaCacheDir()
	schema := filepath.Join(cache, "schema")
	record := filepath.Join(cache, "type.missing")

	require.NoError(t, os.MkdirAll(cache, 0o700))
	require.NoError(t, os.WriteFile(schema, []byte("{}"), 0o600))
	require.NoError(t, os.WriteFile(record, nil, 0o600))

	manifests := t.TempDir()
	manifest := []byte("apiVersion: example.com/v1\nkind: Widget\nmetadata: {name: demo}\n")
	require.NoError(t, os.WriteFile(filepath.Join(manifests, "widget.yaml"), manifest, 0o600))

	// An empty local folder is the only schema location, so nothing is downloaded.
	args := []string{
		manifests, "--schema-location-mode", "only", "--schema-location", t.TempDir(),
	}

	output, err := runValidate(t, args...)
	require.NoError(t, err, output)
	require.FileExists(t, record, "an ordinary run must keep the record")

	_, err = runValidate(t, append(args, "--refresh-schemas")...)
	require.ErrorContains(t, err, "Widget")
	require.NoFileExists(t, record)
	require.FileExists(t, schema, "a failed refresh must keep the schemas")
}
