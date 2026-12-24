package helm

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	helmv4action "helm.sh/helm/v4/pkg/action"
	helmv4release "helm.sh/helm/v4/pkg/release"
	helmv4driver "helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/cli-runtime/pkg/genericclioptions"
)

const (
	releaseReadAttempts      = 3
	releaseReadRetryBaseWait = 1 * time.Second
	releaseReadRetryMaxWait  = 5 * time.Second

	// droppedResponseText is what client-go reports when the connection breaks while it
	// reads an answer, for example "unexpected error when reading response body. Please
	// retry. Original error: stream error: stream ID 11; INTERNAL_ERROR".
	droppedResponseText = "error when reading response body"
)

// initActionConfig points cfg at the release storage of one namespace, with reads that
// survive a dropped response.
func initActionConfig(
	cfg *helmv4action.Configuration,
	getter genericclioptions.RESTClientGetter,
	namespace string,
) error {
	err := cfg.Init(getter, namespace, configuredReleaseStorageDriver())
	if err != nil {
		return fmt.Errorf("init helm action config: %w", err)
	}

	// Helm recognizes its memory driver by type to keep its releases across
	// initializations, and that driver makes no requests to retry.
	if _, inMemory := cfg.Releases.Driver.(*helmv4driver.Memory); !inMemory {
		cfg.Releases.Driver = retryingReleaseReads{Driver: cfg.Releases.Driver}
	}

	return nil
}

// retryingReleaseReads repeats a read of the release records when its response was dropped.
// Helm reads them at several points of an install or upgrade, so the retry sits here, where
// it covers each of those reads and can never repeat a write. The chart install retry does
// not match this error on purpose: a dropped answer to a write leaves unknown whether the
// cluster changed. Other temporary failures stay with that outer retry. See #9002.
type retryingReleaseReads struct {
	helmv4driver.Driver
}

// Get reads one release record.
func (r retryingReleaseReads) Get(key string) (helmv4release.Releaser, error) {
	return retryDroppedRead(func() (helmv4release.Releaser, error) {
		return r.Driver.Get(key)
	})
}

// List reads the release records that filter accepts.
func (r retryingReleaseReads) List(
	filter func(helmv4release.Releaser) bool,
) ([]helmv4release.Releaser, error) {
	return retryDroppedRead(func() ([]helmv4release.Releaser, error) {
		return r.Driver.List(filter)
	})
}

// Query reads the release records with the given labels.
func (r retryingReleaseReads) Query(labels map[string]string) ([]helmv4release.Releaser, error) {
	return retryDroppedRead(func() ([]helmv4release.Releaser, error) {
		return r.Driver.Query(labels)
	})
}

func retryDroppedRead[T any](read func() (T, error)) (T, error) {
	var result T

	// Helm's storage interface passes no context, so the attempts bound the wait.
	err := netretry.Do(
		context.Background(),
		releaseReadAttempts,
		releaseReadRetryBaseWait,
		releaseReadRetryMaxWait,
		func() error {
			var readErr error

			result, readErr = read()

			return readErr
		},
		netretry.WithRetryable(isDroppedResponse),
	)

	return result, err //nolint:wrapcheck // Helm compares storage errors by identity
}

func isDroppedResponse(err error) bool {
	return err != nil && strings.Contains(err.Error(), droppedResponseText)
}

// releaseRecorded reports whether the cluster holds any revision of a release. Only Helm's
// "release not found" means it does not. Any other failure is an error, because installing
// over a release that could not be read is wrong.
func (c *Client) releaseRecorded(releaseName string) (bool, error) {
	history := helmv4action.NewHistory(c.actionConfig)
	history.Max = 1

	releases, err := history.Run(releaseName)
	if errors.Is(err, helmv4driver.ErrReleaseNotFound) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("look up release %q: %w", releaseName, err)
	}

	return len(releases) > 0, nil
}
