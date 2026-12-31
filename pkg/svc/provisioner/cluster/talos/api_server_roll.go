package talosprovisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"slices"
	"strconv"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	cosistate "github.com/cosi-project/runtime/pkg/state"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	talosresk8s "github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
)

const (
	// apiServerRenderWindow is how long Talos gets to render a new kube-apiserver
	// static pod after a config change. Rendering is a local controller step that
	// takes seconds; when nothing is rendered in this window, the change does not
	// touch kube-apiserver and no restart follows.
	apiServerRenderWindow = 20 * time.Second

	// apiServerRollTimeout bounds the wait for one control plane's kube-apiserver.
	apiServerRollTimeout = 5 * time.Minute

	// apiServerRollInterval spaces the reads of the settle wait. Talos itself
	// refreshes the static pod status every 15 seconds.
	apiServerRollInterval = 3 * time.Second

	// apiServerReadTimeout bounds one read of a node's kube-apiserver state.
	apiServerReadTimeout = 20 * time.Second

	// noRenderedVersion matches no state a node reports, so a wait that starts from it
	// never takes a missing kube-apiserver for an unaffected one.
	noRenderedVersion = "none"
)

var (
	// errAPIServerRollStopped reports that a control plane's kube-apiserver did not
	// come back on its new configuration, so the remaining nodes were left alone.
	errAPIServerRollStopped = errors.New("stopped before the remaining nodes")

	// errAPIServerRolling reports a kube-apiserver that still has to settle.
	errAPIServerRolling = errors.New("kube-apiserver has not settled on its new configuration")
)

// apiServerState is what one control-plane node reports about its kube-apiserver.
type apiServerState struct {
	// renderedVersion identifies the static pod definition Talos rendered last.
	renderedVersion string
	// renderedAt is when Talos rendered it, by the node's own clock.
	renderedAt time.Time
	// startedAt is when the running container started, by the same clock.
	startedAt time.Time
	// ready is the container's readiness.
	ready bool
}

// runsRendered reports whether the running container is ready and was started for
// the rendered definition. Container start times carry whole seconds only.
func (s apiServerState) runsRendered() bool {
	return s.renderedVersion != "" && s.ready &&
		!s.startedAt.Before(s.renderedAt.Truncate(time.Second))
}

// startAmbiguous reports whether the container started in the second its definition
// was rendered in, so whole-second start times cannot order the two.
func (s apiServerState) startAmbiguous() bool {
	return s.startedAt.Equal(s.renderedAt.Truncate(time.Second))
}

// sameRender reports whether both states name the same rendered definition. The
// version alone is not enough: Talos restarts it when it recreates the pod.
func (s apiServerState) sameRender(other apiServerState) bool {
	return s.renderedVersion == other.renderedVersion && s.renderedAt.Equal(other.renderedAt)
}

// apiServerRoll holds the timing of the settle wait, so tests can shorten it.
type apiServerRoll struct {
	renderWindow time.Duration
	stableWindow time.Duration
	timeout      time.Duration
	interval     time.Duration
}

func defaultAPIServerRoll() apiServerRoll {
	return apiServerRoll{
		renderWindow: apiServerRenderWindow,
		stableWindow: apiServerStableWindow,
		timeout:      apiServerRollTimeout,
		interval:     apiServerRollInterval,
	}
}

// applyAndSettleAPIServer runs apply for a node and, when it changes a control
// plane's config, waits until that node's kube-apiserver runs the new
// configuration. Talos restarts kube-apiserver for such a change without telling
// the caller, so pushing to the next control plane straight away takes every
// kube-apiserver down at the same time (#8633).
//
// The returned error wraps errAPIServerRollStopped when no further node may be
// changed.
func (p *Provisioner) applyAndSettleAPIServer(
	ctx context.Context,
	node nodeWithRole,
	running, desired talosconfig.Provider,
	apply func() error,
) error {
	if node.Role != RoleControlPlane {
		return apply()
	}

	// Compared with the secrets in place, never printed: a changed secret restarts
	// kube-apiserver as well.
	diff, err := configdiff.DiffConfigs(running, desired)
	if err != nil {
		return stopAPIServerRoll(node, "compare config with the running node", err)
	}

	before, err := p.readAPIServerStateWithRetry(ctx, node.IP)
	if err != nil {
		return stopAPIServerRoll(node, "read kube-apiserver state", err)
	}

	serves, err := p.servingCheck(ctx, node.IP, running, desired)
	if err != nil {
		return stopAPIServerRoll(node, "prepare the kube-apiserver check", err)
	}

	if diff == "" {
		return p.applyUnchangedControlPlane(ctx, node, serves, apply)
	}

	// Any error stops the roll. Talos stores a config before it answers, so an error
	// is no proof that the node still runs the old one.
	err = apply()
	if err != nil {
		return stopAPIServerRoll(node, "apply config", err)
	}

	err = p.waitForAPIServerRoll(ctx, node.IP, before, serves)
	if err != nil {
		return stopAPIServerRoll(node, "wait for kube-apiserver", err)
	}

	return nil
}

// applyUnchangedControlPlane applies a config the node already carries. An earlier
// roll may have stopped at this very node, so its kube-apiserver must run and serve
// what Talos rendered before any other control plane is changed.
func (p *Provisioner) applyUnchangedControlPlane(
	ctx context.Context,
	node nodeWithRole,
	serves func(ctx context.Context) error,
	apply func() error,
) error {
	err := apply()
	if err != nil {
		return stopAPIServerRoll(node, "apply config", err)
	}

	// Read after the apply: the server may have gone down since it was first looked at.
	// One reading settles it only when the server itself answers: the node reports a
	// container that keeps crashing as ready while it runs.
	state, err := p.readAPIServerState(ctx, node.IP)
	if err == nil && serves != nil && !state.startAmbiguous() &&
		p.checkAPIServerRuns(ctx, state, serves) == nil {
		return nil
	}

	err = p.waitForAPIServerRoll(
		ctx, node.IP, apiServerState{renderedVersion: noRenderedVersion}, serves,
	)
	if err != nil {
		return stopAPIServerRoll(node, "wait for kube-apiserver", err)
	}

	return nil
}

func stopAPIServerRoll(node nodeWithRole, action string, err error) error {
	return fmt.Errorf("%w: %s on %s: %w", errAPIServerRollStopped, action, node.IP, err)
}

// stopAtUnreadControlPlane stops the roll at a control plane whose kube-apiserver was
// not inspected: an earlier roll may have stopped there, so changing the next one could
// take two down. A worker cannot, so the update goes on.
func stopAtUnreadControlPlane(node nodeWithRole, action string, err error) error {
	if node.Role != RoleControlPlane {
		return nil
	}

	return stopAPIServerRoll(node, action, err)
}

// servingCheck returns a check that the node's kube-apiserver is ready under the
// desired endpoint, or nil when this machine reaches no API server: the node does not
// answer under its current endpoint even before the change, nor did any other. Talos 1.13 and v1alpha1 configs give
// kube-apiserver no readiness probe, so its container counts as ready as soon as it
// runs; only its own answer shows that it serves.
func (p *Provisioner) servingCheck(
	ctx context.Context,
	nodeIP string,
	running, desired talosconfig.Provider,
) (func(ctx context.Context) error, error) {
	var ready func(ctx context.Context, serverName string) error

	err := p.retryTransientTalosAPICall(ctx, nodeIP, "kube-apiserver credentials read",
		func(ctx context.Context) error {
			var probeErr error

			ready, probeErr = p.apiServerProbe(ctx, nodeIP)

			return probeErr
		})
	if err != nil {
		return nil, err
	}

	check := func(config talosconfig.Provider) func(ctx context.Context) error {
		serverName := clusterEndpointHostname(config)

		return func(ctx context.Context) error {
			ctx, cancel := context.WithTimeout(ctx, apiServerHandshakeTimeout)
			defer cancel()

			return ready(ctx, serverName)
		}
	}

	if apiServerAnswered(check(running)(ctx)) {
		p.reachesAPIServers = true
	}

	if !p.reachesAPIServers {
		p.logf("  ⓘ %s does not answer the Kubernetes API from here; "+
			"relying on what the node reports\n", nodeIP)

		return nil, nil //nolint:nilnil // no check is a valid answer, documented above
	}

	return check(desired), nil
}

// apiServerAnswered reports whether a readiness request reached the API server. A
// refusal or a not-ready answer is an answer: only a failed connection says that this
// machine cannot tell.
func apiServerAnswered(err error) bool {
	var answer *apierrors.StatusError

	return err == nil || errors.As(err, &answer)
}

// newAPIServerProbe returns a check that asks one node's kube-apiserver, and no
// other, whether it is ready.
func (p *Provisioner) newAPIServerProbe(
	ctx context.Context,
	nodeIP string,
) (func(ctx context.Context, serverName string) error, error) {
	ctx, cancel := context.WithTimeout(ctx, apiServerReadTimeout)
	defer cancel()

	client, err := p.createTalosClient(ctx, nodeIP)
	if err != nil {
		return nil, fmt.Errorf("create Talos client: %w", err)
	}

	defer client.Close() //nolint:errcheck

	kubeconfig, err := client.Kubeconfig(ctx)
	if err != nil {
		return nil, fmt.Errorf("read kubeconfig: %w", err)
	}

	config, err := clientcmd.RESTConfigFromKubeConfig(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("parse kubeconfig: %w", err)
	}

	address := net.JoinHostPort(nodeIP, strconv.Itoa(kubernetesAPIPort))

	return func(ctx context.Context, serverName string) error {
		return askAPIServerReady(ctx, config, address, serverName)
	}, nil
}

// askAPIServerReady requests /readyz from the kube-apiserver at address, verifying
// its certificate for serverName.
func askAPIServerReady(
	ctx context.Context,
	config *rest.Config,
	address, serverName string,
) error {
	nodeConfig := rest.CopyConfig(config)
	nodeConfig.Host = "https://" + address
	nodeConfig.ServerName = serverName

	client, err := kubernetes.NewForConfig(nodeConfig)
	if err != nil {
		return fmt.Errorf("create Kubernetes client: %w", err)
	}

	err = client.Discovery().RESTClient().Get().AbsPath("/readyz").MaxRetries(0).Do(ctx).Error()
	if err != nil {
		return fmt.Errorf("ask kube-apiserver whether it is ready: %w", err)
	}

	return nil
}

func (p *Provisioner) readAPIServerStateWithRetry(
	ctx context.Context,
	nodeIP string,
) (apiServerState, error) {
	var state apiServerState

	err := p.retryTransientTalosAPICall(ctx, nodeIP, "kube-apiserver state read",
		func(ctx context.Context) error {
			var readErr error

			state, readErr = p.readAPIServerState(ctx, nodeIP)

			return readErr
		})

	return state, err
}

// readAPIServerState bounds one read, so a connection that swallows traffic cannot
// outlast the wait it belongs to.
func (p *Provisioner) readAPIServerState(
	ctx context.Context,
	nodeIP string,
) (apiServerState, error) {
	ctx, cancel := context.WithTimeout(ctx, apiServerReadTimeout)
	defer cancel()

	return p.apiServerStateReader(ctx, nodeIP)
}

// waitForAPIServerRoll waits until Talos has rendered a kube-apiserver definition
// other than before's, the kubelet runs it, and the same container stayed ready and
// serving for the stable window. The window covers a second render: the files
// kube-apiserver reads are rendered separately from its arguments. When
// nothing is rendered it returns after the render window, unless kube-apiserver does
// not run or serve: the next one must not go down beside it.
func (p *Provisioner) waitForAPIServerRoll(
	ctx context.Context,
	nodeIP string,
	before apiServerState,
	serves func(ctx context.Context) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.apiServerRoll.timeout)
	defer cancel()

	watch := apiServerWatch{
		roll: p.apiServerRoll, before: before, last: before, started: time.Now(),
	}
	lastErr := errAPIServerRolling

	for {
		state, err := p.readAPIServerState(ctx, nodeIP)
		if err == nil {
			watch.observe(state)
			err = errors.Join(watch.checkReplaced(state), p.checkAPIServerRuns(ctx, state, serves))
		}

		if watch.done(state, err) {
			if p.stillReports(ctx, nodeIP, state) {
				return nil
			}

			watch.restart()
		}

		// A read cut short by the deadline says nothing about the server.
		if err != nil && ctx.Err() == nil {
			lastErr = err
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"kube-apiserver on %s did not settle within %s: %w",
				nodeIP, p.apiServerRoll.timeout, lastErr,
			)
		case <-time.After(p.apiServerRoll.interval):
		}
	}
}

// stillReports reads the node once more, so a definition rendered while the last
// observation was being made is not taken for the settled one.
func (p *Provisioner) stillReports(
	ctx context.Context,
	nodeIP string,
	state apiServerState,
) bool {
	confirmed, err := p.readAPIServerState(ctx, nodeIP)

	return err == nil && confirmed == state
}

// apiServerWatch follows one control plane from the config change until its
// kube-apiserver settled or turned out not to be affected.
type apiServerWatch struct {
	roll         apiServerRoll
	before       apiServerState
	last         apiServerState
	superseded   time.Time
	started      time.Time
	rendered     bool
	settled      apiServerState
	settledSince time.Time
}

// observe records whether a definition other than before's is rendered, and which
// container ran when the rendered definition was replaced by the current one.
func (w *apiServerWatch) observe(state apiServerState) {
	w.rendered = !state.sameRender(w.before)

	if !state.sameRender(w.last) && !w.last.startedAt.IsZero() {
		w.superseded = w.last.startedAt
	}

	w.last = state
}

// checkReplaced reports a container that already ran under an earlier definition. Its
// start time can pass for a later one when both fall in the same second.
func (w *apiServerWatch) checkReplaced(state apiServerState) error {
	if !w.superseded.IsZero() && state.startedAt.Equal(w.superseded) {
		return errAPIServerRolling
	}

	return nil
}

// restart begins the stable window again.
func (w *apiServerWatch) restart() {
	w.settledSince = time.Time{}
}

// done takes one observation, whose error says why kube-apiserver does not yet run
// its definition, and reports whether the wait is over.
func (w *apiServerWatch) done(state apiServerState, err error) bool {
	if err != nil {
		w.restart()

		return false
	}

	if !w.rendered {
		return time.Since(w.started) >= w.roll.renderWindow
	}

	if w.settledSince.IsZero() || state != w.settled {
		w.settledSince, w.settled = time.Now(), state
	}

	return time.Since(w.settledSince) >= w.roll.stableWindow
}

// checkAPIServerRuns reports why the node's kube-apiserver does not yet run and
// serve the rendered definition, or nil when it does.
func (p *Provisioner) checkAPIServerRuns(
	ctx context.Context,
	state apiServerState,
	serves func(ctx context.Context) error,
) error {
	if !state.runsRendered() {
		return errAPIServerRolling
	}

	if serves == nil {
		return nil
	}

	return serves(ctx)
}

// fetchAPIServerState reads the node's rendered kube-apiserver static pod and the
// status of the container running it, through the node's own Talos API. A pod or
// container that does not exist is an empty part of the state, never an error: an
// update must still be able to repair a kube-apiserver that does not run.
//
// The container is read before the definition, so a definition rendered between the two
// reads is seen beside the old container and never hidden by it.
func (p *Provisioner) fetchAPIServerState(
	ctx context.Context,
	nodeIP string,
) (apiServerState, error) {
	var state apiServerState

	client, err := p.createTalosClient(ctx, nodeIP)
	if err != nil {
		return state, fmt.Errorf("create Talos client: %w", err)
	}

	defer client.Close() //nolint:errcheck

	statuses, err := safe.StateListAll[*talosresk8s.StaticPodStatus](ctx, client.State())
	if err != nil {
		return state, fmt.Errorf("list static pod statuses: %w", err)
	}

	for podStatus := range statuses.All() {
		startedAt, ready, found, decodeErr := apiServerContainer(podStatus.TypedSpec().PodStatus)
		if decodeErr != nil {
			return state, decodeErr
		}

		if found {
			state.startedAt = startedAt
			state.ready = ready

			break
		}
	}

	pod, err := safe.StateGet[*talosresk8s.StaticPod](
		ctx, client.State(),
		talosresk8s.NewStaticPod(talosresk8s.NamespaceName, talosresk8s.APIServerID).Metadata(),
	)
	if err != nil && !cosistate.IsNotFoundError(err) {
		return state, fmt.Errorf("read rendered kube-apiserver pod: %w", err)
	}

	if err == nil {
		state.renderedVersion = pod.Metadata().Version().String()
		state.renderedAt = pod.Metadata().Updated()
	}

	return state, nil
}

// apiServerContainer finds the kube-apiserver container in a static pod status.
// It reports found only for a running container, so a pod between two containers
// never supplies a start time.
func apiServerContainer(podStatus map[string]any) (time.Time, bool, bool, error) {
	raw, err := json.Marshal(podStatus)
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("encode static pod status: %w", err)
	}

	var decoded corev1.PodStatus

	err = json.Unmarshal(raw, &decoded)
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("decode static pod status: %w", err)
	}

	for _, container := range decoded.ContainerStatuses {
		if container.Name != talosresk8s.APIServerID || container.State.Running == nil {
			continue
		}

		startedAt := container.State.Running.StartedAt.Time

		return startedAt, container.Ready, true, nil
	}

	return time.Time{}, false, false, nil
}

// applyNodesInOrder applies to one node after the other, unsettled control planes
// first, and stops at the first error, so no node after a control plane that did not
// settle is touched.
func (p *Provisioner) applyNodesInOrder(
	ctx context.Context,
	nodes []nodeWithRole,
	apply func(node nodeWithRole) error,
) error {
	for _, node := range p.unsettledFirst(ctx, nodes) {
		err := apply(node)
		if err != nil {
			return err
		}
	}

	return nil
}

// Ranks order the control planes of a roll.
const (
	rankNotRunning = iota
	rankNotServing
	rankSettled
)

// unsettledFirst moves control planes whose kube-apiserver does not run or does not
// serve to the front. An earlier roll may have stopped at one of them, and changing
// another first would take two down. Nodes of one rank keep their order.
func (p *Provisioner) unsettledFirst(ctx context.Context, nodes []nodeWithRole) []nodeWithRole {
	ranked := make([][]nodeWithRole, rankSettled+1)

	for _, node := range nodes {
		rank := rankSettled
		if node.Role == RoleControlPlane {
			rank = p.controlPlaneRank(ctx, node.IP)
		}

		ranked[rank] = append(ranked[rank], node)
	}

	return slices.Concat(ranked...)
}

// controlPlaneRank tells a kube-apiserver that does not run apart from one that does
// not serve, so the first is still found by a machine that cannot reach the Kubernetes
// API of any node.
func (p *Provisioner) controlPlaneRank(ctx context.Context, nodeIP string) int {
	state, err := p.readAPIServerStateWithRetry(ctx, nodeIP)
	if err != nil || !state.runsRendered() {
		return rankNotRunning
	}

	running, err := p.nodeConfigFetcher(ctx, nodeIP)
	if err != nil {
		return rankNotRunning
	}

	serves, err := p.servingCheck(ctx, nodeIP, running, running)
	if err != nil || serves == nil || serves(ctx) != nil {
		return rankNotServing
	}

	return rankSettled
}
