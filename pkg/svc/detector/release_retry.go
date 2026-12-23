package detector

import (
	"context"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

const (
	// releaseReadMaxAttempts bounds how often one read of the Helm releases is tried.
	releaseReadMaxAttempts = 3

	// releaseReadMaxDelay caps the growing wait between two attempts.
	releaseReadMaxDelay = 5 * time.Second
)

// retryingHelmClient repeats a read of the Helm releases that failed on a transient network
// error, so one dropped response does not fail the whole update. Other errors return at once.
type retryingHelmClient struct {
	helm.Interface

	delay time.Duration
}

func (c *retryingHelmClient) ListReleases(ctx context.Context) ([]helm.ReleaseInfo, error) {
	return retryRead(ctx, c.delay, func() ([]helm.ReleaseInfo, error) {
		return c.Interface.ListReleases(ctx)
	})
}

func (c *retryingHelmClient) ReleaseExists(
	ctx context.Context,
	name, namespace string,
) (bool, error) {
	return retryRead(ctx, c.delay, func() (bool, error) {
		return c.Interface.ReleaseExists(ctx, name, namespace)
	})
}

func (c *retryingHelmClient) GetReleaseValues(
	ctx context.Context,
	name, namespace string,
) (map[string]any, error) {
	return retryRead(ctx, c.delay, func() (map[string]any, error) {
		return c.Interface.GetReleaseValues(ctx, name, namespace)
	})
}

// isRetryableRead reports whether repeating a read can help. The dropped-response rule stays here
// rather than in netretry: the installers share that list, and after a dropped response nobody
// knows whether an install or upgrade changed anything.
func isRetryableRead(err error) bool {
	// client-go words both forms of a dropped response this way.
	if strings.Contains(err.Error(), "when reading response body") {
		return true
	}

	// The API answered and refused. Its message can still contain a number such as 500.
	if apierrors.IsForbidden(err) || apierrors.IsUnauthorized(err) {
		return false
	}

	return netretry.IsRetryable(err)
}

func retryRead[T any](
	ctx context.Context,
	delay time.Duration,
	read func() (T, error),
) (T, error) {
	var result T

	err := netretry.Do(
		ctx, releaseReadMaxAttempts, delay, max(delay, releaseReadMaxDelay),
		func() error {
			var readErr error

			result, readErr = read()

			return readErr
		},
		netretry.WithRetryable(isRetryableRead),
	)

	return result, err //nolint:wrapcheck // Callers add the component they were detecting.
}
