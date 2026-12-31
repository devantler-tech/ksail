package state

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

const (
	// stateDir is the directory under the user's home where cluster state is stored.
	stateDir = ".ksail"
	// clustersSubDir holds per-cluster state directories.
	clustersSubDir = "clusters"
	// specFileName is the file containing the serialized ClusterSpec.
	specFileName = "spec.json"
	// clusterSpecVersion is the format of spec.json that this KSail writes, and the newest it reads.
	// A file without a version was saved before the format had one and counts as version 0.
	// Version 2 writes on/off switches as booleans. Version 1 used Enabled and Disabled.
	clusterSpecVersion = 2
	// dirPermissions is the permission mode for state directories.
	dirPermissions = 0o700
	// filePermissions is the permission mode for state files.
	filePermissions = 0o600
)

// ErrStateNotFound is returned when no saved state exists for a cluster.
var ErrStateNotFound = errors.New("cluster state not found")

// ErrStateTooNew is returned when a newer KSail saved the state in a format this one does not know.
var ErrStateTooNew = errors.New("cluster state was saved by a newer KSail")

// ErrInvalidClusterName is returned when a cluster name contains path traversal characters.
var ErrInvalidClusterName = errors.New(
	"invalid cluster name: must not contain path separators or '..'",
)

// persistedClusterSpec keeps the version beside the spec fields so readers
// can check it before decoding fields whose types may have changed.
type persistedClusterSpec struct {
	*v1alpha1.ClusterSpec

	Version int `json:"version"`
}

// clusterStateDir returns the per-cluster state directory path for a given cluster name.
// It validates the cluster name to prevent path traversal attacks.
func clusterStateDir(clusterName string) (string, error) {
	if strings.Contains(clusterName, "/") ||
		strings.Contains(clusterName, "\\") ||
		strings.Contains(clusterName, "..") {
		return "", ErrInvalidClusterName
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("failed to get user home directory: %w", err)
	}

	return filepath.Join(home, stateDir, clustersSubDir, clusterName), nil
}

// clusterStatePath returns the path to the state file for a given cluster name.
func clusterStatePath(clusterName string) (string, error) {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, specFileName), nil
}

// SaveClusterSpec persists the ClusterSpec used during cluster creation.
// This allows the update command to compare against the actual creation-time
// configuration instead of static defaults. A write that is cut off leaves the previous file as it was.
func SaveClusterSpec(clusterName string, spec *v1alpha1.ClusterSpec) error {
	return withClusterStateLock(
		clusterName,
		func() error { return saveClusterSpec(clusterName, spec) },
	)
}

func saveClusterSpec(clusterName string, spec *v1alpha1.ClusterSpec) error {
	statePath, err := clusterStatePath(clusterName)
	if err != nil {
		return err
	}

	dir := filepath.Dir(statePath)

	err = fsutil.MkdirAll(dir, dirPermissions)
	if err != nil {
		return fmt.Errorf("failed to create state directory %s: %w", dir, err)
	}

	data, err := json.MarshalIndent(persistedClusterSpec{
		Version:     clusterSpecVersion,
		ClusterSpec: sanitizeSpecForPersistence(spec),
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal cluster spec: %w", err)
	}

	err = fsutil.AtomicWriteFile(statePath, data, filePermissions)
	if err != nil {
		return fmt.Errorf("failed to write cluster state: %w", err)
	}

	return nil
}

// sanitizeSpecForPersistence returns a copy of spec that is safe to write to
// disk. The persisted spec is only ever used as an update-diff baseline; it is
// never a credential source (registry auth is always resolved at use-time from
// the live config via LocalRegistry.ResolveCredentials). The resolved registry
// password — e.g. an expanded ${GITHUB_TOKEN} / GHCR PAT — must therefore never
// be written to ~/.ksail in cleartext, so it is masked here with the same
// redaction the diff output uses. The work is done on a deep copy so the
// caller's in-memory spec, which may still drive registry operations after the
// save, is left untouched.
func sanitizeSpecForPersistence(spec *v1alpha1.ClusterSpec) *v1alpha1.ClusterSpec {
	if spec == nil {
		return nil
	}

	sanitized := spec.DeepCopy()
	sanitized.LocalRegistry.Registry = v1alpha1.RedactRegistryCredentials(
		sanitized.LocalRegistry.Registry,
	)

	return sanitized
}

// LoadClusterSpec loads a previously saved ClusterSpec for a cluster.
// Returns ErrStateNotFound if no state exists for this cluster name, and ErrStateTooNew if this KSail
// is too old to read it. An unreadable file is an error too, so nobody compares against half of it.
func LoadClusterSpec(clusterName string) (*v1alpha1.ClusterSpec, error) {
	statePath, err := clusterStatePath(clusterName)
	if err != nil {
		return nil, err
	}

	//nolint:gosec // path is constructed from user home + constant subpath, not user input
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, fmt.Errorf("%w: %s", ErrStateNotFound, clusterName)
		}

		return nil, fmt.Errorf("failed to read cluster state: %w", err)
	}

	return parseClusterSpec(statePath, data)
}

// parseClusterSpec reads the version first, because a newer format may not fit today's fields.
func parseClusterSpec(statePath string, data []byte) (*v1alpha1.ClusterSpec, error) {
	var format struct {
		Version int `json:"version"`
	}

	err := json.Unmarshal(data, &format)
	if err == nil && format.Version > clusterSpecVersion {
		return nil, fmt.Errorf(
			"%w: %s has version %d and this KSail reads up to version %d; update KSail",
			ErrStateTooNew, statePath, format.Version, clusterSpecVersion,
		)
	}

	var spec v1alpha1.ClusterSpec

	if err == nil {
		err = json.Unmarshal(data, &spec)
	}

	if err != nil {
		return nil, fmt.Errorf(
			"failed to unmarshal cluster spec: %s is damaged; repair it, or remove it to go on "+
				"without what KSail saved: %w",
			statePath, err,
		)
	}

	return &spec, nil
}

// SameProvider reports whether two providers are the same. An empty one is Docker, the default.
func SameProvider(one, other v1alpha1.Provider) bool {
	return cmp.Or(one, v1alpha1.ProviderDocker) == cmp.Or(other, v1alpha1.ProviderDocker)
}

// DeleteMissingClusterState removes the saved spec and TTL of a cluster that no longer exists, and says
// whether it did. A name can stand for more than one cluster, so belongs decides from the saved spec
// whether the state is that cluster's. Anything else in the directory, such as the records that bind an
// EKS cluster to its region, is kept.
func DeleteMissingClusterState(
	clusterName string,
	belongs func(*v1alpha1.ClusterSpec) bool,
) (bool, error) {
	var removed bool

	err := withClusterStateLock(clusterName, func() error {
		var err error

		removed, err = deleteMissingClusterState(clusterName, belongs)

		return err
	})

	return removed, err
}

func deleteMissingClusterState(
	clusterName string,
	belongs func(*v1alpha1.ClusterSpec) bool,
) (bool, error) {
	saved, err := LoadClusterSpec(clusterName)
	if errors.Is(err, ErrStateNotFound) {
		return false, nil
	}

	if err != nil {
		return false, err
	}

	if !belongs(saved) {
		return false, nil
	}

	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return false, err
	}

	// The spec goes last: it is what says whose state this is, so a failure can be tried again.
	for _, name := range []string{ttlFileName, specFileName} {
		err = os.Remove(filepath.Join(dir, name))
		if err != nil && !os.IsNotExist(err) {
			return false, fmt.Errorf("failed to remove cluster state: %w", err)
		}
	}

	// This fails while something else is left in the directory, which is what should happen.
	_ = os.Remove(dir)

	return true, nil
}

// DeleteClusterState removes the saved state for a cluster.
// This should be called during cluster deletion to clean up.
// Returns nil if the state does not exist (idempotent).
func DeleteClusterState(clusterName string) error {
	return withClusterStateLock(
		clusterName,
		func() error { return deleteClusterState(clusterName) },
	)
}

func deleteClusterState(clusterName string) error {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return err
	}

	err = os.RemoveAll(dir)
	if err != nil {
		return fmt.Errorf("failed to remove cluster state directory: %w", err)
	}

	return nil
}
