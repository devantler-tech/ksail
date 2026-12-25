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

	// client-go words a broken answer in two ways. When the connection to it breaks: "unexpected
	// error when reading response body. Please retry. Original error: stream error: stream ID 11;
	// INTERNAL_ERROR". When something in front of the API server answers that its own connection
	// broke: "an error on the server ("stream error: stream ID 7; PROTOCOL_ERROR; received from
	// peer") has prevented the request from succeeding".
	droppedResponseText = "error when reading response body"
	brokenStreamText    = "an error on the server (\"stream error:"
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

// Get reads one release record. Helm's storage interface passes no context, so in these three the
// attempts alone bound the wait.
func (r retryingReleaseReads) Get(key string) (helmv4release.Releaser, error) {
	return retryDroppedRead(context.Background(), func() (helmv4release.Releaser, error) {
		return r.Driver.Get(key)
	})
}

// List reads the release records that filter accepts.
func (r retryingReleaseReads) List(
	filter func(helmv4release.Releaser) bool,
) ([]helmv4release.Releaser, error) {
	return retryDroppedRead(context.Background(), func() ([]helmv4release.Releaser, error) {
		return r.Driver.List(filter)
	})
}

// Query reads the release records with the given labels.
func (r retryingReleaseReads) Query(labels map[string]string) ([]helmv4release.Releaser, error) {
	return retryDroppedRead(context.Background(), func() ([]helmv4release.Releaser, error) {
		return r.Driver.Query(labels)
	})
}

func retryDroppedRead[T any](ctx context.Context, read func() (T, error)) (T, error) {
	var result T

	err := netretry.Do(
		ctx,
		releaseReadAttempts,
		releaseReadRetryBaseWait,
		releaseReadRetryMaxWait,
		func() error {
			var readErr error

			result, readErr = read()

			return readErr
		},
		netretry.WithRetryable(IsDroppedResponse),
	)

	return result, err //nolint:wrapcheck // Helm compares storage errors by identity
}

// IsDroppedResponse reports whether the API server's answer was lost on its way to KSail. For a
// write, that leaves unknown whether the cluster changed, so only a read may be repeated.
func IsDroppedResponse(err error) bool {
	return err != nil && (strings.Contains(err.Error(), droppedResponseText) ||
		strings.Contains(err.Error(), brokenStreamText))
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
