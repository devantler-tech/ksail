package talosprovisioner_test

import (
	"context"
	"errors"
	"net/netip"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/siderolabs/talos/pkg/machinery/config/machine"
	"github.com/siderolabs/talos/pkg/provision"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

const slowBootstrap = 9 * time.Minute

var errBootstrap = errors.New("bootstrap failed")

// bootstrapTaking stands in for a bootstrap that ends after duration, or with its context.
func bootstrapTaking(duration time.Duration, result error) func(context.Context) error {
	return func(ctx context.Context) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(duration):
			return result
		}
	}
}

func TestBootstrapUnlessRuntimeStuck_EndsEarlyWhenTheRuntimeNeverStarts(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()

		err := talosprovisioner.BootstrapUnlessRuntimeStuckForTest(
			t.Context(),
			func(context.Context) (string, error) { return "Waiting", nil },
			bootstrapTaking(slowBootstrap, nil),
		)

		require.ErrorIs(t, err, talosprovisioner.ErrNestedRuntimeStuckForTest)
		assert.Contains(t, err.Error(), `service "cri" waited 2m0s`)
		assert.GreaterOrEqual(
			t, time.Since(start), talosprovisioner.NestedRuntimeStuckAfterForTest,
		)
		assert.Less(t, time.Since(start), 3*time.Minute)
	})
}

func TestBootstrapUnlessRuntimeStuck_LeavesASlowBootstrapAlone(t *testing.T) {
	t.Parallel()

	for name, stateAt := range map[string]func(time.Duration) (string, error){
		"runtime starts late": func(elapsed time.Duration) (string, error) {
			if elapsed < 100*time.Second {
				return "Waiting", nil
			}

			return "Running", nil
		},
		"runtime leaves the waiting state and returns to it": func(
			elapsed time.Duration,
		) (string, error) {
			if elapsed%time.Minute < 10*time.Second {
				return "Preparing", nil
			}

			return "Waiting", nil
		},
		"state cannot be read":       func(time.Duration) (string, error) { return "", errNodeGone },
		"runtime is not listed":      func(time.Duration) (string, error) { return "", nil },
		"runtime is already running": func(time.Duration) (string, error) { return "Running", nil },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				start := time.Now()

				err := talosprovisioner.BootstrapUnlessRuntimeStuckForTest(
					t.Context(),
					func(context.Context) (string, error) { return stateAt(time.Since(start)) },
					bootstrapTaking(slowBootstrap, errBootstrap),
				)

				require.ErrorIs(t, err, errBootstrap)
				require.NotErrorIs(t, err, talosprovisioner.ErrNestedRuntimeStuckForTest)
				assert.Equal(t, slowBootstrap, time.Since(start))
			})
		})
	}
}

func TestBootstrapUnlessRuntimeStuck_KeepsTheCallersCancellation(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		err := talosprovisioner.BootstrapUnlessRuntimeStuckForTest(
			ctx,
			func(context.Context) (string, error) { return "Waiting", nil },
			bootstrapTaking(slowBootstrap, nil),
		)

		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NotErrorIs(t, err, talosprovisioner.ErrNestedRuntimeStuckForTest)
	})
}

func TestRestartStuckRuntimeOnce(t *testing.T) {
	t.Parallel()

	stuck := talosprovisioner.ErrNestedRuntimeStuckForTest

	for name, testCase := range map[string]struct {
		results    []error
		restartErr error
		want       error
		restarts   int
	}{
		"succeeds at once":         {results: []error{nil}},
		"recovers after a restart": {results: []error{stuck, nil}, restarts: 1},
		"restarts only once": {
			results: []error{stuck, errBootstrap}, want: errBootstrap, restarts: 1,
		},
		"leaves other failures alone": {results: []error{errBootstrap}, want: errBootstrap},
		"reports a failed restart": {
			results: []error{stuck}, restartErr: errNodeGone, want: errNodeGone, restarts: 1,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			bootstraps, restarts := 0, 0

			err := talosprovisioner.RestartStuckRuntimeOnceForTest(
				func(watchRuntime bool) error {
					bootstraps++

					assert.Equal(t, bootstraps == 1, watchRuntime, "only the first try is watched")

					return testCase.results[bootstraps-1]
				},
				func(cause error) error {
					restarts++

					require.ErrorIs(t, cause, stuck)

					return testCase.restartErr
				},
			)

			require.ErrorIs(t, err, testCase.want)
			assert.Equal(t, testCase.restarts, restarts)
			assert.Len(t, testCase.results, bootstraps)
		})
	}
}

func TestNestedRuntimeState(t *testing.T) {
	t.Parallel()

	state, err := talosprovisioner.NestedRuntimeStateForTest(t.Context(), &fakeNodeServices{})
	require.NoError(t, err)
	assert.Equal(t, "Waiting", state)

	_, err = talosprovisioner.NestedRuntimeStateForTest(
		t.Context(), &fakeNodeServices{listErr: errNodeGone},
	)
	require.ErrorIs(t, err, errNodeGone)
}

type fakeCluster struct {
	provision.Cluster

	nodes []provision.NodeInfo
}

func (f fakeCluster) Info() provision.ClusterInfo { return provision.ClusterInfo{Nodes: f.nodes} }

func TestNestedBootstrapNode_IsTheOneTalosBootstraps(t *testing.T) {
	t.Parallel()

	node := func(name string, nodeType machine.Type, address string) provision.NodeInfo {
		return provision.NodeInfo{
			ID: name, Type: nodeType, IPs: []netip.Addr{netip.MustParseAddr(address)},
		}
	}

	got, err := talosprovisioner.NestedBootstrapNodeForTest(fakeCluster{nodes: []provision.NodeInfo{
		node("worker", machine.TypeWorker, "10.5.0.1"),
		node("second", machine.TypeControlPlane, "10.5.0.3"),
		node("first", machine.TypeControlPlane, "10.5.0.2"),
	}})
	require.NoError(t, err)
	assert.Equal(t, "first", got.ID)

	_, err = talosprovisioner.NestedBootstrapNodeForTest(fakeCluster{nodes: []provision.NodeInfo{
		node("worker", machine.TypeWorker, "10.5.0.1"),
	}})
	require.ErrorIs(t, err, talosprovisioner.ErrNoControlPlane)
}

func TestRestartNestedNode(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	stop := client.EXPECT().ContainerStop(mock.Anything, "node-1", mock.Anything).Return(nil).Once()
	client.EXPECT().
		ContainerStart(mock.Anything, "node-1", mock.Anything).
		Return(nil).
		Once().
		NotBefore(stop)

	require.NoError(t, talosprovisioner.RestartNestedNodeForTest(t.Context(), client, "node-1"))
}

func TestRestartNestedNode_DoesNotStartANodeItCouldNotStop(t *testing.T) {
	t.Parallel()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerStop(mock.Anything, "node-1", mock.Anything).Return(errNodeGone).Once()

	require.ErrorIs(
		t, talosprovisioner.RestartNestedNodeForTest(t.Context(), client, "node-1"), errNodeGone,
	)
}
