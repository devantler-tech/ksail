package talosprovisioner

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

// maxStorageVolumesInMessage bounds how many volumes one message names.
const maxStorageVolumesInMessage = 5

// poolStorageState is what stands between a pool server and its deletion.
type poolStorageState struct {
	// needed are settled volumes with a copy on the server and too few healthy copies
	// on other ready servers. Waiting does not change this.
	needed []string
	// unsettled are volumes with a copy on the server, or attached to it, that miss a
	// copy or whose health is not known right now.
	unsettled []string
}

// poolServerNames says which node names stand for the server about to go, and which for
// servers this run already deleted. Kubernetes can keep showing a deleted server as Ready
// for a while, so copies recorded on one must never count.
type poolServerNames struct {
	outgoing []string
	recycled map[string]bool
}

// waitForPoolServerStorage returns nil only once deleting the server recorded under
// names.outgoing cannot cost a Longhorn volume a copy it needs. Deleting a server
// destroys its disks, unlike the reboot that the opt-in storageHealthTimeout gate
// protects, so this check is always on and treats anything it cannot read as unsafe.
//
// Only volumes with a copy on the server or attached to it matter: deleting it takes
// nothing from any other volume, and one that can never be healthy would otherwise block
// every update. Those that are rebuilding and failed reads are retried until timeout. One
// that needs this server's copy ends the wait at once, because only moving the copy
// can change that. Storage other than Longhorn is not checked.
func (p *Provisioner) waitForPoolServerStorage(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	names poolServerNames,
	timeout time.Duration,
) error {
	var (
		stopErr error
		lastErr error
		waiting bool
	)

	pollErr := readiness.PollForReadiness(ctx, timeout, func(ctx context.Context) (bool, error) {
		state, err := p.readPoolStorageState(ctx, clientset, storage, names)

		switch {
		case err != nil:
			lastErr = err
		case len(state.needed) > 0:
			stopErr = fmt.Errorf(
				"%w: %s",
				ErrPoolServerHoldsStorage,
				summarizeVolumes(state.needed),
			)

			return false, stopErr
		case len(state.unsettled) > 0:
			lastErr = fmt.Errorf("%w: %s",
				errVolumesMissCopies, summarizeVolumes(state.unsettled))
		default:
			return true, nil
		}

		if !waiting {
			_, _ = fmt.Fprintf(p.logWriter, "    Waiting for storage: %v\n", lastErr)
			waiting = true
		}

		return false, nil
	})

	switch {
	case pollErr == nil:
		return nil
	case stopErr != nil:
		return stopErr
	case lastErr != nil:
		return fmt.Errorf("%w within %s: %w", ErrPoolServerStorageUnconfirmed, timeout, lastErr)
	default:
		return fmt.Errorf("%w: %w", ErrPoolServerStorageUnconfirmed, pollErr)
	}
}

// readPoolStorageState reads every Longhorn volume and copy once. It reports no
// obstacles for a cluster without Longhorn.
func (p *Provisioner) readPoolStorageState(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	names poolServerNames,
) (poolStorageState, error) {
	volumes, err := storage.Resource(longhornVolumeGVR()).List(ctx, metav1.ListOptions{})
	if apierrors.IsNotFound(err) {
		detected, detectErr := p.longhornDetected(ctx, clientset)
		if detectErr != nil {
			return poolStorageState{}, detectErr
		}

		if !detected {
			return poolStorageState{}, nil
		}
	}

	if err != nil {
		return poolStorageState{}, fmt.Errorf("list longhorn volumes: %w", err)
	}

	replicas, err := storage.Resource(
		longhornVolumeGVR().GroupVersion().WithResource("replicas"),
	).List(ctx, metav1.ListOptions{})
	if err != nil {
		return poolStorageState{}, fmt.Errorf("list longhorn replicas: %w", err)
	}

	readyNodes, err := readyNodeNames(ctx, clientset)
	if err != nil {
		return poolStorageState{}, err
	}

	held, elsewhere, err := countVolumeCopies(replicas.Items, names, readyNodes)
	if err != nil {
		return poolStorageState{}, err
	}

	return classifyVolumes(volumes.Items, names, held, elsewhere)
}

// readyNodeNames returns the names of the Kubernetes nodes that are Ready. Longhorn
// can keep listing a stopped copy as healthy after its server is gone, so a copy
// counts only on a server that is present and Ready.
func readyNodeNames(ctx context.Context, clientset kubernetes.Interface) (map[string]bool, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}

	ready := make(map[string]bool, len(nodes.Items))

	for i := range nodes.Items {
		for _, condition := range nodes.Items[i].Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready[nodes.Items[i].Name] = true
			}
		}
	}

	return ready, nil
}

// countVolumeCopies reports, by "<namespace>/<volume>", which volumes have a copy in
// any condition on the outgoing server, and on how many other ready servers each has a
// healthy one. A failed copy here still counts as held: it can be the one to recover
// from. Two copies on one other server count once, as they would be lost together.
func countVolumeCopies(
	replicas []unstructured.Unstructured,
	names poolServerNames,
	readyNodes map[string]bool,
) (map[string]bool, map[string]map[string]bool, error) {
	held := map[string]bool{}
	elsewhere := map[string]map[string]bool{}

	for i := range replicas {
		replica := &replicas[i]

		volume, _, err := unstructured.NestedString(replica.Object, "spec", "volumeName")
		if err != nil {
			return nil, nil, fmt.Errorf("read longhorn replica volume: %w", err)
		}

		node, _, err := unstructured.NestedString(replica.Object, "spec", "nodeID")
		if err != nil {
			return nil, nil, fmt.Errorf("read longhorn replica node: %w", err)
		}

		key := replica.GetNamespace() + "/" + volume

		switch {
		case slices.Contains(names.outgoing, node):
			held[key] = true
		case readyNodes[node] && !names.recycled[node] && longhornCopyHealthy(replica):
			if elsewhere[key] == nil {
				elsewhere[key] = map[string]bool{}
			}

			elsewhere[key][node] = true
		}
	}

	return held, elsewhere, nil
}

// longhornCopyHealthy mirrors Longhorn's own IsAvailableHealthyReplica, and also
// requires the copy to be the active one, as an engine upgrade keeps inactive twins.
func longhornCopyHealthy(replica *unstructured.Unstructured) bool {
	active, _, _ := unstructured.NestedBool(replica.Object, "spec", "active")
	healthyAt, _, _ := unstructured.NestedString(replica.Object, "spec", "healthyAt")
	failedAt, _, _ := unstructured.NestedString(replica.Object, "spec", "failedAt")

	return active && healthyAt != "" && failedAt == "" && replica.GetDeletionTimestamp() == nil
}

// classifyVolumes sorts every volume that forbids the deletion into its reason. A copy
// of a volume that is not listed is unsettled: the two reads may straddle a change.
func classifyVolumes(
	volumes []unstructured.Unstructured,
	names poolServerNames,
	held map[string]bool,
	elsewhere map[string]map[string]bool,
) (poolStorageState, error) {
	state := poolStorageState{}
	known := make(map[string]bool, len(volumes))

	for i := range volumes {
		volume := &volumes[i]
		key := volume.GetNamespace() + "/" + volume.GetName()
		known[key] = true

		attachedTo, wanted, err := longhornVolumeNeeds(volume)
		if err != nil {
			return poolStorageState{}, err
		}

		if !held[key] && !slices.Contains(names.outgoing, attachedTo) {
			continue
		}

		switch {
		case !longhornVolumeSettled(volume):
			state.unsettled = append(state.unsettled, key)
		case held[key] && int64(len(elsewhere[key])) < wanted:
			state.needed = append(state.needed, key)
		}
	}

	for key := range held {
		if !known[key] {
			state.unsettled = append(state.unsettled, key)
		}
	}

	slices.Sort(state.needed)
	slices.Sort(state.unsettled)

	return state, nil
}

// longhornVolumeNeeds returns the node a volume is attached to, or "", and how many
// copies it wants.
func longhornVolumeNeeds(volume *unstructured.Unstructured) (string, int64, error) {
	attachedTo, _, err := unstructured.NestedString(volume.Object, "status", "currentNodeID")
	if err != nil {
		return "", 0, fmt.Errorf("read longhorn volume node: %w", err)
	}

	wanted, found, err := unstructured.NestedInt64(volume.Object, "spec", "numberOfReplicas")
	if err != nil || !found || wanted < 1 {
		return "", 0, fmt.Errorf("%w: %s", errVolumeCopiesUnknown, volume.GetName())
	}

	return attachedTo, wanted, nil
}

// longhornVolumeSettled reports whether a volume is attached with every copy, or
// detached. Longhorn does not judge a detached volume, so its copies are counted.
func longhornVolumeSettled(volume *unstructured.Unstructured) bool {
	attachment, _, _ := unstructured.NestedString(volume.Object, "status", "state")
	robustness, _, _ := unstructured.NestedString(volume.Object, "status", "robustness")

	if strings.EqualFold(robustness, "healthy") {
		return true
	}

	return attachment == "detached" && !isUnhealthyRobustness(robustness)
}

// summarizeVolumes joins volume names, naming at most maxStorageVolumesInMessage.
func summarizeVolumes(volumes []string) string {
	if len(volumes) <= maxStorageVolumesInMessage {
		return strings.Join(volumes, ", ")
	}

	return fmt.Sprintf("%s and %d more",
		strings.Join(volumes[:maxStorageVolumesInMessage], ", "),
		len(volumes)-maxStorageVolumesInMessage)
}
