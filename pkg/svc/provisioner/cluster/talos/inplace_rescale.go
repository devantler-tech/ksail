package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/kubernetes"
)

const (
	// defaultControlPlaneHealthTimeout bounds each control-plane health gate of an
	// in-place rescale. A control plane that has just booted needs a little time to
	// rejoin etcd and report Ready; one that stays unhealthy longer stops the update.
	defaultControlPlaneHealthTimeout = 5 * time.Minute
	// defaultFloatingIPHandoverTimeout bounds the wait for Talos to move the API
	// floating IP off a control plane that was shut down. A VIP leader that shuts
	// down gracefully hands the address over at once; one that was forced off
	// loses its election lease after 60 seconds.
	defaultFloatingIPHandoverTimeout = 3 * time.Minute
)

var (
	// ErrControlPlaneUnhealthy is returned when an in-place rescale cannot prove,
	// before or after it touches a control-plane server, that every etcd member is
	// healthy and every control-plane node is Ready.
	ErrControlPlaneUnhealthy = errors.New("control plane is not proven healthy")
	// ErrInPlaceRescaleIneligible is returned when a server planned for an in-place
	// rescale can no longer be given its new type while keeping its disk.
	ErrInPlaceRescaleIneligible = errors.New("server cannot be rescaled in place")
	// ErrFloatingIPHandoverFailed is returned when the API floating IP does not
	// move off a control plane that was shut down for a rescale.
	ErrFloatingIPHandoverFailed = errors.New(
		"the API floating IP did not move to another control plane",
	)
	// ErrRescaledNodeNotFound is returned when the Kubernetes node backing a server
	// cannot be found, so its return after the rescale could not be proven.
	ErrRescaledNodeNotFound = errors.New("no Kubernetes node backs the server")
)

// rescaleWaits bounds the waits of an in-place rescale.
type rescaleWaits struct {
	controlPlaneHealth time.Duration
	floatingIPHandover time.Duration
	nodeReady          time.Duration
	interval           time.Duration
}

// waits returns the in-place rescale waits, filling in the defaults.
func (p *Provisioner) waits() rescaleWaits {
	waits := p.rescaleWaits

	if waits.controlPlaneHealth <= 0 {
		waits.controlPlaneHealth = defaultControlPlaneHealthTimeout
	}

	if waits.floatingIPHandover <= 0 {
		waits.floatingIPHandover = defaultFloatingIPHandoverTimeout
	}

	if waits.nodeReady <= 0 {
		waits.nodeReady = nodeReadinessTimeout
	}

	if waits.interval <= 0 {
		waits.interval = retryInterval
	}

	return waits
}

// refineServerTypeCategory turns a rolling recreate of a role's servers into an
// in-place rescale when every server that changes type can keep its disk. It
// never refines any other category: below three control planes, taking one
// offline loses etcd quorum whichever way its type changes. The second result
// explains why a rolling recreate could not be refined, for the plan output.
func (p *Provisioner) refineServerTypeCategory(
	ctx context.Context,
	clusterName, role, desired string,
	category clusterupdate.ChangeCategory,
) (clusterupdate.ChangeCategory, string) {
	if category != clusterupdate.ChangeCategoryRollingRecreate {
		return category, ""
	}

	hzProvider, ok := p.infraProvider.(*hetzner.Provider)
	if !ok {
		return category, ""
	}

	blocker := p.inPlaceRescaleBlocker(ctx, hzProvider, clusterName, role, desired)
	if blocker != "" {
		return category, blocker
	}

	return clusterupdate.ChangeCategoryInPlaceRescale, ""
}

// inPlaceRescaleBlocker returns why the role's servers cannot all be given the
// desired type in place, or an empty string when they can. Anything it cannot
// read is a blocker, so an unreadable server keeps today's rolling recreate.
func (p *Provisioner) inPlaceRescaleBlocker(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role, desired string,
) string {
	desiredType, err := hzProvider.GetServerType(ctx, desired)
	if err != nil {
		return "the new server type could not be read: " + err.Error()
	}

	servers, err := p.listHetznerNodesByRole(ctx, hzProvider, clusterName, role)
	if err != nil {
		return "the servers could not be read: " + err.Error()
	}

	toRescale := serversNeedingReplacement(servers, desired)
	if len(toRescale) == 0 {
		return "no server needs the new type"
	}

	for _, server := range toRescale {
		blocker := hetzner.InPlaceRescaleBlocker(server, desiredType)
		if blocker != "" {
			return server.Name + ": " + blocker
		}
	}

	return ""
}

// applyServerTypeChanges applies Hetzner server-type changes, workers before
// control planes. A role planned as an in-place rescale has its servers resized
// one at a time; a role planned as a rolling recreate has them replaced one at a
// time (see rollingReplaceRole).
func (p *Provisioner) applyServerTypeChanges(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	if len(result.RollingRecreate) == 0 && len(result.InPlaceRescale) == 0 {
		return nil
	}

	// Server-type changes are only implemented for the Hetzner provider. Other
	// providers never classify them as rolling recreate or in-place rescale.
	if p.hetznerOpts == nil || p.infraProvider == nil {
		return nil
	}

	validateErr := p.validateUpdatePlan(result)
	if validateErr != nil {
		return validateErr
	}

	clientset, err := p.createK8sClient(clusterName)
	if err != nil {
		return err
	}

	return p.applyServerTypeChangesWithClient(ctx, clientset, clusterName, result)
}

// applyServerTypeChangesWithClient applies the server-type changes in result
// through the given Kubernetes client, workers before control planes.
func (p *Provisioner) applyServerTypeChangesWithClient(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	rollControlPlane, rollWorker := rolesFromRollingChanges(result.RollingRecreate)
	rescaleControlPlane, rescaleWorker := rolesFromRollingChanges(result.InPlaceRescale)

	for _, step := range []struct {
		role          string
		rescale, roll bool
	}{
		{RoleWorker, rescaleWorker, rollWorker},
		{RoleControlPlane, rescaleControlPlane, rollControlPlane},
	} {
		var err error

		switch {
		case step.rescale:
			err = p.rescaleRoleInPlace(ctx, clientset, clusterName, step.role, result)
		case step.roll:
			err = p.rollingReplaceRole(ctx, clientset, clusterName, step.role, result)
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// rescaleRoleInPlace gives every server of the role whose type differs from the
// desired type the new type, one server at a time. Every server is checked
// before the first is touched, and the first failure stops the update with the
// remaining servers untouched.
func (p *Provisioner) rescaleRoleInPlace(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName, role string,
	result *clusterupdate.UpdateResult,
) error {
	hzProvider, existing, err := p.hetznerNodesForRole(ctx, clusterName, role)
	if err != nil {
		return err
	}

	desired := p.hetznerServerType(role)

	toRescale := serversNeedingReplacement(existing, desired)
	if len(toRescale) == 0 {
		return nil
	}

	desiredType, err := hzProvider.GetServerType(ctx, desired)
	if err != nil {
		return fmt.Errorf("read server type %s: %w", desired, err)
	}

	for _, server := range toRescale {
		eligibleErr := checkInPlaceRescaleEligible(server, desiredType)
		if eligibleErr != nil {
			return eligibleErr
		}
	}

	for idx, server := range toRescale {
		_, _ = fmt.Fprintf(p.logWriter,
			"  [%d/%d] Rescaling %s server %s in place to type %s...\n",
			idx+1, len(toRescale), role, server.Name, desiredType.Name)

		rescaleErr := p.rescaleServerInPlace(
			ctx, clientset, hzProvider, clusterName, role, server, desiredType,
		)
		if rescaleErr != nil {
			recordFailedChange(result, role, server.Name, rescaleErr)

			return fmt.Errorf("failed to rescale %s server %s: %w", role, server.Name, rescaleErr)
		}

		recordAppliedChange(result, role, server.Name, "rescaled")

		_, _ = fmt.Fprintf(p.logWriter, "  ✓ Rescaled %s server %s\n", role, server.Name)
	}

	return nil
}

// checkInPlaceRescaleEligible proves the server can be given the desired type in
// place, keeping its disk, in the location it runs in.
func checkInPlaceRescaleEligible(server *hcloud.Server, desired *hcloud.ServerType) error {
	blocker := hetzner.InPlaceRescaleBlocker(server, desired)
	if blocker != "" {
		return fmt.Errorf("%w: %s: %s", ErrInPlaceRescaleIneligible, server.Name, blocker)
	}

	location := ""
	if server.Location != nil {
		location = server.Location.Name
	}

	if !hetzner.ServerTypeAvailableIn(desired, location) {
		return fmt.Errorf("%w: %s: %s is not available in location %q",
			ErrInPlaceRescaleIneligible, server.Name, desired.Name, location)
	}

	return nil
}

// rescaleServerInPlace gives one server the desired type while keeping its disk:
// drain → power off → change type → power on → wait for the Talos API → wait for
// the node to boot again and be Ready → uncordon. A control plane is only touched
// when every etcd member is healthy and every control-plane node is Ready, and is
// only uncordoned once that holds again with the same etcd membership.
//
// A failure before the type changes powers the server back on as it was. Any
// failure leaves the node cordoned, so an operator checks it before it takes
// workloads again.
func (p *Provisioner) rescaleServerInPlace(
	ctx context.Context,
	clientset kubernetes.Interface,
	hzProvider *hetzner.Provider,
	clusterName, role string,
	server *hcloud.Server,
	desired *hcloud.ServerType,
) error {
	current, nodeIP, err := p.prepareServerForRescale(ctx, hzProvider, server, desired)
	if err != nil {
		return err
	}

	controlPlanes, membership, err := p.gateControlPlaneBeforeRescale(
		ctx, clientset, hzProvider, clusterName, role,
	)
	if err != nil {
		return err
	}

	node, err := p.nodeForServer(ctx, clientset, current, nodeIP)
	if err != nil {
		return err
	}

	holdsEndpoint, err := p.floatingIPHeldBy(ctx, hzProvider, clusterName, role, current)
	if err != nil {
		return err
	}

	drainErr := p.cordonAndDrain(ctx, clientset, node.Name)
	if drainErr != nil {
		return drainErr
	}

	resizeErr := p.resizeServer(ctx, hzProvider, clusterName, current, desired, holdsEndpoint)
	if resizeErr != nil {
		return resizeErr
	}

	return p.finishRescale(ctx, clientset, role, current, nodeIP, node, controlPlanes, membership)
}

// finishRescale waits for a rescaled node to come back, proves the control
// plane healthy again when it is one, and only then uncordons it.
func (p *Provisioner) finishRescale(
	ctx context.Context,
	clientset kubernetes.Interface,
	role string,
	current *hcloud.Server,
	nodeIP string,
	node *corev1.Node,
	controlPlanes []*hcloud.Server,
	membership []uint64,
) error {
	waitErr := p.waitForRescaledNode(ctx, clientset, current, nodeIP, node)
	if waitErr != nil {
		return waitErr
	}

	if role == RoleControlPlane {
		_, healthErr := p.waitForControlPlaneHealthy(ctx, clientset, controlPlanes, membership)
		if healthErr != nil {
			return fmt.Errorf("after rescaling %s (left cordoned): %w", current.Name, healthErr)
		}
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Uncordoning %s...\n", node.Name)

	uncordonErr := p.uncordonNode(ctx, clientset, node.Name)
	if uncordonErr != nil {
		return fmt.Errorf("uncordon %s: %w", node.Name, uncordonErr)
	}

	return nil
}

// prepareServerForRescale re-reads the server and proves it is running and can
// still be rescaled, returning its current state and the address KSail reaches
// its Talos API on.
func (p *Provisioner) prepareServerForRescale(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	server *hcloud.Server,
	desired *hcloud.ServerType,
) (*hcloud.Server, string, error) {
	current, err := hzProvider.GetServerByID(ctx, server.ID)
	if err != nil {
		return nil, "", fmt.Errorf("re-read server %s: %w", server.Name, err)
	}

	eligibleErr := checkInPlaceRescaleEligible(current, desired)
	if eligibleErr != nil {
		return nil, "", eligibleErr
	}

	if current.Status != hcloud.ServerStatusRunning {
		return nil, "", fmt.Errorf("%w: %s is %s, not running",
			ErrInPlaceRescaleIneligible, current.Name, current.Status)
	}

	nodeIP, err := p.hetznerNodeAddress(current)
	if err != nil {
		return nil, "", fmt.Errorf("resolving address for %s: %w", current.Name, err)
	}

	return current, nodeIP, nil
}

// gateControlPlaneBeforeRescale proves the control plane healthy before one of
// its servers is touched and returns the control-plane servers and the etcd
// membership the rescaled server must rejoin. It is a no-op for workers.
func (p *Provisioner) gateControlPlaneBeforeRescale(
	ctx context.Context,
	clientset kubernetes.Interface,
	hzProvider *hetzner.Provider,
	clusterName, role string,
) ([]*hcloud.Server, []uint64, error) {
	if role != RoleControlPlane {
		return nil, nil, nil
	}

	controlPlanes, err := p.listHetznerNodesByRole(ctx, hzProvider, clusterName, RoleControlPlane)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to list control-plane nodes: %w", err)
	}

	if len(controlPlanes) < clusterupdate.MinControlPlanesForRollingReplace {
		return nil, nil, fmt.Errorf("%w: %d present, need at least %d",
			ErrInsufficientControlPlanesForRoll,
			len(controlPlanes), clusterupdate.MinControlPlanesForRollingReplace)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Checking etcd and control-plane health...\n")

	membership, err := p.waitForControlPlaneHealthy(ctx, clientset, controlPlanes, nil)
	if err != nil {
		return nil, nil, fmt.Errorf("before rescaling: %w", err)
	}

	return controlPlanes, membership, nil
}

// nodeForServer returns the Kubernetes node backing the server. Unlike a rolling
// replacement, a rescale never touches a server whose node it cannot find,
// because it could not prove that node came back afterwards.
func (p *Provisioner) nodeForServer(
	ctx context.Context,
	clientset kubernetes.Interface,
	server *hcloud.Server,
	nodeIP string,
) (*corev1.Node, error) {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}

	for index := range nodes.Items {
		if nodeMatchesServer(&nodes.Items[index], server.Name, nodeIP) {
			return &nodes.Items[index], nil
		}
	}

	return nil, fmt.Errorf("%w: %s", ErrRescaledNodeNotFound, server.Name)
}

// resizeServer powers the drained server off, waits for the API floating IP to
// leave it when it held it, changes its type keeping its disk, and powers it on
// again. A failure before the type changes powers the server back on as it was.
func (p *Provisioner) resizeServer(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	server *hcloud.Server,
	desired *hcloud.ServerType,
	holdsEndpoint bool,
) error {
	_, _ = fmt.Fprintf(p.logWriter, "    Shutting down %s...\n", server.Name)

	err := hzProvider.PowerOffServer(ctx, server)
	if err != nil {
		return p.powerBackOnAfterFailure(ctx, hzProvider, server, fmt.Errorf("power off: %w", err))
	}

	if holdsEndpoint {
		err = p.waitForFloatingIPHandover(ctx, hzProvider, clusterName, server)
		if err != nil {
			return p.powerBackOnAfterFailure(ctx, hzProvider, server, err)
		}
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Changing %s to type %s (keeping its disk)...\n",
		server.Name, desired.Name)

	err = hzProvider.ChangeServerType(ctx, server, desired)
	if err != nil {
		return p.powerBackOnAfterFailure(ctx, hzProvider, server, err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Powering on %s...\n", server.Name)

	err = hzProvider.PowerOnServer(ctx, server)
	if err != nil {
		return fmt.Errorf(
			"power on %s after its type changed (left cordoned): %w",
			server.Name,
			err,
		)
	}

	return nil
}

// powerBackOnAfterFailure powers a server back on after its rescale failed, on a
// context detached from a possibly cancelled parent, and returns the failure.
func (p *Provisioner) powerBackOnAfterFailure(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	server *hcloud.Server,
	cause error,
) error {
	cleanupCtx, cancel := context.WithTimeout(
		context.WithoutCancel(
			ctx,
		),
		hetzner.DefaultActionTimeout+hetzner.DefaultGracefulShutdownTimeout,
	)
	defer cancel()

	_, _ = fmt.Fprintf(p.logWriter, "    ⚠ Rescale of %s failed; powering it back on: %v\n",
		server.Name, cause)

	powerErr := hzProvider.PowerOnServer(cleanupCtx, server)
	if powerErr != nil {
		return fmt.Errorf("%w; powering %s back on also failed: %w", cause, server.Name, powerErr)
	}

	return fmt.Errorf("%w; %s was powered back on and left cordoned", cause, server.Name)
}

// floatingIPHeldBy reports whether the API floating IP is assigned to the
// server. It is only asked about control planes, and only when the endpoint is
// enabled.
func (p *Provisioner) floatingIPHeldBy(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role string,
	server *hcloud.Server,
) (bool, error) {
	if role != RoleControlPlane || !p.floatingIPEnabled() {
		return false, nil
	}

	floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, clusterName)
	if err != nil {
		return false, fmt.Errorf("looking up the API floating IP: %w", err)
	}

	return floatingIP != nil && floatingIP.Server != nil && floatingIP.Server.ID == server.ID, nil
}

// waitForFloatingIPHandover waits until the API floating IP no longer points at
// the control plane that was just shut down, and the Kubernetes API answers on
// it again. Talos owns the floating IP: its VIP leader resigns when it shuts
// down, and the control plane elected next claims the address and assigns it to
// itself through the Hetzner API. KSail therefore only verifies the handover; it
// never assigns the address itself, because only the elected leader carries the
// address on its interface and any other holder would drop the traffic.
func (p *Provisioner) waitForFloatingIPHandover(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	server *hcloud.Server,
) error {
	_, _ = fmt.Fprintf(p.logWriter,
		"    Waiting for the API floating IP to move off %s...\n", server.Name)

	endpointIP, err := p.waitForFloatingIPToLeave(ctx, hzProvider, clusterName, server)
	if err != nil {
		return err
	}

	err = p.apiEndpointReachabilityCheck(ctx, endpointIP, floatingIPEndpointProbeTimeout)
	if err != nil {
		return fmt.Errorf("%w: the Kubernetes API does not answer on it: %w",
			ErrFloatingIPHandoverFailed, err)
	}

	_, _ = fmt.Fprintf(p.logWriter,
		"    ✓ API floating IP moved from %s to another control plane\n", server.Name)

	return nil
}

// waitForFloatingIPToLeave polls until the API floating IP is assigned to a
// server other than the given one, and returns the floating IP's address.
func (p *Provisioner) waitForFloatingIPToLeave(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	server *hcloud.Server,
) (string, error) {
	waits := p.waits()

	var (
		endpointIP string
		lastErr    error
	)

	pollErr := wait.PollUntilContextTimeout(
		ctx, waits.interval, waits.floatingIPHandover, true,
		func(ctx context.Context) (bool, error) {
			floatingIP, err := hzProvider.GetOwnedFloatingIP(ctx, clusterName)
			if err != nil {
				lastErr = err

				return false, nil //nolint:nilerr // the API may fail briefly; keep polling
			}

			if floatingIP == nil {
				lastErr = ErrFloatingIPMissingForControlPlaneConfig

				return false, nil
			}

			lastErr = nil

			if floatingIP.Server == nil || floatingIP.Server.ID == server.ID {
				return false, nil
			}

			endpointIP = floatingIP.IP.String()

			return true, nil
		},
	)
	if pollErr == nil {
		return endpointIP, nil
	}

	if lastErr != nil {
		return "", fmt.Errorf("%w within %s: %w", ErrFloatingIPHandoverFailed,
			waits.floatingIPHandover, lastErr)
	}

	return "", fmt.Errorf("%w within %s", ErrFloatingIPHandoverFailed, waits.floatingIPHandover)
}

// waitForRescaledNode waits for the Talos API on the powered-on server, then for
// its Kubernetes node to report a new boot and Ready. Matching the boot ID proves
// the Ready status is from after the power cycle, not a stale one.
func (p *Provisioner) waitForRescaledNode(
	ctx context.Context,
	clientset kubernetes.Interface,
	server *hcloud.Server,
	nodeIP string,
	before *corev1.Node,
) error {
	_, _ = fmt.Fprintf(p.logWriter, "    Waiting for Talos API on %s...\n", server.Name)

	err := p.nodeReachabilityCheck(ctx, nodeIP)
	if err != nil {
		return fmt.Errorf("waiting for Talos API on %s (left cordoned): %w", server.Name, err)
	}

	_, _ = fmt.Fprintf(p.logWriter, "    Waiting for %s to boot and become Ready...\n", before.Name)

	waits := p.waits()
	oldBootID := before.Status.NodeInfo.BootID

	pollErr := wait.PollUntilContextTimeout(
		ctx, waits.interval, waits.nodeReady, true,
		func(ctx context.Context) (bool, error) {
			node, getErr := clientset.CoreV1().Nodes().Get(ctx, before.Name, metav1.GetOptions{})
			if getErr != nil {
				return false, nil //nolint:nilerr // the API may be briefly unreachable; keep polling
			}

			bootID := node.Status.NodeInfo.BootID

			return bootID != "" && bootID != oldBootID && nodeIsReady(node), nil
		},
	)
	if pollErr != nil {
		return fmt.Errorf("waiting for %s to boot and become Ready (left cordoned): %w",
			before.Name, pollErr)
	}

	return nil
}

// waitForControlPlaneHealthy polls until every control plane is proven healthy
// (see proveControlPlaneHealthy) and returns the etcd membership. A non-nil want
// also requires that membership to be exactly want. It fails closed with the
// last reason once the health timeout runs out.
func (p *Provisioner) waitForControlPlaneHealthy(
	ctx context.Context,
	clientset kubernetes.Interface,
	controlPlanes []*hcloud.Server,
	want []uint64,
) ([]uint64, error) {
	addresses := make([]string, 0, len(controlPlanes))

	for _, server := range controlPlanes {
		address, err := p.hetznerNodeAddress(server)
		if err != nil {
			return nil, fmt.Errorf("resolving address for %s: %w", server.Name, err)
		}

		addresses = append(addresses, address)
	}

	waits := p.waits()

	var (
		membership []uint64
		lastErr    error
	)

	pollErr := wait.PollUntilContextTimeout(
		ctx, waits.interval, waits.controlPlaneHealth, true,
		func(ctx context.Context) (bool, error) {
			membership, lastErr = p.proveControlPlaneHealthy(
				ctx, clientset, controlPlanes, addresses, want,
			)

			return lastErr == nil, nil
		},
	)
	if pollErr != nil {
		if lastErr == nil {
			lastErr = pollErr
		}

		return nil, fmt.Errorf("%w: %w", ErrControlPlaneUnhealthy, lastErr)
	}

	return membership, nil
}

// proveControlPlaneHealthy succeeds only when, read from every control-plane
// node: all nodes agree on one learner-free etcd membership with one member per
// control-plane server; every member reports itself healthy and agrees on a
// leader; no member carries an alarm; and every control-plane Kubernetes node is
// Ready. A non-nil want also requires the membership to be exactly want, so a
// rescaled control plane must rejoin as the same member.
func (p *Provisioner) proveControlPlaneHealthy(
	ctx context.Context,
	clientset kubernetes.Interface,
	controlPlanes []*hcloud.Server,
	addresses []string,
	want []uint64,
) ([]uint64, error) {
	observation, err := observeEtcdQuorum(ctx, p.etcdObserver(), addresses)
	if err != nil {
		return nil, err
	}

	membership, err := consistentMembership(observation.Views)
	if err != nil {
		return nil, err
	}

	if len(membership) != len(controlPlanes) {
		return nil, fmt.Errorf("%w: %d etcd member(s) for %d control-plane server(s)",
			ErrEtcdQuorumUnproven, len(membership), len(controlPlanes))
	}

	healthy, err := healthySurvivors(observation.Views, membership, 0)
	if err != nil {
		return nil, err
	}

	if healthy != len(membership) {
		return nil, fmt.Errorf("%w: %d of %d member(s) report themselves healthy",
			ErrEtcdQuorumUnproven, healthy, len(membership))
	}

	err = noActiveAlarms(observation.Alarms)
	if err != nil {
		return nil, err
	}

	if want != nil && !slices.Equal(membership, want) {
		return nil, fmt.Errorf("%w: etcd membership changed from %v to %v",
			ErrEtcdQuorumUnproven, want, membership)
	}

	err = allControlPlaneNodesReady(ctx, clientset, controlPlanes, addresses)
	if err != nil {
		return nil, err
	}

	return membership, nil
}

// allControlPlaneNodesReady proves every control-plane server has a Ready
// Kubernetes node.
func allControlPlaneNodesReady(
	ctx context.Context,
	clientset kubernetes.Interface,
	controlPlanes []*hcloud.Server,
	addresses []string,
) error {
	nodes, err := clientset.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes: %w", err)
	}

	for index, server := range controlPlanes {
		nodeIndex := slices.IndexFunc(nodes.Items, func(node corev1.Node) bool {
			return nodeMatchesServer(&node, server.Name, addresses[index])
		})

		if nodeIndex < 0 || !nodeIsReady(&nodes.Items[nodeIndex]) {
			return fmt.Errorf("%w: control-plane node %s is not Ready",
				ErrControlPlaneUnhealthy, server.Name)
		}
	}

	return nil
}

// etcdObserver returns the opener the control-plane health gate reads etcd
// through: the test override, or an authenticated Talos client.
func (p *Provisioner) etcdObserver() etcdObservationOpener {
	if p.etcdObservationOpener != nil {
		return p.etcdObservationOpener
	}

	return func(ctx context.Context, nodeIP string) (etcdObservationClient, error) {
		client, err := p.dialTalosClientWithRetry(ctx, nodeIP, "etcd health check")
		if err != nil {
			return nil, err
		}

		return client, nil
	}
}
