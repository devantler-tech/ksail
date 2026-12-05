package talosprovisioner

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"testing/synctest"
	"time"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/client-go/rest"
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
		apiServerProbe: func(
			context.Context, string,
		) (func(context.Context, string) error, error) {
			return func(context.Context, string) error { return errRollRead }, nil
		},
		apiServerRoll: defaultAPIServerRoll(),
		talosAPIRetry: talosAPIRetryConfig{
			maxAttempts: 2, baseWait: time.Millisecond, maxWait: time.Millisecond,
		},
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
		renderedVersion: "3",
		renderedAt:      newStart.Add(time.Second),
		startedAt:       newStart,
		ready:           true,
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
					waitForAPIServerRoll(t.Context(), "10.0.0.2", before, nil)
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
			renderedVersion: "3", renderedAt: newStart,
			startedAt: newStart.Add(time.Second), ready: true,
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
		}, nil)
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
			waitForAPIServerRoll(t.Context(), "10.0.0.2", before, nil)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, time.Since(started), apiServerRenderWindow)
		assert.Less(t, time.Since(started), apiServerRenderWindow+apiServerRollInterval)
	})
}

type applyAndSettleCase struct {
	role      string
	unchanged bool
	steps     []rollStep
	applyErr  error
	wantErr   error
	wantStop  bool
	wantReads bool
	wantApply bool
}

func applyAndSettleCases() map[string]applyAndSettleCase {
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

	return map[string]applyAndSettleCase{
		"worker never waits": {
			role: RoleWorker, steps: []rollStep{{err: errRollRead}}, wantApply: true,
		},
		"unchanged control plane finishes an earlier roll": {
			role: RoleControlPlane, unchanged: true, steps: []rollStep{oldProcess, settled},
			wantReads: true, wantApply: true,
		},
		"unchanged control plane that goes down during the apply stops the roll": {
			role: RoleControlPlane, unchanged: true, steps: []rollStep{settled, {}},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
		},
		"unchanged control plane stuck in an earlier roll stops this one": {
			role: RoleControlPlane, unchanged: true, steps: []rollStep{oldProcess},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
		},
		"unchanged control plane without an API server stops the roll": {
			role: RoleControlPlane, unchanged: true, steps: []rollStep{{}},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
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
		"lost answer stops the roll": {
			role: RoleControlPlane, steps: []rollStep{before}, applyErr: context.DeadlineExceeded,
			wantErr: context.DeadlineExceeded, wantStop: true, wantReads: true, wantApply: true,
		},
		"refused config stops the roll": {
			role: RoleControlPlane, steps: []rollStep{before}, applyErr: errRollApply,
			wantErr: errRollApply, wantStop: true, wantReads: true, wantApply: true,
		},
	}
}

// missingAPIServerCases change a control plane that ran no API server before.
func missingAPIServerCases() map[string]applyAndSettleCase {
	oldStart, renderedAt, _ := rollTimes()
	oldProcess := rollStep{state: apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: oldStart, ready: true,
	}}

	return map[string]applyAndSettleCase{
		"changed control plane without an API server stops the roll": {
			role: RoleControlPlane, steps: []rollStep{{}},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
		},
		"changed control plane whose API server was down all along stops the roll": {
			role: RoleControlPlane, steps: []rollStep{oldProcess},
			wantErr: errAPIServerRolling, wantStop: true, wantReads: true, wantApply: true,
		},
	}
}

func TestApplyAndSettleAPIServer(t *testing.T) {
	t.Parallel()

	cases := applyAndSettleCases()
	maps.Copy(cases, missingAPIServerCases())

	for name, test := range cases {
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

func TestWaitForAPIServerRollNeedsAServingAPIServer(t *testing.T) {
	t.Parallel()

	oldStart, renderedAt, newStart := rollTimes()
	before := apiServerState{
		renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
	}
	running := []rollStep{{state: apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
	}}}

	synctest.Test(t, func(t *testing.T) {
		err := rollProvisioner(&rollNode{steps: running}).waitForAPIServerRoll(
			t.Context(), "10.0.0.2", before,
			func(context.Context) error { return errRollRead },
		)
		require.ErrorIs(t, err, errRollRead)
	})

	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, rollProvisioner(&rollNode{steps: running}).waitForAPIServerRoll(
			t.Context(), "10.0.0.2", before, func(context.Context) error { return nil },
		))
	})
}

func TestWaitForAPIServerRollRefusesACrashLoop(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		began := time.Now()
		prov := rollProvisioner(&rollNode{})
		prov.apiServerStateReader = func(context.Context, string) (apiServerState, error) {
			return apiServerState{
				renderedVersion: "2", renderedAt: renderedAt, ready: true,
				startedAt: newStart.Add(
					time.Since(began).Truncate(apiServerStableWindow - apiServerRollInterval),
				),
			}, nil
		}

		err := prov.waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		}, nil)
		require.ErrorIs(t, err, errAPIServerRolling)
	})
}

func TestWaitForAPIServerRollSeesARecreatedPod(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		started := time.Now()

		err := rollProvisioner(&rollNode{steps: []rollStep{{state: apiServerState{
			renderedVersion: "1", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}}}).waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		}, nil)
		require.NoError(t, err)
		assert.GreaterOrEqual(t, time.Since(started), apiServerStableWindow)
	})
}

func TestWaitForAPIServerRollBoundsAHangingRead(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		prov := rollProvisioner(&rollNode{})
		prov.apiServerStateReader = func(ctx context.Context, _ string) (apiServerState, error) {
			<-ctx.Done()

			return apiServerState{}, ctx.Err()
		}

		started := time.Now()

		require.Error(t, prov.waitForAPIServerRoll(
			t.Context(), "10.0.0.2", apiServerState{}, nil,
		))
		assert.LessOrEqual(t, time.Since(started), apiServerRollTimeout)
	})
}

func TestApplyNodesInOrderStopsAtTheFirstError(t *testing.T) {
	t.Parallel()

	nodes := []nodeWithRole{{IP: "10.0.0.2"}, {IP: "10.0.0.3"}, {IP: "10.0.0.4"}}

	var applied []string

	err := rollProvisioner(
		&rollNode{},
	).applyNodesInOrder(t.Context(), nodes, func(node nodeWithRole) error {
		applied = append(applied, node.IP)

		if node.IP == "10.0.0.3" {
			return errAPIServerRollStopped
		}

		return nil
	})
	require.ErrorIs(t, err, errAPIServerRollStopped)
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.3"}, applied)
}

func TestReadAPIServerStateIsBounded(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		prov := rollProvisioner(&rollNode{})
		prov.apiServerStateReader = func(ctx context.Context, _ string) (apiServerState, error) {
			<-ctx.Done()

			return apiServerState{}, ctx.Err()
		}

		ctx, cancel := context.WithTimeout(t.Context(), apiServerRollTimeout)
		defer cancel()

		started := time.Now()

		_, err := prov.readAPIServerState(ctx, "10.0.0.2")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		assert.Equal(t, apiServerReadTimeout, time.Since(started))
	})
}

func TestWaitForAPIServerRollRestartsTheWindowOnAnError(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		running := rollStep{state: apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}
		started := time.Now()

		err := rollProvisioner(&rollNode{steps: []rollStep{
			running, running, {err: errRollRead}, running,
		}}).waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		}, nil)
		require.NoError(t, err)
		assert.Equal(t, 3*apiServerRollInterval+apiServerStableWindow, time.Since(started))
	})
}

// endpointConfig is a config whose cluster endpoint is host.
func endpointConfig(t *testing.T, host string) talosconfig.Provider {
	t.Helper()

	endpoint, err := url.Parse("https://" + net.JoinHostPort(host, "6443"))
	require.NoError(t, err)

	return container.NewV1Alpha1(&v1alpha1.Config{
		ConfigVersion: "v1alpha1",
		ClusterConfig: &v1alpha1.ClusterConfig{
			//nolint:staticcheck // the running nodes still use the v1alpha1 endpoint
			ControlPlane: &v1alpha1.ControlPlaneConfig{
				Endpoint: &v1alpha1.Endpoint{URL: endpoint},
			},
		},
	})
}

func TestServingCheckMovesToTheDesiredEndpoint(t *testing.T) {
	t.Parallel()

	prov := rollProvisioner(&rollNode{})

	var asked []string

	prov.apiServerProbe = func(
		context.Context, string,
	) (func(context.Context, string) error, error) {
		return func(_ context.Context, serverName string) error {
			asked = append(asked, serverName)

			return nil
		}, nil
	}

	check, err := prov.servingCheck(
		t.Context(), "10.0.0.2",
		endpointConfig(t, "10.0.0.2"), endpointConfig(t, "10.0.0.9"),
	)
	require.NoError(t, err)
	require.NotNil(t, check)
	require.NoError(t, check(t.Context()))
	assert.Equal(t, []string{"10.0.0.2", "10.0.0.9"}, asked)
}

func TestServingCheckIsDroppedOnlyForAnUnreachableNode(t *testing.T) {
	t.Parallel()

	config := endpointConfig(t, "10.0.0.2")

	check, err := rollProvisioner(&rollNode{}).servingCheck(
		t.Context(), "10.0.0.2", config, config,
	)
	require.NoError(t, err)
	assert.Nil(t, check)

	prov := rollProvisioner(&rollNode{})
	prov.apiServerProbe = func(
		context.Context, string,
	) (func(context.Context, string) error, error) {
		return nil, errRollRead
	}

	_, err = prov.servingCheck(t.Context(), "10.0.0.2", config, config)
	require.ErrorIs(t, err, errRollRead)
}

func TestAskAPIServerReady(t *testing.T) {
	t.Parallel()

	ready := http.StatusInternalServerError
	requests := 0
	server := httptest.NewTLSServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			if request.URL.Path != "/readyz" {
				writer.WriteHeader(http.StatusNotFound)

				return
			}

			requests++

			writer.Header().Set("Retry-After", "1")
			writer.WriteHeader(ready)
		},
	))

	t.Cleanup(server.Close)

	config := &rest.Config{
		CAData: pem.EncodeToMemory(&pem.Block{
			Type: "CERTIFICATE", Bytes: server.Certificate().Raw,
		}),
	}
	address := server.Listener.Addr().String()

	err := askAPIServerReady(t.Context(), config, address, "example.com")
	require.Error(t, err)
	assert.True(t, apiServerAnswered(err))
	assert.Equal(t, 1, requests)

	ready = http.StatusOK

	require.NoError(t, askAPIServerReady(t.Context(), config, address, "example.com"))
	require.Error(t, askAPIServerReady(t.Context(), config, address, "other.example.org"))
}

func TestDetectControlPlaneConfigDriftChecksEveryControlPlane(t *testing.T) {
	t.Parallel()

	oldConfigs, err := talosconfigmanager.NewDefaultConfigsWithPatches(nil)
	require.NoError(t, err)

	newConfigs, err := talosconfigmanager.NewDefaultConfigsWithPatches(
		[]talosconfigmanager.Patch{{
			Path: "cluster/test.yaml", Scope: talosconfigmanager.PatchScopeCluster,
			Content: []byte("machine:\n  sysctls:\n    net.core.rmem_max: \"1\"\n"),
		}},
	)
	require.NoError(t, err)

	prov := NewProvisioner(newConfigs, nil)
	prov.logWriter = io.Discard

	newRunning := newConfigs.ControlPlane()
	nodes := []nodeWithRole{
		{IP: "10.0.0.2", Role: RoleControlPlane},
		{IP: "10.0.0.5", Role: RoleWorker},
		{IP: "10.0.0.3", Role: RoleControlPlane},
		{IP: "10.0.0.4", Role: RoleControlPlane},
	}

	detect := func(third talosconfig.Provider) []clusterupdate.Change {
		prov.nodeConfigFetcher = func(
			_ context.Context, nodeIP string,
		) (talosconfig.Provider, error) {
			switch nodeIP {
			case "10.0.0.3":
				return nil, errRollRead
			case "10.0.0.4":
				return third, nil
			default:
				return newRunning, nil
			}
		}

		changes, detectErr := prov.detectControlPlaneConfigDrift(t.Context(), nodes, newRunning)
		require.NoError(t, detectErr)

		return changes
	}

	assert.Empty(t, detect(newRunning))
	assert.Len(t, detect(oldConfigs.ControlPlane()), 1)
}

func TestServingCheckIsKeptForANodeThatIsNotReady(t *testing.T) {
	t.Parallel()

	prov := rollProvisioner(&rollNode{})
	prov.apiServerProbe = func(
		context.Context, string,
	) (func(context.Context, string) error, error) {
		return func(context.Context, string) error {
			return fmt.Errorf("readyz: %w", apierrors.NewInternalError(errRollRead))
		}, nil
	}

	config := endpointConfig(t, "10.0.0.2")

	check, err := prov.servingCheck(t.Context(), "10.0.0.2", config, config)
	require.NoError(t, err)
	require.NotNil(t, check)
}

func TestUnchangedControlPlaneThatIsNotReadyStopsTheRoll(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, renderedAt, newStart := rollTimes()

		prov := rollProvisioner(&rollNode{steps: []rollStep{{state: apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}}})
		prov.apiServerProbe = func(
			context.Context, string,
		) (func(context.Context, string) error, error) {
			return func(context.Context, string) error {
				return apierrors.NewInternalError(errRollRead)
			}, nil
		}

		err := prov.applyAndSettleAPIServer(
			t.Context(), nodeWithRole{IP: "10.0.0.2", Role: RoleControlPlane},
			rollConfig(t, true), rollConfig(t, true), func() error { return nil },
		)
		require.ErrorIs(t, err, errAPIServerRollStopped)
	})
}

func TestApplyThatLostAnEarlierAnswerStopsTheRoll(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, _, _ := rollTimes()
		prov := rollProvisioner(&rollNode{steps: []rollStep{{state: apiServerState{
			renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
		}}}})
		answers := []error{
			status.Error(codes.Unavailable, "connection lost"),
			status.Error(codes.FailedPrecondition, "another apply is running"),
		}
		attempts := 0

		err := prov.applyAndSettleAPIServer(
			t.Context(), nodeWithRole{IP: "10.0.0.2", Role: RoleControlPlane},
			rollConfig(t, false), rollConfig(t, true),
			func() error {
				return prov.retryTransientTalosAPICall(t.Context(), "10.0.0.2", "Config apply",
					func(context.Context) error {
						answer := answers[attempts]
						attempts++

						return answer
					})
			},
		)
		require.ErrorIs(t, err, errAPIServerRollStopped)
		assert.Equal(t, len(answers), attempts)
	})
}

func TestWaitForAPIServerRollRefusesARenderDuringTheLastObservation(t *testing.T) {
	t.Parallel()

	oldStart, renderedAt, newStart := rollTimes()
	before := apiServerState{
		renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
	}
	running := apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
	}
	renderedAgain := running
	renderedAgain.renderedVersion = "3"
	renderedAgain.renderedAt = newStart.Add(time.Second)

	// The read after the last one of the window sees the second render.
	reads := int(apiServerStableWindow/apiServerRollInterval) + 1
	lastReads := map[string]rollStep{
		"rendered again": {state: renderedAgain}, "unreadable": {err: errRollRead},
	}

	for name, last := range lastReads {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				steps := make([]rollStep, 0, reads+1)
				for range reads {
					steps = append(steps, rollStep{state: running})
				}

				err := rollProvisioner(&rollNode{steps: append(steps, last)}).
					waitForAPIServerRoll(t.Context(), "10.0.0.2", before, nil)
				require.Error(t, err)
			})
		})
	}
}

func TestWaitForAPIServerRollRefusesTheOldContainerRenderedInItsStartSecond(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, renderedAt, _ := rollTimes()
		startedAt := renderedAt.Truncate(time.Second)
		before := apiServerState{
			renderedVersion: "1", renderedAt: startedAt.Add(-time.Minute),
			startedAt: startedAt, ready: true,
		}
		same := apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: startedAt, ready: true,
		}

		err := rollProvisioner(&rollNode{steps: []rollStep{{state: same}}}).
			waitForAPIServerRoll(t.Context(), "10.0.0.2", before, nil)
		require.ErrorIs(t, err, errAPIServerRolling)

		// The same times without that predecessor are a container that started
		// right after its render.
		before.startedAt = before.renderedAt
		require.NoError(t, rollProvisioner(&rollNode{steps: []rollStep{{state: same}}}).
			waitForAPIServerRoll(t.Context(), "10.0.0.2", before, nil))
	})
}

func TestUnchangedControlPlaneThatServesWaitsOnlyForAnAmbiguousStart(t *testing.T) {
	t.Parallel()

	_, renderedAt, newStart := rollTimes()

	for name, test := range map[string]struct {
		startedAt time.Time
		wantWait  time.Duration
	}{
		"started later":              {newStart, 0},
		"started in the same second": {renderedAt.Truncate(time.Second), apiServerStableWindow},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				prov := rollProvisioner(&rollNode{steps: []rollStep{{state: apiServerState{
					renderedVersion: "2", renderedAt: renderedAt,
					startedAt: test.startedAt, ready: true,
				}}}})
				prov.apiServerProbe = func(
					context.Context, string,
				) (func(context.Context, string) error, error) {
					return func(context.Context, string) error { return nil }, nil
				}

				started := time.Now()

				require.NoError(t, prov.applyAndSettleAPIServer(
					t.Context(), nodeWithRole{IP: "10.0.0.2", Role: RoleControlPlane},
					rollConfig(t, true), rollConfig(t, true), func() error { return nil },
				))
				assert.Equal(t, test.wantWait, time.Since(started))
			})
		})
	}
}

func TestApplyNodeConfigStopsAtAControlPlaneItCannotInspect(t *testing.T) {
	t.Parallel()

	unreadable := func(context.Context, string) (talosconfig.Provider, error) {
		return nil, errRollRead
	}
	readable := func(context.Context, string) (talosconfig.Provider, error) {
		return rollConfig(t, false), nil
	}

	tests := map[string]struct {
		role    string
		fetch   func(context.Context, string) (talosconfig.Provider, error)
		wantErr error
	}{
		"control plane unreadable":  {RoleControlPlane, unreadable, errAPIServerRollStopped},
		"control plane unbuildable": {RoleControlPlane, readable, errAPIServerRollStopped},
		"worker unreadable":         {RoleWorker, unreadable, nil},
		"worker unbuildable":        {RoleWorker, readable, nil},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			prov := rollProvisioner(&rollNode{})
			prov.nodeConfigFetcher = test.fetch
			result := &clusterupdate.UpdateResult{}

			// No configuration builds for a pool the cluster does not have.
			err := prov.applyNodeConfig(t.Context(), nodeWithRole{
				IP: "10.0.0.2", Role: test.role, AutoscalerPool: "missing",
			}, nil, result)
			require.ErrorIs(t, err, test.wantErr)
			assert.Len(t, result.FailedChanges, 1)
		})
	}
}

func TestWaitForAPIServerRollRefusesASupersededContainer(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		first := rollStep{state: apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}
		// Rendered later in the second the container started in.
		second := rollStep{state: apiServerState{
			renderedVersion: "3", renderedAt: newStart.Add(time.Millisecond),
			startedAt: newStart, ready: true,
		}}

		err := rollProvisioner(&rollNode{steps: []rollStep{first, second}}).
			waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
				renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
			}, nil)
		require.ErrorIs(t, err, errAPIServerRolling)
	})
}

func TestWaitForAPIServerRollRestartsTheWindowWhenTheLastReadFails(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		oldStart, renderedAt, newStart := rollTimes()
		running := rollStep{state: apiServerState{
			renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
		}}
		reads := int(apiServerStableWindow/apiServerRollInterval) + 1
		steps := make([]rollStep, 0, reads+2)

		for range reads {
			steps = append(steps, running)
		}

		started := time.Now()
		err := rollProvisioner(
			&rollNode{steps: append(steps, rollStep{err: errRollRead}, running)},
		).
			waitForAPIServerRoll(t.Context(), "10.0.0.2", apiServerState{
				renderedVersion: "1", renderedAt: oldStart, startedAt: oldStart, ready: true,
			}, nil)
		require.NoError(t, err)
		assert.Equal(t, 2*apiServerStableWindow+apiServerRollInterval, time.Since(started))
	})
}

func TestRunsRenderedNeedsADefinition(t *testing.T) {
	t.Parallel()

	_, _, newStart := rollTimes()
	assert.False(t, apiServerState{startedAt: newStart, ready: true}.runsRendered())
}

func TestApplyNodesInOrderStartsWithUnsettledControlPlanes(t *testing.T) {
	t.Parallel()

	_, renderedAt, newStart := rollTimes()
	settled := apiServerState{
		renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
	}
	nodes := []nodeWithRole{
		{IP: "good-1", Role: RoleControlPlane},
		{IP: "worker", Role: RoleWorker},
		{IP: "silent", Role: RoleControlPlane},
		{IP: "down", Role: RoleControlPlane},
		{IP: "good-2", Role: RoleControlPlane},
		{IP: "unreadable", Role: RoleControlPlane},
	}

	order := func(reachable bool) []string {
		prov := rollProvisioner(&rollNode{})
		prov.apiServerStateReader = func(_ context.Context, ip string) (apiServerState, error) {
			switch ip {
			case "down":
				return apiServerState{}, nil
			case "unreadable":
				return apiServerState{}, errRollRead
			default:
				return settled, nil
			}
		}
		prov.nodeConfigFetcher = func(context.Context, string) (talosconfig.Provider, error) {
			return rollConfig(t, false), nil
		}
		prov.apiServerProbe = func(
			_ context.Context, nodeIP string,
		) (func(context.Context, string) error, error) {
			return func(context.Context, string) error {
				if !reachable || nodeIP == "silent" {
					return errRollRead
				}

				return nil
			}, nil
		}

		var ips []string

		require.NoError(
			t,
			prov.applyNodesInOrder(t.Context(), nodes, func(node nodeWithRole) error {
				ips = append(ips, node.IP)

				return nil
			}),
		)

		return ips
	}

	assert.Equal(t,
		[]string{"down", "unreadable", "silent", "good-1", "worker", "good-2"}, order(true))
	assert.Equal(t,
		[]string{"down", "unreadable", "good-1", "silent", "good-2", "worker"}, order(false))
}

func TestRollNeedsASilentControlPlaneToAnswerWhenAnotherDoes(t *testing.T) {
	t.Parallel()

	for name, test := range map[string]struct {
		otherAnswers bool
		wantErr      error
		wantApplied  []string
	}{
		"another answers": {true, errAPIServerRollStopped, []string{"silent"}},
		"none answers":    {false, nil, []string{"answers", "silent"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				_, renderedAt, newStart := rollTimes()
				prov := rollProvisioner(&rollNode{steps: []rollStep{{state: apiServerState{
					renderedVersion: "2", renderedAt: renderedAt, startedAt: newStart, ready: true,
				}}}})
				prov.nodeConfigFetcher = func(
					context.Context, string,
				) (talosconfig.Provider, error) {
					return rollConfig(t, false), nil
				}
				prov.apiServerProbe = func(
					_ context.Context, nodeIP string,
				) (func(context.Context, string) error, error) {
					return func(context.Context, string) error {
						if nodeIP == "answers" && test.otherAnswers {
							return nil
						}

						return errRollRead
					}, nil
				}

				var applied []string

				err := prov.applyNodesInOrder(t.Context(), []nodeWithRole{
					{IP: "answers", Role: RoleControlPlane},
					{IP: "silent", Role: RoleControlPlane},
				}, func(node nodeWithRole) error {
					return prov.applyAndSettleAPIServer(
						t.Context(), node, rollConfig(t, false), rollConfig(t, false),
						func() error {
							applied = append(applied, node.IP)

							return nil
						},
					)
				})
				require.ErrorIs(t, err, test.wantErr)
				assert.Equal(t, test.wantApplied, applied)
			})
		})
	}
}

func TestUnchangedControlPlaneThatCannotBeAskedWaitsForTheWindow(t *testing.T) {
	t.Parallel()

	synctest.Test(t, func(t *testing.T) {
		_, renderedAt, newStart := rollTimes()
		started := time.Now()
		prov := rollProvisioner(&rollNode{})
		prov.apiServerStateReader = func(context.Context, string) (apiServerState, error) {
			// Ready on every read, and restarted between them.
			return apiServerState{
				renderedVersion: "2", renderedAt: renderedAt, ready: true,
				startedAt: newStart.Add(time.Since(started).Truncate(apiServerRollInterval)),
			}, nil
		}

		err := prov.applyAndSettleAPIServer(
			t.Context(), nodeWithRole{IP: "10.0.0.2", Role: RoleControlPlane},
			rollConfig(t, true), rollConfig(t, true), func() error { return nil },
		)
		require.ErrorIs(t, err, errAPIServerRollStopped)
	})
}
