package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var (
	errNestedAPILifecycleScope = errors.New(
		"nested API firewall changes require the active lifecycle lease",
	)
	errNestedAPILeaseIdentity = errors.New(
		"nested API lifecycle lease is missing its server identity",
	)
)

type nestedAPIScopeKey struct{}

type nestedAPIScope struct {
	provider  *Provider
	namespace string
	leased    bool
	active    atomic.Bool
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
	if err != nil {
		return err
	}

	scope := &nestedAPIScope{provider: p, namespace: namespace, leased: managed}
	if managed {
		leases := p.client.CoordinationV1().Leases(metav1.NamespaceSystem)
		name := "ksail-nested-api." + namespace

		// The lock outlives nested namespace deletion and has no expiry. An
		// interrupted operation might still have an outstanding firewall write.
		request := &coordinationv1.Lease{}
		request.Name = name
		request.Labels = map[string]string{LabelManagedBy: LabelManagedByValue}

		lease, err := leases.Create(ctx, request, metav1.CreateOptions{})
		if apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("nested API lifecycle is busy for namespace %q: %w", namespace, err)
		}

		if err != nil {
			return fmt.Errorf("acquire nested API lifecycle for namespace %q: %w", namespace, err)
		}

		if lease.UID == "" || lease.ResourceVersion == "" {
			return fmt.Errorf("namespace %q: %w", namespace, errNestedAPILeaseIdentity)
		}

		defer func() {
			releaseCtx, cancel := context.WithTimeout(
				context.WithoutCancel(ctx), nestedGrantCleanupTimeout,
			)
			defer cancel()

			err := leases.Delete(releaseCtx, name, metav1.DeleteOptions{
				Preconditions: &metav1.Preconditions{
					UID: &lease.UID, ResourceVersion: &lease.ResourceVersion,
				},
			})
			if err != nil {
				operationErr = errors.Join(operationErr, fmt.Errorf(
					"release nested API lifecycle for namespace %q: %w", namespace, err,
				))
			}
		}()
	}

	scope.active.Store(true)
	defer scope.active.Store(false)

	return operation(context.WithValue(ctx, nestedAPIScopeKey{}, scope))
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
