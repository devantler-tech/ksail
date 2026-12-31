package state

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/gofrs/flock"
)

const (
	eksLockRetryInterval      = 25 * time.Millisecond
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
) (result error) {
	err := ctx.Err()
	if err != nil {
		return fmt.Errorf("acquire EKS lifecycle lock: %w", err)
	}

	path, err := namedLockPath(clusterName, "eks")
	if err != nil {
		return err
	}

	lock := flock.New(path, flock.SetPermissions(filePermissions))

	defer func() {
		result = errors.Join(result, closeNamedLock(lock, "EKS lifecycle"))
	}()

	lockCtx, cancel := context.WithTimeout(ctx, DefaultEKSLifecycleLockTimeout)
	defer cancel()

	err = fsutil.WithOwner(path, func() error {
		_, lockErr := lock.TryLockContext(lockCtx, eksLockRetryInterval)
		if lockErr != nil {
			return fmt.Errorf("wait for EKS lifecycle operation on %q: %w", clusterName, lockErr)
		}

		return nil
	})
	if err != nil {
		return fmt.Errorf("lock EKS lifecycle: %w", err)
	}

	// Cancellation can race the successful OS lock attempt. Do not enter the transition after it.
	err = lockCtx.Err()
	if err != nil {
		return fmt.Errorf("enter EKS lifecycle operation: %w", err)
	}

	cancel()

	return action()
}

func withClusterStateLock(clusterName string, action func() error) error {
	return withFileLock(
		clusterName,
		clusterStateLockScope,
		clusterStateLockOperation,
		func(path string, lock *flock.Flock) error {
			// The legacy state APIs have no caller context. Bound the wait using the same
			// file lock and retry interval as receipt operations, which have a context.
			deadline := time.Now().Add(DefaultEKSLifecycleLockTimeout)

			err := fsutil.WithOwner(path, func() error {
				return tryClusterStateLock(clusterName, lock, deadline)
			})
			if err != nil {
				return fmt.Errorf("lock cluster state: %w", err)
			}

			if !time.Now().Before(deadline) {
				return fmt.Errorf("enter cluster state operation: %w", context.DeadlineExceeded)
			}

			return nil
		},
		action,
	)
}

func tryClusterStateLock(clusterName string, lock *flock.Flock, deadline time.Time) error {
	for time.Now().Before(deadline) {
		locked, err := lock.TryLock()
		if err != nil {
			return fmt.Errorf("wait for cluster state operation on %q: %w", clusterName, err)
		}

		if locked {
			return nil
		}

		time.Sleep(min(time.Until(deadline), eksLockRetryInterval))
	}

	return fmt.Errorf(
		"wait for cluster state operation on %q: %w",
		clusterName,
		context.DeadlineExceeded,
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

	return withFileLock(clusterName, scope, operation, func(path string, lock *flock.Flock) error {
		lockCtx, cancel := context.WithTimeout(ctx, DefaultEKSLifecycleLockTimeout)
		defer cancel()

		err := fsutil.WithOwner(path, func() error {
			_, lockErr := lock.TryLockContext(lockCtx, eksLockRetryInterval)
			if lockErr != nil {
				return fmt.Errorf(
					"wait for %s operation on %q: %w",
					operation,
					clusterName,
					lockErr,
				)
			}

			return nil
		})
		if err != nil {
			return fmt.Errorf("lock %s: %w", operation, err)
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
	acquire func(string, *flock.Flock) error,
	action func() error,
) (result error) {
	path, err := namedLockPath(clusterName, scope)
	if err != nil {
		return err
	}

	lock := flock.New(path, flock.SetPermissions(filePermissions))

	defer func() {
		result = errors.Join(result, closeNamedLock(lock, operation))
	}()

	err = acquire(path, lock)
	if err != nil {
		return err
	}

	return action()
}

func closeNamedLock(lock *flock.Flock, operation string) error {
	err := lock.Close()
	if err != nil {
		return fmt.Errorf("release %s lock: %w", operation, err)
	}

	return nil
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

	err = fsutil.MkdirAll(dir, dirPermissions)
	if err != nil {
		return "", fmt.Errorf("create cluster lock directory: %w", err)
	}

	path, err := fsutil.EvalCanonicalPath(filepath.Join(dir, clusterName+".lock"))
	if err != nil {
		return "", fmt.Errorf("resolve cluster lock path: %w", err)
	}

	return path, nil
}
