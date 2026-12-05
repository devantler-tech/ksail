package k8s_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestResolveKubeconfigPath_ExplicitWins verifies an explicit path is expanded
// and returned even when KUBECONFIG is set.
func TestResolveKubeconfigPath_ExplicitWins(t *testing.T) {
	explicit := filepath.Join(t.TempDir(), "explicit")
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "env"))

	resolved, err := k8s.ResolveKubeconfigPath(explicit)

	require.NoError(t, err)
	assert.Equal(t, explicit, resolved)
}

// TestResolveKubeconfigPath_HonorsKubeconfigEnv verifies that, with an empty
// input path, the first KUBECONFIG entry is used (the behavior adopted from the
// detector variant — the flagged provisioner-path change).
func TestResolveKubeconfigPath_HonorsKubeconfigEnv(t *testing.T) {
	first := filepath.Join(t.TempDir(), "first")
	second := filepath.Join(t.TempDir(), "second")
	t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+second)

	resolved, err := k8s.ResolveKubeconfigPath("")

	require.NoError(t, err)
	assert.Equal(t, first, resolved)
}

// TestResolveKubeconfigPath_DefaultsWhenEnvEmpty verifies the default path is
// returned when both the input and KUBECONFIG are empty.
func TestResolveKubeconfigPath_DefaultsWhenEnvEmpty(t *testing.T) {
	t.Setenv("KUBECONFIG", "")

	resolved, err := k8s.ResolveKubeconfigPath("")

	require.NoError(t, err)
	assert.Equal(t, k8s.DefaultKubeconfigPath(), resolved)
}

// TestResolveKubeconfigPath_LeadingSeparatorSkipsEmptyEntry verifies a leading
// path-list separator (empty first entry) is skipped, as client-go skips it, so
// the first file KUBECONFIG names is used rather than the default.
func TestResolveKubeconfigPath_LeadingSeparatorSkipsEmptyEntry(t *testing.T) {
	second := filepath.Join(t.TempDir(), "second")
	t.Setenv("KUBECONFIG", string(os.PathListSeparator)+second)

	resolved, err := k8s.ResolveKubeconfigPath("")

	require.NoError(t, err)
	assert.Equal(t, second, resolved)
}

// TestResolveKubeconfigPath_OnlySeparatorsFallsBack verifies a KUBECONFIG that
// names no path (only separators) falls back to the default.
func TestResolveKubeconfigPath_OnlySeparatorsFallsBack(t *testing.T) {
	sep := string(os.PathListSeparator)
	t.Setenv("KUBECONFIG", sep+sep)

	resolved, err := k8s.ResolveKubeconfigPath("")

	require.NoError(t, err)
	assert.Equal(t, k8s.DefaultKubeconfigPath(), resolved)
}

// TestHostKubeconfigPath_HonorsHostEnv verifies KSAIL_HOST_KUBECONFIG is used.
func TestHostKubeconfigPath_HonorsHostEnv(t *testing.T) {
	hostPath := filepath.Join(t.TempDir(), "host")
	t.Setenv("KSAIL_HOST_KUBECONFIG", hostPath)
	// KUBECONFIG must not influence host resolution.
	t.Setenv("KUBECONFIG", filepath.Join(t.TempDir(), "active"))

	resolved, err := k8s.HostKubeconfigPath()

	require.NoError(t, err)
	assert.Equal(t, hostPath, resolved)
}

// TestHostKubeconfigPath_DefaultsWhenUnset verifies the default path is used
// when KSAIL_HOST_KUBECONFIG is unset.
func TestHostKubeconfigPath_DefaultsWhenUnset(t *testing.T) {
	t.Setenv("KSAIL_HOST_KUBECONFIG", "")

	resolved, err := k8s.HostKubeconfigPath()

	require.NoError(t, err)
	assert.Equal(t, k8s.DefaultKubeconfigPath(), resolved)
}

// TestActiveKubeconfigPath_HonorsKubeconfigEnv verifies the active path is the first KUBECONFIG entry.
func TestActiveKubeconfigPath_HonorsKubeconfigEnv(t *testing.T) {
	first := filepath.Join(t.TempDir(), "first")
	t.Setenv("KUBECONFIG", first+string(os.PathListSeparator)+filepath.Join(t.TempDir(), "second"))

	assert.Equal(t, first, k8s.ActiveKubeconfigPath())
}

// TestActiveKubeconfigPath_DefaultsWhenEnvEmpty verifies the default path is used without KUBECONFIG.
func TestActiveKubeconfigPath_DefaultsWhenEnvEmpty(t *testing.T) {
	t.Setenv("KUBECONFIG", "")

	assert.Equal(t, k8s.DefaultKubeconfigPath(), k8s.ActiveKubeconfigPath())
}

// TestActiveKubeconfigPath_KeepsAnUnexpandableEntry verifies a KUBECONFIG entry that cannot be
// expanded is returned as given rather than replaced by the default path.
func TestActiveKubeconfigPath_KeepsAnUnexpandableEntry(t *testing.T) {
	t.Setenv("HOME", "")
	t.Setenv("KUBECONFIG", "~/unexpandable")

	assert.Equal(t, "~/unexpandable", k8s.ActiveKubeconfigPath())
}
