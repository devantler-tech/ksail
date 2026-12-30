package k8s_test

import (
	"context"
	"io"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"k8s.io/client-go/kubernetes/fake"
)

func TestNewDrainHelper_StaticOptions(t *testing.T) {
	t.Parallel()

	helper := k8s.NewDrainHelper(
		context.Background(), fake.NewClientset(), 7*time.Minute, false, io.Discard,
	)

	assert.True(t, helper.Force, "Force should be set so bare pods are drained")
	assert.True(t, helper.IgnoreAllDaemonSets, "DaemonSet pods should be ignored")
	assert.True(t, helper.DeleteEmptyDirData, "emptyDir-backed pods should be deletable")
	assert.Equal(t, 7*time.Minute, helper.Timeout, "timeout should be threaded through")
	assert.Equal(t, -1, helper.GracePeriodSeconds, "should use pod's terminationGracePeriodSeconds")
	assert.Positive(t, helper.SkipWaitForDeleteTimeoutSeconds,
		"already-terminating pods should not block the whole drain")
	assert.Equal(t, 5*time.Second, helper.EvictErrorRetryDelay,
		"a refused eviction should not be retried without a pause")
}

func TestNewDrainHelper_DisableEviction(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		disableEviction bool
	}{
		{name: "graceful eviction respects PodDisruptionBudgets", disableEviction: false},
		{name: "force deletes pods bypassing PodDisruptionBudgets", disableEviction: true},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			helper := k8s.NewDrainHelper(
				context.Background(), fake.NewClientset(),
				time.Minute, testCase.disableEviction, io.Discard,
			)

			assert.Equal(t, testCase.disableEviction, helper.DisableEviction)
		})
	}
}
