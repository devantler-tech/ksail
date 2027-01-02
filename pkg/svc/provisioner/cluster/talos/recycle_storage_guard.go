package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s/readiness"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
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
	// copy, whose health is not known right now, or whose copy is being moved away.
	unsettled []string
	diskIDs   map[string]bool
}

// poolServerNames identifies the cluster inventory, the outgoing server and the copies to exclude.
// A pool recycle excludes deleted node names. A rolling replacement excludes deleted disks because
// the replacement server takes over the node name.
type poolServerNames struct {
	provider     *hetzner.Provider
	clusterName  string
	outgoing     []string
	recycled     map[string]bool
	retiredDisks map[string]bool
}

// volumeCopies says, by "<namespace>/<volume>", where the copies of each volume are.
type volumeCopies struct {
	// held are volumes with a copy in any condition on the outgoing server. A failed copy
	// still counts: it can be the one to recover from.
	held map[string]bool
	// leaving are held volumes whose copy Longhorn is already moving off that server.
	leaving map[string]bool
	// elsewhere are the other servers with a healthy copy. Two copies on one server count
	// once, as they would be lost together.
	elsewhere map[string]map[string]bool
	// healthy counts the healthy copies behind elsewhere, two on one server as two.
	healthy map[string]int64
	diskIDs map[string]bool
}

// waitForPoolServerStorage returns the outgoing Longhorn disks once deleting the server
// recorded under names.outgoing cannot cost a volume a copy it needs. Deleting a server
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
) (map[string]bool, error) {
	var (
		stopErr error
		lastErr error
		waiting bool
		diskIDs map[string]bool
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
			diskIDs = state.diskIDs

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
		return diskIDs, nil
	case stopErr != nil:
		return nil, stopErr
	case lastErr != nil:
		return nil, fmt.Errorf(
			"%w within %s: %w",
			ErrPoolServerStorageUnconfirmed,
			timeout,
			lastErr,
		)
	default:
		return nil, fmt.Errorf("%w: %w", ErrPoolServerStorageUnconfirmed, pollErr)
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
	volumes, err := p.listLonghornVolumes(ctx, clientset, storage)
	switch {
	case errors.Is(err, errLonghornAbsent):
		return poolStorageState{}, nil
	case err != nil:
		return poolStorageState{}, err
	}

	replicas, err := storage.Resource(
		longhornVolumeGVR().GroupVersion().WithResource("replicas"),
	).List(ctx, metav1.ListOptions{})
	if err != nil {
		return poolStorageState{}, fmt.Errorf("list longhorn replicas: %w", err)
	}

	readyNodes, err := readyStorageNodeNames(ctx, clientset, names, len(replicas.Items) > 0)
	if err != nil {
		return poolStorageState{}, err
	}

	longhornNodes, err := storage.Resource(
		longhornVolumeGVR().GroupVersion().WithResource("nodes"),
	).List(ctx, metav1.ListOptions{})
	if err != nil {
		return poolStorageState{}, fmt.Errorf("list longhorn nodes: %w", err)
	}

	copies, err := countVolumeCopies(
		replicas.Items, names, readyDisks(longhornNodes.Items, readyNodes),
	)
	if err != nil {
		return poolStorageState{}, err
	}

	state, err := classifyVolumes(volumes.Items, names, copies)
	if err != nil {
		return poolStorageState{}, err
	}

	if names.retiredDisks != nil {
		state.diskIDs = outgoingDiskIDs(longhornNodes.Items, names.outgoing)
		maps.Copy(state.diskIDs, copies.diskIDs)
	}

	return state, nil
}

// longhornServerNames returns the names of all servers Longhorn has a record of, also those
// that are gone. It returns none for a cluster without Longhorn.
func (p *Provisioner) longhornServerNames(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
) ([]string, error) {
	_, err := p.listLonghornVolumes(ctx, clientset, storage)
	switch {
	case errors.Is(err, errLonghornAbsent):
		return nil, nil
	case err != nil:
		return nil, err
	}

	nodes, err := storage.Resource(
		longhornVolumeGVR().GroupVersion().WithResource("nodes"),
	).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list longhorn nodes: %w", err)
	}

	names := make([]string, len(nodes.Items))
	for i := range nodes.Items {
		names[i] = nodes.Items[i].GetName()
	}

	return names, nil
}

// listLonghornVolumes reports errLonghornAbsent when Longhorn is not installed.
func (p *Provisioner) listLonghornVolumes(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
) (*unstructured.UnstructuredList, error) {
	volumes, err := storage.Resource(longhornVolumeGVR()).List(ctx, metav1.ListOptions{})

	switch {
	case apierrors.IsNotFound(err):
		detected, detectErr := p.longhornDetected(ctx, clientset)
		if detectErr != nil {
			return nil, detectErr
		}

		if !detected {
			return nil, errLonghornAbsent
		}

		return nil, fmt.Errorf("%w: %w", errLonghornTypesMissing, err)
	case err != nil:
		return nil, fmt.Errorf("list longhorn volumes: %w", err)
	default:
		return volumes, nil
	}
}

// outgoingDiskIDs records disks even when their node or disk is not Ready.
func outgoingDiskIDs(nodes []unstructured.Unstructured, outgoing []string) map[string]bool {
	disks := map[string]bool{}

	for i := range nodes {
		node := &nodes[i]
		if !slices.Contains(outgoing, node.GetName()) {
			continue
		}

		status, _, _ := unstructured.NestedMap(node.Object, "status", "diskStatus")
		for _, entry := range status {
			disk, _ := entry.(map[string]any)
			diskID, _, _ := unstructured.NestedString(disk, "diskUUID")

			if diskID != "" {
				disks[diskID] = true
			}
		}
	}

	return disks
}

// readyStorageNodeNames corroborates Ready nodes against the current cluster network.
// Kubernetes and Longhorn can still report a deleted server as healthy after an interrupted update.
func readyStorageNodeNames(
	ctx context.Context,
	clientset kubernetes.Interface,
	names poolServerNames,
	hasReplicas bool,
) (map[string]bool, error) {
	if !hasReplicas {
		return readyNodeNames(ctx, clientset, nil)
	}

	serverIDs, err := names.provider.ClusterNetworkServerIDs(ctx, names.clusterName)
	if err != nil {
		return nil, fmt.Errorf("verify storage server inventory: %w", err)
	}

	providerIDs := make(map[string]bool, len(serverIDs))
	for _, id := range serverIDs {
		providerIDs[hetznerProviderIDPrefix+strconv.FormatInt(id, 10)] = true
	}

	return readyNodeNames(ctx, clientset, func(node *corev1.Node) bool {
		return providerIDs[node.Spec.ProviderID]
	})
}

// readyNodeNames returns the Ready Kubernetes nodes matching include, or all Ready nodes if it is nil.
func readyNodeNames(
	ctx context.Context,
	clientset kubernetes.Interface,
	include func(*corev1.Node) bool,
) (map[string]bool, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}

	ready := make(map[string]bool, len(nodes.Items))

	for i := range nodes.Items {
		node := &nodes.Items[i]
		if include != nil && !include(node) {
			continue
		}

		for _, condition := range node.Status.Conditions {
			if condition.Type == corev1.NodeReady && condition.Status == corev1.ConditionTrue {
				ready[node.Name] = true
			}
		}
	}

	return ready, nil
}

// readyDisks returns, per server, the IDs of the disks Longhorn finds working there right
// now. A replacement server takes over the old name with an empty disk, and Longhorn can
// keep listing a stopped copy as healthy, so only the disk's own ID proves that a copy is
// still there. The disks of a server without a running Longhorn may be out of date.
func readyDisks(
	longhornNodes []unstructured.Unstructured,
	readyNodes map[string]bool,
) map[string]map[string]bool {
	disks := make(map[string]map[string]bool, len(longhornNodes))

	for i := range longhornNodes {
		node := &longhornNodes[i]

		status, _, _ := unstructured.NestedMap(node.Object, "status")
		if !readyNodes[node.GetName()] || !longhornReady(status) {
			continue
		}

		ready := map[string]bool{}
		all, _, _ := unstructured.NestedMap(status, "diskStatus")

		for _, entry := range all {
			disk, _ := entry.(map[string]any)

			diskID, _, _ := unstructured.NestedString(disk, "diskUUID")
			if diskID != "" && longhornReady(disk) {
				ready[diskID] = true
			}
		}

		disks[node.GetName()] = ready
	}

	return disks
}

// longhornReady reports whether the conditions in a Longhorn node or disk status say Ready.
func longhornReady(status map[string]any) bool {
	conditions, _, _ := unstructured.NestedSlice(status, "conditions")

	return slices.ContainsFunc(conditions, func(entry any) bool {
		condition, _ := entry.(map[string]any)

		return condition["type"] == "Ready" && condition["status"] == "True"
	})
}

// countVolumeCopies sorts all copies into those on the outgoing server and the healthy
// ones on a working disk of another server that this run has not deleted.
func countVolumeCopies(
	replicas []unstructured.Unstructured,
	names poolServerNames,
	disks map[string]map[string]bool,
) (volumeCopies, error) {
	copies := volumeCopies{
		held:      map[string]bool{},
		leaving:   map[string]bool{},
		elsewhere: map[string]map[string]bool{},
		healthy:   map[string]int64{},
		diskIDs:   map[string]bool{},
	}

	for i := range replicas {
		replica := &replicas[i]

		volume, _, err := unstructured.NestedString(replica.Object, "spec", "volumeName")
		if err != nil {
			return volumeCopies{}, fmt.Errorf("read longhorn replica volume: %w", err)
		}

		node, _, err := unstructured.NestedString(replica.Object, "spec", "nodeID")
		if err != nil {
			return volumeCopies{}, fmt.Errorf("read longhorn replica node: %w", err)
		}

		diskID, _, _ := unstructured.NestedString(replica.Object, "spec", "diskID")
		key := replica.GetNamespace() + "/" + volume

		switch {
		case slices.Contains(names.outgoing, node):
			copies.recordOutgoingReplica(key, diskID, replica)
		case disks[node][diskID] && !names.recycled[node] &&
			!names.retiredDisks[diskID] && longhornCopyHealthy(replica):
			if copies.elsewhere[key] == nil {
				copies.elsewhere[key] = map[string]bool{}
			}

			copies.elsewhere[key][node] = true
			copies.healthy[key]++
		}
	}

	return copies, nil
}

func (copies volumeCopies) recordOutgoingReplica(
	key, diskID string,
	replica *unstructured.Unstructured,
) {
	copies.held[key] = true
	if diskID != "" {
		copies.diskIDs[diskID] = true
	}

	moving, _, _ := unstructured.NestedBool(replica.Object, "spec", "evictionRequested")
	if moving {
		copies.leaving[key] = true
	}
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
	copies volumeCopies,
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

		if !copies.held[key] && !slices.Contains(names.outgoing, attachedTo) {
			continue
		}

		short := copies.held[key] && int64(len(copies.elsewhere[key])) < wanted
		// The deletion takes no copy of a volume that is only attached here. It still has to
		// be whole, and Longhorn can say healthy for a while after a copy's server failed.
		missing := !copies.held[key] && copies.healthy[key] < wanted

		switch {
		case !longhornVolumeSettled(volume), missing, short && copies.leaving[key]:
			state.unsettled = append(state.unsettled, key)
		case short:
			state.needed = append(state.needed, key)
		}
	}

	state.unsettled = append(state.unsettled, unlistedVolumes(copies.held, known)...)

	slices.Sort(state.needed)
	slices.Sort(state.unsettled)

	return state, nil
}

// unlistedVolumes returns the held volumes that are not among the known ones.
func unlistedVolumes(held, known map[string]bool) []string {
	var unlisted []string

	for key := range held {
		if !known[key] {
			unlisted = append(unlisted, key)
		}
	}

	return unlisted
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
