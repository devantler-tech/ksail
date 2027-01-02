package talosprovisioner

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	docker "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/client/netretry"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	dockerprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/go-connections/nat"
	"github.com/siderolabs/talos/pkg/machinery/client/config"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/provision"
	"github.com/siderolabs/talos/pkg/provision/access"
)

// createDockerCluster creates a Talos-in-Docker cluster using the Talos SDK.
func (p *Provisioner) createDockerCluster(ctx context.Context, clusterName string) error {
	provisionStart := time.Now()

	// Ensure required kernel modules are loaded (Linux only)
	err := p.kernelModuleLoader(ctx, p.logWriter)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrKernelModuleLoadFailed, err)
	}

	// Verify Docker is available and running
	err = p.checkDockerAvailable(ctx)
	if err != nil {
		return err
	}

	err = p.prepareNewDockerCluster(ctx, clusterName)
	if err != nil {
		return err
	}

	// Use the pre-loaded configs (already have all patches applied)
	configBundle := p.talosConfigs.Bundle()

	// Pre-pull the Talos node image with retry logic to handle transient
	// registry failures (e.g., ghcr.io 504 Gateway Timeout).
	// The Talos SDK pulls this image internally during provision.Create(),
	// but pre-pulling ensures retryable errors are handled gracefully.
	imagePullStart := time.Now()

	err = p.ensureTalosImage(ctx)
	if err != nil {
		return fmt.Errorf("failed to ensure talos image: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "Image ready [%s]\n",
		time.Since(imagePullStart).Truncate(time.Second))

	// Provision cluster and save configurations
	sdkCreateStart := time.Now()

	cluster, err := p.provisionCluster(ctx, clusterName, configBundle)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "SDK cluster creation completed [%s]\n",
		time.Since(sdkCreateStart).Truncate(time.Second))

	err = p.saveClusterConfigs(ctx, cluster, configBundle)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "Total provisioning time [%s]\n",
		time.Since(provisionStart).Truncate(time.Second))

	return nil
}

// prepareNewDockerCluster refuses a name that is taken and a host that cannot run Talos, and then
// settles the network range the nodes use.
func (p *Provisioner) prepareNewDockerCluster(ctx context.Context, clusterName string) error {
	exists, err := p.Exists(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to check if cluster exists: %w", err)
	}

	if exists {
		return fmt.Errorf("%w: %s", ErrClusterAlreadyExists, clusterName)
	}

	err = CheckDockerHostKernel(ctx, p.dockerClient, p.options.TalosImage, p.logWriter)
	if err != nil {
		return err
	}

	return p.useNodeNetwork(ctx, clusterName)
}

// deleteDockerCluster deletes a Talos-in-Docker cluster using the Talos SDK.
func (p *Provisioner) deleteDockerCluster(ctx context.Context, clusterName string) error {
	_, err := p.validateClusterOperation(ctx, clusterName)
	if err != nil {
		return err
	}

	// Collect volumes before destroying cluster (they won't be accessible after)
	volumes, err := p.collectClusterVolumes(ctx, clusterName)
	if err != nil {
		return err
	}

	// Destroy cluster using Talos SDK
	err = p.destroyClusterWithProvisioner(ctx, clusterName)
	if err != nil {
		return err
	}

	// Clean up volumes and config files
	p.cleanupVolumesAfterDestroy(ctx, volumes)
	p.cleanupConfigFiles(clusterName)

	_, _ = fmt.Fprintf(p.logWriter, "Successfully deleted Talos cluster %q\n", clusterName)

	return nil
}

// collectClusterVolumes gathers all volumes used by Talos containers before cluster deletion.
// These are anonymous volumes that the Talos SDK doesn't clean up automatically.
func (p *Provisioner) collectClusterVolumes(
	ctx context.Context,
	clusterName string,
) ([]string, error) {
	containers, err := p.listTalosContainers(ctx, clusterName)
	if err != nil {
		return nil, fmt.Errorf("failed to list Talos containers: %w", err)
	}

	return p.collectContainerVolumes(ctx, containers), nil
}

// destroyClusterWithProvisioner reflects cluster state and destroys it using the Talos SDK.
func (p *Provisioner) destroyClusterWithProvisioner(ctx context.Context, clusterName string) error {
	stateDir, err := getStateDirectory()
	if err != nil {
		return fmt.Errorf("failed to get state directory: %w", err)
	}

	talosProvisioner, err := p.provisionerFactory(ctx)
	if err != nil {
		return fmt.Errorf("failed to create Talos provisioner: %w", err)
	}

	defer func() { _ = talosProvisioner.Close() }()

	cluster, err := talosProvisioner.Reflect(ctx, clusterName, stateDir)
	if err != nil {
		return fmt.Errorf("failed to reflect cluster state: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "Deleting Talos cluster %q...\n", clusterName)

	err = talosProvisioner.Destroy(ctx, cluster, provision.WithLogWriter(p.logWriter))
	if err != nil {
		return fmt.Errorf("failed to destroy cluster: %w", err)
	}

	return nil
}

// cleanupVolumesAfterDestroy removes anonymous Docker volumes used by Talos containers.
func (p *Provisioner) cleanupVolumesAfterDestroy(ctx context.Context, volumes []string) {
	if len(volumes) > 0 {
		_, _ = fmt.Fprintf(p.logWriter, "Cleaning up %d Talos node volumes...\n", len(volumes))
		p.removeVolumes(ctx, volumes)
	}
}

// cleanupConfigFiles removes kubeconfig and talosconfig contexts for the deleted cluster.
// Logs warnings but doesn't fail the delete operation if cleanup fails.
func (p *Provisioner) cleanupConfigFiles(clusterName string) {
	if p.options.KubeconfigPath != "" {
		err := p.cleanupKubeconfig(clusterName)
		if err != nil {
			_, _ = fmt.Fprintf(
				p.logWriter,
				"Warning: failed to clean up kubeconfig: %v\n",
				err,
			)
		}
	}

	if p.options.TalosconfigPath != "" {
		err := p.cleanupTalosconfig(clusterName)
		if err != nil {
			_, _ = fmt.Fprintf(
				p.logWriter,
				"Warning: failed to clean up talosconfig: %v\n",
				err,
			)
		}
	}
}

// containerStopTimeout is the timeout (in seconds) for stopping a container gracefully.
const containerStopTimeout = 30

// dockerNodeProvider returns a Docker provider on the canonical Talos label
// scheme, backed by the provisioner's Docker client. It is the single seam for
// Docker-based node listing/existence so the Talos provisioner no longer
// duplicates docker.Provider's container queries. Returns ErrDockerNotAvailable
// when no Docker client is configured.
func (p *Provisioner) dockerNodeProvider() (*dockerprovider.Provider, error) {
	if p.dockerClient == nil {
		return nil, ErrDockerNotAvailable
	}

	return dockerprovider.NewProvider(p.dockerClient, dockerprovider.LabelSchemeTalos), nil
}

// listTalosContainers lists all containers for a specific Talos cluster.
func (p *Provisioner) listTalosContainers(
	ctx context.Context,
	clusterName string,
) ([]container.Summary, error) {
	containers, err := p.dockerClient.ContainerList(ctx, container.ListOptions{
		All: true, // Include stopped containers
		Filters: filters.NewArgs(
			filters.Arg("label", LabelTalosOwned+"=true"),
			filters.Arg("label", LabelTalosClusterName+"="+clusterName),
		),
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list Talos containers: %w", err)
	}

	return containers, nil
}

// collectContainerVolumes collects all volume names used by the given containers.
// It inspects each container to find mounted volumes (anonymous volumes used by Talos).
func (p *Provisioner) collectContainerVolumes(
	ctx context.Context,
	containers []container.Summary,
) []string {
	volumeSet := make(map[string]struct{})

	for _, containerSummary := range containers {
		inspect, err := p.dockerClient.ContainerInspect(ctx, containerSummary.ID)
		if err != nil {
			// Log warning but continue with other containers
			_, _ = fmt.Fprintf(
				p.logWriter,
				"Warning: failed to inspect container %s: %v\n",
				containerSummary.ID[:12],
				err,
			)

			continue
		}

		for _, mount := range inspect.Mounts {
			// Only collect volume mounts (not bind mounts or tmpfs)
			if mount.Type == "volume" && mount.Name != "" {
				volumeSet[mount.Name] = struct{}{}
			}
		}
	}

	volumes := make([]string, 0, len(volumeSet))
	for vol := range volumeSet {
		volumes = append(volumes, vol)
	}

	return volumes
}

// removeVolumes removes the specified volumes.
// Errors are logged but do not cause the operation to fail.
func (p *Provisioner) removeVolumes(ctx context.Context, volumes []string) {
	for _, vol := range volumes {
		err := p.dockerClient.VolumeRemove(ctx, vol, true) // force=true
		if err != nil {
			_, _ = fmt.Fprintf(
				p.logWriter,
				"Warning: failed to remove volume %s: %v\n",
				vol,
				err,
			)
		}
	}
}

// validateClusterOperation validates that Docker is available and the cluster exists.
// Returns the resolved cluster name or an error.
func (p *Provisioner) validateClusterOperation(
	ctx context.Context,
	name string,
) (string, error) {
	// Verify Docker is available and running
	err := p.checkDockerAvailable(ctx)
	if err != nil {
		return "", err
	}

	clusterName := p.resolveClusterName(name)

	// Check if cluster exists
	exists, err := p.Exists(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("failed to check if cluster exists: %w", err)
	}

	if !exists {
		return "", fmt.Errorf("%w: %s", clustererr.ErrClusterNotFound, clusterName)
	}

	return clusterName, nil
}

// bootstrapAndSaveKubeconfig bootstraps the cluster and saves the kubeconfig.
func (p *Provisioner) bootstrapAndSaveKubeconfig(
	ctx context.Context,
	cluster provision.Cluster,
	configBundle *bundle.Bundle,
) error {
	// Configure endpoints for Docker-in-VM environments (macOS, Windows)
	talosConfig, kubernetesEndpoint, err := p.setupClusterEndpoints(ctx, cluster, configBundle)
	if err != nil {
		return err
	}

	// Create cluster access adapter
	clusterAccess := p.createClusterAccess(cluster, talosConfig, kubernetesEndpoint)

	defer func() { _ = clusterAccess.Close() }()

	// Bootstrap cluster and wait for readiness
	err = p.bootstrapAndWaitForReady(ctx, clusterAccess)
	if err != nil {
		return err
	}

	// Fetch and save kubeconfig
	return p.fetchAndSaveKubeconfig(ctx, clusterAccess)
}

// setupClusterEndpoints configures Talos and Kubernetes API endpoints for Docker-in-VM environments.
// Returns the modified talosconfig and kubernetes endpoint for cluster access.
func (p *Provisioner) setupClusterEndpoints(
	ctx context.Context,
	cluster provision.Cluster,
	configBundle *bundle.Bundle,
) (*config.Config, string, error) {
	// Get the mapped Talos API endpoint for Docker-in-VM environments (macOS, Windows).
	// On these platforms, the container's internal IP is not accessible from the host,
	// so we need to use 127.0.0.1 with the mapped port.
	mappedEndpoint, err := p.getMappedTalosAPIEndpoint(ctx, cluster.Info().ClusterName)
	if err != nil {
		return nil, "", fmt.Errorf("failed to get mapped Talos API endpoint: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "Using Talos API endpoint: %s\n", mappedEndpoint)

	// Create a modified talosconfig with the mapped endpoint
	talosConfig := configBundle.TalosConfig()
	patchTalosConfigEndpoint(talosConfig, mappedEndpoint)

	// Get the Kubernetes API endpoint from the cluster info.
	// The Docker provisioner automatically sets this to the external endpoint
	// (https://127.0.0.1:<mapped-port>) when the cluster is created.
	kubernetesEndpoint := cluster.Info().KubernetesEndpoint
	if kubernetesEndpoint == "" {
		return nil, "", ErrMissingKubernetesEndpoint
	}

	_, _ = fmt.Fprintf(p.logWriter, "Using Kubernetes API endpoint: %s\n", kubernetesEndpoint)

	return talosConfig, kubernetesEndpoint, nil
}

// createClusterAccess creates an access adapter for cluster operations with configured endpoints.
func (p *Provisioner) createClusterAccess(
	cluster provision.Cluster,
	talosConfig *config.Config,
	kubernetesEndpoint string,
) *access.Adapter {
	// Create access adapter for cluster operations.
	// WithKubernetesEndpoint sets ForceEndpoint which is used to rewrite the kubeconfig.
	return access.NewAdapter(
		cluster,
		provision.WithTalosConfig(talosConfig),
		provision.WithKubernetesEndpoint(kubernetesEndpoint),
	)
}

// bootstrapAndWaitForReady bootstraps the cluster and waits for all components to be ready.
func (p *Provisioner) bootstrapAndWaitForReady(
	ctx context.Context,
	clusterAccess *access.Adapter,
) error {
	// Bootstrap the cluster
	_, _ = fmt.Fprintf(p.logWriter, "Bootstrapping cluster...\n")

	bootstrapStart := time.Now()

	err := clusterAccess.Bootstrap(ctx, p.logWriter)
	if err != nil {
		return fmt.Errorf("bootstrap failed: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "Bootstrap completed [%s]\n",
		time.Since(bootstrapStart).Truncate(time.Second))

	// Wait for cluster to be ready (Talos API, etcd, Kubernetes API via external endpoint).
	// Since clusterAccess has ForceEndpoint set to the mapped localhost port,
	// K8s checks in DefaultClusterChecks() validate host connectivity.
	readinessStart := time.Now()

	err = p.runClusterChecks(ctx, clusterAccess, dockerClusterCreateTimeout)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "Cluster is ready [%s]\n",
		time.Since(readinessStart).Truncate(time.Second))

	return nil
}

// fetchAndSaveKubeconfig retrieves the kubeconfig from the cluster and writes it to disk.
func (p *Provisioner) fetchAndSaveKubeconfig(
	ctx context.Context,
	clusterAccess *access.Adapter,
) error {
	_, _ = fmt.Fprintf(p.logWriter, "Fetching kubeconfig...\n")

	kubeconfig, err := clusterAccess.Kubeconfig(ctx)
	if err != nil {
		return fmt.Errorf("failed to fetch kubeconfig: %w", err)
	}

	// Rewrite kubeconfig server endpoint using ForceEndpoint (set via WithKubernetesEndpoint).
	// The kubeconfig from Talos uses internal IPs, but we need the mapped localhost endpoint.
	kubeconfig, err = rewriteKubeconfigEndpoint(kubeconfig, clusterAccess.ForceEndpoint)
	if err != nil {
		return fmt.Errorf("failed to rewrite kubeconfig endpoint: %w", err)
	}

	// Write kubeconfig to the configured path
	return p.writeKubeconfig(kubeconfig)
}

// provisionCluster creates the Talos cluster using the SDK.
func (p *Provisioner) provisionCluster(
	ctx context.Context,
	clusterName string,
	configBundle *bundle.Bundle,
	extraPortMappings ...string,
) (provision.Cluster, error) {
	// Create Talos provisioner
	talosProvisioner, err := p.provisionerFactory(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos provisioner: %w", err)
	}

	defer func() { _ = talosProvisioner.Close() }()

	// Build cluster request with node configs from bundle
	clusterRequest, err := p.buildClusterRequest(clusterName, configBundle)
	if err != nil {
		return nil, fmt.Errorf("failed to build cluster request: %w", err)
	}

	if len(extraPortMappings) > 0 {
		if len(clusterRequest.Nodes) == 0 {
			return nil, ErrNoControlPlane
		}

		clusterRequest.Nodes[0].Ports = append(
			slices.Clone(clusterRequest.Nodes[0].Ports), extraPortMappings...,
		)
	}

	// Create the cluster using Talos provisioner
	cluster, err := talosProvisioner.Create(
		ctx,
		clusterRequest,
		provision.WithLogWriter(p.logWriter),
		provision.WithTalosConfig(configBundle.TalosConfig()),
	)

	// The library writes its record of the cluster itself, also when it fails halfway.
	fsutil.GiveFolder(filepath.Join(clusterRequest.StateDirectory, clusterName))

	if err != nil {
		return nil, fmt.Errorf("failed to create cluster: %w", err)
	}

	// Log cluster info
	_, _ = fmt.Fprintf(p.logWriter, "Created Talos cluster %q with %d nodes\n",
		cluster.Info().ClusterName,
		len(cluster.Info().Nodes))

	return cluster, nil
}

// saveClusterConfigs saves talosconfig and kubeconfig if paths are configured.
// Both saves run sequentially to avoid concurrent writes to p.logWriter and to
// prevent a data race on configBundle.TalosConfig(), which setupClusterEndpoints
// modifies in place during bootstrapAndSaveKubeconfig.
func (p *Provisioner) saveClusterConfigs(
	ctx context.Context,
	cluster provision.Cluster,
	configBundle *bundle.Bundle,
) error {
	// Save talosconfig before bootstrapping so it is persisted even if bootstrap fails.
	if p.options.TalosconfigPath != "" {
		saveErr := p.saveTalosconfig(configBundle)
		if saveErr != nil {
			return fmt.Errorf("failed to save talosconfig: %w", saveErr)
		}
	}

	// Bootstrap the cluster and retrieve kubeconfig.
	if p.options.KubeconfigPath != "" {
		saveErr := p.bootstrapAndSaveKubeconfig(ctx, cluster, configBundle)
		if saveErr != nil {
			return fmt.Errorf("failed to save kubeconfig: %w", saveErr)
		}
	}

	return nil
}

// checkDockerAvailable verifies that Docker is configured and running.
func (p *Provisioner) checkDockerAvailable(ctx context.Context) error {
	if p.dockerClient == nil {
		return ErrDockerNotAvailable
	}

	// Ping Docker to verify it's actually running
	_, err := p.dockerClient.Ping(ctx)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrDockerNotAvailable, err)
	}

	return nil
}

// ensureTalosImage pulls the Talos node image if not already present locally.
// Retries transient network errors (e.g., ghcr.io 504 Gateway Timeout) with exponential backoff.
func (p *Provisioner) ensureTalosImage(ctx context.Context) error {
	// Check if image already exists locally
	_, err := p.dockerClient.ImageInspect(ctx, p.options.TalosImage)
	if err == nil {
		return nil
	}

	_, _ = fmt.Fprintf(p.logWriter, "Pulling Talos image %s...\n", p.options.TalosImage)

	var lastErr error

	for attempt := 1; attempt <= p.imagePullRetry.maxRetries; attempt++ {
		pullErr := p.pullTalosImage(ctx)
		if pullErr == nil {
			return nil
		}

		lastErr = pullErr
		if !netretry.IsRetryable(lastErr) || attempt == p.imagePullRetry.maxRetries {
			break
		}

		delay := netretry.ExponentialDelay(
			attempt,
			p.imagePullRetry.baseWait,
			p.imagePullRetry.maxWait,
		)

		_, _ = fmt.Fprintf(p.logWriter,
			"Talos image pull attempt %d failed (retrying in %s): %v\n",
			attempt, delay, lastErr)

		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			if !timer.Stop() {
				<-timer.C
			}

			return fmt.Errorf("talos image pull cancelled: %w", ctx.Err())
		case <-timer.C:
		}
	}

	return fmt.Errorf("failed to pull talos image %s: %w", p.options.TalosImage, lastErr)
}

// pullTalosImage performs a single attempt to pull the Talos node image.
func (p *Provisioner) pullTalosImage(ctx context.Context) error {
	err := docker.PullImage(ctx, p.dockerClient, p.options.TalosImage)
	if err != nil {
		return fmt.Errorf("pulling talos image: %w", err)
	}

	return nil
}

// buildClusterRequest creates a provision.ClusterRequest from our config.
func (p *Provisioner) buildClusterRequest(
	clusterName string,
	configBundle *bundle.Bundle,
) (provision.ClusterRequest, error) {
	// Parse the network CIDR
	cidr, err := netip.ParsePrefix(p.options.NetworkCIDR)
	if err != nil {
		return provision.ClusterRequest{}, fmt.Errorf("invalid network CIDR: %w", err)
	}

	// Calculate gateway (first usable IP)
	gatewayIP, err := nthIPInNetwork(cidr, 1)
	if err != nil {
		return provision.ClusterRequest{}, fmt.Errorf("failed to calculate gateway IP: %w", err)
	}

	// State directory for cluster
	stateDir, err := getStateDirectory()
	if err != nil {
		return provision.ClusterRequest{}, fmt.Errorf("failed to get state directory: %w", err)
	}

	// Build node requests with configs from bundle
	nodes, err := p.buildNodeRequests(clusterName, cidr, configBundle)
	if err != nil {
		return provision.ClusterRequest{}, err
	}

	return provision.ClusterRequest{
		Name:           clusterName,
		Image:          p.options.TalosImage,
		StateDirectory: stateDir,
		Network: provision.NetworkRequest{
			Name:         clusterName,
			CIDRs:        []netip.Prefix{cidr},
			GatewayAddrs: []netip.Addr{gatewayIP},
			MTU:          defaultMTU,
		},
		Nodes: nodes,
	}, nil
}

// buildNodeRequests creates node request configurations for control plane and worker nodes.
func (p *Provisioner) buildNodeRequests(
	clusterName string,
	cidr netip.Prefix,
	configBundle *bundle.Bundle,
) ([]provision.NodeRequest, error) {
	nodes := make([]provision.NodeRequest, 0, p.options.ControlPlaneNodes+p.options.WorkerNodes)

	// Control plane nodes - use ControlPlane config from bundle
	for nodeIndex := range p.options.ControlPlaneNodes {
		nodeIP, ipErr := nthIPInNetwork(cidr, nodeIndex+ipv4Offset)
		if ipErr != nil {
			return nil, fmt.Errorf(
				"failed to calculate IP for control-plane-%d: %w",
				nodeIndex+1,
				ipErr,
			)
		}

		nodeRequest := provision.NodeRequest{
			Name:   fmt.Sprintf("%s-control-plane-%d", clusterName, nodeIndex+1),
			Type:   machine.TypeControlPlane,
			IPs:    []netip.Addr{nodeIP},
			Config: configBundle.ControlPlane(),
			Mounts: legacyNodeMounts(p.options.TalosImage),
		}

		// Only the first control-plane node gets port mappings to avoid host port collisions
		if nodeIndex == 0 {
			nodeRequest.Ports = p.options.ExtraPortMappings
		}

		nodes = append(nodes, nodeRequest)
	}

	// Worker nodes - use Worker config from bundle
	for nodeIndex := range p.options.WorkerNodes {
		nodeIP, ipErr := nthIPInNetwork(cidr, p.options.ControlPlaneNodes+nodeIndex+ipv4Offset)
		if ipErr != nil {
			return nil, fmt.Errorf(
				"failed to calculate IP for worker-%d: %w",
				nodeIndex+1,
				ipErr,
			)
		}

		nodes = append(nodes, provision.NodeRequest{
			Name:   fmt.Sprintf("%s-worker-%d", clusterName, nodeIndex+1),
			Type:   machine.TypeWorker,
			IPs:    []netip.Addr{nodeIP},
			Config: configBundle.Worker(),
			Mounts: legacyNodeMounts(p.options.TalosImage),
		})
	}

	return nodes, nil
}

// talosAPIPort is the Talos apid service port.
const talosAPIPort = 50000

// k8sAPIPort is the Kubernetes API server port.
const k8sAPIPort = 6443

// loopbackIPv4 is the host address Docker publishes a node's ports on.
const loopbackIPv4 = "127.0.0.1"

// getMappedPortEndpoint inspects the first control-plane container for the given
// cluster and returns a 127.0.0.1:<hostPort> endpoint for the specified container port.
// On macOS and other non-Linux systems Docker runs in a VM, so we need to use the
// mapped port via 127.0.0.1 instead of the container's internal IP.
func (p *Provisioner) getMappedPortEndpoint(
	ctx context.Context,
	clusterName string,
	containerPort int,
	bindingAddress string,
) (string, error) {
	if p.dockerClient == nil {
		return "", ErrDockerNotAvailable
	}

	containers, err := p.listDockerNodesByRole(ctx, clusterName, RoleControlPlane)
	if err != nil {
		return "", fmt.Errorf("failed to list control-plane containers: %w", err)
	}

	if len(containers) == 0 {
		return "", fmt.Errorf("%w for cluster %s", ErrNoControlPlane, clusterName)
	}

	portKey := nat.Port(fmt.Sprintf("%d/tcp", containerPort))

	// One control plane publishes the ports. It is not always the first by name: a
	// replacement for a lost one has another name (ksail#9774).
	for _, node := range containers {
		inspect, inspectErr := p.dockerClient.ContainerInspect(ctx, node.ID)
		if inspectErr != nil {
			return "", fmt.Errorf("failed to inspect container: %w", inspectErr)
		}

		if inspect.NetworkSettings == nil {
			continue
		}

		if bindings := inspect.NetworkSettings.Ports[portKey]; len(bindings) > 0 {
			return mappedPortEndpoint(bindings, bindingAddress)
		}
	}

	return "", fmt.Errorf("%w for port %d", ErrNoPortMapping, containerPort)
}

// mappedPortEndpoint preserves ordinary Docker's host access when no address is
// specified. Pod port-forward uses an explicit loopback binding when available,
// otherwise the SDK's non-Linux wildcard default. Service traffic requires the
// exact pod IP. Both nested paths require an unambiguous, valid mapped port.
func mappedPortEndpoint(bindings []nat.PortBinding, bindingAddress string) (string, error) {
	if bindingAddress == "" {
		return net.JoinHostPort(loopbackIPv4, bindings[0].HostPort), nil
	}

	bindingAddress = preferredMappedAddress(bindings, bindingAddress)

	var endpoint string

	for _, binding := range bindings {
		if binding.HostIP != bindingAddress {
			continue
		}

		if endpoint != "" {
			return "", fmt.Errorf("%w: ambiguous binding on %s", ErrNoPortMapping, bindingAddress)
		}

		endpoint = net.JoinHostPort(bindingAddress, binding.HostPort)

		_, err := parsePort(endpoint)
		if err != nil {
			return "", fmt.Errorf("invalid mapped API port: %w", err)
		}
	}

	if endpoint == "" {
		return "", fmt.Errorf("%w on %s", ErrNoPortMapping, bindingAddress)
	}

	return endpoint, nil
}

func preferredMappedAddress(bindings []nat.PortBinding, bindingAddress string) string {
	if bindingAddress == loopbackIPv4 &&
		!slices.ContainsFunc(bindings, func(binding nat.PortBinding) bool {
			return binding.HostIP == loopbackIPv4
		}) {
		return "0.0.0.0"
	}

	return bindingAddress
}

// getMappedTalosAPIEndpoint returns the host-mapped endpoint for the Talos API (port 50000).
func (p *Provisioner) getMappedTalosAPIEndpoint(
	ctx context.Context,
	clusterName string,
) (string, error) {
	return p.getMappedPortEndpoint(ctx, clusterName, talosAPIPort, "")
}

// getMappedK8sAPIEndpoint returns the host-mapped endpoint for the Kubernetes API (port 6443).
func (p *Provisioner) getMappedK8sAPIEndpoint(
	ctx context.Context,
	clusterName string,
) (string, error) {
	return p.getMappedPortEndpoint(ctx, clusterName, k8sAPIPort, "")
}

// patchTalosConfigEndpoint updates the active context's Talos API endpoint in cfg.
// It is a no-op when cfg is nil or has no active context name.
func patchTalosConfigEndpoint(cfg *config.Config, hostEndpoint string) {
	if cfg == nil || cfg.Context == "" {
		return
	}

	if talosCtx, ok := cfg.Contexts[cfg.Context]; ok {
		talosCtx.Endpoints = []string{hostEndpoint}
	}
}
