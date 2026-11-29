package talosprovisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"strconv"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	cosistate "github.com/cosi-project/runtime/pkg/state"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	talosresk8s "github.com/siderolabs/talos/pkg/machinery/resources/k8s"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	corev1 "k8s.io/api/core/v1"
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
	return s.ready && !s.startedAt.Before(s.renderedAt.Truncate(time.Second))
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
// changed. An error from apply itself is returned unchanged.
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
		return fmt.Errorf("compare config with the running node: %w", err)
	}

	if diff == "" {
		return apply()
	}

	var before apiServerState

	err = p.retryTransientTalosAPICall(ctx, node.IP, "kube-apiserver state read",
		func(ctx context.Context) error {
			var readErr error

			before, readErr = p.readAPIServerState(ctx, node.IP)

			return readErr
		})
	if err != nil {
		return fmt.Errorf(
			"%w: read kube-apiserver state of %s before applying config: %w",
			errAPIServerRollStopped, node.IP, err,
		)
	}

	serves := p.apiServerProbeFor(ctx, node.IP, desired)

	err = apply()
	if err != nil {
		if nodeMayHaveAccepted(err) {
			return fmt.Errorf("%w: %s may have taken the config: %w",
				errAPIServerRollStopped, node.IP, err)
		}

		return err
	}

	err = p.waitForAPIServerRoll(ctx, node.IP, before, serves)
	if err != nil {
		return fmt.Errorf("%w: %w", errAPIServerRollStopped, err)
	}

	return nil
}

// nodeMayHaveAccepted reports whether a failed apply leaves open whether the node
// took the config: Talos stores it before it answers, so a lost answer is no refusal.
func nodeMayHaveAccepted(err error) bool {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		isTransientTalosAPIError(err) || errors.Is(err, errRetriesExhausted) {
		return true
	}

	switch status.Code(err) { //nolint:exhaustive // every other code is the node's own answer
	case codes.Unavailable, codes.DeadlineExceeded, codes.Canceled, codes.Aborted:
		return true
	default:
		return false
	}
}

// apiServerProbeFor returns a check that the node's kube-apiserver answers, or nil
// when it does not answer this machine even before the change. Talos 1.13 and
// v1alpha1 configs give kube-apiserver no readiness probe, so its container counts
// as ready as soon as it runs; only a connection shows that it serves.
func (p *Provisioner) apiServerProbeFor(
	ctx context.Context,
	nodeIP string,
	desired talosconfig.Provider,
) func(ctx context.Context) error {
	caConfig := desired.K8sAPIServerCAConfig()
	if caConfig == nil || caConfig.IssuingCA() == nil {
		return nil
	}

	caPEM := caConfig.IssuingCA().Crt
	serverName := clusterEndpointHostname(desired)

	probe := func(ctx context.Context) error {
		ctx, cancel := context.WithTimeout(ctx, apiServerHandshakeTimeout)
		defer cancel()

		return p.apiServerProbe(ctx, nodeIP, serverName, caPEM)
	}

	if probe(ctx) != nil {
		p.logf("  ⓘ %s does not answer the Kubernetes API from here; "+
			"relying on what the node reports\n", nodeIP)

		return nil
	}

	return probe
}

// probeAPIServer completes one TLS handshake with the node's kube-apiserver.
func probeAPIServer(ctx context.Context, nodeIP, serverName string, caPEM []byte) error {
	dialer, err := servingCertificateDialer(serverName, caPEM)
	if err != nil {
		return err
	}

	conn, err := dialer.DialContext(
		ctx, "tcp", net.JoinHostPort(nodeIP, strconv.Itoa(kubernetesAPIPort)),
	)
	if err != nil {
		return fmt.Errorf("connect to kube-apiserver: %w", err)
	}

	_ = conn.Close()

	return nil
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
// kube-apiserver reads are rendered separately from its arguments. It returns after
// the render window when nothing was rendered.
func (p *Provisioner) waitForAPIServerRoll(
	ctx context.Context,
	nodeIP string,
	before apiServerState,
	serves func(ctx context.Context) error,
) error {
	ctx, cancel := context.WithTimeout(ctx, p.apiServerRoll.timeout)
	defer cancel()

	watch := apiServerWatch{roll: p.apiServerRoll, before: before, started: time.Now()}
	lastErr := errAPIServerRolling

	for {
		state, err := p.readAPIServerState(ctx, nodeIP)
		if err == nil && watch.sawRender(state) {
			err = p.checkAPIServerRuns(ctx, state, serves)
		}

		if watch.done(state, err) {
			return nil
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

// apiServerWatch follows one control plane from the config change until its
// kube-apiserver settled or turned out not to be affected.
type apiServerWatch struct {
	roll         apiServerRoll
	before       apiServerState
	started      time.Time
	rendered     bool
	settled      apiServerState
	settledSince time.Time
}

// sawRender reports whether a new definition has been rendered since the change.
func (w *apiServerWatch) sawRender(state apiServerState) bool {
	w.rendered = !state.sameRender(w.before)

	return w.rendered
}

// done takes one observation, whose error says why kube-apiserver does not yet run
// its definition, and reports whether the wait is over.
func (w *apiServerWatch) done(state apiServerState, err error) bool {
	if err != nil {
		w.settledSince = time.Time{}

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

	pod, err := safe.StateGet[*talosresk8s.StaticPod](
		ctx, client.COSI,
		talosresk8s.NewStaticPod(talosresk8s.NamespaceName, talosresk8s.APIServerID).Metadata(),
	)
	if err != nil && !cosistate.IsNotFoundError(err) {
		return state, fmt.Errorf("read rendered kube-apiserver pod: %w", err)
	}

	if err == nil {
		state.renderedVersion = pod.Metadata().Version().String()
		state.renderedAt = pod.Metadata().Updated()
	}

	statuses, err := safe.StateListAll[*talosresk8s.StaticPodStatus](ctx, client.COSI)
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

// applyNodesInOrder applies to one node after the other and stops at the first
// error, so no node after a control plane that did not settle is touched.
func applyNodesInOrder(nodes []nodeWithRole, apply func(node nodeWithRole) error) error {
	for _, node := range nodes {
		err := apply(node)
		if err != nil {
			return err
		}
	}

	return nil
}
