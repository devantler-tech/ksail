package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
)

const (
	// EKSComponentStateVersion is the on-disk schema version for declarative EKS component state.
	EKSComponentStateVersion = 3
	// eksComponentStateFileNameFormat is account-and-region-scoped because EKS cluster names are
	// unique only within one AWS account and region.
	eksComponentStateFileNameFormat = "eks-components-%s-%s.json"
)

var (
	// ErrEKSComponentStateNotFound reports that no EKS component baseline exists.
	ErrEKSComponentStateNotFound = errors.New("EKS component state not found")
	// ErrInvalidEKSComponentState reports malformed or mismatched component state.
	ErrInvalidEKSComponentState = errors.New("invalid EKS component state")
)

// EKSComponentState preserves declarative choices that cannot be inferred
// unambiguously from the live EKS cluster.
type EKSComponentState struct {
	Version                                  int    `json:"version"`
	ClusterName                              string `json:"clusterName"`
	Region                                   string `json:"region"`
	AccountID                                string `json:"accountId"`
	AWSLoadBalancerControllerManaged         bool   `json:"awsLoadBalancerControllerManaged,omitzero"`          //nolint:lll // exact component ownership marker
	AWSLoadBalancerControllerReleaseIdentity string `json:"awsLoadBalancerControllerReleaseIdentity,omitempty"` //nolint:lll // Helm storage object UID
	AWSLoadBalancerControllerServiceAccount  string `json:"awsLoadBalancerControllerServiceAccount,omitempty"`  //nolint:lll // matches public EKS option key
}

// SaveEKSComponentState atomically persists an exact-account-and-region component baseline.
func SaveEKSComponentState(clusterName, region string, snapshot *EKSComponentState) error {
	accountID := ""
	if snapshot != nil {
		accountID = snapshot.AccountID
	}

	err := validateEKSComponentState(clusterName, region, accountID, snapshot)
	if err != nil {
		return err
	}

	statePath, err := eksComponentStatePath(clusterName, region, accountID)
	if err != nil {
		return err
	}

	err = fsutil.MkdirAll(filepath.Dir(statePath), dirPermissions)
	if err != nil {
		return fmt.Errorf("failed to create EKS component state directory: %w", err)
	}

	data, err := json.MarshalIndent(snapshot, "", "  ")
	if err != nil {
		return fmt.Errorf("failed to marshal EKS component state: %w", err)
	}

	err = fsutil.AtomicWriteFile(statePath, data, filePermissions)
	if err != nil {
		return fmt.Errorf("failed to write EKS component state: %w", err)
	}

	return nil
}

// LoadEKSComponentState reads and validates an exact-account-and-region component baseline. Normal
// callers omit accountID so the immutable ownership record supplies it; tests and migrations may
// provide one explicit account ID without creating a live ownership binding.
func LoadEKSComponentState(
	clusterName, region string,
	accountIDs ...string,
) (*EKSComponentState, error) {
	accountID, err := resolveEKSComponentAccountID(clusterName, region, accountIDs)
	if err != nil {
		return nil, err
	}

	statePath, err := eksComponentStatePath(clusterName, region, accountID)
	if err != nil {
		return nil, err
	}

	data, err := fsutil.ReadFileSafe(filepath.Dir(statePath), statePath)
	if err != nil {
		missingState := errors.Is(err, os.ErrNotExist)
		if errors.Is(err, fsutil.ErrPathOutsideBase) {
			_, statErr := os.Stat(statePath)
			missingState = errors.Is(statErr, os.ErrNotExist)
		}

		if missingState {
			return nil, fmt.Errorf(
				"%w: %s in %s",
				ErrEKSComponentStateNotFound,
				clusterName,
				region,
			)
		}

		return nil, fmt.Errorf("failed to read EKS component state: %w", err)
	}

	var snapshot EKSComponentState

	err = json.Unmarshal(data, &snapshot)
	if err != nil {
		return nil, fmt.Errorf(
			"unmarshal EKS component state: %w: %w",
			err,
			ErrInvalidEKSComponentState,
		)
	}

	err = validateEKSComponentState(clusterName, region, accountID, &snapshot)
	if err != nil {
		return nil, err
	}

	return &snapshot, nil
}

func validateEKSComponentState(
	clusterName, region, accountID string,
	snapshot *EKSComponentState,
) error {
	if snapshot == nil {
		return fmt.Errorf("%w: state is nil", ErrInvalidEKSComponentState)
	}

	clusterName = strings.TrimSpace(clusterName)
	region = strings.TrimSpace(region)
	accountID = strings.TrimSpace(accountID)

	if snapshot.Version != EKSComponentStateVersion ||
		strings.TrimSpace(snapshot.ClusterName) != clusterName ||
		strings.TrimSpace(snapshot.Region) != region ||
		strings.TrimSpace(snapshot.AccountID) != accountID ||
		!awsAccountIDPattern.MatchString(accountID) {
		return fmt.Errorf(
			"%w: identity or version does not match",
			ErrInvalidEKSComponentState,
		)
	}

	hasReleaseIdentity := strings.TrimSpace(
		snapshot.AWSLoadBalancerControllerReleaseIdentity,
	) != ""
	if snapshot.AWSLoadBalancerControllerManaged != hasReleaseIdentity {
		return fmt.Errorf(
			"%w: controller ownership and release identity do not match",
			ErrInvalidEKSComponentState,
		)
	}

	return nil
}

func eksComponentStatePath(clusterName, region, accountID string) (string, error) {
	accountID = strings.TrimSpace(accountID)
	if !awsAccountIDPattern.MatchString(accountID) {
		return "", fmt.Errorf("%w: invalid AWS account ID", ErrInvalidEKSComponentState)
	}

	return eksRegionScopedStatePath(
		clusterName,
		region,
		fmt.Sprintf(eksComponentStateFileNameFormat, accountID, "%s"),
	)
}

func resolveEKSComponentAccountID(
	clusterName, region string,
	accountIDs []string,
) (string, error) {
	if len(accountIDs) > 1 {
		return "", fmt.Errorf("%w: multiple AWS account IDs", ErrInvalidEKSComponentState)
	}

	if len(accountIDs) == 1 {
		accountID := strings.TrimSpace(accountIDs[0])
		if !awsAccountIDPattern.MatchString(accountID) {
			return "", fmt.Errorf("%w: invalid AWS account ID", ErrInvalidEKSComponentState)
		}

		return accountID, nil
	}

	ownership, err := LoadEKSOwnershipState(clusterName, region)
	if err != nil {
		if errors.Is(err, ErrEKSOwnershipStateNotFound) {
			return "", fmt.Errorf(
				"%w: %s in %s has no account binding",
				ErrEKSComponentStateNotFound,
				clusterName,
				region,
			)
		}

		return "", fmt.Errorf("resolve EKS component account binding: %w", err)
	}

	return ownership.AccountID, nil
}

func eksRegionScopedStatePath(clusterName, region, fileNameFormat string) (string, error) {
	dir, err := clusterStateDir(clusterName)
	if err != nil {
		return "", err
	}

	region = strings.TrimSpace(region)
	if region == "" || strings.Contains(region, "/") || strings.Contains(region, "\\") ||
		strings.Contains(region, "..") {
		return "", ErrInvalidRegion
	}

	return filepath.Join(dir, fmt.Sprintf(fileNameFormat, region)), nil
}

// DeleteEKSRegionState removes state scoped to one exact EKS target, retaining
// same-named clusters in other AWS regions, including their TTLs. The ClusterSpec
// file is name-scoped, so it is also removed: retaining it can misconfigure a later
// same-named cluster, while it cannot safely identify another region. A name-scoped
// TTL saved before TTLs were region-scoped is handled by eksRegionTTLPaths.
func DeleteEKSRegionState(clusterName, region string, accountIDs ...string) error {
	return withClusterStateLock(clusterName, func() error {
		return deleteEKSRegionState(clusterName, region, accountIDs)
	})
}

func deleteEKSRegionState(clusterName, region string, accountIDs []string) error {
	statePaths, err := eksRegionStatePaths(clusterName, region, accountIDs)
	if err != nil {
		return err
	}

	var cleanupErrs []error

	for _, statePath := range statePaths {
		removeErr := os.Remove(statePath)
		if removeErr != nil && !os.IsNotExist(removeErr) {
			cleanupErrs = append(cleanupErrs, fmt.Errorf(
				"remove EKS region state %q: %w",
				statePath,
				removeErr,
			))
		}
	}

	return errors.Join(cleanupErrs...)
}

// unboundEKSComponentStatePaths lists every account's component state for one region. The ownership
// record that binds an account is region-scoped, so when it is absent no account's baseline in this
// region belongs to a live local binding; keeping any of them would let a later ownership record for
// that account revive stale controller ownership.
func unboundEKSComponentStatePaths(clusterName, region string) ([]string, error) {
	probe, err := eksRegionScopedStatePath(clusterName, region, "%s")
	if err != nil {
		return nil, err
	}

	dir := filepath.Dir(probe)
	suffix := "-" + filepath.Base(probe) + ".json"

	exists, err := clusterStateDirExists(dir)
	if err != nil {
		return nil, err
	}

	if !exists {
		return nil, nil
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("list EKS component state: %w", err)
	}

	var paths []string

	for _, entry := range entries {
		accountID, hasPrefix := strings.CutPrefix(entry.Name(), "eks-components-")
		if entry.IsDir() || !hasPrefix {
			continue
		}

		accountID, hasSuffix := strings.CutSuffix(accountID, suffix)
		if hasSuffix && awsAccountIDPattern.MatchString(accountID) {
			paths = append(paths, filepath.Join(dir, entry.Name()))
		}
	}

	return paths, nil
}

// clusterStateDirExists reports whether a per-cluster state directory exists, and rejects one that
// resolves anywhere other than its own entry under the clusters root. Pattern-based cleanup removes
// whatever matching files it finds, so it must not follow a cluster directory that points elsewhere;
// a relocated state root still works because the root and the directory resolve together.
func clusterStateDirExists(dir string) (bool, error) {
	_, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("inspect cluster state directory: %w", err)
	}

	canonicalRoot, err := fsutil.EvalCanonicalPath(filepath.Dir(dir))
	if err != nil {
		return false, fmt.Errorf("resolve cluster state root: %w", err)
	}

	canonicalDir, err := fsutil.EvalCanonicalPath(dir)
	if err != nil {
		return false, fmt.Errorf("resolve cluster state directory: %w", err)
	}

	if canonicalDir != filepath.Join(canonicalRoot, filepath.Base(dir)) {
		return false, fmt.Errorf(
			"%w: %s resolves to %s",
			fsutil.ErrPathOutsideBase,
			dir,
			canonicalDir,
		)
	}

	return true, nil
}

// eksRegionStatePaths lists every state file belonging to one exact EKS target. A target with no
// ownership record and no explicit account ID has no bound account, so every account's component
// state for that region is returned instead of one; its region-scoped and name-scoped state is
// returned either way.
func eksRegionStatePaths(clusterName, region string, accountIDs []string) ([]string, error) {
	var paths []string

	accountID, err := resolveEKSComponentAccountID(clusterName, region, accountIDs)
	if err != nil && !errors.Is(err, ErrEKSComponentStateNotFound) {
		return nil, err
	}

	if accountID != "" {
		componentPath, pathErr := eksComponentStatePath(clusterName, region, accountID)
		if pathErr != nil {
			return nil, pathErr
		}

		paths = append(paths, componentPath)
	} else {
		unboundPaths, listErr := unboundEKSComponentStatePaths(clusterName, region)
		if listErr != nil {
			return nil, listErr
		}

		paths = append(paths, unboundPaths...)
	}

	nodegroupPath, err := eksNodegroupStatePath(clusterName, region)
	if err != nil {
		return nil, err
	}

	ownershipPath, err := eksOwnershipStatePath(clusterName, region)
	if err != nil {
		return nil, err
	}

	ttlPaths, err := eksRegionTTLPaths(clusterName, region)
	if err != nil {
		return nil, err
	}

	specPath, err := clusterStatePath(clusterName)
	if err != nil {
		return nil, err
	}

	paths = append(paths, nodegroupPath, ownershipPath)
	paths = append(paths, ttlPaths...)

	return append(paths, specPath), nil
}
