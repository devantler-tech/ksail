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

const (
	lockRetryInterval         = 25 * time.Millisecond
	clusterStateLockScope     = "state"
	clusterStateLockOperation = "cluster state"
)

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
	return withFileLock(
		clusterName,
		clusterStateLockScope,
		clusterStateLockOperation,
		func(lock *flock.Flock) error {
			// The legacy state APIs have no caller context. Bound the wait using the same
			// file lock and retry interval as receipt operations, which have a context.
			deadline := time.Now().Add(DefaultEKSLifecycleLockTimeout)
			for time.Now().Before(deadline) {
				locked, err := lock.TryLock()
				if err != nil {
					return fmt.Errorf(
						"wait for cluster state operation on %q: %w",
						clusterName,
						err,
					)
				}

				if locked {
					if !time.Now().Before(deadline) {
						return fmt.Errorf(
							"enter cluster state operation: %w",
							context.DeadlineExceeded,
						)
					}

					return nil
				}

				time.Sleep(min(time.Until(deadline), lockRetryInterval))
			}

			return fmt.Errorf(
				"wait for cluster state operation on %q: %w",
				clusterName,
				context.DeadlineExceeded,
			)
		},
		action,
	)
}

func withNamedLock(
	ctx context.Context,
	clusterName, scope, operation string,
	action func() error,
) error {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("acquire %s lock: %w", operation, err)
	}

	return withFileLock(clusterName, scope, operation, func(lock *flock.Flock) error {
		lockCtx, cancel := context.WithTimeout(ctx, DefaultEKSLifecycleLockTimeout)
		defer cancel()

		_, err := lock.TryLockContext(lockCtx, lockRetryInterval)
		if err != nil {
			return fmt.Errorf("wait for %s operation on %q: %w", operation, clusterName, err)
		}

		// Cancellation can race acquisition. Do not enter the transition after it.
		err = lockCtx.Err()
		if err != nil {
			return fmt.Errorf("enter %s operation: %w", operation, err)
		}

		return nil
	}, action)
}

func withFileLock(
	clusterName, scope, operation string,
	acquire func(*flock.Flock) error,
	action func() error,
) (result error) {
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

	err = acquire(lock)
	if err != nil {
		return err
	}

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
