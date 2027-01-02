package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	talosresk8s "github.com/siderolabs/talos/pkg/machinery/resources/k8s"
)

const (
	// containerRuntimeService is containerd for the node's pods, as Talos names it.
	containerRuntimeService = "cri"

	// kubeletService runs on that containerd, so a containerd restart ends it too.
	kubeletService = "kubelet"

	// nodeRuntimeServices is how many services must run: containerd and the kubelet.
	nodeRuntimeServices = 2

	// serviceStateRunning is the state Talos reports for a service that runs.
	serviceStateRunning = "Running"
)

// errNodeRuntimeUnsettled reports a node whose containerd or kubelet is not back, or
// that Kubernetes does not see as ready again.
var errNodeRuntimeUnsettled = errors.New("containerd, the kubelet or the node is not ready")

// nodeRuntimeState is what one node reports about containerd and its kubelet.
type nodeRuntimeState struct {
	// version is the Talos version the node runs.
	version string
	// launchedAt is when either service last stopped or started, by the node's own clock.
	launchedAt time.Time
	// running reports that both services run and pass their health checks.
	running bool
	// notReady reports that Kubernetes sees the node as not ready. It is false as well
	// when the node cannot tell.
	notReady bool
}

// applyAndSettleNodeRuntime runs apply for a node and, when it changes the config of a
// node on Talos 1.14 or newer, waits until a restart of containerd or the kubelet is over.
// Those releases restart containerd as soon as its configuration changes, for example for
// a registry sign-in, without telling the caller. Going on straight away takes the pods
// of several nodes down at the same time (#9257).
//
// The returned error wraps errAPIServerRollStopped when no further node may be changed.
func (p *Provisioner) applyAndSettleNodeRuntime(
	ctx context.Context,
	node nodeWithRole,
	running, desired talosconfig.Provider,
	apply func() error,
) error {
	before, err := p.readNodeRuntimeWithRetry(ctx, node.IP)
	if err != nil {
		return stopAtUntouchedControlPlane(node, "read containerd state", err)
	}

	restarts, err := restartsContainerd(before.version)
	if err != nil {
		return stopAtUntouchedControlPlane(node, "read Talos version", err)
	}

	if !restarts {
		return apply()
	}

	// Compared with the secrets in place, never printed: a changed password restarts
	// containerd as well.
	diff, err := configdiff.DiffConfigs(running, desired)
	if err != nil {
		return stopAtUntouchedControlPlane(node, "compare config with the running node", err)
	}

	if diff == "" {
		// An earlier roll may have stopped at this very node.
		if !before.settled(nodeRuntimeState{}) {
			p.unsettledNode = node.IP
		}

		return apply()
	}

	if p.unsettledNode != "" {
		return stopAPIServerRoll(node, "restart containerd", fmt.Errorf(
			"%w: %s already has its new config", errNodeRuntimeUnsettled, p.unsettledNode,
		))
	}

	return p.applyAndWaitForNodeRuntime(ctx, node, before, apply)
}

// applyAndWaitForNodeRuntime applies a changed config and waits for the restart it may
// cause. Every error stops the roll.
func (p *Provisioner) applyAndWaitForNodeRuntime(
	ctx context.Context,
	node nodeWithRole,
	before nodeRuntimeState,
	apply func() error,
) error {
	watch := nodeRuntimeWatch{roll: p.apiServerRoll, before: before, applied: time.Now()}

	err := apply()
	if errors.Is(err, errAPIServerRollStopped) {
		return err
	}

	// Talos stores a config before it answers, so an error is no proof that containerd
	// keeps running.
	if err != nil {
		return stopAPIServerRoll(node, "apply config", err)
	}

	err = p.waitForNodeRuntime(ctx, node.IP, watch)
	if err != nil {
		return stopAPIServerRoll(node, "wait for containerd", err)
	}

	return nil
}

// stopAtUntouchedControlPlane returns an error for a node that was not changed. It stops
// the roll at a control plane only, like stopAtUnreadControlPlane.
func stopAtUntouchedControlPlane(node nodeWithRole, action string, err error) error {
	stopErr := stopAtUnreadControlPlane(node, action, err)
	if stopErr != nil {
		return stopErr
	}

	return fmt.Errorf("%s: %w", action, err)
}

// restartsContainerd reports whether a Talos version restarts containerd when its
// configuration changes. Earlier versions wait for the next start of the node.
func restartsContainerd(version string) (bool, error) {
	contract, err := talosconfig.ParseContractFromVersion(version)
	if err != nil {
		return false, fmt.Errorf("parse Talos version %q: %w", version, err)
	}

	return contract.Greater(talosconfig.TalosVersion1_13), nil
}

// settled reports whether the node is as well as it was before the change. A node that
// was not ready before is not expected to become ready.
func (s nodeRuntimeState) settled(before nodeRuntimeState) bool {
	return s.running && (!s.notReady || before.notReady)
}

// nodeRuntimeWatch follows one node from the config change until its restarted services
// settled or turned out not to be affected.
type nodeRuntimeWatch struct {
	roll         apiServerRoll
	before       nodeRuntimeState
	applied      time.Time
	restarted    bool
	last         nodeRuntimeState
	settledSince time.Time
}

// done takes one observation and reports whether the wait is over: the render window has
// passed without a restart, or the restarted services have run unchanged, on a ready node,
// for the stable window. That window is longer than the 30 seconds the kubelet takes to
// report a missing containerd, so a readiness from before the restart does not count.
func (w *nodeRuntimeWatch) done(state nodeRuntimeState) bool {
	w.restarted = w.restarted || !state.launchedAt.Equal(w.before.launchedAt)
	if !w.restarted {
		return time.Since(w.applied) >= w.roll.renderWindow
	}

	if !state.settled(w.before) {
		w.settledSince = time.Time{}

		return false
	}

	if w.settledSince.IsZero() || state != w.last {
		w.settledSince, w.last = time.Now(), state
	}

	return time.Since(w.settledSince) >= w.roll.stableWindow
}

// waitForNodeRuntime reads the node until the watch is done. A failed read starts the
// stable window again.
func (p *Provisioner) waitForNodeRuntime(
	ctx context.Context,
	nodeIP string,
	watch nodeRuntimeWatch,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.apiServerRoll.timeout)
	defer cancel()

	announced := false
	lastErr := errNodeRuntimeUnsettled

	for {
		state, err := p.readNodeRuntime(ctx, nodeIP)
		if err == nil {
			if watch.done(state) {
				return nil
			}

			lastErr = errNodeRuntimeUnsettled
		} else {
			watch.settledSince = time.Time{}

			// A read cut short by the deadline says nothing about the node.
			if ctx.Err() == nil {
				lastErr = err
			}
		}

		if watch.restarted && !announced {
			announced = true

			p.logf("  ⏳ containerd or the kubelet restarted on %s; "+
				"waiting until the node is ready again\n", nodeIP)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"%s did not settle within %s: %w", nodeIP, p.apiServerRoll.timeout, lastErr,
			)
		case <-time.After(p.apiServerRoll.interval):
		}
	}
}

func (p *Provisioner) readNodeRuntimeWithRetry(
	ctx context.Context,
	nodeIP string,
) (nodeRuntimeState, error) {
	var state nodeRuntimeState

	err := p.retryTransientTalosAPICall(ctx, nodeIP, "containerd state read",
		func(ctx context.Context) error {
			var readErr error

			state, readErr = p.readNodeRuntime(ctx, nodeIP)

			return readErr
		})

	return state, err
}

// readNodeRuntime bounds one read, so a connection that swallows traffic cannot outlast
// the wait it belongs to.
func (p *Provisioner) readNodeRuntime(
	ctx context.Context,
	nodeIP string,
) (nodeRuntimeState, error) {
	ctx, cancel := context.WithTimeout(ctx, apiServerReadTimeout)
	defer cancel()

	return p.nodeRuntimeReader(ctx, nodeIP)
}

// fetchNodeRuntime reads the node's services and its readiness through the node's own
// Talos API, which does not run on the containerd that restarts.
func (p *Provisioner) fetchNodeRuntime(
	ctx context.Context,
	nodeIP string,
) (nodeRuntimeState, error) {
	var state nodeRuntimeState

	client, err := p.createTalosClient(ctx, nodeIP)
	if err != nil {
		return state, fmt.Errorf("create Talos client: %w", err)
	}

	defer client.Close() //nolint:errcheck

	version, err := versionTagFromClient(ctx, client)
	if err != nil {
		return state, err
	}

	resp, err := client.ServiceList(ctx)
	if err != nil {
		return state, fmt.Errorf("list Talos services: %w", err)
	}

	var services []*machineapi.ServiceInfo
	for _, message := range resp.GetMessages() {
		services = append(services, message.GetServices()...)
	}

	nodes, err := safe.StateListAll[*talosresk8s.NodeStatus](ctx, client.State())
	if err != nil {
		return state, fmt.Errorf("list node statuses: %w", err)
	}

	state = nodeRuntimeFromServices(services)
	state.version = version

	for node := range nodes.All() {
		state.notReady = !node.TypedSpec().NodeReady
	}

	return state, nil
}

// nodeRuntimeFromServices reads containerd and the kubelet from a node's services. Health
// checks add events in the running state, so only the other states mark a stop or a start.
func nodeRuntimeFromServices(services []*machineapi.ServiceInfo) nodeRuntimeState {
	var (
		state   nodeRuntimeState
		healthy int
	)

	for _, service := range services {
		if service.GetId() != containerRuntimeService && service.GetId() != kubeletService {
			continue
		}

		if service.GetState() == serviceStateRunning && service.GetHealth().GetHealthy() &&
			!service.GetHealth().GetUnknown() {
			healthy++
		}

		for _, event := range service.GetEvents().GetEvents() {
			at := event.GetTs().AsTime()
			if event.GetState() != serviceStateRunning && at.After(state.launchedAt) {
				state.launchedAt = at
			}
		}
	}

	state.running = healthy == nodeRuntimeServices

	return state
}
