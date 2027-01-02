package talosprovisioner

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// loadBalancerLeaveTime is how long a drained server keeps running after its node was taken
// out of the load balancers. The cloud controller drops the target within seconds, and the
// rest lets open connections end.
const loadBalancerLeaveTime = 15 * time.Second

// deleteDrainedServer takes a drained server out of the cluster's load balancers and then
// deletes it, so that no new connection is sent to a server that is gone. When the deletion
// fails, the server can serve the load balancers again.
func (p *Provisioner) deleteDrainedServer(
	ctx context.Context,
	clientset kubernetes.Interface,
	hzProvider *hetzner.Provider,
	server *hcloud.Server,
	nodeName string,
) error {
	excluded := p.leaveLoadBalancers(ctx, clientset, nodeName)

	err := p.deleteHetznerServer(ctx, hzProvider, server)
	if err != nil && excluded {
		p.rejoinLoadBalancers(ctx, clientset, nodeName)
	}

	return err
}

// leaveLoadBalancers sets the standard label that keeps a node out of external load balancers
// and gives them time to follow. It reports whether this run set the label. A cluster without
// a load balancer has nothing to wait for. A failure is only a warning, because the server is
// drained already and its deletion must not depend on this step.
func (p *Provisioner) leaveLoadBalancers(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) bool {
	if nodeName == "" {
		return false
	}

	services, err := clientset.CoreV1().Services(metav1.NamespaceAll).
		List(ctx, metav1.ListOptions{})
	if err != nil {
		p.warnLoadBalancers("find the load balancers of", nodeName, err)

		return false
	}

	if !slices.ContainsFunc(services.Items, func(service corev1.Service) bool {
		return service.Spec.Type == corev1.ServiceTypeLoadBalancer
	}) {
		return false
	}

	excluded := false

	err = updateLatestNode(ctx, clientset, nodeName, func(node *corev1.Node) bool {
		// After a conflict this runs again, and someone else can have set the label meanwhile.
		_, present := node.Labels[corev1.LabelNodeExcludeBalancers]
		excluded = !present

		if present {
			return false
		}

		if node.Labels == nil {
			node.Labels = map[string]string{}
		}

		node.Labels[corev1.LabelNodeExcludeBalancers] = labelValueTrue

		return true
	})
	if err != nil {
		p.warnLoadBalancers("take out of the load balancers:", nodeName, err)

		return false
	}

	if excluded {
		_, _ = fmt.Fprintf(p.logWriter,
			"    Taking %s out of the load balancers...\n", nodeName)

		select {
		case <-ctx.Done():
		case <-time.After(min(loadBalancerLeaveTime, p.drainTimeout())):
		}
	}

	return excluded
}

// rejoinLoadBalancers removes the label that leaveLoadBalancers set. Like
// uncordonAfterFailure, it also works after the parent context was cancelled.
func (p *Provisioner) rejoinLoadBalancers(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(ctx), uncordonCleanupTimeout,
	)
	defer cancel()

	err := updateLatestNode(cleanupCtx, clientset, nodeName, func(node *corev1.Node) bool {
		_, present := node.Labels[corev1.LabelNodeExcludeBalancers]
		delete(node.Labels, corev1.LabelNodeExcludeBalancers)

		return present
	})
	if err != nil {
		p.warnLoadBalancers("put back into the load balancers:", nodeName, err)
	}
}

func (p *Provisioner) warnLoadBalancers(step, nodeName string, err error) {
	_, _ = fmt.Fprintf(p.logWriter,
		"    ⚠ Failed to %s %s (best-effort): %v\n", step, nodeName, err)
}
