package docker

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"time"

	"github.com/docker/docker/client"
)

// Error definitions for container engine operations.
var (
	// ErrAPIClientNil is returned when apiClient is nil.
	ErrAPIClientNil = errors.New("apiClient cannot be nil")

	// ErrUnexpectedDockerClientType is returned when the Docker client has an unexpected concrete type.
	ErrUnexpectedDockerClientType = errors.New("unexpected docker client type")
)

// GetDockerClient creates a Docker client using environment configuration.
func GetDockerClient() (Client, error) {
	dockerClient, err := client.NewClientWithOpts(
		client.FromEnv,
		client.WithAPIVersionNegotiation(),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Docker client: %w", err)
	}

	return dockerClient, nil
}

// CLIHasServer reports whether the Docker CLI can read the server version on its active context.
// Unlike the SDK's environment configuration, the CLI also reads the selected Docker context.
func CLIHasServer(ctx context.Context) bool {
	cmd := exec.CommandContext(ctx, "docker", "version", "--format", "{{.Server.Version}}")
	// An SSH subprocess can keep the output pipe open after the CLI has been killed.
	cmd.WaitDelay = time.Second

	output, err := cmd.Output()

	return err == nil && len(bytes.TrimSpace(output)) > 0
}

// GetConcreteDockerClient creates a Docker client and returns the concrete *client.Client type.
// This is useful for callers that need the concrete type rather than the narrow Client interface
// (the Kind and VCluster SDK injection points).
func GetConcreteDockerClient() (*client.Client, error) {
	dockerClient, err := GetDockerClient()
	if err != nil {
		return nil, err
	}

	clientPtr, ok := dockerClient.(*client.Client)
	if !ok {
		return nil, fmt.Errorf("%w: %T", ErrUnexpectedDockerClientType, dockerClient)
	}

	return clientPtr, nil
}
