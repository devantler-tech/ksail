package talosprovisioner

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"runtime"
	"slices"
	"strconv"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/go-connections/nat"
)

// KeepDockerAPIServer remembers the Kubernetes API address in the user's kubeconfig. When the
// control plane that published it is replaced, the new one publishes the same port, so the
// kubeconfig keeps working without a change (ksail#9774).
func (p *Provisioner) KeepDockerAPIServer(server string) {
	p.dockerAPIServer = server
}

// publishedPorts are the ports a Docker container opens on the computer.
type publishedPorts struct {
	exposed  nat.PortSet
	bindings nat.PortMap
}

// replacementPorts returns the ports for a new control plane when no other one publishes the
// Kubernetes API, which is the case after the first one was lost. Creating a cluster publishes
// the ports of the first control plane only. A stopped control plane takes its ports back when
// it starts, so nothing is published while one is stopped.
func (p *Provisioner) replacementPorts(
	ctx context.Context,
	clusterName string,
	existing []container.Summary,
) (publishedPorts, error) {
	for _, node := range existing {
		if node.State != container.StateRunning || publishesPort(node, k8sAPIPort) {
			return publishedPorts{}, nil
		}
	}

	specs := append([]string{
		publishedPortSpec(ctx, p.savedTalosAPIPort(clusterName), talosAPIPort),
		publishedPortSpec(ctx, savedKubernetesAPIPort(p.dockerAPIServer), k8sAPIPort),
	}, p.options.ExtraPortMappings...)

	exposed, bindings, err := nat.ParsePortSpecs(specs)
	if err != nil {
		return publishedPorts{}, fmt.Errorf("failed to parse the published ports: %w", err)
	}

	return publishedPorts{exposed: exposed, bindings: bindings}, nil
}

// publishesPort reports whether a running container opens a port on the computer.
func publishesPort(node container.Summary, port uint16) bool {
	return slices.ContainsFunc(node.Ports, func(published container.Port) bool {
		return published.PrivatePort == port && published.PublicPort != 0
	})
}

// publishedPortSpec publishes a container port the way the Talos SDK does: on Linux only for
// the computer itself, elsewhere on every address of Docker's virtual machine. Docker picks a
// port when the saved one is unknown or in use.
func publishedPortSpec(ctx context.Context, hostPort string, containerPort int) string {
	address := ""
	if runtime.GOOS == "linux" {
		address = loopbackIPv4
	}

	if hostPort != "" {
		listener, err := (&net.ListenConfig{}).Listen(
			ctx, "tcp", net.JoinHostPort(address, hostPort),
		)
		if err != nil {
			hostPort = ""
		} else {
			_ = listener.Close()
		}
	}

	return fmt.Sprintf("%s:%s:%d/tcp", address, hostPort, containerPort)
}

// savedKubernetesAPIPort returns the published port in a saved Kubernetes API address.
func savedKubernetesAPIPort(server string) string {
	address, err := url.Parse(server)
	if err != nil {
		return ""
	}

	return loopbackPort(address.Host)
}

// savedTalosAPIPort returns the published port in the cluster's saved talosconfig.
func (p *Provisioner) savedTalosAPIPort(clusterName string) string {
	if p.options.TalosconfigPath == "" {
		return ""
	}

	path, err := fsutil.ExpandHomePath(p.options.TalosconfigPath)
	if err != nil {
		return ""
	}

	saved, err := OpenClusterTalosconfig(path, clusterName)
	if err != nil {
		return ""
	}

	entry, found := saved.Contexts[saved.Context]
	if !found || len(entry.Endpoints) == 0 {
		return ""
	}

	return loopbackPort(entry.Endpoints[0])
}

// loopbackPort returns the port of an address on the computer itself. It is empty for every
// other address.
func loopbackPort(address string) string {
	host, port, err := net.SplitHostPort(address)
	if err != nil || (host != loopbackIPv4 && host != "localhost") {
		return ""
	}

	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil || number == 0 {
		return ""
	}

	return port
}
