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
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/clientcmd"
	kubedrain "k8s.io/kubectl/pkg/drain"
)

const (
	// agentDrainTimeout is how long the pods of a removed worker get to move to other nodes.
	agentDrainTimeout = 5 * time.Minute
	// agentUncordonTimeout is how long a worker that could not be drained gets to be used again.
	agentUncordonTimeout = 30 * time.Second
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

	err = drainAgentNode(ctx, clientset, nodeName, force)
	if err != nil {
		return err
	}

	err = k.deleteNodeContainer(ctx, nodeName)
	if err != nil {
		return err
	}

	err = clientset.CoreV1().Nodes().Delete(ctx, nodeName, metav1.DeleteOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete Kubernetes node: %w", err)
	}

	return nil
}

// drainAgentNode stops new pods from starting on a worker and moves the others away. A worker that
// cannot be drained stays in the cluster, so it is opened for new pods again.
func drainAgentNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	force bool,
) error {
	node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil // the worker never joined, so nothing runs on it
	}

	if err != nil {
		return fmt.Errorf("get Kubernetes node: %w", err)
	}

	wasCordoned := node.Spec.Unschedulable
	drainer := k8s.NewDrainHelper(ctx, clientset, agentDrainTimeout, force, io.Discard)

	err = kubedrain.RunCordonOrUncordon(drainer, node, true)
	if err != nil {
		return fmt.Errorf("cordon: %w", err)
	}

	drainErr := kubedrain.RunNodeDrain(drainer, nodeName)
	if drainErr == nil {
		return nil
	}

	if !force {
		drainErr = fmt.Errorf(
			"drain: %w; re-run with --force-drain to delete pods bypassing PodDisruptionBudgets",
			drainErr,
		)
	}

	if wasCordoned {
		return drainErr
	}

	// The drain may have failed because ctx ended, and the worker must be usable again also then.
	uncordonCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), agentUncordonTimeout)
	defer cancel()

	drainer.Ctx = uncordonCtx

	err = kubedrain.RunCordonOrUncordon(drainer, node, false)
	if err != nil {
		return errors.Join(drainErr, fmt.Errorf("uncordon: %w", err))
	}

	return drainErr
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
