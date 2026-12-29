package k3dprovisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	runner "github.com/devantler-tech/ksail/v7/pkg/runner"
	nodecommand "github.com/k3d-io/k3d/v5/cmd/node"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	kubedrain "k8s.io/kubectl/pkg/drain"
)

const (
	// agentDrainTimeout is how long the pods of a removed worker get to move to other nodes.
	agentDrainTimeout = 5 * time.Minute
	// agentCleanupTimeout is how long the steps after a drain or a removal may take. They also run
	// when the update was cancelled, because no later update would do them.
	agentCleanupTimeout = 30 * time.Second
	// agentCleanupInterval is the time between two tries of such a step.
	agentCleanupInterval = time.Second
)

// removeAgentNode moves the pods off a worker, deletes its container and then its Kubernetes node.
// k3d only deletes the container. Without the other steps, Kubernetes keeps a node that is never
// ready again, and the pods on it wait for minutes before they start somewhere else.
func (k *Provisioner) removeAgentNode(
	ctx context.Context,
	clusterName, nodeName string,
	force bool,
) error {
	clientset, err := k.clusterClient(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("connect to the cluster: %w", err)
	}

	node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("get Kubernetes node: %w", err)
	}

	if err != nil {
		// The worker never joined the cluster, so nothing runs on it.
		return k.deleteNodeContainer(ctx, nodeName)
	}

	wasCordoned := node.Spec.Unschedulable

	err = drainAgentNode(ctx, clientset, node, force)
	if err == nil {
		err = k.deleteNodeContainer(ctx, nodeName)
	}

	if err != nil {
		if wasCordoned {
			return err
		}

		return errors.Join(err, reopenAgentNode(ctx, clientset, node))
	}

	return deleteKubernetesNode(ctx, clientset, nodeName)
}

// drainAgentNode stops new pods from starting on a worker and moves the others away.
func drainAgentNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	node *corev1.Node,
	force bool,
) error {
	drainer := k8s.NewDrainHelper(ctx, clientset, agentDrainTimeout, force, io.Discard)

	err := kubedrain.RunCordonOrUncordon(drainer, node, true)
	if err != nil {
		return fmt.Errorf("cordon: %w", err)
	}

	err = kubedrain.RunNodeDrain(drainer, node.Name)
	if err != nil && !force {
		return fmt.Errorf(
			"drain: %w; re-run with --force-drain to delete pods bypassing PodDisruptionBudgets",
			err,
		)
	}

	if err != nil {
		return fmt.Errorf("drain: %w", err)
	}

	return nil
}

// reopenAgentNode lets new pods start again on a worker that could not be removed.
func reopenAgentNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	node *corev1.Node,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentCleanupTimeout)
	defer cancel()

	drainer := k8s.NewDrainHelper(ctx, clientset, agentCleanupTimeout, false, io.Discard)

	err := kubedrain.RunCordonOrUncordon(drainer, node, false)
	if err != nil {
		return fmt.Errorf("uncordon: %w", err)
	}

	return nil
}

// deleteKubernetesNode removes the node of a worker whose container is gone. The next update counts
// containers and would not find it, so this tries until it works or says what is left to do.
func deleteKubernetesNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentCleanupTimeout)
	defer cancel()

	var lastErr error

	err := wait.PollUntilContextCancel(ctx, agentCleanupInterval, true,
		func(ctx context.Context) (bool, error) {
			lastErr = clientset.CoreV1().Nodes().Delete(ctx, nodeName, metav1.DeleteOptions{})

			return lastErr == nil || apierrors.IsNotFound(lastErr), nil
		},
	)
	if err != nil {
		return fmt.Errorf(
			"the worker is removed, but its Kubernetes node is not: %w; run 'kubectl delete node %s'",
			errors.Join(lastErr, err),
			nodeName,
		)
	}

	return nil
}

// deleteK3dNode deletes the container of a node with k3d.
func (k *Provisioner) deleteK3dNode(ctx context.Context, nodeName string) error {
	nodeRunner := runner.NewCobraCommandRunner(io.Discard, io.Discard)
	cmd := nodecommand.NewCmdNodeDelete()

	return k.runK3dSafely(func() error {
		_, err := nodeRunner.Run(ctx, cmd, []string{nodeName})

		return err //nolint:wrapcheck // wrapped by the caller with the node's name
	})
}

// newClusterClient connects to the cluster with the access its own server node holds, so it cannot
// reach another cluster whatever the user's kubeconfig says.
func (k *Provisioner) newClusterClient(
	ctx context.Context,
	clusterName string,
) (kubernetes.Interface, error) {
	data, err := k.fetchKubeconfig(ctx, clusterName)
	if err != nil {
		return nil, err
	}

	config, err := clientcmd.RESTConfigFromKubeConfig(data)
	if err != nil {
		return nil, fmt.Errorf("read the cluster's access: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create the cluster's client: %w", err)
	}

	return clientset, nil
}
