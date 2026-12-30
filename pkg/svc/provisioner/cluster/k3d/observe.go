package k3dprovisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	k3dtypes "github.com/k3d-io/k3d/v5/pkg/types"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var errUnsafeWorkerAddition = errors.New("cannot establish that adding one K3d worker is safe")

const registeredNodeTimeout = 10 * time.Second

// ObserveNodes reads the Docker inventory used by GetCurrentVersions. K3k runs on
// Kubernetes and may have no embedded Docker provisioner.
func (k *Provisioner) ObserveNodes(
	ctx context.Context, name string, _ *v1alpha1.ClusterSpec,
) (*clusterupdate.NodeObservation, error) {
	if k == nil || k.dockerNodes == nil {
		return nil, nil //nolint:nilnil // Unsupported for K3k.
	}

	current, _, err := k.observeDocker(ctx, name)

	return current, err
}

func (k *Provisioner) observeDocker(
	ctx context.Context, name string,
) (*clusterupdate.NodeObservation, []provider.NodeInfo, error) {
	nodes, err := k.dockerNodes(ctx, name)
	if err != nil {
		return nil, nil, fmt.Errorf("list K3d nodes: %w", err)
	}

	current, err := clusterupdate.ObserveDockerNodes(
		nodes,
		string(k3dtypes.ServerRole),
		roleAgent,
		string(k3dtypes.LoadBalancerRole),
		string(k3dtypes.RegistryRole),
	)
	if err != nil {
		return nil, nil, fmt.Errorf("observe K3d nodes: %w", err)
	}

	return current, nodes, nil
}

// AddMissingWorkers can only append one worker. Never enter the CLI's scale-down
// path if the inventory has changed since the controller observed it.
func (k *Provisioner) AddMissingWorkers(
	ctx context.Context, name string, observed, desired *v1alpha1.ClusterSpec,
	stillCurrent func(context.Context) error,
) error {
	if name == "" || stillCurrent == nil || !k.canAddAgent(observed, desired) {
		return errUnsafeWorkerAddition
	}

	current, nodes, err := k.observeDocker(ctx, name)
	if err != nil {
		return err
	}

	if !matchesObservation(current, observed) {
		return errUnsafeWorkerAddition
	}

	next, image, err := k.nextAgent(nodes, name, current.Workers)
	if err != nil {
		return err
	}

	err = k.checkRegisteredNodes(ctx, name, nodes)
	if err != nil {
		return err
	}

	err = stillCurrent(ctx)
	if err != nil {
		return fmt.Errorf("recheck K3d cluster: %w", err)
	}

	return k.createAgent(ctx, name, next, image)
}

func matchesObservation(
	current *clusterupdate.NodeObservation,
	observed *v1alpha1.ClusterSpec,
) bool {
	return current.Workers == observed.Workers && current.ControlPlanes == observed.ControlPlanes &&
		current.Stopped == 0
}

func (k *Provisioner) canAddAgent(observed, desired *v1alpha1.ClusterSpec) bool {
	return k != nil && k.dockerNodes != nil && k.simpleCfg != nil &&
		observed != nil && desired != nil && desired.Workers > 0 &&
		observed.Workers == desired.Workers-1 && int(desired.Workers) == k.simpleCfg.Agents &&
		observed.ControlPlanes == max(1, desired.ControlPlanes) &&
		int(observed.ControlPlanes) == max(1, k.simpleCfg.Servers)
}

func isK3dNode(node provider.NodeInfo) bool {
	return node.Role == roleAgent || node.Role == string(k3dtypes.ServerRole)
}

// nextAgent refuses a mixed or unknown image, a gap or an ambiguous identity.
func (k *Provisioner) nextAgent(
	nodes []provider.NodeInfo,
	name string,
	workers int32,
) (string, string, error) {
	image := provider.ControlPlaneImage(nodes)
	if image == "" || image != k.simpleCfg.Image {
		return "", "", errUnsafeWorkerAddition
	}

	var agents []string

	for _, node := range nodes {
		if isK3dNode(node) && node.Image != image {
			return "", "", errUnsafeWorkerAddition
		}

		if node.Role == roleAgent {
			agents = append(agents, node.Name)
		}
	}

	next := agentNodeNames(agents, name, 1)[0]
	if next != agentNamePrefix(name)+strconv.Itoa(int(workers)) {
		return "", "", errUnsafeWorkerAddition
	}

	return next, image, nil
}

// checkRegisteredNodes uses the named cluster's own server kubeconfig, as for
// CLI worker removal. A vanished container may still have a Kubernetes Node.
func (k *Provisioner) checkRegisteredNodes(
	ctx context.Context,
	name string,
	nodes []provider.NodeInfo,
) error {
	ctx, cancel := context.WithTimeout(ctx, registeredNodeTimeout)
	defer cancel()

	child, err := k.clusterClient(ctx, name)
	if err != nil {
		return fmt.Errorf("connect to K3d cluster: %w", err)
	}

	expected := make(map[string]bool)

	for _, node := range nodes {
		if isK3dNode(node) {
			expected[node.Name] = true
		}
	}

	registered, err := child.CoreV1().
		Nodes().
		List(ctx, metav1.ListOptions{Limit: int64(len(expected)) + 1})
	if err != nil {
		return fmt.Errorf("list registered K3d nodes: %w", err)
	}

	if registered.Continue != "" || len(registered.Items) != len(expected) {
		return errUnsafeWorkerAddition
	}

	return checkNodeNames(registered.Items, expected)
}

func checkNodeNames(nodes []corev1.Node, expected map[string]bool) error {
	for i := range nodes {
		node := &nodes[i]
		if !expected[node.Name] || node.DeletionTimestamp != nil ||
			!slices.ContainsFunc(node.Status.Conditions, func(c corev1.NodeCondition) bool {
				return c.Type == corev1.NodeReady && c.Status == corev1.ConditionTrue
			}) {
			return errUnsafeWorkerAddition
		}

		delete(expected, node.Name)
	}

	return nil
}
