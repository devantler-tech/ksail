package k8s_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/wait"
)

var errDenied = errors.New("denied")

func TestRetryReturnsTheErrorOfTheLastAttempt(t *testing.T) {
	t.Parallel()

	resource := schema.GroupResource{Resource: "secrets"}
	conflict := fmt.Errorf("update: %w", apierrors.NewConflict(resource, "demo", errDenied))
	exists := fmt.Errorf("create: %w", apierrors.NewAlreadyExists(resource, "demo"))
	timeout := fmt.Errorf("update: %w", context.DeadlineExceeded)
	canceled := fmt.Errorf("update: %w", context.Canceled)
	onlyRaces := []error{exists, conflict, exists}

	type retryFunc func(wait.Backoff, func() error) error

	for _, testCase := range []struct {
		name     string
		retry    retryFunc
		answers  []error
		want     error
		attempts int
	}{
		{"success", k8s.RetryOnConflict, []error{nil}, nil, 1},
		{"conflict, then success", k8s.RetryOnConflict, []error{conflict, nil}, nil, 2},
		{"conflict, then timeout", k8s.RetryOnConflict, []error{conflict, timeout}, timeout, 2},
		{"timeout", k8s.RetryOnConflict, []error{timeout}, timeout, 1},
		{"cancellation", k8s.RetryOnConflict, []error{canceled}, canceled, 1},
		{"other error", k8s.RetryOnConflict, []error{errDenied}, errDenied, 1},
		{"only conflicts", k8s.RetryOnConflict, []error{conflict, conflict, conflict}, conflict, 3},
		{"created first, update only", k8s.RetryOnConflict, []error{exists}, exists, 1},
		{"created first", k8s.RetryOnWriteRace, []error{exists, nil}, nil, 2},
		{"only races", k8s.RetryOnWriteRace, onlyRaces, exists, 3},
		{"race, then timeout", k8s.RetryOnWriteRace, []error{conflict, timeout}, timeout, 2},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			attempts := 0
			err := testCase.retry(wait.Backoff{Steps: 3}, func() error {
				attempts++

				return testCase.answers[attempts-1]
			})

			if testCase.want == nil {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, testCase.want)
			}

			assert.Equal(t, testCase.attempts, attempts)
		})
	}
}

func TestRetryWithoutAnAttemptIsNoSuccess(t *testing.T) {
	t.Parallel()

	err := k8s.RetryOnConflict(wait.Backoff{}, func() error { return nil })
	require.ErrorContains(t, err, "no attempt was made")
}
