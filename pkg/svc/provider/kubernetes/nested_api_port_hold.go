package kubernetes

import (
	"context"
	"errors"
	"fmt"
	"slices"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const nestedAPIPortFinalizer = "ksail.io/nested-api-grant"

var errUnverifiedNestedAPIPort = errors.New(
	"cannot release nested API port without verifying its firewall grant",
)

func hasNestedAPIPortHold(service *corev1.Service) bool {
	return service != nil && slices.Contains(service.Finalizers, nestedAPIPortFinalizer)
}

// A present managed Service proves whether its port is held. An absent Service
// does not prove that the host firewall contains no orphaned grant.
func serviceShowsNoNestedAPIPortHold(service *corev1.Service) bool {
	return service != nil && service.Labels[LabelManagedBy] == LabelManagedByValue &&
		!hasNestedAPIPortHold(service)
}

func serviceAPINodePort(service *corev1.Service) int32 {
	for _, port := range service.Spec.Ports {
		if port.Name == "https" {
			return port.NodePort
		}
	}

	return 0
}

func (p *Provider) nestedAPIService(
	ctx context.Context,
	namespace string,
) (*corev1.Service, error) {
	service, err := p.client.CoreV1().
		Services(namespace).
		Get(ctx, APIServiceName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("read API service before verifying its firewall grant: %w", err)
	}

	return service, nil
}

// The finalizer retains the Service and its NodePort during namespace deletion.
// An update uses the Service UID and resource version read by the caller.
func (p *Provider) setNestedAPIPortHold(
	ctx context.Context,
	service *corev1.Service,
	hold bool,
) error {
	if service.UID == "" || service.ResourceVersion == "" ||
		service.Labels[LabelManagedBy] != LabelManagedByValue {
		return errUnverifiedNestedAPIPort
	}

	if hold && (!service.DeletionTimestamp.IsZero() || serviceAPINodePort(service) == 0) {
		return errUnverifiedNestedAPIPort
	}

	if hasNestedAPIPortHold(service) == hold {
		return nil
	}

	updated := service.DeepCopy()
	if hold {
		updated.Finalizers = append(updated.Finalizers, nestedAPIPortFinalizer)
	} else {
		updated.Finalizers = slices.DeleteFunc(updated.Finalizers, func(name string) bool {
			return name == nestedAPIPortFinalizer
		})
	}

	persisted, err := p.client.CoreV1().
		Services(service.Namespace).
		Update(ctx, updated, metav1.UpdateOptions{})
	if err != nil {
		return fmt.Errorf("update the API service firewall reservation: %w", err)
	}

	return verifyNestedAPIPortReservation(service, persisted, hold)
}

func verifyNestedAPIPortReservation(original, persisted *corev1.Service, hold bool) error {
	if hold && (persisted == nil || persisted.UID != original.UID ||
		persisted.Labels[LabelManagedBy] != LabelManagedByValue ||
		!persisted.DeletionTimestamp.IsZero() || !hasNestedAPIPortHold(persisted) ||
		serviceAPINodePort(persisted) != serviceAPINodePort(original)) {
		return fmt.Errorf("verify the API service firewall reservation: %w", errUnverifiedNestedAPIPort)
	}

	return nil
}
