package docker

import (
	"context"
	"fmt"
	"io"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/pkg/jsonmessage"
)

// PullImage performs a single Docker image pull and consumes the output stream.
// This is the shared implementation used by both the registry manager and the Talos provisioner.
func PullImage(ctx context.Context, dockerClient Client, imageName string) error {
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
