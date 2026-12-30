package docker

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/pkg/jsonmessage"
)

const (
	registryPullAttempts   = 4
	registryPullFirstDelay = time.Second
	registryPullMaxDelay   = 4 * time.Second
)

// PullImage pulls an image and consumes the output stream. Kubernetes registry
// quota errors get a bounded retry for host-side pulls that bypass the node mirror.
// This is the shared implementation used by both the registry manager and the Talos provisioner.
func PullImage(ctx context.Context, dockerClient Client, imageName string) error {
	if !strings.HasPrefix(imageName, "registry.k8s.io/") {
		return pullImageOnce(ctx, dockerClient, imageName)
	}

	err := netretry.Do(ctx, registryPullAttempts, registryPullFirstDelay, registryPullMaxDelay,
		func() error { return pullImageOnce(ctx, dockerClient, imageName) },
		netretry.WithRetryable(func(err error) bool {
			// The daemon can send the upstream HTTP error in either the API error
			// or the JSON progress stream, with no Retry-After header attached.
			return strings.Contains(err.Error(), "429 Too Many Requests")
		}),
	)
	if err != nil {
		return fmt.Errorf("pull from Kubernetes registry: %w", err)
	}

	return nil
}

func pullImageOnce(ctx context.Context, dockerClient Client, imageName string) error {
	reader, err := dockerClient.ImagePull(ctx, imageName, image.PullOptions{})
	if err != nil {
		return fmt.Errorf("image pull request: %w", err)
	}

	// Reading the output to the end completes the download. Docker reports a pull that fails
	// after it started as a record in this output, not as an error from ImagePull.
	err = jsonmessage.DisplayJSONMessagesStream(reader, io.Discard, 0, false, nil)
	closeErr := reader.Close()

	if err != nil {
		return fmt.Errorf("reading image pull output: %w", err)
	}

	if closeErr != nil {
		return fmt.Errorf("closing image pull reader: %w", closeErr)
	}

	return nil
}
