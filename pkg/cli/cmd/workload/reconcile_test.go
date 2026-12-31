package workload_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/workload"
	"github.com/devantler-tech/ksail/v7/pkg/client/argocd"
	"github.com/devantler-tech/ksail/v7/pkg/client/reconciler"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
	k8stesting "k8s.io/client-go/testing"
)

// newArgoCDPollClient serves scripted API responses to the real polling loop.
func newArgoCDPollClient(
	reactor k8stesting.ReactionFunc,
) *argocd.Reconciler {
	client := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
	client.PrependReactor("get", "applications", reactor)

	return &argocd.Reconciler{Base: reconciler.NewBaseWithClient(client)}
}

// argoCDPollApplication retains healthy status alongside an optional active comparison error.
func argoCDPollApplication(message string) *unstructured.Unstructured {
	conditions := []any{}
	if message != "" {
		conditions = append(conditions, map[string]any{
			"type": "ComparisonError", "message": message,
		})
	}

	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "argoproj.io/v1alpha1",
		"kind":       "Application",
		"metadata":   map[string]any{"name": "test-app", "namespace": "argocd"},
		"status": map[string]any{
			"sync":       map[string]any{"status": "Synced"},
			"health":     map[string]any{"status": "Healthy"},
			"conditions": conditions,
		},
	}}
}

// TestPollArgoCDApplicationRecoversFromTransportFailure waits for an error-free comparison.
func TestPollArgoCDApplicationRecoversFromTransportFailure(t *testing.T) {
	t.Parallel()

	for _, message := range []string{
		"lookup registry.example: no such host", "429 Too Many Requests", "503 Service Unavailable",
	} {
		t.Run(message, func(t *testing.T) {
			t.Parallel()

			synctest.Test(t, func(t *testing.T) {
				assertArgoCDPollRecovery(t, message)
			})
		})
	}
}

func assertArgoCDPollRecovery(t *testing.T, message string) {
	t.Helper()

	var calls atomic.Int32

	client := newArgoCDPollClient(
		func(action k8stesting.Action) (bool, runtime.Object, error) {
			assert.Equal(t, "argocd", action.GetNamespace())
			getAction, ok := action.(k8stesting.GetAction)
			require.True(t, ok)
			assert.Equal(t, "test-app", getAction.GetName())

			if calls.Add(1) == 1 {
				return true, argoCDPollApplication(message), nil
			}

			return true, argoCDPollApplication(""), nil
		},
	)

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	err := workload.ExportPollUntilApplicationReady(ctx, client, "test-app")
	require.NoError(t, err)
	assert.Equal(
		t, int32(2), calls.Load(),
		"stale healthy status must not finish the first poll",
	)
}

// TestPollArgoCDApplicationFailsFastOnMissingArtifact rejects permanent failures on the first poll.
func TestPollArgoCDApplicationFailsFastOnMissingArtifact(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32

	client := newArgoCDPollClient(func(_ k8stesting.Action) (bool, runtime.Object, error) {
		calls.Add(1)

		return true, argoCDPollApplication("manifest unknown"), nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	err := workload.ExportPollUntilApplicationReady(ctx, client, "test-app")
	require.ErrorIs(t, err, argocd.ErrSourceNotAvailable)
	require.NotErrorIs(t, err, argocd.ErrReconcileTimeout)
	assert.Contains(t, err.Error(), "test-app")
	assert.Equal(t, int32(1), calls.Load())
}

// TestPollArgoCDApplicationTimeoutPreservesTransportCause keeps failure details and an inspection command.
func TestPollArgoCDApplicationTimeoutPreservesTransportCause(t *testing.T) {
	t.Parallel()

	synctest.Test(t, assertArgoCDTransportTimeout)
}

func assertArgoCDTransportTimeout(t *testing.T) {
	t.Helper()

	client := newArgoCDPollClient(func(_ k8stesting.Action) (bool, runtime.Object, error) {
		return true, argoCDPollApplication("connection refused"), nil
	})

	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()

	err := workload.ExportPollUntilApplicationReady(ctx, client, "test-app")
	require.ErrorIs(t, err, argocd.ErrReconcileTimeout)
	assert.Contains(t, err.Error(), "test-app")
	assert.Contains(t, err.Error(), "connection refused")
	assert.Contains(
		t,
		err.Error(),
		"ksail workload get applications.argoproj.io test-app -n argocd",
	)
}

// TestPollArgoCDApplicationCancellation preserves cancellation during a transient failure.
func TestPollArgoCDApplicationCancellation(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	client := newArgoCDPollClient(func(_ k8stesting.Action) (bool, runtime.Object, error) {
		cancel()

		return true, argoCDPollApplication("connection refused"), nil
	})

	err := workload.ExportPollUntilApplicationReady(ctx, client, "test-app")
	require.ErrorIs(t, err, context.Canceled)
	assert.NotErrorIs(t, err, argocd.ErrReconcileTimeout)
}

func TestPermanentArgoCDPollFailureDoesNotEscapeIntoOuterRetries(t *testing.T) {
	t.Parallel()

	for _, message := range []string{
		"manifest unknown (previous attempt: i/o timeout)",
		"permission denied (previous attempt: connection refused)",
	} {
		t.Run(message, func(t *testing.T) {
			t.Parallel()

			client := newArgoCDPollClient(func(k8stesting.Action) (bool, runtime.Object, error) {
				return true, argoCDPollApplication(message), nil
			})
			permanent := workload.ExportPollUntilApplicationReady(t.Context(), client, "test-app")
			require.Error(t, permanent)

			transientClient := newArgoCDPollClient(
				func(k8stesting.Action) (bool, runtime.Object, error) {
					return true, argoCDPollApplication("connection refused"), nil
				},
			)
			_, transient := transientClient.CheckNamedApplicationReady(t.Context(), "test-app")
			require.Error(t, transient)

			for _, failure := range []error{
				permanent, errors.Join(transient, permanent), errors.Join(permanent, transient),
			} {
				attempts := 0
				cmd := &cobra.Command{}
				cmd.SetOut(io.Discard)
				cmd.SetErr(io.Discard)
				err := workload.ExportRetryOnTransientError(
					t.Context(),
					cmd,
					3,
					0,
					0,
					func() error {
						attempts++

						return failure
					},
				)
				require.ErrorIs(t, err, permanent)
				assert.Equal(t, 1, attempts)
			}
		})
	}
}

// TestArgoCDReadinessTimeoutIsNotRetried preserves the completed polling budget
// even when retained diagnostics contain an earlier transient transport failure.
func TestArgoCDReadinessTimeoutIsNotRetried(t *testing.T) {
	t.Parallel()

	var timeoutErr error

	synctest.Test(t, func(t *testing.T) {
		timeoutErr = expiredArgoCDPollingError(t)
	})

	client := newArgoCDPollClient(func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, argoCDPollApplication("connection refused"), nil
	})
	_, transient := client.CheckNamedApplicationReady(t.Context(), "test-app")
	require.Error(t, transient)

	for _, testCase := range []struct {
		name         string
		failure      error
		wantAttempts int
	}{
		{"timeout", timeoutErr, 1},
		{"wrapped", fmt.Errorf("reconcile application: %w", timeoutErr), 1},
		{"joined_first", errors.Join(timeoutErr, transient), 1},
		{"joined_last", errors.Join(transient, timeoutErr), 1},
		{"active_transient", transient, 3},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			assertReconcileRetryAttempts(t, testCase.failure, testCase.wantAttempts)
		})
	}
}

// expiredArgoCDPollingError exercises a transient failure followed by clean but
// unsynced status and an expired read, retaining the earlier diagnostic.
func expiredArgoCDPollingError(t *testing.T) error {
	t.Helper()

	calls := 0
	client := newArgoCDPollClient(func(k8stesting.Action) (bool, runtime.Object, error) {
		calls++
		switch calls {
		case 1:
			return true, argoCDPollApplication("connection refused"), nil
		case 2:
			application := argoCDPollApplication("")
			require.NoError(
				t,
				unstructured.SetNestedField(
					application.Object,
					"OutOfSync",
					"status",
					"sync",
					"status",
				),
			)

			return true, application, nil
		default:
			return true, nil, context.DeadlineExceeded
		}
	})

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	failure := workload.ExportPollUntilApplicationReady(ctx, client, "test-app")
	require.ErrorIs(t, failure, argocd.ErrReconcileTimeout)
	require.ErrorContains(t, failure, "connection refused")
	require.ErrorContains(
		t,
		failure,
		"ksail workload get applications.argoproj.io test-app -n argocd",
	)
	require.Equal(t, 3, calls)

	//nolint:wrapcheck // Preserve the real polling error for wrapping and joining regressions.
	return failure
}

func assertReconcileRetryAttempts(t *testing.T, failure error, want int) {
	t.Helper()

	attempts := 0
	cmd := &cobra.Command{}
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	err := workload.ExportRetryOnTransientError(t.Context(), cmd, 3, 0, 0, func() error {
		attempts++

		return failure
	})
	require.ErrorIs(t, err, failure)
	assert.Equal(t, want, attempts)
}
