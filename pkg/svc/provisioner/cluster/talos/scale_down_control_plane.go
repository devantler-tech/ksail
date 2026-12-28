package talosprovisioner

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/gofrs/flock"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	minimumRemovalSurvivors  = 3
	removalRecordPermissions = 0o600
	removalReadTimeout       = 45 * time.Second
	removalSnapshotTimeout   = 3 * time.Minute
)

type controlPlaneRemovalState struct {
	target  replacementTarget
	servers []*hcloud.Server
	nodes   []corev1.Node
	quorum  etcdQuorumObservation
}

func (p *Provisioner) removeHetznerControlPlanes(
	ctx context.Context, cloud *hetzner.Provider, existing []*hcloud.Server,
	clusterName string, count int, result *clusterupdate.UpdateResult,
) error {
	if count <= 0 {
		return nil
	}

	if len(existing)-count < minimumRemovalSurvivors {
		return fmt.Errorf(
			"%w: automated removal must retain at least three control planes",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	err := proveDurableRecoveryPlatform(runtime.GOOS)
	if err != nil {
		return err
	}

	kubePath, kubeContext, err := p.resolveKubeconfig(clusterName)
	if err != nil {
		return err
	}

	parent := filepath.Dir(kubePath)

	lock, err := acquireControlPlaneRemovalLock(ctx, parent, clusterName)
	if err != nil {
		return err
	}
	defer lock.Close() //nolint:errcheck // The lock is also released when the process exits.

	err = proveNoRemovalRecord(parent, clusterName)
	if err != nil {
		return err
	}

	targets, floating, err := readRemovalSelection(ctx, cloud, existing, clusterName, count)
	if err != nil {
		return err
	}

	clientset, route, err := createRemovalClient(kubePath, kubeContext, existing, targets, floating)
	if err != nil {
		return err
	}

	removal := &controlPlaneRemoval{
		provisioner:    p,
		cloud:          cloud,
		clientset:      clientset,
		apiRoute:       route,
		clusterName:    clusterName,
		floating:       floating,
		recoveryParent: parent,
	}

	return removal.runSelected(ctx, existing, targets, result)
}

// The lock and every recovery record use the same canonical directory. The lock
// file is never unlinked: the OS releases its ownership, while a durable active
// record still blocks a later attempt after an uncertain removal.
func acquireControlPlaneRemovalLock(
	ctx context.Context,
	parent, clusterName string,
) (*flock.Flock, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("start control-plane removal: %w", err)
	}

	if len(validation.IsDNS1123Subdomain(clusterName)) > 0 {
		return nil, fmt.Errorf(
			"%w: invalid cluster name for removal lock",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	path := filepath.Join(parent, ".ksail-cp-removal-"+clusterName+".lock")
	lock := flock.New(path, flock.SetPermissions(removalRecordPermissions))
	locked, err := lock.TryLock()
	if err != nil {
		return nil, fmt.Errorf("acquire control-plane removal lock: %w", err)
	}

	if !locked {
		return nil, fmt.Errorf(
			"%w: a removal already in progress for this cluster",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return lock, nil
}

func createRemovalClient(
	kubePath, kubeContext string, servers, targets []*hcloud.Server, floating *hcloud.FloatingIP,
) (kubernetes.Interface, string, error) {
	config, err := k8s.BuildRESTConfig(kubePath, kubeContext)
	if err != nil {
		return nil, "", fmt.Errorf("load removal kubeconfig: %w", err)
	}

	err = proveRetainedRemovalRoute(config.Host, servers, targets, floating)
	if err != nil {
		return nil, "", err
	}

	clientset, err := kubernetes.NewForConfig(config)
	if err != nil {
		return nil, "", fmt.Errorf("create removal Kubernetes client: %w", err)
	}

	return clientset, config.Host, nil
}

func readRemovalSelection(
	ctx context.Context,
	cloud *hetzner.Provider,
	existing []*hcloud.Server,
	clusterName string,
	count int,
) ([]*hcloud.Server, *hcloud.FloatingIP, error) {
	// The removal lock is already held, so an unanswered request must not wait forever.
	ctx, cancel := context.WithTimeout(ctx, removalPassTimeout)
	defer cancel()

	floating, err := cloud.GetOwnedFloatingIP(ctx, clusterName)
	if err != nil {
		return nil, nil, fmt.Errorf("read assigned removal endpoint: %w", err)
	}

	if floating == nil {
		return nil, nil, fmt.Errorf(
			"%w: an assigned owned floating endpoint is required for automated control-plane removal",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	targets, err := controlPlaneScaleDownTargets(existing, floating, clusterName, count)
	if err != nil {
		return nil, nil, err
	}

	return targets, floating, nil
}

func (p *Provisioner) readControlPlaneRemoval(
	ctx context.Context, cloud *hetzner.Provider, clientset kubernetes.Interface,
	expected []*hcloud.Server, floating *hcloud.FloatingIP, clusterName, targetName string,
) (controlPlaneRemovalState, error) {
	current, err := p.listHetznerNodesByRole(ctx, cloud, clusterName, RoleControlPlane)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	err = sameRemovalInventory(expected, current)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	err = checkRemovalEndpoint(ctx, cloud, clusterName, floating)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	nodes, err := p.readScaleDownNodes(ctx, clientset, current)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	survivors := slices.DeleteFunc(slices.Clone(current), func(server *hcloud.Server) bool {
		return server.Name == targetName
	})

	quorum, err := p.observeRemovalQuorum(ctx, survivors)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	target, err := resolveReplacementTarget(replacementObservation{
		ClusterName: clusterName,
		NodeName:    targetName,
		Servers:     current,
		Nodes:       nodes,
		EtcdMembers: quorum.Views[0].Members,
	})
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	state := controlPlaneRemovalState{
		target:  target,
		servers: current,
		nodes:   nodes,
		quorum:  quorum,
	}

	err = p.proveRemovalState(ctx, clientset, state, floating.IP.String())
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	return state, nil
}

// A legacy control plane may still name every peer. Removing one of those names
// can restart the API on the floating IP owner. Refuse before cordon and recheck
// before leave. Never keep a withdrawn address to make the comparison pass.
func (p *Provisioner) proveRemovalEndpointNames(
	ctx context.Context, servers []*hcloud.Server, targetID int64, endpoint string,
) error {
	if !p.floatingIPEnabled() {
		return nil
	}

	index := slices.IndexFunc(servers, func(s *hcloud.Server) bool { return s.ID == targetID })
	if index < 0 || p.talosConfigs == nil || p.nodeConfigFetcher == nil {
		return fmt.Errorf(
			"%w: cannot establish survivor certificate names",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	for _, server := range servers {
		if server.ID == targetID {
			continue
		}

		survivorIP, err := hetznerNodeTalosAddress(server)
		if err != nil {
			return fmt.Errorf(
				"%w: unresolved survivor address: %w", ErrControlPlaneScaleDownUnsafe, err,
			)
		}

		err = p.proveSurvivorNames(ctx, survivorIP, endpoint, servers[index])
		if err != nil {
			return err
		}
	}

	return nil
}

func hasSurvivorEndpoint(cfg talosconfig.Provider, endpoint string) bool {
	return hasHetznerFloatingIPConfig(cfg, endpoint) && cfg.RawV1Alpha1() != nil &&
		cfg.RawV1Alpha1().MachineConfig != nil
}

func (p *Provisioner) proveSurvivorNames(
	ctx context.Context, nodeIP, endpoint string, target *hcloud.Server,
) error {
	running, err := p.nodeConfigFetcher(ctx, nodeIP)
	if err != nil {
		return fmt.Errorf(
			"%w: cannot read survivor configuration: %w", ErrControlPlaneScaleDownUnsafe, err,
		)
	}

	if !hasSurvivorEndpoint(running, endpoint) {
		return fmt.Errorf("%w: cannot verify survivor endpoint", ErrControlPlaneScaleDownUnsafe)
	}

	desired, err := p.talosConfigs.HetznerControlPlane(nodeIP)
	if err != nil {
		return fmt.Errorf(
			"%w: cannot render survivor configuration: %w", ErrControlPlaneScaleDownUnsafe, err,
		)
	}

	if !hasSurvivorEndpoint(desired, endpoint) {
		return fmt.Errorf("%w: cannot render survivor endpoint", ErrControlPlaneScaleDownUnsafe)
	}

	namesTarget := func(name string) bool {
		address := net.ParseIP(name)

		return address != nil && hasRemovalRouteAddress(target, address)
	}
	api := runningAPIServerCertSANs(running)
	machine := running.RawV1Alpha1().MachineConfig.MachineCertSANs

	if slices.ContainsFunc(api, namesTarget) || slices.ContainsFunc(machine, namesTarget) ||
		!slices.Equal(api, runningAPIServerCertSANs(desired)) ||
		!slices.Equal(machine, desired.RawV1Alpha1().MachineConfig.MachineCertSANs) {
		return fmt.Errorf(
			"%w: reconcile survivor certificate names separately before removing a control plane",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return nil
}

func (p *Provisioner) proveRemovalState(
	ctx context.Context,
	clientset kubernetes.Interface,
	state controlPlaneRemovalState,
	endpoint string,
) error {
	err := p.proveRemovalEndpointNames(ctx, state.servers, state.target.ServerID, endpoint)
	if err != nil {
		return err
	}

	err = proveInitialRemovalMembership(state.servers, state.target, state.quorum)
	if err != nil {
		return err
	}

	err = p.proveRemovalWorkloads(ctx, clientset, state.target, state.nodes)
	if err != nil {
		return err
	}

	// Checked last: leadership is the one refusal KSail resolves itself, and only for a
	// target that is otherwise ready to be removed.
	if state.quorum.Views[0].Status.GetLeader() == state.target.EtcdMemberID {
		return fmt.Errorf("%w: %w", ErrControlPlaneScaleDownUnsafe, errRemovalTargetLeads)
	}

	return nil
}

func proveInitialRemovalMembership(
	servers []*hcloud.Server,
	target replacementTarget,
	quorum etcdQuorumObservation,
) error {
	// Storage, delete protection and floating endpoints are target-only properties: they are
	// read fresh on every observation, including the one before each leave RPC, and again
	// before provider deletion.
	err := proveRemovableTarget(serverFromRemoval(servers, target.ServerID))
	if err != nil {
		return err
	}

	err = proveSurvivingQuorum(target, quorum)
	if err != nil {
		return err
	}

	err = proveRemovalMembership(servers, quorum)
	if err != nil {
		return err
	}

	return nil
}

// sameRemovalServer compares the identity of one control-plane server. Storage and delete
// protection are deliberately not identity: on a retained server they never block removal,
// and on the target proveRemovableTarget rechecks them before the leave and before deletion.
func sameRemovalServer(planned, observed *hcloud.Server) bool {
	return planned.ID == observed.ID && planned.Name == observed.Name &&
		planned.Created.Equal(observed.Created) &&
		planned.Labels[hetzner.LabelOwned] == observed.Labels[hetzner.LabelOwned] &&
		planned.Labels[hetzner.LabelClusterName] == observed.Labels[hetzner.LabelClusterName] &&
		planned.Labels[hetzner.LabelNodeType] == observed.Labels[hetzner.LabelNodeType]
}

func sameRemovalInventory(expected, current []*hcloud.Server) error {
	if len(expected) != len(current) {
		return fmt.Errorf("%w: control-plane inventory changed", ErrControlPlaneScaleDownUnsafe)
	}

	for _, planned := range expected {
		matches := 0

		for _, observed := range current {
			if sameRemovalServer(planned, observed) {
				matches++
			}
		}

		if matches != 1 {
			return fmt.Errorf("%w: control-plane identity changed", ErrControlPlaneScaleDownUnsafe)
		}
	}

	return nil
}

func checkRemovalEndpoint(
	ctx context.Context,
	cloud *hetzner.Provider,
	clusterName string,
	planned *hcloud.FloatingIP,
) error {
	current, err := cloud.GetOwnedFloatingIP(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("rebind assigned removal endpoint: %w", err)
	}

	err = validateRemovalEndpoint(planned, clusterName)
	if err != nil {
		return err
	}

	err = validateRemovalEndpoint(current, clusterName)
	if err != nil {
		return err
	}

	if planned.ID != current.ID || planned.IP.String() != current.IP.String() ||
		planned.Server.ID != current.Server.ID {
		return fmt.Errorf("%w: assigned API endpoint changed", ErrControlPlaneScaleDownUnsafe)
	}

	return nil
}

func (p *Provisioner) openRemovalObservation(
	ctx context.Context,
	address string,
) (etcdObservationClient, error) {
	client, err := p.openEtcdMembershipClient(ctx, address)
	if err != nil {
		return nil, err
	}

	reader, ok := client.(etcdObservationClient)
	if !ok {
		_ = client.Close()

		return nil, fmt.Errorf(
			"%w: client cannot observe etcd health",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return reader, nil
}

func (p *Provisioner) observeRemovalQuorum(
	ctx context.Context,
	servers []*hcloud.Server,
) (etcdQuorumObservation, error) {
	addresses := make([]string, 0, len(servers))
	for _, server := range servers {
		address, err := p.hetznerNodeAddress(server)
		if err != nil {
			return etcdQuorumObservation{}, err
		}

		addresses = append(addresses, address)
	}

	var quorum etcdQuorumObservation

	err := p.settleRemoval(ctx, p.removalTiming.catchUp, func(ctx context.Context) error {
		var err error

		quorum, err = observeEtcdQuorum(ctx, p.openRemovalObservation, addresses)
		if err != nil {
			return err
		}

		return removalViewsCaughtUp(quorum)
	})

	return quorum, err
}

func proveRemovalMembership(servers []*hcloud.Server, quorum etcdQuorumObservation) error {
	if len(quorum.Views) == 0 {
		return fmt.Errorf("%w: no etcd observations", ErrControlPlaneScaleDownUnsafe)
	}

	ids, err := consistentMembership(quorum.Views)
	if err != nil {
		return err
	}

	bound := make([]uint64, 0, len(servers))
	for _, server := range servers {
		memberID, bindErr := etcdMemberForTarget(
			quorum.Views[0].Members,
			replacementTarget{ServerName: server.Name, Role: hetzner.NodeTypeControlPlane},
		)
		if bindErr != nil {
			return bindErr
		}

		bound = append(bound, memberID)
	}

	slices.Sort(bound)

	if !slices.Equal(bound, ids) {
		return fmt.Errorf(
			"%w: provider and etcd inventories differ",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	_, err = healthySurvivors(quorum.Views, ids, 0)
	if err != nil {
		return err
	}

	err = noActiveAlarms(quorum.Alarms)
	if err != nil {
		return err
	}

	return removalViewsCaughtUp(quorum)
}

type controlPlaneRemoval struct {
	provisioner     *Provisioner
	cloud           *hetzner.Provider
	clientset       kubernetes.Interface
	apiRoute        string
	clusterName     string
	state           controlPlaneRemovalState
	floating        *hcloud.FloatingIP
	recoveryParent  string
	cordonMark      string
	cordonUncertain bool
	recordPublished bool
	leaveInvoked    bool
}

func (removal *controlPlaneRemoval) runSelected(
	ctx context.Context,
	existing, targets []*hcloud.Server,
	result *clusterupdate.UpdateResult,
) error {
	slices.Reverse(targets)

	expected := slices.Clone(existing)
	for _, server := range targets {
		state, err := removal.readTarget(ctx, expected, server)
		if err != nil {
			return err
		}

		selected := *removal
		selected.state = state

		err = selected.run(ctx)
		if err != nil {
			return err
		}

		expected = slices.DeleteFunc(
			expected,
			func(current *hcloud.Server) bool { return current.ID == server.ID },
		)

		recordAppliedChange(result, RoleControlPlane, server.Name, "removed")
	}

	return nil
}

func (removal *controlPlaneRemoval) run(ctx context.Context) (result error) {
	defer func() {
		if result != nil && !removal.leaveInvoked {
			result = errors.Join(result, removal.abortBeforeLeave(ctx))
		}
	}()

	state := removal.state

	err := removal.prepare(ctx)
	if err != nil {
		return err
	}

	err = removal.changeMembership(ctx)
	if err != nil {
		return err
	}

	survivors := slices.DeleteFunc(
		slices.Clone(state.servers),
		func(server *hcloud.Server) bool { return server.ID == state.target.ServerID },
	)

	err = removal.proveAfterMembership(ctx, survivors)
	if err != nil {
		return err
	}

	err = removal.deleteProvider(ctx, survivors)
	if err != nil {
		return err
	}

	err = removal.deleteNative(ctx)
	if err != nil {
		return err
	}

	return removal.finish(ctx, survivors)
}

func (removal *controlPlaneRemoval) changeMembership(ctx context.Context) error {
	state := removal.state

	address, err := removal.provisioner.hetznerNodeAddress(
		serverFromRemoval(state.servers, state.target.ServerID),
	)
	if err != nil {
		return err
	}

	return removal.leave(ctx, address)
}

func (removal *controlPlaneRemoval) prepare(ctx context.Context) error {
	parent := removal.recoveryParent
	recordName := removalRecordName(removal.clusterName, removal.state.target.ServerID)

	artifact, err := removal.provisioner.captureRemovalSnapshot(ctx, removal.state, parent)
	if err != nil {
		return err
	}

	// A scheduling PATCH may take effect even if its response is lost. Persist the
	// attempt first so an uncertain cordon still has a durable recovery record.
	err = writeRemovalRecord(parent, recordName, removal.state.target, artifact)
	if err != nil {
		return err
	}

	removal.recordPublished = true
	removal.cordonMark, err = removal.cordon(ctx)

	return err
}

// An exact pre-leave failure can undo our own cordon. If that undo or record
// publication is uncertain, preserve the active recovery record for review.
func (removal *controlPlaneRemoval) abortBeforeLeave(ctx context.Context) error {
	if removal.cordonUncertain {
		return fmt.Errorf("%w: cordon outcome for Node %s needs recovery review",
			ErrControlPlaneScaleDownUnsafe, removal.state.target.ServerName)
	}

	if removal.cordonMark != "" {
		err := removal.uncordon(context.WithoutCancel(ctx))
		if err != nil {
			return fmt.Errorf("restore scheduling after pre-membership failure: %w", err)
		}
	}

	if !removal.recordPublished {
		return nil
	}

	parent := removal.recoveryParent
	targetID := removal.state.target.ServerID
	archive := fmt.Sprintf(
		".ksail-cp-aborted-%s@%d-%s.json",
		removal.clusterName,
		targetID,
		rand.Text(),
	)

	err := os.Rename(
		filepath.Join(parent, removalRecordName(removal.clusterName, targetID)),
		filepath.Join(parent, archive),
	)
	if err != nil {
		return fmt.Errorf("archive removal stopped before membership change: %w", err)
	}

	return syncRemovalDirectory(parent)
}

// removalRecordName names the attempt record of one server. Cluster names are DNS labels,
// so the "@" separator cannot occur in them and one cluster's records never match another's.
func removalRecordName(clusterName string, serverID int64) string {
	return fmt.Sprintf(".ksail-cp-removal-%s@%d.json", clusterName, serverID)
}

// removalCompletedName names the record of a removal that finished and was verified.
func removalCompletedName(clusterName string, serverID int64) string {
	return fmt.Sprintf(".ksail-cp-removed-%s@%d.json", clusterName, serverID)
}

// proveNoRemovalRecord refuses a new removal while any attempt for the cluster is
// unresolved, whichever server it targeted. A verified removal renames its record to the
// completed name, so it never blocks later removals.
func proveNoRemovalRecord(parent, clusterName string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return fmt.Errorf("read prior removal attempts: %w", err)
	}

	prefix := fmt.Sprintf(".ksail-cp-removal-%s@", clusterName)

	if slices.ContainsFunc(entries, func(entry os.DirEntry) bool {
		return strings.HasPrefix(entry.Name(), prefix) && strings.HasSuffix(entry.Name(), ".json")
	}) {
		return fmt.Errorf(
			"%w: a prior removal attempt for this cluster needs recovery review",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return nil
}

// warnUnfinishedRemoval shows an unfinished removal on every update. Once its server is gone
// the node counts match again, so an update could otherwise report "No changes detected".
func (p *Provisioner) warnUnfinishedRemoval(clusterName string) {
	kubePath, _, err := p.resolveKubeconfig(clusterName)
	if err != nil {
		return
	}

	err = proveNoRemovalRecord(filepath.Dir(kubePath), clusterName)
	if errors.Is(err, ErrControlPlaneScaleDownUnsafe) {
		_, _ = fmt.Fprintf(p.logWriter, "  ⚠ %v\n", err)
	}
}

// completeRemovalRecord marks a verified removal by renaming its attempt record. The
// completed record is kept as private recovery evidence.
func completeRemovalRecord(parent, clusterName string, serverID int64) error {
	err := os.Rename(
		filepath.Join(parent, removalRecordName(clusterName, serverID)),
		filepath.Join(parent, removalCompletedName(clusterName, serverID)),
	)
	if err != nil {
		return fmt.Errorf("mark removal attempt complete: %w", err)
	}

	return syncRemovalDirectory(parent)
}

func (removal *controlPlaneRemoval) reproveCordon(ctx context.Context) error {
	fresh, err := removal.provisioner.readControlPlaneRemoval(
		ctx, removal.cloud, removal.clientset, removal.state.servers,
		removal.floating, removal.clusterName, removal.state.target.ServerName,
	)
	if err != nil {
		return err
	}

	if fresh.target != removal.state.target {
		return fmt.Errorf("%w: target changed after cordon", ErrControlPlaneScaleDownUnsafe)
	}

	err = sameRemovalMembership(removal.state.quorum, fresh.quorum)
	if err != nil {
		return err
	}

	return removal.proveNativeTargetCordon(ctx)
}

// sameRemovalMembership refuses any membership change between the observation the recovery
// snapshot and the expected post-removal membership were derived from and the fresh proof
// taken immediately before the leave RPC. A survivor that rejoined under a new member ID
// would otherwise pass the fresh proof while the later exact-membership check could only
// detect the mismatch after the target's membership was already removed.
func sameRemovalMembership(before, fresh etcdQuorumObservation) error {
	expected, err := consistentMembership(before.Views)
	if err != nil {
		return err
	}

	actual, err := consistentMembership(fresh.Views)
	if err != nil {
		return err
	}

	if !slices.Equal(expected, actual) {
		return fmt.Errorf(
			"%w: etcd membership changed after cordon: %v and %v",
			ErrControlPlaneScaleDownUnsafe, expected, actual,
		)
	}

	return nil
}

// writeRemovalRecord publishes the membership-attempt record before cordoning the Node. The record
// is written and synced under a partial name unique to this attempt and then linked to its
// final name, which never replaces an existing record. A concurrent attempt for the same
// target therefore cannot publish this attempt's file before it is complete. If an error
// occurs after linking, the final record remains active for review.
func writeRemovalRecord(
	parent, recordName string,
	target replacementTarget,
	artifact etcdSnapshotArtifact,
) error {
	root, err := os.OpenRoot(parent)
	if err != nil {
		return fmt.Errorf("open private recovery directory: %w", err)
	}
	defer root.Close() //nolint:errcheck

	partial := recordName + "." + rand.Text() + ".partial"

	err = writeRemovalRecordFile(root, partial, target, artifact)
	if err == nil {
		err = root.Link(partial, recordName)
		if err != nil {
			err = fmt.Errorf("publish membership attempt: %w", err)
		}
	}

	removeErr := root.Remove(partial)

	if err != nil {
		return err
	}

	if removeErr != nil {
		return fmt.Errorf("remove partial membership attempt: %w", removeErr)
	}

	// The record and the recovery directory are both entries of parent; sync it so neither
	// can vanish after a crash once the leave has committed.
	return syncRemovalDirectory(parent)
}

func writeRemovalRecordFile(
	root *os.Root,
	name string,
	target replacementTarget,
	artifact etcdSnapshotArtifact,
) error {
	record, err := root.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, removalRecordPermissions)
	if err != nil {
		return fmt.Errorf("reserve membership attempt: %w", err)
	}

	writeErr := json.NewEncoder(record).Encode(struct {
		Target   replacementTarget    `json:"target"`
		Snapshot etcdSnapshotArtifact `json:"snapshot"`
		Phase    string               `json:"phase"`
	}{target, artifact, "membership-attempted"})
	if writeErr == nil {
		writeErr = record.Sync()
	}

	closeErr := record.Close()

	if writeErr != nil {
		return fmt.Errorf("persist membership attempt: %w", writeErr)
	}

	if closeErr != nil {
		return fmt.Errorf("close membership attempt: %w", closeErr)
	}

	return nil
}

func (removal *controlPlaneRemoval) proveAfterMembership(
	ctx context.Context,
	survivors []*hcloud.Server,
) error {
	return removal.provisioner.settleRemoval(
		ctx, removal.provisioner.removalTiming.settle,
		func(ctx context.Context) error {
			return removal.provisioner.proveRemovalAfterMembership(
				ctx, removal.cloud, removal.clientset, removal.clusterName,
				removal.state, survivors, removal.floating,
			)
		},
	)
}

func (removal *controlPlaneRemoval) deleteProvider(
	ctx context.Context,
	survivors []*hcloud.Server,
) error {
	var server *hcloud.Server

	err := removal.provisioner.settleRemoval(
		ctx, removal.provisioner.removalTiming.settle,
		func(ctx context.Context) error {
			var err error

			server, err = removal.proveBeforeDeletion(ctx, survivors)

			return err
		},
	)
	if err != nil {
		return err
	}

	// Sent once, but never waited for without a limit.
	deleteCtx, cancel := context.WithTimeout(ctx, removalPassTimeout)
	defer cancel()

	err = removal.provisioner.deleteHetznerServer(deleteCtx, removal.cloud, server)

	// The deletion may have been accepted although its answer failed or was lost. It is not
	// sent again; whether the server is gone decides the outcome.
	absentErr := removal.confirmProviderAbsent(ctx)
	if absentErr != nil {
		return errors.Join(err, absentErr)
	}

	return nil
}

// proveBeforeDeletion is one complete read-only pass over everything that must hold at the
// moment the server is deleted. A repeated pass starts over, so no stale result is reused.
func (removal *controlPlaneRemoval) proveBeforeDeletion(
	ctx context.Context,
	survivors []*hcloud.Server,
) (*hcloud.Server, error) {
	allNodes, err := removal.provisioner.readScaleDownNodes(ctx, removal.clientset, survivors)
	if err != nil {
		return nil, err
	}

	err = removal.provisioner.proveRemovalWorkloads(
		ctx,
		removal.clientset,
		removal.state.target,
		allNodes,
	)
	if err != nil {
		return nil, err
	}

	err = removal.proveNativeTargetCordon(ctx)
	if err != nil {
		return nil, err
	}

	return removal.rebindProviderTarget(ctx)
}

// rebindProviderTarget verifies both the exact target and the retained API route
// against current provider observations before either irreversible operation.
func (removal *controlPlaneRemoval) rebindProviderTarget(
	ctx context.Context,
) (*hcloud.Server, error) {
	current, err := removal.provisioner.listHetznerNodesByRole(
		ctx, removal.cloud, removal.clusterName, RoleControlPlane,
	)
	if err != nil {
		return nil, err
	}

	err = sameRemovalInventory(removal.state.servers, current)
	if err != nil {
		return nil, err
	}

	server, err := removal.cloud.GetServerByID(ctx, removal.state.target.ServerID)
	if err != nil {
		return nil, fmt.Errorf("rebind provider removal target: %w", err)
	}

	err = removal.proveProviderTarget(server)
	if err != nil {
		return nil, err
	}

	err = checkRemovalEndpoint(ctx, removal.cloud, removal.clusterName, removal.floating)
	if err != nil {
		return nil, err
	}

	targets := []*hcloud.Server{server}

	err = proveRetainedRemovalRoute(removal.apiRoute, current, targets, removal.floating)
	if err != nil {
		return nil, err
	}

	// The ID lookup is newer than the list. Also refuse a route that moved to the
	// target between those reads without dropping the list's ownership proof.
	index := slices.IndexFunc(current, func(observed *hcloud.Server) bool {
		return observed.ID == server.ID
	})
	current[index] = server

	err = proveRetainedRemovalRoute(removal.apiRoute, current, targets, removal.floating)

	return server, err
}

func (removal *controlPlaneRemoval) proveProviderTarget(server *hcloud.Server) error {
	planned := serverFromRemoval(removal.state.servers, removal.state.target.ServerID)
	if server == nil || server.ID != removal.state.target.ServerID ||
		server.Name != removal.state.target.ServerName ||
		!server.Created.Equal(planned.Created) {
		return fmt.Errorf(
			"%w: target provider identity changed before deletion",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return validateRemovalTarget(server, removal.clusterName)
}

func (removal *controlPlaneRemoval) confirmProviderAbsent(ctx context.Context) error {
	var lastErr error

	err := wait.PollUntilContextTimeout(
		ctx, time.Second, time.Minute, true,
		func(pollCtx context.Context) (bool, error) {
			readCtx, cancel := context.WithTimeout(
				pollCtx, removalRequestTimeout,
			)
			defer cancel()

			remaining, readErr := removal.cloud.GetServerByID(
				readCtx,
				removal.state.target.ServerID,
			)
			lastErr = readErr

			return readErr == nil && remaining == nil, nil
		},
	)
	if err != nil {
		return fmt.Errorf("confirm server absence: %w", errors.Join(err, lastErr))
	}

	return nil
}

func (removal *controlPlaneRemoval) deleteNative(ctx context.Context) error {
	// The limit covers the DELETE too: an API that never answers must not hold the lock forever.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()

	uid := removal.state.target.NodeUID
	accepted := false

	var lastErr error

	// The deletion is bound to the UID, so repeating it after a failed answer cannot reach
	// another Node. A finalizer can keep an accepted deletion visible for a while, so wait for
	// it to finish. A Node with another UID is a replacement: stop without touching it.
	err := wait.PollUntilContextTimeout(
		ctx, time.Second, time.Minute, true,
		func(pollCtx context.Context) (bool, error) {
			if !accepted {
				lastErr = removal.sendNodeDeletion(pollCtx)
				accepted = lastErr == nil
			}

			readCtx, cancelRead := context.WithTimeout(
				pollCtx, removalRequestTimeout,
			)
			defer cancelRead()

			node, readErr := removal.clientset.CoreV1().
				Nodes().
				Get(readCtx, removal.state.target.ServerName, metav1.GetOptions{})
			if apierrors.IsNotFound(readErr) {
				return true, nil
			}

			if accepted {
				lastErr = readErr // An answered read clears an earlier failure.
			}

			if readErr != nil {
				return false, nil // Read again; the last error is reported on timeout.
			}

			if node.UID != uid {
				return false, fmt.Errorf(
					"%w: a replacement Node took the target's name",
					ErrControlPlaneScaleDownUnsafe,
				)
			}

			return false, nil
		},
	)
	if err != nil {
		return fmt.Errorf("%w: native target deletion is not confirmed: %w",
			ErrControlPlaneScaleDownUnsafe, errors.Join(err, lastErr))
	}

	return nil
}

// sendNodeDeletion deletes exactly the planned Node. A Node that is already gone is deleted.
func (removal *controlPlaneRemoval) sendNodeDeletion(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, removalRequestTimeout)
	defer cancel()

	uid := removal.state.target.NodeUID

	err := removal.clientset.CoreV1().Nodes().Delete(ctx, removal.state.target.ServerName,
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid}})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete removed native target: %w", err)
	}

	return nil
}

func (removal *controlPlaneRemoval) finish(ctx context.Context, survivors []*hcloud.Server) error {
	err := removal.provisioner.settleRemoval(
		ctx, removal.provisioner.removalTiming.settle,
		func(ctx context.Context) error {
			current, err := removal.provisioner.listHetznerNodesByRole(
				ctx, removal.cloud, removal.clusterName, RoleControlPlane,
			)
			if err != nil {
				return err
			}

			return sameRemovalInventory(survivors, current)
		},
	)
	if err != nil {
		return err
	}

	err = removal.proveAfterMembership(ctx, survivors)
	if err != nil {
		return err
	}

	err = completeRemovalRecord(
		removal.recoveryParent, removal.clusterName, removal.state.target.ServerID,
	)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintln(removal.provisioner.logWriter,
		"  Control-plane removal verified; private recovery evidence retained")

	return nil
}

func proveRemovalCordon(nodes []corev1.Node, target replacementTarget) error {
	for _, node := range nodes {
		if node.Name != target.ServerName {
			continue
		}

		if node.UID != target.NodeUID ||
			node.Spec.ProviderID != fmt.Sprintf("hcloud://%d", target.ServerID) ||
			!node.Spec.Unschedulable ||
			len(node.Status.VolumesAttached) > 0 ||
			len(node.Status.VolumesInUse) > 0 {
			return fmt.Errorf(
				"%w: target identity, cordon or storage state changed",
				ErrControlPlaneScaleDownUnsafe,
			)
		}

		return nil
	}

	return fmt.Errorf("%w: native target is no longer present", ErrControlPlaneScaleDownUnsafe)
}

func (removal *controlPlaneRemoval) proveNativeTargetCordon(ctx context.Context) error {
	native, err := removal.clientset.CoreV1().
		Nodes().
		Get(ctx, removal.state.target.ServerName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("rebind cordoned native target: %w", err)
	}

	return proveRemovalCordon([]corev1.Node{*native}, removal.state.target)
}

func (removal *controlPlaneRemoval) leave(ctx context.Context, address string) error {
	writeCtx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	target := removal.state.target

	client, err := removal.provisioner.openEtcdMembershipClient(writeCtx, address)
	if err != nil {
		return err
	}
	defer client.Close() //nolint:errcheck

	reader, ok := client.(etcdObservationClient)
	if !ok {
		return fmt.Errorf(
			"%w: membership client identity is unproven",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	err = removal.provisioner.readRemovalMember(writeCtx, reader, target)
	if err != nil {
		return err
	}

	// Recheck storage, the native cordon and the surviving membership after the
	// target connection is established and the attempt record is durable.
	err = removal.reproveCordon(writeCtx)
	if err != nil {
		return err
	}

	// Check the provider route last. Changes during the RPC itself are still
	// caught only before deletion, since the APIs cannot commit atomically.
	_, err = removal.rebindProviderTarget(writeCtx)
	if err != nil {
		return err
	}

	// The proofs above may have used up most of their limit. The leave cannot be undone or
	// repeated, so it gets a full limit of its own.
	leaveCtx, cancelLeave := context.WithTimeout(ctx, removalReadTimeout)
	defer cancelLeave()

	// Exactly once. Once the call is invoked, retain the record and cordon on error.
	removal.leaveInvoked = true

	err = client.EtcdLeaveCluster(leaveCtx, &machineapi.EtcdLeaveClusterRequest{})
	if err != nil {
		return fmt.Errorf("leave planned control-plane member: %w", err)
	}

	return nil
}

func removalMemberReady(member *machineapi.EtcdMemberStatus, target replacementTarget) bool {
	return member.GetMemberId() == target.EtcdMemberID &&
		member.GetLeader() != target.EtcdMemberID &&
		member.GetLeader() != 0 &&
		len(member.GetErrors()) == 0 &&
		member.GetRaftAppliedIndex() == member.GetRaftIndex()
}

func serverFromRemoval(servers []*hcloud.Server, id int64) *hcloud.Server {
	for _, server := range servers {
		if server.ID == id {
			return server
		}
	}

	return nil
}

func (p *Provisioner) captureRemovalSnapshot(
	ctx context.Context,
	state controlPlaneRemovalState,
	parent string,
) (etcdSnapshotArtifact, error) {
	ctx, cancel := context.WithTimeout(ctx, removalSnapshotTimeout)
	defer cancel()

	var survivor *hcloud.Server

	for _, server := range state.servers {
		if server.ID != state.target.ServerID {
			survivor = server

			break
		}
	}

	address, err := p.hetznerNodeAddress(survivor)
	if err != nil {
		return etcdSnapshotArtifact{}, err
	}

	client, err := p.openEtcdMembershipClient(ctx, address)
	if err != nil {
		return etcdSnapshotArtifact{}, err
	}
	defer client.Close() //nolint:errcheck

	source, ok := client.(etcdSnapshotSource)
	if !ok {
		return etcdSnapshotArtifact{}, fmt.Errorf(
			"%w: client cannot capture recovery snapshot",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	dir, err := os.MkdirTemp(parent, ".ksail-control-plane-recovery-")
	if err != nil {
		return etcdSnapshotArtifact{}, fmt.Errorf("create private recovery directory: %w", err)
	}

	membership, err := consistentMembership(state.quorum.Views)
	if err != nil {
		return etcdSnapshotArtifact{}, err
	}

	artifact, err := captureVerifiedSnapshot(ctx, source, dir, "etcd-before-removal.db", membership)
	if err != nil {
		return etcdSnapshotArtifact{}, err
	}

	// The snapshot is named in the recovery record, so its directory entry must survive a
	// host crash before any membership change. The parent entry is synced with the record.
	err = syncRemovalDirectory(dir)
	if err != nil {
		return etcdSnapshotArtifact{}, err
	}

	return artifact, nil
}

// proveDurableRecoveryPlatform refuses automated control-plane removal where the recovery
// record and snapshot names cannot be made durable before the leave RPC. Removal flushes the
// directories that hold them; Windows offers no supported way to flush a directory handle,
// and filesystem journaling keeps metadata consistent without making a completed link durable
// when the call returns. A crash after the leave could then lose the recovery evidence.
func proveDurableRecoveryPlatform(goos string) error {
	if goos == "windows" {
		return fmt.Errorf(
			"%w: automated control-plane removal is not supported on Windows, because the "+
				"recovery record cannot be made durable before the membership change; run it "+
				"from Linux, macOS or WSL2",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return nil
}

// syncRemovalDirectory flushes a directory so the entries created in it are durable. A file
// sync alone does not persist the name that points at the file.
func syncRemovalDirectory(dir string) error {
	err := proveDurableRecoveryPlatform(runtime.GOOS)
	if err != nil {
		return err
	}

	handle, err := os.Open(dir) //nolint:gosec // dir is a KSail-created recovery path
	if err != nil {
		return fmt.Errorf("open recovery directory for sync: %w", err)
	}

	syncErr := handle.Sync()
	closeErr := handle.Close()

	if syncErr != nil {
		return fmt.Errorf("sync recovery directory: %w", syncErr)
	}

	if closeErr != nil {
		return fmt.Errorf("close recovery directory: %w", closeErr)
	}

	return nil
}

func (p *Provisioner) proveRemovalAfterMembership(
	ctx context.Context,
	cloud *hetzner.Provider,
	clientset kubernetes.Interface,
	clusterName string,
	before controlPlaneRemovalState,
	survivors []*hcloud.Server,
	floating *hcloud.FloatingIP,
) error {
	err := checkRemovalEndpoint(ctx, cloud, clusterName, floating)
	if err != nil {
		return err
	}

	_, err = p.readScaleDownNodes(ctx, clientset, survivors)
	if err != nil {
		return err
	}

	after, err := p.observeRemovalQuorum(ctx, survivors)
	if err != nil {
		return err
	}

	err = proveRemovalMembership(survivors, after)
	if err != nil {
		return err
	}

	expected, err := consistentMembership(before.quorum.Views)
	if err != nil {
		return err
	}

	expected = slices.DeleteFunc(
		expected,
		func(id uint64) bool { return id == before.target.EtcdMemberID },
	)

	actual, err := consistentMembership(after.Views)
	if err != nil {
		return err
	}

	if !slices.Equal(expected, actual) {
		return fmt.Errorf(
			"%w: membership removal not confirmed exactly",
			ErrControlPlaneScaleDownUnsafe,
		)
	}

	return nil
}
