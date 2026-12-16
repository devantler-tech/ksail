package hetzner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"k8s.io/apimachinery/pkg/util/wait"
)

// DefaultChangeTypeTimeout bounds one change_type action. Hetzner may move the
// server to another host to give it the new type, which takes longer than an
// ordinary power action.
const DefaultChangeTypeTimeout = 20 * time.Minute

// ErrServerNotFound is returned when a server KSail is about to act on no
// longer exists.
var ErrServerNotFound = errors.New("server not found")

// GetServerType looks up a server type by name.
func (p *Provider) GetServerType(ctx context.Context, name string) (*hcloud.ServerType, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	serverType, err := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.ServerType, error) {
			serverType, _, err := p.client.ServerType.GetByName(ctx, name)

			return serverType, err //nolint:wrapcheck // wrapped below, after retries
		},
	)
	if err != nil {
		return nil, fmt.Errorf("looking up server type %q: %w", name, err)
	}

	if serverType == nil {
		return nil, fmt.Errorf("%w: %q", ErrServerTypeNotFound, name)
	}

	return serverType, nil
}

// InPlaceRescaleBlocker returns why the server cannot be given the desired
// type in place while keeping its disk, or an empty string when it can.
//
// Hetzner changes a powered-off server's type with change_type. With
// upgrade_disk=false the server keeps its disk, addresses and identity, and the
// change can be reversed later, but only when the new type has the same CPU
// architecture and storage type and a disk at least as large as the server's.
// The server must also boot its installed disk after the power cycle, so an
// attached ISO blocks it too.
func InPlaceRescaleBlocker(server *hcloud.Server, desired *hcloud.ServerType) string {
	switch {
	case server == nil:
		return "the server was not found"
	case desired == nil:
		return "the new server type was not found"
	case server.ServerType == nil:
		return "the server's current type is unknown"
	case server.ISO != nil:
		return "an ISO is attached, so a power cycle would boot it instead of the installed disk"
	default:
		return serverTypeCompatibility(server, desired)
	}
}

// serverTypeCompatibility returns why the desired type cannot take over the
// server's disk, or an empty string when it can.
func serverTypeCompatibility(server *hcloud.Server, desired *hcloud.ServerType) string {
	current := server.ServerType

	switch {
	case current.Architecture == "" || current.Architecture != desired.Architecture:
		return fmt.Sprintf("the CPU architecture changes from %q to %q",
			current.Architecture, desired.Architecture)
	case current.StorageType == "" || current.StorageType != desired.StorageType:
		return fmt.Sprintf("the storage type changes from %q to %q",
			current.StorageType, desired.StorageType)
	case server.PrimaryDiskSize <= 0:
		return "the server's disk size is unknown"
	case desired.Disk < server.PrimaryDiskSize:
		return fmt.Sprintf("%s has a %d GB disk, smaller than the server's %d GB",
			desired.Name, desired.Disk, server.PrimaryDiskSize)
	default:
		return ""
	}
}

// ServerTypeAvailableIn reports whether Hetzner offers the server type in the
// given location.
func ServerTypeAvailableIn(serverType *hcloud.ServerType, location string) bool {
	if serverType == nil || location == "" {
		return false
	}

	return len(availableLocations(serverType, []string{location})) > 0
}

// GetServerByID returns the server's current state, or ErrServerNotFound.
func (p *Provider) GetServerByID(ctx context.Context, serverID int64) (*hcloud.Server, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	server, err := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.Server, error) {
			server, _, err := p.client.Server.GetByID(ctx, serverID)

			return server, err //nolint:wrapcheck // wrapped below, after retries
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get server %d: %w", serverID, err)
	}

	if server == nil {
		return nil, fmt.Errorf("%w: %d", ErrServerNotFound, serverID)
	}

	return server, nil
}

// PowerOffServer stops one server: a graceful shutdown (ACPI signal) first, and
// a forced power off only when the server is still on after the graceful
// shutdown window, the same as StopNodes does for a whole cluster. A server
// that is already off is left alone.
func (p *Provider) PowerOffServer(ctx context.Context, server *hcloud.Server) error {
	current, err := p.GetServerByID(ctx, server.ID)
	if err != nil {
		return err
	}

	if current.Status == hcloud.ServerStatusOff {
		return nil
	}

	action, _, err := p.client.Server.Shutdown(ctx, current)
	if err != nil {
		return fmt.Errorf("failed to shutdown server %s: %w", current.Name, err)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return err
	}

	gracefulErr := p.waitForServerStatus(
		ctx, current, hcloud.ServerStatusOff, p.gracefulShutdownWindow(),
	)
	// Force the server off only when the graceful window itself ran out. An API
	// failure, or a caller that cancelled the stop, is returned unchanged.
	if gracefulErr == nil || !errors.Is(gracefulErr, ErrServerStatusTimeout) || ctx.Err() != nil {
		return gracefulErr
	}

	action, _, err = p.client.Server.Poweroff(ctx, current)
	if err != nil {
		return fmt.Errorf(
			"graceful shutdown of %s did not finish (%w), and forcing power off failed: %w",
			current.Name,
			gracefulErr,
			err,
		)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return err
	}

	return p.waitForServerStatus(ctx, current, hcloud.ServerStatusOff, DefaultActionTimeout)
}

// ChangeServerType gives a powered-off server the new type and keeps its disk
// (upgrade_disk=false), so the change can be reversed later.
func (p *Provider) ChangeServerType(
	ctx context.Context,
	server *hcloud.Server,
	serverType *hcloud.ServerType,
) error {
	if p.client == nil {
		return provider.ErrProviderUnavailable
	}

	action, _, err := p.client.Server.ChangeType(ctx, server, hcloud.ServerChangeTypeOpts{
		ServerType:  serverType,
		UpgradeDisk: false,
	})
	if err != nil {
		return fmt.Errorf("failed to change type of server %s to %s: %w",
			server.Name, serverType.Name, err)
	}

	return p.waitForActionWithin(ctx, action, DefaultChangeTypeTimeout)
}

// PowerOnServer starts one server and waits until Hetzner reports it running.
// A server that is already running is left alone.
func (p *Provider) PowerOnServer(ctx context.Context, server *hcloud.Server) error {
	current, err := p.GetServerByID(ctx, server.ID)
	if err != nil {
		return err
	}

	if current.Status == hcloud.ServerStatusRunning {
		return nil
	}

	action, _, err := p.client.Server.Poweron(ctx, current)
	if err != nil {
		return fmt.Errorf("failed to power on server %s: %w", current.Name, err)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return err
	}

	return p.waitForServerStatus(ctx, current, hcloud.ServerStatusRunning, DefaultActionTimeout)
}

// waitForServerStatus polls one server until it reaches the desired status.
func (p *Provider) waitForServerStatus(
	ctx context.Context,
	server *hcloud.Server,
	desiredStatus hcloud.ServerStatus,
	timeout time.Duration,
) error {
	var condErr error

	err := wait.PollUntilContextTimeout(
		ctx,
		DefaultPollingInterval,
		timeout,
		true,
		func(ctx context.Context) (bool, error) {
			current, checkErr := p.GetServerByID(ctx, server.ID)
			condErr = checkErr

			if checkErr != nil {
				return false, checkErr
			}

			return current.Status == desiredStatus, nil
		},
	)
	if err == nil {
		return nil
	}

	// A request that failed on its own is returned unchanged; one cut short by
	// the poll's deadline or the caller's cancellation is the timeout.
	if condErr != nil &&
		!errors.Is(condErr, context.DeadlineExceeded) && !errors.Is(condErr, context.Canceled) {
		return condErr
	}

	return fmt.Errorf(
		"%w %s (server %s): %w",
		ErrServerStatusTimeout,
		desiredStatus,
		server.Name,
		err,
	)
}
