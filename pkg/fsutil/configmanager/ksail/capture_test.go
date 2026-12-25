//go:build !windows

package configmanager_test

import (
	"io"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A pipe can be read only once, so this load would wait forever if KSail read the config file again.
func TestLoadReadsTheConfigFileOnce(t *testing.T) {
	t.Parallel()

	content := "apiVersion: ksail.io/v1alpha1\nkind: Cluster\nmetadata:\n  name: piped\n"
	path := filepath.Join(t.TempDir(), "ksail.yaml")
	require.NoError(t, syscall.Mkfifo(path, 0o600))

	written := make(chan error, 1)

	go func() { written <- os.WriteFile(path, []byte(content), 0o600) }()

	manager := configmanager.NewConfigManager(io.Discard, path)
	loaded, err := manager.Load(configmanagerinterface.LoadOptions{SkipValidation: true})
	require.NoError(t, err)
	require.NoError(t, <-written)
	assert.Equal(t, "piped", loaded.Name)
	assert.Equal(t, content, string(manager.ConfigContent()))
}
