package state_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// savedClusterDir returns where the state of a cluster is, and removes it after the test.
func savedClusterDir(t *testing.T, name string) string {
	t.Helper()
	t.Cleanup(func() { _ = state.DeleteClusterState(name) })

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	return filepath.Join(home, ".ksail", "clusters", name)
}

func writeSavedSpec(t *testing.T, name, content string) string {
	t.Helper()

	dir := savedClusterDir(t, name)
	require.NoError(t, os.MkdirAll(dir, 0o700))

	path := filepath.Join(dir, "spec.json")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

func anyCluster(*v1alpha1.ClusterSpec) bool { return true }

func TestSaveClusterSpec_WritesTheVersionBesideTheSpec(t *testing.T) {
	t.Parallel()

	const name = "test-format-version"

	dir := savedClusterDir(t, name)

	require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionTalos,
		Provider:     v1alpha1.ProviderHetzner,
		CertManager:  v1alpha1.CertManagerEnabled,
	}))

	assert.JSONEq(
		t,
		`{"version": 2, "distribution": "Talos", "provider": "Hetzner", "certManager": true}`,
		string(readPersistedSpec(t, name)),
	)

	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	assert.Len(t, entries, 1, "the temporary file of the write is left")
}

func TestLoadClusterSpec_ReadsVersionOneStringToggles(t *testing.T) {
	t.Parallel()

	const name = "test-format-version-one"

	writeSavedSpec(t, name, `{"version":1,"certManager":"Enabled","imageVerification":"Disabled"}`)

	loaded, err := state.LoadClusterSpec(name)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.CertManagerEnabled, loaded.CertManager)
	assert.Equal(t, v1alpha1.ImageVerificationDisabled, loaded.ImageVerification)
}

func TestLoadClusterSpec_ReadsAFileFromBeforeTheVersion(t *testing.T) {
	t.Parallel()

	const name = "test-format-unversioned"

	writeSavedSpec(t, name, `{"distribution": "K3s", "provider": "Docker"}`)

	loaded, err := state.LoadClusterSpec(name)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.DistributionK3s, loaded.Distribution)
	assert.Equal(t, v1alpha1.ProviderDocker, loaded.Provider)
}

func TestLoadClusterSpec_RefusesWhatItCannotRead(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		name, content, says string
		tooNew              bool
	}{
		// A field that changed its shape must not hide that the version is the reason.
		{
			name:    "newer",
			content: `{"version": 3, "distribution": {"name": "K3s"}}`,
			says:    "version 3",
			tooNew:  true,
		},
		{name: "cut-off", content: `{"version": 1, "distribution": "K3`, says: "is damaged"},
		{name: "empty", content: "", says: "is damaged"},
		{name: "wrong-version", content: `{"version": "one"}`, says: "is damaged"},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			name := "test-format-" + testCase.name
			path := writeSavedSpec(t, name, testCase.content)

			loaded, err := state.LoadClusterSpec(name)
			require.Error(t, err)
			require.ErrorContains(t, err, testCase.says)
			require.ErrorContains(t, err, path)
			assert.Nil(t, loaded)
			assert.Equal(t, testCase.tooNew, errors.Is(err, state.ErrStateTooNew))

			removed, err := state.DeleteMissingClusterState(name, anyCluster)
			require.Error(t, err, "nobody can tell whose state this is")
			assert.False(t, removed)
			assert.FileExists(t, path)
		})
	}
}

// TestSaveClusterSpec_FailedWriteKeepsThePreviousFile stops the write before it can replace the file.
func TestSaveClusterSpec_FailedWriteKeepsThePreviousFile(t *testing.T) {
	t.Parallel()

	if os.Geteuid() == 0 {
		t.Skip("root can write in a read-only directory")
	}

	const name = "test-format-failed-write"

	dir := savedClusterDir(t, name)

	require.NoError(t, state.SaveClusterSpec(
		name, &v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionK3s},
	))
	//nolint:gosec // a directory needs its execute bit
	require.NoError(t, os.Chmod(dir, 0o500))
	//nolint:gosec // a directory needs its execute bit
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	require.Error(t, state.SaveClusterSpec(
		name, &v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionTalos},
	))

	loaded, err := state.LoadClusterSpec(name)
	require.NoError(t, err)
	assert.Equal(t, v1alpha1.DistributionK3s, loaded.Distribution)
}

func TestSameProvider(t *testing.T) {
	t.Parallel()

	assert.True(t, state.SameProvider("", v1alpha1.ProviderDocker))
	assert.True(t, state.SameProvider(v1alpha1.ProviderHetzner, v1alpha1.ProviderHetzner))
	assert.False(t, state.SameProvider("", v1alpha1.ProviderHetzner))
	assert.False(t, state.SameProvider(v1alpha1.ProviderOmni, v1alpha1.ProviderHetzner))
}

func TestDeleteMissingClusterState(t *testing.T) {
	t.Parallel()

	const name = "test-missing-cluster"

	dir := savedClusterDir(t, name)

	removed, err := state.DeleteMissingClusterState(name, anyCluster)
	require.NoError(t, err)
	assert.False(t, removed, "nothing was saved")

	require.NoError(t, state.SaveClusterSpec(
		name, &v1alpha1.ClusterSpec{Distribution: v1alpha1.DistributionK3s},
	))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "ttl.json"), []byte("{}"), 0o600))

	removed, err = state.DeleteMissingClusterState(name, func(saved *v1alpha1.ClusterSpec) bool {
		return saved.Distribution == v1alpha1.DistributionVanilla
	})
	require.NoError(t, err)
	assert.False(t, removed, "the state is another cluster's")
	assert.FileExists(t, filepath.Join(dir, "spec.json"))

	record := filepath.Join(dir, "eks-ownership-eu-north-1.json")
	require.NoError(t, os.WriteFile(record, []byte("{}"), 0o600))

	removed, err = state.DeleteMissingClusterState(name, anyCluster)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoFileExists(t, filepath.Join(dir, "spec.json"))
	assert.NoFileExists(t, filepath.Join(dir, "ttl.json"))
	assert.FileExists(t, record, "a cluster with the same name on EKS lost its record")

	require.NoError(t, os.Remove(record))
	require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{}))

	removed, err = state.DeleteMissingClusterState(name, anyCluster)
	require.NoError(t, err)
	assert.True(t, removed)
	assert.NoDirExists(t, dir)
}
