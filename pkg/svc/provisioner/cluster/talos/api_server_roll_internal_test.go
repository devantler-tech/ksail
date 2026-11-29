package talosprovisioner

import (
	"context"
	"errors"
	"io"
	"testing"
	"testing/synctest"
	"time"

	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errRollRead  = errors.New("talos API unavailable")
	errRollApply = errors.New("node refused the config")
)

// rollNode is a fake control plane: steps are the states successive reads return,
// and the last one repeats.
type rollNode struct {
	steps []rollStep
	reads int
}

type rollStep struct {
	state apiServerState
	err   error
}

func (n *rollNode) read(context.Context, string) (apiServerState, error) {
	step := n.steps[min(n.reads, len(n.steps)-1)]
	n.reads++

	return step.state, step.err
}

func rollProvisioner(node *rollNode) *Provisioner {
	return &Provisioner{
		logWriter:            io.Discard,
		apiServerStateReader: node.read,
		apiServerRoll:        defaultAPIServerRoll(),
	}
}

func rollConfig(t *testing.T, debug bool) talosconfig.Provider {
	t.Helper()

	return container.NewV1Alpha1(&v1alpha1.Config{
		ConfigVersion: "v1alpha1",
		ConfigDebug:   &debug,
	})
}

func rollTimes() (time.Time, time.Time, time.Time) {
	renderedAt := time.Date(2026, 11, 28, 23, 55, 33, 900_000_000, time.UTC)

	return renderedAt.Add(-time.Hour), renderedAt, renderedAt.Add(50 * time.Second)
}

func TestWaitForAPIServerRoll(t *testing.T) {
	t.Parallel()

	oldStart, renderedAt, newStart := rollTimes()
	before := apiServerState{
		renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
	}
	oldProcess := apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: oldStart, ready: true,
	}
	notReady := apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart,
	}
	settled := apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
	}
	renderedAgain := apiServerState{
		renderedVersion: "3", renderedAt: newStart.Add(time.Second), startedAt: newStart, ready: true,
	}

	tests := map[string]struct {
		steps   []rollStep
		wantErr error
	}{
		"nothing rendered": {steps: []rollStep{{state: before}}},
		"restarted": {steps: []rollStep{
			{state: oldProcess}, {state: notReady}, {state: settled},
		}},
		"read fails while restarting": {steps: []rollStep{
			{state: oldProcess}, {err: errRollRead}, {state: settled},
		}},
		"old process never counts": {
			steps: []rollStep{{state: oldProcess}}, wantErr: errAPIServerRolling,
		},
		"never ready": {
			steps: []rollStep{{state: notReady}}, wantErr: errAPIServerRolling,
		},
		"second render resets the wait": {
			steps:   []rollStep{{state: settled}, {state: settled}, {state: renderedAgain}},
			wantErr: errAPIServerRolling,
		},
		"unreadable is never settled": {
			steps: []rollStep{{err: errRollRead}}, wantErr: errRollRead,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				err := rollProvisioner(&rollNode{steps: test.steps}).
					waitForAPIServerRoll(t.Context(), "10.0.0.2", before)
				require.ErrorIs(t, err, test.wantErr)
			})
		})
	}
}

func TestWaitForAPIServerRollRestartsTheWindowOnAnotherRender(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		first := rollStep{state: apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}
		second := rollStep{state: apiServerState{
			renderedVersion: "3", renderedAt: newStart, startedAt: newStart, ready: true,
		}}

		const firstReads = 10

		steps := make([]rollStep, 0, firstReads+1)
		for range firstReads {
			steps = append(steps, first)
		}

		prov := rollProvisioner(&rollNode{steps: append(steps, second)})
		started := time.Now()

		err := prov.waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		})
		require.NoError(t, err)
		assert.Equal(
			t,
			firstReads*apiServerRollInterval+apiServerStableWindow,
			time.Since(started),
		)
	})
}

func TestWaitForAPIServerRollSkipsTheStableWindowWhenNothingIsRendered(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, _, _ := rollTimes()
		before := apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		}
		started := time.Now()

		err := rollProvisioner(&rollNode{steps: []rollStep{{state: before}}}).
			waitForAPIServerRoll(t.Context(), "10.0.0.2", before)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, time.Since(started), apiServerRenderWindow)
		assert.Less(t, time.Since(started), apiServerRenderWindow+apiServerRollInterval)
	})
}

func TestApplyAndSettleAPIServer(t *testing.T) {
	t.Parallel()

	oldStart, renderedAt, newStart := rollTimes()
	before := rollStep{state: apiServerState{
		renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
	}}
	oldProcess := rollStep{state: apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: oldStart, ready: true,
	}}
	settled := rollStep{state: apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
	}}

	tests := map[string]struct {
		role      string
		unchanged bool
		steps     []rollStep
		applyErr  error
		wantErr   error
		wantStop  bool
		wantReads bool
		wantApply bool
	}{
		"worker never waits": {
			role: RoleWorker, steps: []rollStep{{err: errRollRead}}, wantApply: true,
		},
		"unchanged control plane never waits": {
			role: RoleControlPlane, unchanged: true,
			steps: []rollStep{{err: errRollRead}}, wantApply: true,
		},
		"changed control plane settles": {
			role: RoleControlPlane, steps: []rollStep{before, oldProcess, settled},
			wantReads: true, wantApply: true,
		},
		"control plane that does not settle stops the roll": {
			role: RoleControlPlane, steps: []rollStep{before, oldProcess},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
		},
		"unreadable control plane is not changed": {
			role: RoleControlPlane, steps: []rollStep{{err: errRollRead}},
			wantErr: errRollRead, wantStop: true, wantReads: true,
		},
		"refused config does not stop the roll": {
			role: RoleControlPlane, steps: []rollStep{before}, applyErr: errRollApply,
			wantErr: errRollApply, wantReads: true, wantApply: true,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				node := &rollNode{steps: test.steps}
				applied := false

				err := rollProvisioner(node).applyAndSettleAPIServer(
					t.Context(), nodeWithRole{IP: "10.0.0.2", Role: test.role},
					rollConfig(t, false), rollConfig(t, !test.unchanged),
					func() error {
						applied = true

						return test.applyErr
					},
				)

				if test.wantErr == nil {
					require.NoError(t, err)
				} else {
					require.ErrorIs(t, err, test.wantErr)
				}

				assert.Equal(t, test.wantStop, errors.Is(err, errAPIServerRollStopped))
				assert.Equal(t, test.wantApply, applied)
				assert.Equal(t, test.wantReads, node.reads > 0)
			})
		})
	}
}

func TestAPIServerContainer(t *testing.T) {
	t.Parallel()

	startedAt, ready, found, err := apiServerContainer(map[string]any{
		"containerStatuses": []any{map[string]any{
			"name": "kube-apiserver", "ready": true,
			"state": map[string]any{"running": map[string]any{"startedAt": "2026-11-28T23:56:27Z"}},
		}},
	})
	require.NoError(t, err)
	assert.True(t, found)
	assert.True(t, ready)
	assert.Equal(t, time.Date(2026, 11, 28, 23, 56, 27, 0, time.UTC), startedAt.UTC())

	for name, status := range map[string]map[string]any{
		"another pod": {"containerStatuses": []any{map[string]any{
			"name": "kube-scheduler", "state": map[string]any{"running": map[string]any{}},
		}}},
		"not running": {"containerStatuses": []any{map[string]any{
			"name": "kube-apiserver", "state": map[string]any{"waiting": map[string]any{}},
		}}},
		"empty": {},
	} {
		_, _, found, err = apiServerContainer(status)
		require.NoError(t, err, name)
		assert.False(t, found, name)
	}
}
