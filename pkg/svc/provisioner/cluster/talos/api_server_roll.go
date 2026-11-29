package talosprovisioner

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/cosi-project/runtime/pkg/safe"
	cosistate "github.com/cosi-project/runtime/pkg/state"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configdiff"
	talosresk8s "github.com/siderolabs/talos/pkg/machinery/resources/k8s"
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

	before, err := p.apiServerStateReader(ctx, node.IP)
	if err != nil {
		return fmt.Errorf(
			"%w: read kube-apiserver state before applying config: %w",
			errAPIServerRollStopped, err,
		)
	}

	err = apply()
	if err != nil {
		return err
	}

	err = p.waitForAPIServerRoll(ctx, node.IP, before)
	if err != nil {
		return fmt.Errorf("%w: %w", errAPIServerRollStopped, err)
	}

	return nil
}

// waitForAPIServerRoll waits until Talos has rendered a kube-apiserver definition
// newer than before, the kubelet runs it, and it stayed ready for the stable
// window. The window covers a second render: the files kube-apiserver reads are
// rendered separately from its arguments. It returns at once after the render
// window when nothing was rendered.
func (p *Provisioner) waitForAPIServerRoll(
	ctx context.Context,
	nodeIP string,
	before apiServerState,
) error {
	started := time.Now()
	lastErr := errAPIServerRolling

	var settledSince time.Time

	settledVersion := ""
	rendered := false

	for {
		state, err := p.apiServerStateReader(ctx, nodeIP)

		switch {
		case err != nil:
			lastErr = err
			settledSince = time.Time{}
		case state.renderedVersion != before.renderedVersion:
			rendered = true

			if !state.runsRendered() || state.renderedVersion != settledVersion {
				settledSince = time.Time{}
				lastErr = errAPIServerRolling
			}

			if state.runsRendered() && settledSince.IsZero() {
				settledSince = time.Now()
				settledVersion = state.renderedVersion

				_, _ = fmt.Fprintf(
					p.logWriter, "  ⏳ Waiting for kube-apiserver on %s to stay ready\n", nodeIP,
				)
			}
		}

		elapsed := time.Since(started)

		switch {
		case !settledSince.IsZero() && time.Since(settledSince) >= p.apiServerRoll.stableWindow:
			return nil
		case !rendered && err == nil && elapsed >= p.apiServerRoll.renderWindow:
			return nil
		case elapsed >= p.apiServerRoll.timeout:
			return fmt.Errorf(
				"wait %s for kube-apiserver on %s: %w", p.apiServerRoll.timeout, nodeIP, lastErr,
			)
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf("wait for kube-apiserver on %s: %w", nodeIP, ctx.Err())
		case <-time.After(p.apiServerRoll.interval):
		}
	}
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

	for status := range statuses.All() {
		startedAt, ready, found, decodeErr := apiServerContainer(status.TypedSpec().PodStatus)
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

	var status corev1.PodStatus

	err = json.Unmarshal(raw, &status)
	if err != nil {
		return time.Time{}, false, false, fmt.Errorf("decode static pod status: %w", err)
	}

	for _, container := range status.ContainerStatuses {
		if container.Name != talosresk8s.APIServerID || container.State.Running == nil {
			continue
		}

		startedAt := container.State.Running.StartedAt.Time

		return startedAt, container.Ready, true, nil
	}

	return time.Time{}, false, false, nil
}
