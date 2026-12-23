package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"strings"
	"time"

	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/docker/docker/api/types/container"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/provision"
	"github.com/siderolabs/talos/pkg/provision/access"
)

const (
	// nestedRuntimeStuckAfter is how long a node's container runtime may wait to start.
	// A healthy node leaves that state within seconds.
	nestedRuntimeStuckAfter = 2 * time.Minute
	// nestedRuntimePollInterval is how often the container runtime's state is read.
	nestedRuntimePollInterval = 5 * time.Second
	// nestedNodeStopSeconds is how long a stuck node gets to shut down before it is killed.
	nestedNodeStopSeconds = 10
	// nestedServiceWaiting is the state of a Talos service that waits for its conditions.
	nestedServiceWaiting = "Waiting"
)

var errNestedRuntimeStuck = errors.New(
	"the container runtime of the nested Talos node is stuck waiting to start",
)

// nestedCluster is a provisioned nested cluster that is not bootstrapped yet.
type nestedCluster struct {
	name         string
	podIP        string
	cluster      provision.Cluster
	dockerClient dockerpkg.Client
}

// nestedConnection reaches a nested cluster from the host.
type nestedConnection struct {
	access      *access.Adapter
	servicePort int
}

// bootstrapNested connects to the nested cluster, bootstraps it and waits until it is ready.
//
// Talos can lose a volume mount request while a node starts. Its container runtime then
// waits forever and the bootstrap can never succeed (ksail#8637), so such a node is
// restarted once. The caller closes the returned connection.
func (p *KubernetesProvisioner) bootstrapNested(
	ctx context.Context,
	target nestedCluster,
) (*nestedConnection, error) {
	node, err := nestedBootstrapNode(target.cluster)
	if err != nil {
		return nil, err
	}

	var (
		connection *nestedConnection
		connected  bool
	)

	err = restartStuckRuntimeOnce(
		func(watchRuntime bool) error {
			connection, err = p.connectNested(ctx, target)
			if err != nil {
				return err
			}

			connected = true

			return p.bootstrapConnection(ctx, target, connection, node, watchRuntime)
		},
		func(cause error) error {
			_, _ = fmt.Fprintf(p.progressWriter(), "► %v; restarting node %s\n",
				cause, strings.TrimPrefix(node.Name, "/"))

			return restartNestedNode(ctx, target.dockerClient, node.ID)
		},
	)

	// Saved once, after the last attempt: a restart changes the endpoint, and saving adds a
	// context each time. A failed bootstrap saves it too, because the nodes keep running and
	// can only be inspected with these credentials.
	if connected && p.inner.options.TalosconfigPath != "" {
		saveErr := p.inner.saveTalosconfig(p.inner.talosConfigs.Bundle())
		if saveErr != nil {
			saveErr = fmt.Errorf("save talosconfig: %w", saveErr)

			if err == nil {
				_ = connection.access.Close()
			}

			err = errors.Join(err, saveErr)
		}
	}

	if err != nil {
		return nil, err
	}

	return connection, nil
}

// restartStuckRuntimeOnce runs bootstrap, and runs it once more after a restart when the
// node's container runtime was stuck. Any other failure is returned as it is. The second run
// does not watch the runtime: with no restart left, a slow node gets the full bootstrap time.
func restartStuckRuntimeOnce(
	bootstrap func(watchRuntime bool) error,
	restart func(cause error) error,
) error {
	err := bootstrap(true)
	if !errors.Is(err, errNestedRuntimeStuck) {
		return err
	}

	err = restart(err)
	if err != nil {
		return err
	}

	return bootstrap(false)
}

// bootstrapConnection bootstraps the nested cluster through connection, which it closes when
// that fails.
func (p *KubernetesProvisioner) bootstrapConnection(
	ctx context.Context,
	target nestedCluster,
	connection *nestedConnection,
	node provision.NodeInfo,
	watchRuntime bool,
) error {
	var err error
	if watchRuntime {
		err = p.bootstrapNestedNode(ctx, connection.access, node)
	} else {
		err = p.inner.bootstrapAndWaitForReady(ctx, connection.access)
	}

	if err == nil {
		return nil
	}

	// Opt-in (KSAIL_NESTED_DEBUG) diagnostic: dump nested Talos node + mirror
	// container logs to understand why the kubelet stalls in "Preparing" (image
	// pull) — is it using the mirror, is the upstream pull failing/auth-falling-
	// back, or just slow on a cold cache? No-op unless the env var is set.
	p.dumpNestedDiagnostics(ctx, target.dockerClient, target.name, connection.access)

	_ = connection.access.Close()

	return fmt.Errorf("bootstrap: %w", err)
}

// connectNested forwards the nested cluster's Talos and Kubernetes APIs to the host. Docker
// assigns new host ports when a node restarts, so every call discovers them again.
func (p *KubernetesProvisioner) connectNested(
	ctx context.Context,
	target nestedCluster,
) (*nestedConnection, error) {
	talosPort, k8sPort, err := p.discoverMappedPorts(ctx, target.name)
	if err != nil {
		return nil, err
	}

	servicePort, err := p.discoverServicePort(ctx, target.name, target.podIP)
	if err != nil {
		return nil, err
	}

	talosPF, err := p.k8sProvider.StartPortForward(
		ctx, p.restConfig, target.name, kubernetesprovider.DinDPodName, talosPort,
	)
	if err != nil {
		return nil, fmt.Errorf("port-forward Talos API: %w", err)
	}

	p.portForwards = append(p.portForwards, talosPF)

	k8sPF, err := p.k8sProvider.StartPortForward(
		ctx, p.restConfig, target.name, kubernetesprovider.DinDPodName, k8sPort,
	)
	if err != nil {
		return nil, fmt.Errorf("port-forward K8s API: %w", err)
	}

	p.portForwards = append(p.portForwards, k8sPF)

	_, _ = fmt.Fprintf(p.progressWriter(), "► Talos API → localhost:%d\n", talosPF.LocalPort)
	_, _ = fmt.Fprintf(p.progressWriter(), "► K8s API → localhost:%d\n", k8sPF.LocalPort)

	talosConfig := p.inner.talosConfigs.Bundle().TalosConfig()
	patchTalosConfigEndpoint(
		talosConfig, net.JoinHostPort(loopbackIPv4, strconv.Itoa(talosPF.LocalPort)),
	)

	return &nestedConnection{
		access: access.NewAdapter(
			target.cluster,
			provision.WithTalosConfig(talosConfig),
			provision.WithKubernetesEndpoint(
				fmt.Sprintf("https://127.0.0.1:%d", k8sPF.LocalPort),
			),
		),
		servicePort: servicePort,
	}, nil
}

// bootstrapNestedNode bootstraps the cluster while watching the node's container runtime.
func (p *KubernetesProvisioner) bootstrapNestedNode(
	ctx context.Context,
	clusterAccess *access.Adapter,
	node provision.NodeInfo,
) error {
	client, err := clusterAccess.Client()
	if err != nil {
		return fmt.Errorf("create Talos API client: %w", err)
	}

	// The adapter does not track this client, so its Close does not close it.
	defer func() { _ = client.Close() }()

	nodeAddress := node.IPs[0].String()

	return bootstrapUnlessRuntimeStuck(
		ctx,
		func(ctx context.Context) (string, error) {
			return nestedRuntimeState(talosclient.WithNode(ctx, nodeAddress), client)
		},
		func(ctx context.Context) error {
			return p.inner.bootstrapAndWaitForReady(ctx, clusterAccess)
		},
	)
}

// bootstrapUnlessRuntimeStuck runs bootstrap, and ends it with errNestedRuntimeStuck once the
// container runtime has only been waiting for nestedRuntimeStuckAfter.
func bootstrapUnlessRuntimeStuck(
	ctx context.Context,
	runtimeState func(context.Context) (string, error),
	bootstrap func(context.Context) error,
) error {
	bootstrapCtx, cancel := context.WithCancelCause(ctx)
	watchDone := make(chan struct{})

	go func() {
		defer close(watchDone)

		if runtimeStaysWaiting(bootstrapCtx, runtimeState) {
			cancel(errNestedRuntimeStuck)
		}
	}()

	err := bootstrap(bootstrapCtx)
	stuck := errors.Is(context.Cause(bootstrapCtx), errNestedRuntimeStuck)

	cancel(nil)
	<-watchDone

	if err != nil && stuck {
		return fmt.Errorf("%w (service %q waited %s)",
			errNestedRuntimeStuck, nestedRuntimeService, nestedRuntimeStuckAfter)
	}

	return err
}

// runtimeStaysWaiting reports whether the container runtime was waiting at every reading for
// nestedRuntimeStuckAfter. It returns false once the runtime starts or ctx ends. A failed
// reading says nothing about the runtime, so it neither confirms nor resets the wait.
func runtimeStaysWaiting(
	ctx context.Context,
	runtimeState func(context.Context) (string, error),
) bool {
	ticker := time.NewTicker(nestedRuntimePollInterval)
	defer ticker.Stop()

	var waitingSince time.Time

	for {
		select {
		case <-ctx.Done():
			return false
		case <-ticker.C:
		}

		state, err := runtimeState(ctx)

		switch {
		case err != nil:
		case state == "Running":
			return false
		case state != nestedServiceWaiting:
			waitingSince = time.Time{}
		case waitingSince.IsZero():
			waitingSince = time.Now()
		case time.Since(waitingSince) >= nestedRuntimeStuckAfter:
			return true
		}
	}
}

// nestedRuntimeState returns the state of the node's container runtime service, or an empty
// string when the node does not list it.
func nestedRuntimeState(ctx context.Context, services nodeServices) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, nestedRuntimePollInterval)
	defer cancel()

	resp, err := services.ServiceList(ctx)
	if err != nil {
		return "", fmt.Errorf("list nested Talos services: %w", err)
	}

	for _, message := range resp.GetMessages() {
		for _, service := range message.GetServices() {
			if service.GetId() == nestedRuntimeService {
				return service.GetState(), nil
			}
		}
	}

	return "", nil
}

// nestedBootstrapNode returns the node Talos bootstraps: the control-plane node whose address
// sorts first, as in the SDK's APIBootstrapper.
func nestedBootstrapNode(cluster provision.Cluster) (provision.NodeInfo, error) {
	nodes := slices.DeleteFunc(
		slices.Clone(cluster.Info().Nodes),
		func(node provision.NodeInfo) bool {
			return node.Type != machine.TypeControlPlane || len(node.IPs) == 0
		},
	)
	if len(nodes) == 0 {
		return provision.NodeInfo{}, ErrNoControlPlane
	}

	return slices.MinFunc(nodes, func(first, second provision.NodeInfo) int {
		return strings.Compare(first.IPs[0].String(), second.IPs[0].String())
	}), nil
}

// restartNestedNode restarts one node container. The node keeps its address and its volumes.
func restartNestedNode(ctx context.Context, client dockerpkg.Client, containerID string) error {
	timeout := nestedNodeStopSeconds

	err := client.ContainerStop(ctx, containerID, container.StopOptions{Timeout: &timeout})
	if err != nil {
		return fmt.Errorf("stop stuck nested Talos node: %w", err)
	}

	err = client.ContainerStart(ctx, containerID, container.StartOptions{})
	if err != nil {
		return fmt.Errorf("start stuck nested Talos node: %w", err)
	}

	return nil
}
