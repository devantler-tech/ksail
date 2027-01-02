package talosprovisioner

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const runtimeTestVersion = "v1.14.6"

// runtimeNode is a fake node: states are what successive reads return, and the last one
// repeats.
type runtimeNode struct {
	states []nodeRuntimeState
	errs   map[int]error
	reads  int
}

func (n *runtimeNode) read(context.Context, string) (nodeRuntimeState, error) {
	read := n.reads
	n.reads++

	err := n.errs[read]
	if err != nil {
		return nodeRuntimeState{}, err
	}

	return n.states[min(read, len(n.states)-1)], nil
}

func runtimeProvisioner(nodes map[string]*runtimeNode) *Provisioner {
	return &Provisioner{
		logWriter:     io.Discard,
		apiServerRoll: defaultAPIServerRoll(),
		nodeRuntimeReader: func(ctx context.Context, nodeIP string) (nodeRuntimeState, error) {
			return nodes[nodeIP].read(ctx, nodeIP)
		},
		talosAPIRetry: talosAPIRetryConfig{
			maxAttempts: 2, baseWait: time.Millisecond, maxWait: time.Millisecond,
		},
	}
}

func runtimeStates() (nodeRuntimeState, nodeRuntimeState, nodeRuntimeState) {
	launched := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	before := nodeRuntimeState{version: runtimeTestVersion, launchedAt: launched, running: true}

	stopped := before
	stopped.launchedAt = launched.Add(time.Hour)
	stopped.running = false

	back := before
	back.launchedAt = launched.Add(time.Hour + 5*time.Second)

	return before, stopped, back
}

func TestApplyAndSettleNodeRuntimeWaitsForARestart(t *testing.T) {
	t.Parallel()

	before, stopped, back := runtimeStates()
	notReady := back
	notReady.notReady = true

	tests := map[string]struct {
		states   []nodeRuntimeState
		errs     map[int]error
		wantWait time.Duration
	}{
		"containerd keeps running": {
			states:   []nodeRuntimeState{before},
			wantWait: 7 * apiServerRollInterval, // the first read after the render window
		},
		"containerd restarts": {
			states:   []nodeRuntimeState{before, before, stopped, back},
			wantWait: 2*apiServerRollInterval + apiServerStableWindow,
		},
		"Kubernetes sees the node as not ready for a while": {
			states:   []nodeRuntimeState{before, stopped, back, notReady, back},
			wantWait: 3*apiServerRollInterval + apiServerStableWindow,
		},
		"a failed read starts the window again": {
			states:   []nodeRuntimeState{before, stopped, back},
			errs:     map[int]error{4: errRollRead},
			wantWait: 4*apiServerRollInterval + apiServerStableWindow,
		},
		"containerd restarts twice": {
			states:   []nodeRuntimeState{before, back, stopped, back},
			wantWait: 2*apiServerRollInterval + apiServerStableWindow,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				node := &runtimeNode{states: test.states, errs: test.errs}
				prov := runtimeProvisioner(map[string]*runtimeNode{"10.0.0.5": node})
				started := time.Now()

				err := prov.applyAndSettleNodeRuntime(
					t.Context(), nodeWithRole{IP: "10.0.0.5", Role: RoleWorker},
					rollConfig(t, false), rollConfig(t, true), func() error { return nil },
				)
				require.NoError(t, err)
				assert.Equal(t, test.wantWait, time.Since(started))
			})
		})
	}
}

func TestApplyAndSettleNodeRuntimeStopsAtANodeThatDoesNotComeBack(t *testing.T) {
	t.Parallel()

	before, stopped, back := runtimeStates()
	notReady := back
	notReady.notReady = true

	tests := map[string]nodeRuntimeState{
		"containerd does not run": stopped,
		"the node is not ready":   notReady,
	}

	for name, stuck := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				first := &runtimeNode{states: []nodeRuntimeState{before, stuck}}
				second := &runtimeNode{states: []nodeRuntimeState{before}}
				prov := runtimeProvisioner(map[string]*runtimeNode{
					"10.0.0.5": first, "10.0.0.6": second,
				})

				var applied []string

				err := prov.applyNodesInOrder(t.Context(), []nodeWithRole{
					{IP: "10.0.0.5", Role: RoleWorker}, {IP: "10.0.0.6", Role: RoleWorker},
				}, func(node nodeWithRole) error {
					return prov.applyAndSettleNodeRuntime(
						t.Context(), node, rollConfig(t, false), rollConfig(t, true),
						func() error {
							applied = append(applied, node.IP)

							return nil
						},
					)
				})
				require.ErrorIs(t, err, errAPIServerRollStopped)
				require.ErrorIs(t, err, errNodeRuntimeUnsettled)
				assert.Equal(t, []string{"10.0.0.5"}, applied)
			})
		})
	}
}

// A second update finds the node an earlier one stopped at with its new config already in
// place. The next node must still not restart beside it.
func TestApplyAndSettleNodeRuntimeRemembersAnUnsettledNode(t *testing.T) {
	t.Parallel()

	before, stopped, _ := runtimeStates()
	prov := runtimeProvisioner(map[string]*runtimeNode{
		"10.0.0.5": {states: []nodeRuntimeState{stopped}},
		"10.0.0.6": {states: []nodeRuntimeState{before}},
	})
	applied := 0
	apply := func() error {
		applied++

		return nil
	}

	err := prov.applyAndSettleNodeRuntime(
		t.Context(), nodeWithRole{IP: "10.0.0.5", Role: RoleWorker},
		rollConfig(t, true), rollConfig(t, true), apply,
	)
	require.NoError(t, err)

	err = prov.applyAndSettleNodeRuntime(
		t.Context(), nodeWithRole{IP: "10.0.0.6", Role: RoleWorker},
		rollConfig(t, false), rollConfig(t, true), apply,
	)
	require.ErrorIs(t, err, errAPIServerRollStopped)
	require.ErrorContains(t, err, "10.0.0.5")
	assert.Equal(t, 1, applied)
}

// A node that was not ready before the change is not expected to become ready.
func TestApplyAndSettleNodeRuntimeAcceptsANodeThatWasNotReady(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		before, _, back := runtimeStates()
		before.notReady, back.notReady = true, true

		err := runtimeProvisioner(map[string]*runtimeNode{
			"10.0.0.5": {states: []nodeRuntimeState{before, back}},
		}).applyAndSettleNodeRuntime(
			t.Context(), nodeWithRole{IP: "10.0.0.5", Role: RoleWorker},
			rollConfig(t, false), rollConfig(t, true), func() error { return nil },
		)
		require.NoError(t, err)
	})
}

// Talos 1.13 and older leave containerd alone, so nothing is waited for.
func TestApplyAndSettleNodeRuntimeSkipsOlderTalos(t *testing.T) {
	t.Parallel()

	before, _, _ := runtimeStates()
	before.version = "v1.13.14"
	node := &runtimeNode{states: []nodeRuntimeState{before}}

	err := runtimeProvisioner(map[string]*runtimeNode{"10.0.0.5": node}).applyAndSettleNodeRuntime(
		t.Context(), nodeWithRole{IP: "10.0.0.5", Role: RoleWorker},
		rollConfig(t, false), rollConfig(t, true), func() error { return nil },
	)
	require.NoError(t, err)
	assert.Equal(t, 1, node.reads)
}

func TestApplyAndSettleNodeRuntimeErrors(t *testing.T) {
	t.Parallel()

	before, _, _ := runtimeStates()
	unknown := before
	unknown.version = "unknown"

	tests := map[string]struct {
		role     string
		node     runtimeNode
		applyErr error
		wantStop bool
		applies  int
	}{
		"worker unreadable": {
			role: RoleWorker,
			node: runtimeNode{errs: map[int]error{0: errRollRead, 1: errRollRead}},
		},
		"control plane unreadable": {
			role:     RoleControlPlane,
			node:     runtimeNode{errs: map[int]error{0: errRollRead, 1: errRollRead}},
			wantStop: true,
		},
		"worker with an unknown version": {
			role: RoleWorker, node: runtimeNode{states: []nodeRuntimeState{unknown}},
		},
		"worker refuses the config": {
			role: RoleWorker, node: runtimeNode{states: []nodeRuntimeState{before}},
			applyErr: errRollApply, wantStop: true, applies: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			applies := 0

			err := runtimeProvisioner(map[string]*runtimeNode{
				"10.0.0.5": &test.node,
			}).applyAndSettleNodeRuntime(
				t.Context(), nodeWithRole{IP: "10.0.0.5", Role: test.role},
				rollConfig(t, false), rollConfig(t, true), func() error {
					applies++

					return test.applyErr
				},
			)
			require.Error(t, err)
			assert.Equal(t, test.wantStop, errors.Is(err, errAPIServerRollStopped))
			assert.Equal(t, test.applies, applies)
		})
	}
}

func TestNodeRuntimeFromServices(t *testing.T) {
	t.Parallel()

	started := time.Date(2027, 1, 2, 18, 0, 0, 0, time.UTC)
	service := func(name, state string, healthy bool, at time.Time) *machineapi.ServiceInfo {
		return &machineapi.ServiceInfo{
			Id: name, State: state,
			Health: &machineapi.ServiceHealth{Healthy: healthy},
			Events: &machineapi.ServiceEvents{Events: []*machineapi.ServiceEvent{
				{State: "Preparing", Ts: timestamppb.New(at)},
				// A health check reports in the running state and is no restart.
				{State: "Running", Ts: timestamppb.New(at.Add(time.Hour))},
			}},
		}
	}

	tests := map[string]struct {
		services []*machineapi.ServiceInfo
		want     nodeRuntimeState
	}{
		"both run": {
			services: []*machineapi.ServiceInfo{
				service("cri", "Running", true, started),
				service("kubelet", "Running", true, started.Add(time.Second)),
				service("apid", "Running", true, started.Add(time.Minute)),
			},
			want: nodeRuntimeState{launchedAt: started.Add(time.Second), running: true},
		},
		"the kubelet waits for containerd": {
			services: []*machineapi.ServiceInfo{
				service("cri", "Running", true, started),
				service("kubelet", "Waiting", true, started),
			},
			want: nodeRuntimeState{launchedAt: started},
		},
		"containerd fails its health check": {
			services: []*machineapi.ServiceInfo{
				service("cri", "Running", false, started),
				service("kubelet", "Running", true, started),
			},
			want: nodeRuntimeState{launchedAt: started},
		},
		"a service is missing": {
			services: []*machineapi.ServiceInfo{service("cri", "Running", true, started)},
			want:     nodeRuntimeState{launchedAt: started},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			assert.Equal(t, test.want, nodeRuntimeFromServices(test.services))
		})
	}
}

// signInConfig is a worker config that signs in to a registry with the given password.
func signInConfig(t *testing.T, password string) talosconfig.Provider {
	t.Helper()

	config, err := configloader.NewFromBytes([]byte(`apiVersion: v1alpha1
kind: RegistryAuthConfig
name: registry.example.com
username: robot
password: ` + password + "\n"))
	require.NoError(t, err)

	return config
}

// A new registry password restarts containerd on every worker. The second worker must keep
// its containerd until the first one is ready again.
func TestApplyAndSettleNodeRuntimeChangesASignInOneWorkerAtATime(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		before, stopped, back := runtimeStates()
		prov := runtimeProvisioner(map[string]*runtimeNode{
			"10.0.0.5": {states: []nodeRuntimeState{before, stopped, back}},
			"10.0.0.6": {states: []nodeRuntimeState{before, stopped, back}},
		})
		started := time.Now()
		applied := map[string]time.Duration{}

		for _, nodeIP := range []string{"10.0.0.5", "10.0.0.6"} {
			err := prov.applyAndSettleNodeRuntime(
				t.Context(), nodeWithRole{IP: nodeIP, Role: RoleWorker},
				signInConfig(t, "first"), signInConfig(t, "second"), func() error {
					applied[nodeIP] = time.Since(started)

					return nil
				},
			)
			require.NoError(t, err)
		}

		assert.Equal(t, map[string]time.Duration{
			"10.0.0.5": 0,
			"10.0.0.6": apiServerRollInterval + apiServerStableWindow,
		}, applied)
	})
}
