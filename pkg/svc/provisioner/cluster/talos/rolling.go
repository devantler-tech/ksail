package talosprovisioner

import (
	"context"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosruntime "github.com/siderolabs/talos/pkg/machinery/resources/runtime"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/util/retry"
	kubedrain "k8s.io/kubectl/pkg/drain"
)

// defaultDrainTimeout is the maximum duration to wait for pod eviction during a
// node drain when spec.cluster.talos.drainTimeout is not set. The previous value
// of two minutes was too aggressive for production clusters: graceful eviction of
// PodDisruptionBudget-protected workloads (e.g. Longhorn instance-managers whose
// replicas must rebuild elsewhere, or databases that must fail over) routinely
// takes several minutes, and overrunning it aborted the whole update. It is
// aligned with nodeReadinessTimeout.
const defaultDrainTimeout = 10 * time.Minute

// nodeReadinessTimeout is the timeout for waiting for a single node to become ready
// after reboot.
const nodeReadinessTimeout = 10 * time.Minute

// uncordonCleanupTimeout bounds the best-effort uncordon performed after a drain
// failure (see cordonAndDrain). It runs on a context detached from the (possibly
// already-cancelled or unreachable-API) parent, so it needs its own deadline to
// avoid hanging an already-failing update.
const uncordonCleanupTimeout = 30 * time.Second

// setNodeSchedulable changes scheduling and reports whether the node already
// had a cordon that KSail did not own.
func (p *Provisioner) setNodeSchedulable(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	schedulable bool,
) (bool, error) {
	node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
	if err != nil {
		return false, fmt.Errorf("get node %s: %w", nodeName, err)
	}

	ownsImageUpgradeCordon := node.Annotations[imageUpgradeCordonAnnotation] == labelValueTrue
	externallyCordoned := node.Spec.Unschedulable && !ownsImageUpgradeCordon

	if schedulable && ownsImageUpgradeCordon {
		// Clear the recovery marker in the same API update that uncordons the
		// node, so a later administrative cordon cannot inherit stale ownership.
		err = updateLatestNode(ctx, clientset, nodeName, func(latest *corev1.Node) bool {
			if latest.Annotations[imageUpgradeCordonAnnotation] != labelValueTrue {
				return false // ownership was released between reads
			}

			latest.Spec.Unschedulable = false
			delete(latest.Annotations, imageUpgradeCordonAnnotation)

			return true
		})
		if err != nil {
			return false, fmt.Errorf("unmarking image-upgrade cordon on %s: %w", nodeName, err)
		}

		return externallyCordoned, nil
	}

	helper := kubedrain.NewCordonHelper(node)
	if !helper.UpdateIfRequired(!schedulable) {
		return externallyCordoned, nil
	}

	patchErr, updateErr := helper.PatchOrReplaceWithContext(ctx, clientset, false)
	if patchErr != nil {
		return false, fmt.Errorf(
			"set schedulable=%v on node %s (patch): %w",
			schedulable,
			nodeName,
			patchErr,
		)
	}

	if updateErr != nil {
		return false, fmt.Errorf(
			"set schedulable=%v on node %s (update): %w",
			schedulable,
			nodeName,
			updateErr,
		)
	}

	return externallyCordoned, nil
}

// cordonNode marks a Kubernetes node as unschedulable.
func (p *Provisioner) cordonNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	_, err := p.setNodeSchedulable(ctx, clientset, nodeName, false)

	return err
}

// uncordonNode marks a Kubernetes node as schedulable.
func (p *Provisioner) uncordonNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	_, err := p.setNodeSchedulable(ctx, clientset, nodeName, true)

	return err
}

// drainTimeout returns the configured per-node drain timeout, falling back to
// defaultDrainTimeout when unset or non-positive.
func (p *Provisioner) drainTimeout() time.Duration {
	if p.options != nil && p.options.DrainTimeout > 0 {
		return p.options.DrainTimeout
	}

	return defaultDrainTimeout
}

// drainNode evicts all pods from a Kubernetes node. The wait budget is
// p.drainTimeout(); pods that have been terminating for a while
// no longer block it. When p.drainForce is set (an explicit --force/--yes on the
// update) the drain deletes pods directly, bypassing PodDisruptionBudgets so the
// roll can complete even when a budget would never allow graceful eviction (e.g.
// a single-replica StatefulSet) — at the cost of the disruption the budget
// guards against.
func (p *Provisioner) drainNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	timeout := p.drainTimeout()
	drainer := k8s.NewDrainHelper(ctx, clientset, timeout, p.drainForce, p.logWriter)

	pods, errs := drainer.GetPodsForDeletion(nodeName)
	if len(errs) > 0 {
		return fmt.Errorf("%w on %s: %v", ErrDrainPodRetrieval, nodeName, errs)
	}

	deleteErr := drainer.DeleteOrEvictPods(pods.Pods())
	if deleteErr != nil {
		// Don't suggest --force when it is already in effect (drainForce set).
		hint := ""
		if !p.drainForce {
			hint = "; raise spec.cluster.talos.drainTimeout (or --drain-timeout) to give " +
				"workloads more time, or re-run with --force-drain to delete pods bypassing " +
				"PodDisruptionBudgets"
		}

		return fmt.Errorf("drain node %s (timeout %s): %w%s", nodeName, timeout, deleteErr, hint)
	}

	return nil
}

// rebootNode restarts the node once and waits for a new Talos boot to report
// Ready. The reboot RPC acknowledges before shutdown, so Kubernetes can still
// report the old Ready condition while the node is about to go down.
func (p *Provisioner) rebootNode(
	ctx context.Context,
	node nodeWithRole,
	stagedConfig talosconfig.Provider,
) error {
	talosClient, err := p.dialTalosClientWithRetry(ctx, node.IP, "reboot connect")
	if err != nil {
		return err
	}

	defer talosClient.Close() //nolint:errcheck

	docker := node.DockerContainerID != ""
	nodeState := talosClient.State()

	bootID, err := readTalosBootIdentity(ctx, talosClient, docker)
	if err != nil {
		return fmt.Errorf("read current Talos boot identity: %w", err)
	}

	if docker {
		err = waitForDockerStagedConfig(ctx, talosClient, stagedConfig)
		if err == nil {
			err = p.restartDockerNode(ctx, node)
		}
	} else {
		// A reboot is not idempotent. The connection probe handles transient
		// handshakes, and a lost acknowledgement must not cause another reboot.
		err = talosClient.Reboot(ctx)
	}

	if err != nil {
		return fmt.Errorf("request restart: %w", err)
	}

	err = readiness.PollForReadiness(
		ctx,
		nodeReadinessTimeout,
		func(ctx context.Context) (bool, error) {
			probeCtx, cancel := context.WithTimeout(ctx, retryInterval)
			defer cancel()

			currentBootID, readErr := readTalosBootIdentity(probeCtx, talosClient, docker)

			return readErr == nil &&
				talosRestartReady(probeCtx, nodeState, bootID, currentBootID), nil
		},
	)
	if err != nil {
		return fmt.Errorf("wait for Talos to restart: %w", err)
	}

	return nil
}

func readTalosBootIdentity(
	ctx context.Context,
	client *talosclient.Client,
	docker bool,
) (string, error) {
	if docker {
		// Containers share the host kernel and Talos exposes no boot ID there.
		// MachineStatus lives in memory and is recreated when the container starts.
		machineStatus, err := safe.StateGet[*talosruntime.MachineStatus](
			ctx, client.State(), talosruntime.NewMachineStatus().Metadata(),
		)
		if err != nil {
			return "", fmt.Errorf("read Talos machine status: %w", err)
		}

		return machineStatus.Metadata().Created().Format(time.RFC3339Nano), nil
	}

	data, err := readTalosFile(ctx, client, "/proc/sys/kernel/random/boot_id")
	if err != nil {
		return "", fmt.Errorf("read Talos boot ID: %w", err)
	}

	bootID := strings.TrimSpace(string(data))
	if bootID == "" {
		return "", ErrEmptyTalosBootIdentity
	}

	return bootID, nil
}

func readTalosFile(ctx context.Context, client *talosclient.Client, path string) ([]byte, error) {
	reader, err := client.Read(ctx, path)
	if err != nil {
		return nil, fmt.Errorf("request Talos file: %w", err)
	}

	defer reader.Close() //nolint:errcheck

	data, err := io.ReadAll(reader)
	if err != nil {
		return nil, fmt.Errorf("read Talos file response: %w", err)
	}

	return data, nil
}

func talosRestartReady(
	ctx context.Context,
	nodeState state.State,
	previousBootID, currentBootID string,
) bool {
	if currentBootID == previousBootID {
		return false
	}

	machineStatus, err := safe.StateGet[*talosruntime.MachineStatus](
		ctx, nodeState, talosruntime.NewMachineStatus().Metadata(),
	)

	return err == nil && machineStatus.TypedSpec().Stage == talosruntime.MachineStageRunning &&
		machineStatus.TypedSpec().Status.Ready
}

// waitForK8sNodeReady polls until a specific Kubernetes node has condition Ready=True.
func (p *Provisioner) waitForK8sNodeReady(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	pollErr := readiness.PollForReadiness(
		ctx, nodeReadinessTimeout, func(ctx context.Context) (bool, error) {
			node, err := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
			if err != nil {
				return false, nil //nolint:nilerr // returning nil to continue polling
			}

			for _, cond := range node.Status.Conditions {
				if cond.Type == corev1.NodeReady && cond.Status == corev1.ConditionTrue {
					return true, nil
				}
			}

			return false, nil
		},
	)
	if pollErr != nil {
		return fmt.Errorf("wait for node %s readiness: %w", nodeName, pollErr)
	}

	return nil
}

// resolveNodeName maps a Talos node IP address to its Kubernetes node name.
// It searches all nodes for one with a matching InternalIP or ExternalIP address.
func (p *Provisioner) resolveNodeName(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
) (string, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list nodes for IP lookup: %w", err)
	}

	for i := range nodes.Items {
		for _, addr := range nodes.Items[i].Status.Addresses {
			if (addr.Type == corev1.NodeInternalIP || addr.Type == corev1.NodeExternalIP) &&
				addr.Address == nodeIP {
				return nodes.Items[i].Name, nil
			}
		}
	}

	return "", fmt.Errorf("%w: %s", ErrNodeNotFoundByIP, nodeIP)
}

// sortNodesWorkersFirst returns nodes sorted with workers first, then control-planes.
// Within each group, nodes are sorted by IP for deterministic ordering.
func sortNodesWorkersFirst(nodes []nodeWithRole) []nodeWithRole {
	var workers, controlPlanes []nodeWithRole

	for _, n := range nodes {
		switch n.Role {
		case RoleWorker:
			workers = append(workers, n)
		case RoleControlPlane:
			controlPlanes = append(controlPlanes, n)
		}
	}

	slices.SortFunc(workers, func(a, b nodeWithRole) int { return strings.Compare(a.IP, b.IP) })
	slices.SortFunc(
		controlPlanes,
		func(a, b nodeWithRole) int { return strings.Compare(a.IP, b.IP) },
	)

	ordered := make([]nodeWithRole, 0, len(workers)+len(controlPlanes))
	ordered = append(ordered, workers...)
	ordered = append(ordered, controlPlanes...)

	return ordered
}

// resolveKubeconfig expands and canonicalizes the provisioner's kubeconfig path and
// resolves the context for clusterName (defaulting to "admin@<clusterName>"). It is
// shared by createK8sClient and the dynamic client used by the storage-health gate so
// both reach the same cluster the same way.
func (p *Provisioner) resolveKubeconfig(clusterName string) (string, string, error) {
	kubeconfigPath, err := fsutil.ExpandHomePath(p.options.KubeconfigPath)
	if err != nil {
		return "", "", fmt.Errorf("expand kubeconfig path: %w", err)
	}

	canonicalPath, err := fsutil.EvalCanonicalPath(kubeconfigPath)
	if err != nil {
		return "", "", fmt.Errorf("canonicalize kubeconfig path: %w", err)
	}

	kubeconfigContext := p.options.KubeconfigContext
	if kubeconfigContext == "" {
		kubeconfigContext = "admin@" + clusterName
	}

	return canonicalPath, kubeconfigContext, nil
}

// createK8sClient creates a Kubernetes clientset using the provisioner's kubeconfig
// path and the appropriate context for the given cluster name. The kubeconfig path
// is expanded and canonicalized for path safety.
func (p *Provisioner) createK8sClient(clusterName string) (kubernetes.Interface, error) {
	canonicalPath, kubeconfigContext, err := p.resolveKubeconfig(clusterName)
	if err != nil {
		return nil, err
	}

	clientset, err := k8s.NewClientset(canonicalPath, kubeconfigContext)
	if err != nil {
		return nil, fmt.Errorf("create kubernetes client: %w", err)
	}

	return clientset, nil
}

// rollingApplyRebootChanges applies config changes with STAGED mode and performs
// a rolling reboot across all cluster nodes. Workers are rebooted first to minimize
// control-plane disruption. For each node: cordon → drain → apply config (STAGED) →
// reboot → wait for Ready → uncordon.
func (p *Provisioner) rollingApplyRebootChanges(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return err
	}

	nodes, err := p.getNodesByRole(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("list nodes for rolling reboot: %w", err)
	}

	ordered := sortNodesWorkersFirst(nodes)

	// The staged-config rebuild needs the cluster PKI, which only a control-plane
	// node carries. Resolve one control-plane config up front and reuse it as the
	// secrets source for every node — seeding the rebuild from a worker's own config
	// fails with "failed to parse PEM block" (#4963). All control-planes share the
	// same PKI, so any one is a valid source (mirrors applyInPlaceConfigChanges).
	secretsSource := p.fetchSecretsSource(ctx, clusterName)

	// Build the between-node storage-health prober once (it is reused for every node).
	// It is nil when the gate is disabled (spec.cluster.talos.storageHealthTimeout
	// unset) or no replicated storage backend is detected, in which case the gate
	// no-ops. A construction error degrades gracefully: warn and proceed without the
	// gate rather than aborting the roll.
	storageProber := p.buildStorageHealthProberOrWarn(ctx, clientset, clusterName)

	for i, node := range ordered {
		_, _ = fmt.Fprintf(p.logWriter,
			"  [%d/%d] Rolling reboot for %s (%s)...\n",
			i+1, len(ordered), node.IP, node.Role,
		)

		rebootErr := p.rollingRebootSingleNode(ctx, clientset, node, secretsSource, storageProber)
		if rebootErr != nil {
			recordFailedChange(result, node.Role, node.IP, rebootErr)

			return fmt.Errorf("rolling reboot node %s (%s): %w", node.IP, node.Role, rebootErr)
		}

		result.RebootsPerformed++

		recordAppliedChange(result, node.Role, node.IP, "rebooted")

		_, _ = fmt.Fprintf(p.logWriter,
			"  ✓ Node %s (%s) rebooted successfully\n",
			node.IP, node.Role,
		)
	}

	return nil
}

// rollingRebootSingleNode performs the cordon → drain → stage config → reboot →
// wait → uncordon sequence for a single node. secretsSource is a control-plane
// config supplying the cluster PKI for the staged-config rebuild (see
// stageNodeConfigForReboot). prober, when non-nil, gates progression to the next
// node on replicated-storage volume health after the node is Ready and uncordoned
// (see waitForStorageHealthy); a nil prober skips the gate.
func (p *Provisioner) rollingRebootSingleNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	node nodeWithRole,
	secretsSource talosconfig.Provider,
	prober storageHealthProber,
) error {
	nodeName, err := p.resolveNodeName(ctx, clientset, node.IP)
	if err != nil {
		return fmt.Errorf("resolve node name: %w", err)
	}

	drainErr := p.cordonAndDrain(ctx, clientset, nodeName)
	if drainErr != nil {
		return drainErr
	}

	var stagedConfig talosconfig.Provider

	if p.talosConfigs != nil {
		stagedConfig, err = p.stageNodeConfigForReboot(ctx, node, secretsSource)
		if err != nil {
			return err
		}
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Rebooting %s...\n", node.IP)

	rebootErr := p.rebootNode(ctx, node, stagedConfig)
	if rebootErr != nil {
		return fmt.Errorf("reboot: %w", rebootErr)
	}

	err = p.verifyStagedConfig(ctx, node, stagedConfig)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Waiting for %s to become ready...\n", nodeName)

	waitErr := p.waitForK8sNodeReady(ctx, clientset, nodeName)
	if waitErr != nil {
		return fmt.Errorf("wait for ready: %w", waitErr)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Uncordoning %s...\n", nodeName)

	uncordonErr := p.uncordonNode(ctx, clientset, nodeName)
	if uncordonErr != nil {
		return fmt.Errorf("uncordon: %w", uncordonErr)
	}

	// Before advancing to the next node, optionally wait for replicated-storage
	// volumes to recover so a one-replica-per-node volume is not faulted by rebooting
	// consecutive replica holders before a rebuild completes (#5467). No-op when the
	// gate is disabled or no backend was detected (prober == nil).
	storageErr := p.waitForStorageHealthy(ctx, prober, p.storageHealthTimeout())
	if storageErr != nil {
		return fmt.Errorf("storage health gate: %w", storageErr)
	}

	return nil
}

// stageNodeConfigForReboot stages the node's desired machine config with STAGED
// mode, so it takes effect on the next reboot. The config is rebuilt from the
// node's running config through buildDesiredNodeConfig — the same machinery the
// in-place reconcile uses — so the per-node sections ksail injects post-generation
// at create/scale (static hostname, registry mirrors, cert SANs) survive the
// reboot. Staging the raw regenerated talosConfigs.ControlPlane()/Worker() instead
// would silently revert them: e.g. dropping machine.network.hostname so a Hetzner
// node re-registers under a generated talos-xxxxx name once it reboots — the same
// class of bug fixed for the in-place path in detect_inplace.go (graftNodeHostname).
func (p *Provisioner) stageNodeConfigForReboot(
	ctx context.Context,
	node nodeWithRole,
	secretsSource talosconfig.Provider,
) (talosconfig.Provider, error) {
	return p.applyDesiredNodeConfig(
		ctx, node, secretsSource,
		machineapi.ApplyConfigurationRequest_STAGED, "Staging",
	)
}

// applyDesiredNodeConfig rebuilds a node's desired machine config (see
// fetchAndBuildDesiredNodeConfig) and applies it with the given mode, logging the
// step with actionLabel (e.g. "Staging", "Reconciling"). It is the shared core of
// the two per-node config-application paths: the rolling-reboot path STAGES the
// config (stageNodeConfigForReboot) and the pre-upgrade reconcile applies it
// NO_REBOOT (reconcileNodeConfigBeforeUpgrade). secretsSource supplies the cluster PKI and must be a
// control-plane config (see buildDesiredNodeConfig and #4963).
func (p *Provisioner) applyDesiredNodeConfig(
	ctx context.Context,
	node nodeWithRole,
	secretsSource talosconfig.Provider,
	mode machineapi.ApplyConfigurationRequest_Mode,
	actionLabel string,
) (talosconfig.Provider, error) {
	desired, err := p.fetchAndBuildDesiredNodeConfig(ctx, node, secretsSource)
	if err != nil {
		return nil, fmt.Errorf("build desired config: %w", err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    %s config on %s...\n", actionLabel, node.IP)

	err = p.applyConfigWithMode(ctx, node.IP, desired, mode)
	if err != nil {
		return nil, fmt.Errorf("apply config: %w", err)
	}

	return desired, nil
}

func (p *Provisioner) verifyStagedConfig(
	ctx context.Context,
	node nodeWithRole,
	staged talosconfig.Provider,
) error {
	if staged == nil {
		return nil
	}

	running, err := p.nodeConfigFetcher(ctx, node.IP)
	if err != nil {
		return fmt.Errorf("read running config after reboot: %w", err)
	}

	diff, err := machineConfigDiff(running, staged)
	if err != nil {
		return err
	}

	if diff != "" {
		return ErrTalosStagedConfigInactive
	}

	return nil
}

// fetchAndBuildDesiredNodeConfig fetches a node's running config and rebuilds the
// machine config KSail wants on it through buildDesiredConfigForNode, which preserves
// the per-node post-generation transforms (static hostname, registry mirrors, cert
// SANs) instead of reverting to the freshly regenerated base config. The caller
// decides how to apply the result: the rolling-reboot path STAGES it
// (stageNodeConfigForReboot), while the pre-upgrade reconcile applies it NO_REBOOT
// so the Talos installer validates the desired config (reconcileNodeConfigBeforeUpgrade,
// #5294). secretsSource supplies the cluster PKI and must be a control-plane config
// (see buildDesiredNodeConfig and #4963).
func (p *Provisioner) fetchAndBuildDesiredNodeConfig(
	ctx context.Context,
	node nodeWithRole,
	secretsSource talosconfig.Provider,
) (talosconfig.Provider, error) {
	running, err := p.nodeConfigFetcher(ctx, node.IP)
	if err != nil {
		return nil, fmt.Errorf("fetch running config: %w", err)
	}

	desired, err := p.buildDesiredConfigForNode(running, secretsSource, node)
	if err != nil {
		return nil, fmt.Errorf("build desired config: %w", err)
	}

	return desired, nil
}

// updateLatestNode applies mutate to a fresh copy of the named Node and writes it,
// retrying on a resourceVersion conflict. Kubelet status reports move a Node's
// resourceVersion continually, most of all right after a reboot, so a plain
// read-modify-write of KSail's image-upgrade markers can otherwise fail with 409.
// mutate reports whether a write is needed; returning false ends without writing.
func updateLatestNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	mutate func(node *corev1.Node) bool,
) error {
	retryErr := k8s.RetryOnConflict(retry.DefaultRetry, func() error {
		node, getErr := clientset.CoreV1().Nodes().Get(ctx, nodeName, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("get node %s: %w", nodeName, getErr)
		}

		updated := node.DeepCopy()
		if !mutate(updated) {
			return nil
		}

		_, updateErr := clientset.CoreV1().Nodes().Update(ctx, updated, metav1.UpdateOptions{})
		if updateErr != nil {
			return fmt.Errorf("update node %s: %w", nodeName, updateErr)
		}

		return nil
	})
	if retryErr != nil {
		return fmt.Errorf("conflict-retrying node write: %w", retryErr)
	}

	return nil
}
