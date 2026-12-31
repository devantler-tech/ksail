package state

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/gofrs/flock"
)

const eksLockRetryInterval = 25 * time.Millisecond

// DefaultEKSLifecycleLockTimeout lets brief contention settle while returning a retryable failure
// when another long-running transition owns the cluster. It only bounds acquisition, not the action.
const DefaultEKSLifecycleLockTimeout = 30 * time.Second

// WithEKSLifecycleLock serializes an EKS lifecycle transition across processes using this user's
// state store. The name-scoped lock covers region/ownership resolution as well as mutations:
// spec.json and the local API are keyed by name, so account or region selectors cannot safely
// partition access to that shared state. This lock does not replace immutable AWS identity checks.
//
// Lock files live outside the removable cluster directory and are never unlinked. The operating
// system releases ownership on process exit; an existing file does not indicate a stale lock.
// Acquisition waits at most DefaultEKSLifecycleLockTimeout, or the caller's shorter deadline.
func WithEKSLifecycleLock(
	ctx context.Context,
	clusterName string,
	action func() error,
) error {
	return withNamedLock(ctx, clusterName, "eks", "EKS lifecycle", action)
}

func withClusterStateLock(clusterName string, action func() error) error {
	return withNamedLock(context.Background(), clusterName, "state", "cluster state", action)
}

func withNamedLock(
	ctx context.Context,
	clusterName, scope, operation string,
	action func() error,
) (result error) {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("acquire %s lock: %w", operation, err)
	}

	path, err := namedLockPath(clusterName, scope)
	if err != nil {
		return err
	}

	lock := flock.New(path, flock.SetPermissions(filePermissions))

	defer func() {
		closeErr := lock.Close()
		if closeErr != nil {
			result = errors.Join(result, fmt.Errorf("release %s lock: %w", operation, closeErr))
		}
	}()

	lockCtx, cancel := context.WithTimeout(ctx, DefaultEKSLifecycleLockTimeout)
	defer cancel()

	_, err = lock.TryLockContext(lockCtx, eksLockRetryInterval)
	if err != nil {
		return fmt.Errorf("wait for %s operation on %q: %w", operation, clusterName, err)
	}

	// Cancellation can race the successful OS lock attempt. Do not enter the transition after it.
	err = lockCtx.Err()
	if err != nil {
		return fmt.Errorf("enter %s operation: %w", operation, err)
	}

	cancel()

	return action()
}

// namedLockPath validates the name and keeps the lock outside removable cluster state.
func namedLockPath(clusterName, scope string) (string, error) {
	if strings.TrimSpace(clusterName) == "" || clusterName == "." {
		return "", ErrInvalidClusterName
	}

	clusterDir, err := clusterStateDir(clusterName)
	if err != nil {
		return "", err
	}

	dir := filepath.Join(filepath.Dir(filepath.Dir(clusterDir)), "locks", scope)

	err = os.MkdirAll(dir, dirPermissions)
	if err != nil {
		return "", fmt.Errorf("create cluster lock directory: %w", err)
	}

	path, err := fsutil.EvalCanonicalPath(filepath.Join(dir, clusterName+".lock"))
	if err != nil {
		return "", fmt.Errorf("resolve cluster lock path: %w", err)
	}

	return path, nil
}
