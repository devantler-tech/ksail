package k8s

import (
	"errors"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/util/wait"
	"k8s.io/client-go/util/retry"
)

var errNoAttempt = errors.New("no attempt was made")

// RetryOnConflict runs write again while another writer changed the object in between. It
// returns the error of the last attempt.
//
// Use it instead of retry.RetryOnConflict from client-go. When an attempt times out or is
// cancelled, that one returns nil, or an earlier conflict. With nil, the caller would take a
// write that never happened for a success.
func RetryOnConflict(backoff wait.Backoff, write func() error) error {
	return retryOnError(backoff, apierrors.IsConflict, write)
}

// RetryOnWriteRace is RetryOnConflict for a write that may also create the object: it runs
// write again too when another writer created the object first.
func RetryOnWriteRace(backoff wait.Backoff, write func() error) error {
	return retryOnError(backoff, func(err error) bool {
		return apierrors.IsConflict(err) || apierrors.IsAlreadyExists(err)
	}, write)
}

// retryOnError runs attempt again while it returns a retriable error. It returns the error of
// the last attempt, for the reason given at RetryOnConflict, or errNoAttempt when the backoff
// allows none.
func retryOnError(
	backoff wait.Backoff,
	retriable func(error) bool,
	attempt func() error,
) error {
	lastErr := errNoAttempt

	_ = retry.OnError(backoff, retriable, func() error {
		lastErr = attempt()

		return lastErr
	})

	return lastErr
}
