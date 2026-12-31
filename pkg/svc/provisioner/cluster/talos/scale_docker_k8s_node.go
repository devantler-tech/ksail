package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// removedK8sNodeTimeout bounds each wait for an API server that does not answer.
const removedK8sNodeTimeout = 30 * time.Second

var (
	errDifferentK8sNode   = errors.New("the Kubernetes context has a different node with this name")
	errDifferentCluster   = errors.New("the Kubernetes context has no node of this cluster")
	errListNodes          = errors.New("list the Kubernetes nodes")
	errNoContainerAddress = errors.New(
		"its container is stopped, so KSail cannot tell if it is the same node",
	)
)

// dockerNodeSuffix is what follows the name of the cluster in the name of a node.
var dockerNodeSuffix = regexp.MustCompile(`^(control-?plane|worker)-[0-9]+$`)

// k8sNodeDeletion looks up the Kubernetes entry of a Docker node that is about to be removed
// and returns the function that deletes it afterwards. Without that, the node stays listed as
// NotReady. It only deletes the entry it looked up, and only if that has the container's
// address. A node that never joined has no entry, but then the cluster has others. The node itself
// is already removed by then, so a failure is only reported.
func (p *Provisioner) k8sNodeDeletion(
	ctx context.Context,
	clusterName, nodeName, nodeIP string,
) func() {
	clientset, uid, err := p.findDockerK8sNode(ctx, clusterName, nodeName, nodeIP)
	if apierrors.IsNotFound(err) {
		return func() {}
	}

	if err != nil {
		return func() {
			p.logf("    ⚠ Node %s may still be listed in Kubernetes: %v\n", nodeName, err)
		}
	}

	return func() {
		deleteCtx, cancel := context.WithTimeout(ctx, removedK8sNodeTimeout)
		defer cancel()

		p.deleteK8sNode(deleteCtx, clientset, nodeName, *metav1.NewPreconditionDeleteOptions(uid))
	}
}

// findDockerK8sNode returns the UID of the Kubernetes node that runs in a container.
func (p *Provisioner) findDockerK8sNode(
	ctx context.Context,
	clusterName, nodeName, nodeIP string,
) (kubernetes.Interface, string, error) {
	if nodeIP == "" {
		return nil, "", errNoContainerAddress
	}

	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return nil, "", err
	}

	getCtx, cancel := context.WithTimeout(ctx, removedK8sNodeTimeout)
	defer cancel()

	node, err := clientset.CoreV1().Nodes().Get(getCtx, nodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, "", missingNodeError(ctx, clientset, clusterName, err)
	}

	if err != nil {
		return nil, "", fmt.Errorf("get node: %w", err)
	}

	if !slices.Contains(node.Status.Addresses,
		corev1.NodeAddress{Type: corev1.NodeInternalIP, Address: nodeIP}) {
		return nil, "", errDifferentK8sNode
	}

	return clientset, string(node.UID), nil
}

// missingNodeError tells a node that never joined from a context for another cluster: only the
// first returns notFound.
func missingNodeError(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName string,
	notFound error,
) error {
	listCtx, cancel := context.WithTimeout(ctx, removedK8sNodeTimeout)
	defer cancel()

	nodes, err := clientset.CoreV1().Nodes().List(listCtx, metav1.ListOptions{})
	if err != nil {
		// Not wrapped: a server that does not know the list does not say that the node never joined.
		return fmt.Errorf("%w: %s", errListNodes, err.Error())
	}

	for _, node := range nodes.Items {
		suffix, found := strings.CutPrefix(node.Name, clusterName+"-")
		if found && dockerNodeSuffix.MatchString(suffix) {
			return fmt.Errorf("get node: %w", notFound)
		}
	}

	return errDifferentCluster
}
