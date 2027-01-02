package hetzner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	"k8s.io/apimachinery/pkg/util/wait"
)

// Default timeouts for Hetzner operations.
const (
	// DefaultActionTimeout is the timeout for waiting on Hetzner actions.
	DefaultActionTimeout = 5 * time.Minute
	// DefaultGracefulShutdownTimeout is how long StopNodes waits for a graceful
	// (ACPI) shutdown before it powers off the servers that are still on.
	DefaultGracefulShutdownTimeout = 3 * time.Minute
	// DefaultOperationTimeout is the timeout for individual operations.
	DefaultOperationTimeout = 2 * time.Minute
	// DefaultPollingInterval is the interval between status checks.
	DefaultPollingInterval = 2 * time.Second
	// DefaultDeleteRetryDelay is the delay between delete retry attempts.
	DefaultDeleteRetryDelay = 2 * time.Second
	// DefaultPreDeleteDelay is the delay before deleting infrastructure resources.
	DefaultPreDeleteDelay = 5 * time.Second
	// MaxDeleteRetries is the maximum number of retries for resource deletion.
	MaxDeleteRetries = 5
	// DefaultFirewallReleaseTimeout is how long deletion waits for Hetzner to release the
	// firewall of deleted servers. More than two minutes has been seen.
	DefaultFirewallReleaseTimeout = 10 * time.Minute
	// IPv4CIDRBits is the number of bits in an IPv4 CIDR mask for 0.0.0.0/0.
	IPv4CIDRBits = 32
	// IPv6CIDRBits is the number of bits in an IPv6 CIDR mask for ::/0.
	IPv6CIDRBits = 128
	// DefaultMaxServerCreateRetries is the number of retry attempts for server creation.
	DefaultMaxServerCreateRetries = 3
	// DefaultMaxAvailabilityCheckRetries is the number of attempts for the server-type
	// availability precheck. When a server type is temporarily unavailable in all
	// configured locations, the check is retried with backoff so transient Hetzner
	// capacity shortages have a chance to clear before create/scale operations abort.
	DefaultMaxAvailabilityCheckRetries = 5
	// DefaultRetryBaseDelay is the base delay for exponential backoff.
	DefaultRetryBaseDelay = 2 * time.Second
	// DefaultRetryMaxDelay is the maximum delay between retry attempts.
	DefaultRetryMaxDelay = 10 * time.Second
	// DefaultTransientRetryCount is the number of retries for transient Hetzner API errors.
	DefaultTransientRetryCount = 3
)

// ErrHetznerActionFailed indicates that a Hetzner action failed.
var ErrHetznerActionFailed = errors.New("hetzner action failed")

// ErrServerStatusTimeout indicates that servers did not reach a status in time.
var ErrServerStatusTimeout = errors.New("timeout waiting for servers to reach status")

// Provider implements provider.Provider for Hetzner Cloud servers.
type Provider struct {
	client *hcloud.Client
	// gracefulShutdownTimeout overrides DefaultGracefulShutdownTimeout when positive.
	gracefulShutdownTimeout time.Duration
	// logWriter receives notices about resources cleanup leaves in place. Nil
	// discards them.
	logWriter io.Writer
}

// NewProvider creates a new Hetzner Cloud provider with the given client.
func NewProvider(client *hcloud.Client) *Provider {
	return &Provider{
		client: client,
	}
}

// NewProviderFromToken creates a new Hetzner Cloud provider using an API token.
func NewProviderFromToken(token string) *Provider {
	client := hcloud.NewClient(hcloud.WithToken(token))

	return &Provider{
		client: client,
	}
}

// SetLogWriter sets where the provider reports resources that cluster cleanup
// keeps because KSail does not own them. A nil writer discards the notices.
func (p *Provider) SetLogWriter(writer io.Writer) {
	p.logWriter = writer
}

// StartNodes starts all servers for the given cluster.
func (p *Provider) StartNodes(ctx context.Context, clusterName string) error {
	return p.forEachServer(ctx, clusterName, func(server *hcloud.Server) (*hcloud.Action, error) {
		// Skip if already running
		if server.Status == hcloud.ServerStatusRunning {
			return nil, nil
		}

		action, _, err := p.client.Server.Poweron(ctx, server)
		if err != nil {
			return nil, fmt.Errorf("failed to power on server %s: %w", server.Name, err)
		}

		return action, nil
	})
}

// StopNodes stops all servers for the given cluster.
//
// It sends a graceful shutdown (ACPI signal) and waits up to the graceful
// shutdown timeout for every server to be off. Servers still on after that
// window are powered off, the same as pulling the plug, so a node whose
// operating system never finishes its shutdown cannot leave the cluster
// half-stopped.
func (p *Provider) StopNodes(ctx context.Context, clusterName string) error {
	err := p.forEachServer(ctx, clusterName, func(server *hcloud.Server) (*hcloud.Action, error) {
		// Skip if already off
		if server.Status == hcloud.ServerStatusOff {
			return nil, provider.ErrSkipAction
		}

		action, _, shutdownErr := p.client.Server.Shutdown(ctx, server)
		if shutdownErr != nil {
			return nil, fmt.Errorf("failed to shutdown server %s: %w", server.Name, shutdownErr)
		}

		return action, nil
	})
	if err != nil {
		return err
	}

	gracefulErr := p.waitForServersStatus(
		ctx,
		clusterName,
		hcloud.ServerStatusOff,
		p.gracefulShutdownWindow(),
	)
	// Force servers off only when the graceful window itself ran out. An API
	// failure, or a caller that cancelled the stop, is returned unchanged.
	if gracefulErr == nil || !errors.Is(gracefulErr, ErrServerStatusTimeout) || ctx.Err() != nil {
		return gracefulErr
	}

	err = p.forEachServer(ctx, clusterName, func(server *hcloud.Server) (*hcloud.Action, error) {
		if server.Status == hcloud.ServerStatusOff {
			return nil, provider.ErrSkipAction
		}

		action, _, poweroffErr := p.client.Server.Poweroff(ctx, server)
		if poweroffErr != nil {
			return nil, fmt.Errorf("failed to power off server %s: %w", server.Name, poweroffErr)
		}

		return action, nil
	})
	if err != nil {
		return fmt.Errorf("graceful shutdown did not finish (%w), and forcing power off failed: %w",
			gracefulErr, err)
	}

	return p.waitForServersStatus(ctx, clusterName, hcloud.ServerStatusOff, DefaultActionTimeout)
}

// gracefulShutdownWindow returns how long StopNodes waits for an ACPI shutdown.
//
//nolint:funcorder // Grouped with StopNodes for logical code organization
func (p *Provider) gracefulShutdownWindow() time.Duration {
	if p.gracefulShutdownTimeout > 0 {
		return p.gracefulShutdownTimeout
	}

	return DefaultGracefulShutdownTimeout
}

// waitForServersStatus polls until all servers in the cluster reach the desired status.
//
//nolint:funcorder // Grouped with StopNodes for logical code organization
func (p *Provider) waitForServersStatus(
	ctx context.Context,
	clusterName string,
	desiredStatus hcloud.ServerStatus,
	timeout time.Duration,
) error {
	var (
		condErr error
		pollErr error
	)

	err := wait.PollUntilContextTimeout(
		ctx,
		DefaultPollingInterval,
		timeout,
		false, // match the legacy ticker: wait one interval before the first check.
		func(ctx context.Context) (bool, error) {
			ready, checkErr := p.allServersAtStatus(ctx, clusterName, desiredStatus)
			// Keep both observations: matching context sentinels do not prove
			// the poll caused the request failure, so never replace its error.
			condErr = checkErr
			pollErr = ctx.Err()

			return ready, checkErr
		},
	)
	if err == nil {
		return nil
	}

	// API failures without a matching poll interruption remain unchanged.
	// When the poll also stopped with a matching context error, add the
	// timeout diagnostic around the complete request error so neither
	// observation loses its cause.
	if condErr != nil && (pollErr == nil || !errors.Is(condErr, pollErr)) {
		return condErr
	}

	return fmt.Errorf(
		"%w %s: %w",
		ErrServerStatusTimeout,
		desiredStatus,
		err,
	)
}

//nolint:funcorder // Helper for waitForServersStatus, grouped for logical code organization
func (p *Provider) allServersAtStatus(
	ctx context.Context,
	clusterName string,
	desiredStatus hcloud.ServerStatus,
) (bool, error) {
	nodes, err := p.ListNodes(ctx, clusterName)
	if err != nil {
		return false, fmt.Errorf("failed to list nodes: %w", err)
	}

	for _, node := range nodes {
		server, err := retryTransientHetznerOperation(
			ctx,
			DefaultTransientRetryCount,
			p.calculateRetryDelay,
			func() (*hcloud.Server, error) {
				server, _, err := p.client.Server.GetByName(ctx, node.Name)
				if err != nil {
					return nil, fmt.Errorf("failed to get server %s: %w", node.Name, err)
				}

				return server, nil
			},
		)
		if err != nil {
			return false, err
		}

		if server != nil && server.Status != desiredStatus {
			return false, nil
		}
	}

	return true, nil
}

// ListNodes returns all nodes for the given cluster based on labels.
func (p *Provider) ListNodes(ctx context.Context, clusterName string) ([]provider.NodeInfo, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	// Use label selector to filter servers
	labelSelector := fmt.Sprintf("%s=true,%s=%s", LabelOwned, LabelClusterName, clusterName)

	servers, err := p.listServersByLabelSelector(ctx, labelSelector)
	if err != nil {
		return nil, err
	}

	nodes := make([]provider.NodeInfo, 0, len(servers))

	for _, server := range servers {
		nodeType := server.Labels[LabelNodeType]

		var serverType string
		if server.ServerType != nil {
			serverType = server.ServerType.Name
		}

		nodes = append(nodes, provider.NodeInfo{
			Name:        server.Name,
			ClusterName: clusterName,
			Role:        normalizeNodeRole(nodeType),
			State:       string(server.Status),
			ServerType:  serverType,
		})
	}

	return nodes, nil
}

// normalizeNodeRole maps Hetzner-specific node type label values to the
// canonical role strings defined by provider.NodeInfo (control-plane, worker).
func normalizeNodeRole(hetznerNodeType string) string {
	if hetznerNodeType == NodeTypeControlPlane {
		return "control-plane"
	}

	return hetznerNodeType
}

// ListAllClusters returns the names of all clusters managed by this provider.
func (p *Provider) ListAllClusters(ctx context.Context) ([]string, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	// Use label selector to filter KSail-owned servers
	labelSelector := LabelOwned + "=true"

	servers, err := p.listServersByLabelSelector(ctx, labelSelector)
	if err != nil {
		return nil, err
	}

	return k8s.UniqueLabelValues(
		servers,
		LabelClusterName,
		func(s *hcloud.Server) map[string]string {
			return s.Labels
		},
	), nil
}

// NodesExist returns true if nodes exist for the given cluster name.
func (p *Provider) NodesExist(ctx context.Context, clusterName string) (bool, error) {
	exists, err := provider.CheckNodesExist(ctx, p, clusterName)
	if err != nil {
		return false, fmt.Errorf("hetzner: check nodes exist: %w", err)
	}

	return exists, nil
}

// NetworkExists returns true if the KSail-owned private network for the given
// cluster exists. This is a more robust cluster-existence check than
// NodesExist because the network is part of the KSail-managed infrastructure
// and remains present even when all nodes have been deleted by the cluster
// autoscaler.
func (p *Provider) NetworkExists(ctx context.Context, clusterName string) (bool, error) {
	if p.client == nil {
		return false, provider.ErrProviderUnavailable
	}

	networkName := clusterName + NetworkSuffix

	network, _, err := p.client.Network.GetByName(ctx, networkName)
	if err != nil {
		return false, fmt.Errorf("hetzner: get network %s: %w", networkName, err)
	}

	return network != nil, nil
}

// DeleteNodes removes all servers for the given cluster.
func (p *Provider) DeleteNodes(ctx context.Context, clusterName string) error {
	return p.DeleteNodesWithAutoscaler(ctx, clusterName, nil)
}

// DeleteNodesWithAutoscaler deletes the KSail-owned servers first so the control
// plane cannot replace pool servers during teardown. The network stays in place
// until pool cleanup finishes because it identifies which pool servers to delete.
func (p *Provider) DeleteNodesWithAutoscaler(
	ctx context.Context,
	clusterName string,
	poolNames []string,
) error {
	if p.client == nil {
		return provider.ErrProviderUnavailable
	}

	err := p.forEachServerOptional(
		ctx,
		clusterName,
		func(server *hcloud.Server) (*hcloud.Action, error) {
			result, _, err := p.client.Server.DeleteWithResult(ctx, server)
			if err != nil {
				if hcloud.IsError(err, hcloud.ErrorCodeNotFound) {
					return nil, provider.ErrSkipAction
				}

				return nil, fmt.Errorf("failed to delete server %s: %w", server.Name, err)
			}

			return result.Action, nil
		},
	)
	if err != nil {
		return fmt.Errorf("failed to delete KSail-owned servers: %w", err)
	}

	err = p.DeleteAutoscalerNodes(ctx, clusterName, poolNames)
	if err != nil {
		return fmt.Errorf("failed to delete autoscaler nodes: %w", err)
	}

	err = p.deleteInfrastructure(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to delete infrastructure: %w", err)
	}

	return nil
}

// ListAutoscalerNodes returns the servers created by the Kubernetes Cluster
// Autoscaler for the given cluster. Autoscaler-managed servers are identified by
// the hcloud/node-group label matching one of the configured pool names AND by
// membership in the cluster's private network (<clusterName>-network).
//
// The network guard prevents cross-cluster bleed when pool names are reused
// across clusters in the same Hetzner project. Servers matched by more than one
// pool selector are returned once. If poolNames is empty, it returns no servers
// without making any API calls.
func (p *Provider) ListAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	poolNames []string,
) ([]*hcloud.Server, error) {
	if len(poolNames) == 0 {
		return nil, nil
	}

	selectors := make([]string, 0, len(poolNames))
	for _, poolName := range poolNames {
		selectors = append(selectors, fmt.Sprintf("%s=%s", LabelAutoscalerNodeGroup, poolName))
	}

	return p.listAutoscalerNodesInNetwork(ctx, clusterName, selectors)
}

// ListClusterAutoscalerNodes returns every server the Kubernetes Cluster
// Autoscaler created for the given cluster, whatever its pool: every server that
// carries the hcloud/node-group label AND is a member of the cluster's private
// network (<clusterName>-network). Unlike ListAutoscalerNodes it does not depend
// on the configured pool names, so it also finds the servers of a pool that has
// since been removed from the configuration.
//
// The network guard keeps the servers of every other cluster in the same Hetzner
// project out of the result, whatever their pool names.
func (p *Provider) ListClusterAutoscalerNodes(
	ctx context.Context,
	clusterName string,
) ([]*hcloud.Server, error) {
	// A bare label key selects every server that carries the label, whatever its
	// value.
	return p.listAutoscalerNodesInNetwork(ctx, clusterName, []string{LabelAutoscalerNodeGroup})
}

// ClusterNetworkServerIDs returns the server IDs currently attached to the cluster network.
func (p *Provider) ClusterNetworkServerIDs(
	ctx context.Context,
	clusterName string,
) ([]int64, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	networkName := clusterName + NetworkSuffix

	network, _, err := p.client.Network.GetByName(ctx, networkName)
	if err != nil {
		return nil, fmt.Errorf("getting cluster network %s: %w", networkName, err)
	}

	if network == nil {
		return nil, fmt.Errorf("%w: network %s is missing", provider.ErrNoNodes, networkName)
	}

	ids := make([]int64, 0, len(network.Servers))
	for _, server := range network.Servers {
		if server != nil && server.ID > 0 {
			ids = append(ids, server.ID)
		}
	}

	return ids, nil
}

// DeleteAutoscalerNodes deletes all servers created by the Kubernetes Cluster
// Autoscaler for the given cluster (identified as in ListAutoscalerNodes).
//
// The method is idempotent: servers that have already been deleted are silently
// skipped. If poolNames is empty, the method returns nil without making any API
// calls.
func (p *Provider) DeleteAutoscalerNodes(
	ctx context.Context,
	clusterName string,
	poolNames []string,
) error {
	servers, err := p.ListAutoscalerNodes(ctx, clusterName, poolNames)
	if err != nil {
		return err
	}

	for _, server := range servers {
		result, _, deleteErr := p.client.Server.DeleteWithResult(ctx, server)
		if deleteErr != nil {
			if hcloud.IsError(deleteErr, hcloud.ErrorCodeNotFound) {
				continue
			}

			return fmt.Errorf("failed to delete autoscaler server %s (cluster %s): %w",
				server.Name, clusterName, deleteErr)
		}

		waitErr := p.waitForAction(ctx, result.Action)
		if waitErr != nil {
			return fmt.Errorf(
				"failed to wait for deletion of autoscaler server %s (cluster %s): %w",
				server.Name,
				clusterName,
				waitErr,
			)
		}
	}

	return nil
}

// serverInNetwork reports whether the given server is attached to the private
// network with the given ID. Server list responses populate each PrivateNet
// entry's Network with its ID only (the name is empty), so membership must be
// tested by ID.
func serverInNetwork(server *hcloud.Server, networkID int64) bool {
	for _, privateNet := range server.PrivateNet {
		if privateNet.Network != nil && privateNet.Network.ID == networkID {
			return true
		}
	}

	return false
}

// GetClusterStatus returns the provider-level status of a Hetzner Cloud cluster.
// It derives the cluster phase and readiness from individual server states.
func (p *Provider) GetClusterStatus(
	ctx context.Context,
	clusterName string,
) (*provider.ClusterStatus, error) {
	result, err := provider.GetClusterStatusFromLister(
		ctx, p, clusterName,
		string(hcloud.ServerStatusRunning),
	)
	if err != nil {
		return nil, fmt.Errorf("hetzner cluster status: %w", err)
	}

	return result, nil
}

// DeleteServer deletes a single Hetzner Cloud server and waits until it is gone. Hetzner can
// list a server while its deletion runs, and an update that still sees it would replace it.
// Unlike DeleteNodes, this targets a specific server without removing infrastructure.
func (p *Provider) DeleteServer(ctx context.Context, server *hcloud.Server) error {
	if p.client == nil {
		return provider.ErrProviderUnavailable
	}

	result, _, err := p.client.Server.DeleteWithResult(ctx, server)
	if err != nil {
		return fmt.Errorf("failed to delete server %s: %w", server.Name, err)
	}

	err = p.waitForAction(ctx, result.Action)
	if err != nil {
		return fmt.Errorf("failed to wait for the deletion of server %s: %w", server.Name, err)
	}

	return nil
}

// CreateServer creates a new Hetzner server with the specified configuration.
func (p *Provider) CreateServer(
	ctx context.Context,
	opts CreateServerOpts,
) (*hcloud.Server, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	createOpts, err := p.buildServerCreateOpts(opts)
	if err != nil {
		return nil, fmt.Errorf("invalid server options for %s: %w", opts.Name, err)
	}

	result, _, err := p.client.Server.Create(ctx, createOpts)
	if err != nil {
		return nil, fmt.Errorf("failed to create server %s: %w", opts.Name, err)
	}

	// Wait for server creation to complete
	err = p.waitForAction(ctx, result.Action)
	if err != nil {
		return nil, fmt.Errorf("failed waiting for server %s creation: %w", opts.Name, err)
	}

	// If using ISO, attach it and power on the server to boot from ISO.
	// The server was created with StartAfterCreate=false, so this is the
	// first boot and the ISO takes priority over the placeholder disk image.
	if opts.ISOID > 0 {
		err = p.attachISOAndPoweron(ctx, result.Server, opts.ISOID)
		if err != nil {
			return nil, fmt.Errorf("failed to attach ISO to server %s: %w", opts.Name, err)
		}
	}

	return result.Server, nil
}

// attachISOAndPoweron attaches an ISO to a stopped server and powers it on.
// The server must have been created with StartAfterCreate=false so this is
// the first boot — the ISO takes priority over the placeholder disk image.
//
//nolint:funcorder // Grouped with CreateServer for logical code organization
func (p *Provider) attachISOAndPoweron(
	ctx context.Context,
	server *hcloud.Server,
	isoID int64,
) error {
	// Attach the ISO
	action, _, err := p.client.Server.AttachISO(ctx, server, &hcloud.ISO{ID: isoID})
	if err != nil {
		return fmt.Errorf("failed to attach ISO: %w", err)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return fmt.Errorf("failed waiting for ISO attachment: %w", err)
	}

	// Power on the server for the first time — boots from the attached ISO
	action, _, err = p.client.Server.Poweron(ctx, server)
	if err != nil {
		return fmt.Errorf("failed to power on server: %w", err)
	}

	return p.waitForAction(ctx, action)
}

// DetachISO detaches any attached ISO from a server.
// This is necessary after applying Talos config in maintenance mode so the server
// boots from disk (with the installed Talos) instead of the ISO.
func (p *Provider) DetachISO(ctx context.Context, server *hcloud.Server) error {
	if p.client == nil {
		return provider.ErrProviderUnavailable
	}

	// Detach the ISO
	action, _, err := p.client.Server.DetachISO(ctx, server)
	if err != nil {
		return fmt.Errorf("failed to detach ISO: %w", err)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return fmt.Errorf("failed waiting for ISO detachment: %w", err)
	}

	return nil
}

// ResetServer performs a hard reset (reboot) on a server.
// This is used after detaching the ISO to boot from disk.
func (p *Provider) ResetServer(ctx context.Context, server *hcloud.Server) error {
	if p.client == nil {
		return provider.ErrProviderUnavailable
	}

	action, _, err := p.client.Server.Reset(ctx, server)
	if err != nil {
		return fmt.Errorf("failed to reset server: %w", err)
	}

	err = p.waitForAction(ctx, action)
	if err != nil {
		return fmt.Errorf("failed waiting for server reset: %w", err)
	}

	return nil
}

// GetSSHKey retrieves an SSH key by name.
func (p *Provider) GetSSHKey(ctx context.Context, name string) (*hcloud.SSHKey, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	sshKey, _, err := p.client.SSHKey.GetByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("failed to get SSH key %s: %w", name, err)
	}

	return sshKey, nil
}

// GetServerByName retrieves a server by name.
func (p *Provider) GetServerByName(ctx context.Context, name string) (*hcloud.Server, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	server, _, err := p.client.Server.GetByName(ctx, name)
	if err != nil {
		return nil, fmt.Errorf("failed to get server %s: %w", name, err)
	}

	return server, nil
}

// IsAvailable returns true if the provider is ready for use.
func (p *Provider) IsAvailable() bool {
	return p.client != nil
}

// listAutoscalerNodesInNetwork returns the servers matched by any of the label
// selectors that are members of the cluster's private network, each server once.
// A missing network means the cluster is gone, so it returns no servers.
func (p *Provider) listAutoscalerNodesInNetwork(
	ctx context.Context,
	clusterName string,
	labelSelectors []string,
) ([]*hcloud.Server, error) {
	if p.client == nil {
		return nil, provider.ErrProviderUnavailable
	}

	networkName := clusterName + NetworkSuffix

	// Resolve the cluster network's ID for the membership guard. Servers returned
	// by a list call carry only the private network's ID (the API omits its name),
	// so the guard must compare IDs, not names. A missing network means the cluster
	// is gone — there is nothing to match.
	network, _, err := p.client.Network.GetByName(ctx, networkName)
	if err != nil {
		return nil, fmt.Errorf("getting cluster network %s: %w", networkName, err)
	}

	if network == nil {
		return nil, nil
	}

	seen := make(map[int64]struct{})

	var autoscalerServers []*hcloud.Server

	for _, labelSelector := range labelSelectors {
		servers, listErr := p.listServersByLabelSelector(ctx, labelSelector)
		if listErr != nil {
			return nil, fmt.Errorf(
				"failed to list autoscaler servers matching %s: %w",
				labelSelector,
				listErr,
			)
		}

		for _, server := range servers {
			// Guard: only include servers that belong to this cluster's network to
			// avoid touching servers from another cluster that happens to use the
			// same pool name in the same Hetzner project.
			if !serverInNetwork(server, network.ID) {
				continue
			}

			if _, dup := seen[server.ID]; dup {
				continue
			}

			seen[server.ID] = struct{}{}
			autoscalerServers = append(autoscalerServers, server)
		}
	}

	return autoscalerServers, nil
}

// forEachServer executes an action on each server in the cluster.
// Returns ErrNoNodes if no nodes exist.
func (p *Provider) forEachServer(
	ctx context.Context,
	clusterName string,
	action func(*hcloud.Server) (*hcloud.Action, error),
) error {
	return p.forEachServerWithOptions(ctx, clusterName, action, true)
}

// forEachServerOptional executes an action on each server in the cluster.
// Does not error if no nodes exist (useful for delete operations).
func (p *Provider) forEachServerOptional(
	ctx context.Context,
	clusterName string,
	action func(*hcloud.Server) (*hcloud.Action, error),
) error {
	return p.forEachServerWithOptions(ctx, clusterName, action, false)
}

// forEachServerWithOptions is the core implementation for iterating servers.
func (p *Provider) forEachServerWithOptions(
	ctx context.Context,
	clusterName string,
	action func(*hcloud.Server) (*hcloud.Action, error),
	requireNodes bool,
) error {
	nodes, err := provider.EnsureAvailableAndListNodes(ctx, p, clusterName)
	if err != nil {
		return fmt.Errorf("failed to prepare server operation: %w", err)
	}

	if len(nodes) == 0 {
		if requireNodes {
			return provider.ErrNoNodes
		}

		return nil
	}

	for _, node := range nodes {
		err := p.executeServerAction(ctx, node.Name, action)
		if err != nil {
			return err
		}
	}

	return nil
}

// executeServerAction executes an action on a single server by name.
func (p *Provider) executeServerAction(
	ctx context.Context,
	nodeName string,
	action func(*hcloud.Server) (*hcloud.Action, error),
) error {
	server, serverErr := retryTransientHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		func() (*hcloud.Server, error) {
			server, _, err := p.client.Server.GetByName(ctx, nodeName)
			if err != nil {
				return nil, fmt.Errorf("failed to get server %s: %w", nodeName, err)
			}

			return server, nil
		},
	)
	if serverErr != nil {
		return serverErr
	}

	if server == nil {
		return nil
	}

	hcloudAction, actionErr := action(server)
	if actionErr != nil {
		// ErrSkipAction signals no action is needed
		if errors.Is(actionErr, provider.ErrSkipAction) {
			return nil
		}

		return actionErr
	}

	if hcloudAction != nil {
		return p.waitForAction(ctx, hcloudAction)
	}

	return nil
}

// waitForAction waits for a Hetzner action to complete.
func (p *Provider) waitForAction(ctx context.Context, action *hcloud.Action) error {
	if action == nil {
		return nil
	}

	// Create a context with timeout
	ctx, cancel := context.WithTimeout(ctx, DefaultActionTimeout)
	defer cancel()

	// Poll for action completion
	//nolint:staticcheck // WatchProgress is deprecated but still the simplest option
	_, errChan := p.client.Action.WatchProgress(ctx, action)

	err := <-errChan
	if err != nil {
		return fmt.Errorf("%w: %w", ErrHetznerActionFailed, err)
	}

	return nil
}

func (p *Provider) listServersByLabelSelector(
	ctx context.Context,
	labelSelector string,
) ([]*hcloud.Server, error) {
	servers, err := retryHetznerOperation(
		ctx,
		DefaultTransientRetryCount,
		p.calculateRetryDelay,
		isRetryableListError,
		func() ([]*hcloud.Server, error) {
			return p.client.Server.AllWithOpts(ctx, hcloud.ServerListOpts{
				LabelSelector: labelSelector,
			})
		},
	)
	if err != nil {
		return nil, fmt.Errorf("failed to list servers: %w", err)
	}

	return servers, nil
}

func retryTransientHetznerOperation[T any](
	ctx context.Context,
	retryCount int,
	delayFunc func(int) time.Duration,
	operation func() (T, error),
) (T, error) {
	return retryHetznerOperation(ctx, retryCount, delayFunc, IsRetryableHetznerError, operation)
}

// retryHetznerOperation repeats operation while retryable accepts its error, at most
// retryCount more times.
func retryHetznerOperation[T any](
	ctx context.Context,
	retryCount int,
	delayFunc func(int) time.Duration,
	retryable func(error) bool,
	operation func() (T, error),
) (T, error) {
	var zeroValue T

	if retryCount < 0 {
		retryCount = 0
	}

	result, err := operation()
	for attempt := 0; err != nil && retryable(err) && attempt < retryCount; attempt++ {
		delay := delayFunc(attempt + 1)

		select {
		case <-ctx.Done():
			return zeroValue, fmt.Errorf("context cancelled during retry: %w", ctx.Err())
		case <-time.After(delay):
		}

		result, err = operation()
	}

	return result, err
}

// reportRetained tells the user that cleanup kept a same-named resource because
// it is not labelled as owned by the cluster being deleted.
func (p *Provider) reportRetained(kind, name, clusterName string) {
	if p.logWriter == nil {
		return
	}

	_, _ = fmt.Fprintf(
		p.logWriter,
		"Keeping %s %q: it is not labelled as owned by KSail cluster %q\n",
		kind, name, clusterName,
	)
}
