package kubernetes

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/duration"
	utilnet "k8s.io/apimachinery/pkg/util/net"
	coordinationclient "k8s.io/client-go/kubernetes/typed/coordination/v1"
	"k8s.io/client-go/util/retry"
)

var (
	// ErrNestedAPILeaseRetained reports completed work with a possible residual lease.
	ErrNestedAPILeaseRetained = errors.New(
		"nested API operation completed, but its lifecycle lease may remain",
	)
	// ErrNestedAPIInterrupted reports that an interrupt arrived during the operation, also when
	// the operation itself still finished. Callers must not start their next step.
	ErrNestedAPIInterrupted    = errors.New("interrupted")
	errNestedAPILifecycleScope = errors.New(
		"nested API firewall changes require the active lifecycle lease",
	)
	errNestedAPILeaseIdentity = errors.New(
		"nested API lifecycle lease is missing its server identity",
	)
)

const nestedAPILeaseCompleted = "ksail.io/nested-api-completed"

type nestedAPIScopeKey struct{}

type nestedAPIScope struct {
	provider          *Provider
	namespace         string
	leased            bool
	hostReadUncertain bool
	active            atomic.Bool
}

// WithNestedAPILifecycle owns nested API changes for a namespace until operation
// returns. The operation must finish all cluster and firewall writes before returning.
func (p *Provider) WithNestedAPILifecycle(
	ctx context.Context,
	namespace string,
	operation func(context.Context) error,
) (operationErr error) {
	if p.currentNestedAPIScope(ctx, namespace) != nil {
		return operation(ctx)
	}

	managed, err := p.hasHetznerHost(ctx)

	hostReadUncertain := transientNestedAPIRequestError(err)
	if err != nil && !hostReadUncertain {
		return err
	}

	scope := &nestedAPIScope{
		provider: p, namespace: namespace, leased: managed, hostReadUncertain: hostReadUncertain,
	}
	completed := false

	if managed {
		signalCtx, finish := cancelOnInterrupt(ctx)
		defer func() { operationErr = finish(operationErr) }()

		ctx = signalCtx

		leases := p.client.CoordinationV1().Leases(metav1.NamespaceSystem)

		lease, err := acquireNestedAPILifecycleLease(ctx, leases, namespace)

		switch {
		case err == nil:
			defer func() {
				operationErr = finishNestedAPILifecycle(ctx, leases, lease, completed, operationErr)
			}()
		case apierrors.IsForbidden(err) && p.cannotChangeNestedAPIGrant(ctx, namespace):
			scope.leased = false
		default:
			return err
		}
	}

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("nested API lifecycle canceled: %w", err)
	}

	scope.active.Store(true)
	defer scope.active.Store(false)

	operationErr = operation(context.WithValue(ctx, nestedAPIScopeKey{}, scope))
	completed = operationErr == nil

	return operationErr
}

// cancelOnInterrupt cancels the returned context on an interrupt, so that a Lease, which has no
// expiry, is released before the process stops. A second interrupt stops the process at once.
// The caller's own context is not canceled then, so finish adds the error that stops the caller.
func cancelOnInterrupt(ctx context.Context) (context.Context, func(error) error) {
	signalCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(signalCtx, stop)

	return signalCtx, func(err error) error {
		interrupted := signalCtx.Err() != nil && ctx.Err() == nil

		stop()

		if interrupted {
			return errors.Join(ErrNestedAPIInterrupted, err)
		}

		return err
	}
}

// cannotChangeNestedAPIGrant reports whether an operation on namespace needs no Lease: without a
// Hetzner credential it cannot change the firewall, and no Service holds a granted port that it
// could release.
func (p *Provider) cannotChangeNestedAPIGrant(ctx context.Context, namespace string) bool {
	if p.hetznerClient != nil {
		return false
	}

	service, err := p.nestedAPIService(ctx, namespace)

	return apierrors.IsNotFound(err) || serviceShowsNoNestedAPIPortHold(service)
}

func finishNestedAPILifecycle(
	ctx context.Context,
	leases coordinationclient.LeaseInterface,
	lease *coordinationv1.Lease,
	completed bool,
	operationErr error,
) error {
	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	err := releaseNestedAPILifecycleLease(releaseCtx, leases, lease)
	if err == nil {
		return operationErr
	}

	if !completed {
		return errors.Join(operationErr, err)
	}

	recordErr := recordNestedAPILifecycleCompletion(ctx, leases, lease)
	if recordErr != nil {
		err = errors.Join(err, recordErr)
	}

	return fmt.Errorf("%w: %w", ErrNestedAPILeaseRetained, err)
}

func recordNestedAPILifecycleCompletion(
	ctx context.Context,
	leases coordinationclient.LeaseInterface,
	lease *coordinationv1.Lease,
) error {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	completed := lease.DeepCopy()
	if completed.Annotations == nil {
		completed.Annotations = make(map[string]string)
	}

	completed.Annotations[nestedAPILeaseCompleted] = *lease.Spec.HolderIdentity

	// Preserve the server UID and resourceVersion. Only mark the exact lease
	// from the completed operation, even if a different holder took its name.
	_, err := leases.Update(recordCtx, completed, metav1.UpdateOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("record completion of lifecycle lease %q: %w", lease.Name, err)
	}

	return nil
}

func acquireNestedAPILifecycleLease(
	ctx context.Context,
	leases coordinationclient.LeaseInterface,
	namespace string,
) (*coordinationv1.Lease, error) {
	// The lock outlives namespace deletion and has no expiry. The holder
	// identity identifies this create attempt if its response is lost.
	name := "ksail-nested-api." + namespace
	owner := rand.Text()
	request := new(coordinationv1.Lease)
	request.Name = name
	request.Labels = map[string]string{LabelManagedBy: LabelManagedByValue}
	request.Spec.HolderIdentity = &owner

	lease, err := createNestedAPILease(ctx, leases, request)
	if apierrors.IsAlreadyExists(err) && isCompletedNestedAPILease(lease, name) {
		err = releaseNestedAPILifecycleLease(ctx, leases, lease)
		if err != nil {
			return nil, fmt.Errorf("recover completed nested API lifecycle: %w", err)
		}

		lease, err = createNestedAPILease(ctx, leases, request)
	}

	if err != nil {
		return nil, nestedAPILeaseAcquireError(namespace, name, lease, err)
	}

	if !hasNestedAPILeaseIdentity(lease) || !isOwnedNestedAPILease(lease, name, owner) {
		return nil, fmt.Errorf("namespace %q: %w", namespace, errNestedAPILeaseIdentity)
	}

	return lease, nil
}

func createNestedAPILease(
	ctx context.Context,
	leases coordinationclient.LeaseInterface,
	request *coordinationv1.Lease,
) (*coordinationv1.Lease, error) {
	lease, err := leases.Create(ctx, request, metav1.CreateOptions{})
	if err == nil {
		return lease, nil
	}

	checkCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), nestedGrantCleanupTimeout)
	defer cancel()

	var recovered *coordinationv1.Lease

	readErr := retry.OnError(retry.DefaultRetry, transientNestedAPIRequestError, func() error {
		current, err := leases.Get(checkCtx, request.Name, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("read lease after ambiguous create: %w", err)
		}

		recovered = current

		return nil
	})
	if readErr == nil &&
		isOwnedNestedAPILease(recovered, request.Name, *request.Spec.HolderIdentity) {
		return recovered, nil
	}

	return recovered, fmt.Errorf("create lease %q: %w", request.Name, err)
}

func hasNestedAPILeaseIdentity(lease *coordinationv1.Lease) bool {
	return lease != nil && lease.UID != "" && lease.ResourceVersion != ""
}

func isCompletedNestedAPILease(lease *coordinationv1.Lease, name string) bool {
	if !hasNestedAPILeaseIdentity(lease) {
		return false
	}

	owner := lease.Annotations[nestedAPILeaseCompleted]

	return owner != "" && isOwnedNestedAPILease(lease, name, owner)
}

func isOwnedNestedAPILease(lease *coordinationv1.Lease, name, owner string) bool {
	return lease != nil && lease.Name == name && lease.Spec.HolderIdentity != nil &&
		*lease.Spec.HolderIdentity == owner && lease.Labels[LabelManagedBy] == LabelManagedByValue
}

func nestedAPILeaseAcquireError(
	namespace, name string, existing *coordinationv1.Lease, err error,
) error {
	if apierrors.IsAlreadyExists(err) {
		age := "an unknown time"
		if existing != nil && !existing.CreationTimestamp.IsZero() {
			age = duration.HumanDuration(time.Since(existing.CreationTimestamp.Time))
		}

		return fmt.Errorf(
			"nested API lifecycle is busy for namespace %q: Lease %s/%s has existed for %s; "+
				"if no other ksail process is working on this cluster and its Hetzner firewall "+
				"actions have finished, delete the Lease and retry: %w",
			namespace, metav1.NamespaceSystem, name, age, err,
		)
	}

	return fmt.Errorf("acquire nested API lifecycle for namespace %q: %w", namespace, err)
}

func releaseNestedAPILifecycleLease(
	ctx context.Context,
	leases coordinationclient.LeaseInterface,
	lease *coordinationv1.Lease,
) error {
	options := metav1.DeleteOptions{Preconditions: &metav1.Preconditions{
		UID: &lease.UID, ResourceVersion: &lease.ResourceVersion,
	}}

	var err error

	// retry.OnError returns nil when an attempt times out, so the last error is kept here.
	_ = retry.OnError(retry.DefaultRetry, transientNestedAPIRequestError, func() error {
		err = leases.Delete(ctx, lease.Name, options)
		if apierrors.IsNotFound(err) {
			err = nil
		}

		return err
	})

	if err != nil {
		return fmt.Errorf("release lease %q: %w", lease.Name, err)
	}

	return nil
}

func transientNestedAPIRequestError(err error) bool {
	return apierrors.IsTimeout(err) || apierrors.IsServerTimeout(err) ||
		apierrors.IsServiceUnavailable(err) || apierrors.IsTooManyRequests(err) ||
		utilnet.IsConnectionReset(err) || utilnet.IsProbableEOF(err)
}

func (p *Provider) currentNestedAPIScope(ctx context.Context, namespace string) *nestedAPIScope {
	scope, _ := ctx.Value(nestedAPIScopeKey{}).(*nestedAPIScope)
	if scope == nil || scope.provider != p || scope.namespace != namespace || !scope.active.Load() {
		return nil
	}

	return scope
}

func (p *Provider) hasHetznerHost(ctx context.Context) (bool, error) {
	nodes, err := p.hostNodes(ctx)
	if apierrors.IsForbidden(err) {
		// Namespace-only access can still resolve an endpoint. Firewall reads,
		// writes and port release separately require host ownership information.
		return false, nil
	}

	if err != nil {
		return false, err
	}

	for i := range nodes {
		if strings.HasPrefix(nodes[i].Spec.ProviderID, "hcloud://") {
			return true, nil
		}
	}

	return false, nil
}
