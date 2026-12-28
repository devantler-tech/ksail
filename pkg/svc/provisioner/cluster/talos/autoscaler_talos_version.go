package talosprovisioner

import (
	"context"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// autoscalerTalosVersion returns the lowest Talos version on the servers the cluster autoscaler
// created, or "" when none has joined the cluster. A Talos upgrade leaves those servers on their
// version, yet the Kubernetes upgrade checks every node, so they limit the Kubernetes version.
//
// It covers every pool, also one that is no longer configured, because the upgrade checks those
// nodes as well.
func (p *Provisioner) autoscalerTalosVersion(
	ctx context.Context,
	clusterName string,
) (string, error) {
	hzProvider, ok := p.infraProvider.(*hetzner.Provider)
	if !ok || p.hetznerOpts == nil {
		return "", nil
	}

	servers, err := hzProvider.ListClusterAutoscalerNodes(ctx, clusterName)
	if err != nil {
		return "", fmt.Errorf("listing autoscaler nodes: %w", err)
	}

	if len(servers) == 0 {
		return "", nil
	}

	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return "", err
	}

	return lowestJoinedTalosVersion(ctx, clientset, servers)
}

// lowestJoinedTalosVersion returns the lowest Talos version that Kubernetes reports for the given
// servers. Kubernetes keeps the version of a node that is down, so such a node cannot block the
// check. A server that has not joined, or does not run Talos, is left out.
func lowestJoinedTalosVersion(
	ctx context.Context,
	clientset kubernetes.Interface,
	servers []*hcloud.Server,
) (string, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("listing Kubernetes nodes: %w", err)
	}

	names := make(map[string]bool, len(servers))
	for _, server := range servers {
		names[server.Name] = true
	}

	tags := make([]string, 0, len(servers))

	for i := range nodes.Items {
		node := &nodes.Items[i]

		tag := talosVersionFromOSImage(node.Status.NodeInfo.OSImage)
		if names[node.Name] && tag != "" {
			tags = append(tags, tag)
		}
	}

	if len(tags) == 0 {
		return "", nil
	}

	return lowestTalosVersion(tags)
}

// talosVersionFromOSImage returns the version in the OS image a Talos node reports, such as
// "Talos (v1.14.6)", or "" for any other operating system.
func talosVersionFromOSImage(osImage string) string {
	version, found := strings.CutPrefix(osImage, "Talos (")
	if !found {
		return ""
	}

	version, found = strings.CutSuffix(version, ")")
	if !found {
		return ""
	}

	return version
}
