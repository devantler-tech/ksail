package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

// Reasons of the Owned condition.
const (
	reasonNotOwned      = "NotOwned"
	reasonCreating      = "CreatedByOperator"
	reasonAdopted       = "Adopted"
	reasonManagedBefore = "ManagedBefore"
)

// Failure reasons that say nothing about the underlying cluster, because it was never reached.
const (
	reasonProvisionerError  = "ProvisionerError"
	reasonExistsCheckFailed = "ExistsCheckFailed"
)

// errNotOwned is reported when the expected name belongs to a cluster the operator did not create.
var errNotOwned = errors.New(
	"a cluster with this name already exists and the operator did not create it",
)

// ensureOwned records that the underlying cluster belongs to the operator before anything touches
// it, so an operator that stops during a create still recognises its cluster. It returns errNotOwned
// for an existing cluster that is neither recorded nor explicitly adopted.
func (r *ClusterReconciler) ensureOwned(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	exists bool,
) error {
	before := cluster.Status.DeepCopy()

	switch {
	case ownedByRecord(cluster):
		return nil
	case managedBefore(cluster):
		recordManagedBefore(cluster)
	case !exists:
		recordOwned(cluster, reasonCreating, "The operator creates this cluster")
	case cluster.Annotations[v1alpha1.AdoptAnnotation] == "true":
		recordOwned(cluster, reasonAdopted, "The operator was asked to adopt this cluster")
	default:
		return fmt.Errorf(
			"%w: %q is left alone. Rename this resource, or set the annotation %s=true to hand the "+
				"cluster over. The operator then changes it to match the spec, and deletes it when "+
				"this resource is deleted",
			errNotOwned,
			ProvisionedName(cluster),
			v1alpha1.AdoptAnnotation,
		)
	}

	return r.updateStatusIfChanged(ctx, cluster, before)
}

// refuse reports a cluster that is not the operator's. Any other error is only retried, because the
// ownership record could not be written and nothing was done to the cluster.
func (r *ClusterReconciler) refuse(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	err error,
) (ctrl.Result, error) {
	if errors.Is(err, errNotOwned) {
		return r.fail(ctx, cluster, reasonNotOwned, err)
	}

	return ctrl.Result{}, err
}

func recordOwned(cluster *v1alpha1.Cluster, reason, message string) {
	// ownedByRecord compares this time with the creation time, which comes from the API server's
	// clock. An operator whose clock is behind must not disown its own cluster.
	recordedAt := metav1.Now()
	if recordedAt.Before(&cluster.CreationTimestamp) {
		recordedAt = cluster.CreationTimestamp
	}

	// A condition keeps its old time while it stays True, so a restored one is replaced.
	apimeta.RemoveStatusCondition(&cluster.Status.Conditions, v1alpha1.ConditionOwned)
	apimeta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionOwned,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: cluster.Generation,
		LastTransitionTime: recordedAt,
		Reason:             reason,
		Message:            message,
	})
}

func recordManagedBefore(cluster *v1alpha1.Cluster) {
	recordOwned(
		cluster,
		reasonManagedBefore,
		"An earlier operator version already managed this cluster",
	)
}

// isOwned reports whether the operator may delete the underlying cluster.
func isOwned(cluster *v1alpha1.Cluster) bool {
	return ownedByRecord(cluster) || managedBefore(cluster)
}

// ownedByRecord reads the Owned condition. A record older than the resource came from a backup: the
// cluster it was written for may have been replaced since.
func ownedByRecord(cluster *v1alpha1.Cluster) bool {
	owned := apimeta.FindStatusCondition(cluster.Status.Conditions, v1alpha1.ConditionOwned)

	return owned != nil && owned.Status == metav1.ConditionTrue &&
		!owned.LastTransitionTime.Before(&cluster.CreationTimestamp)
}

// managedBefore recognises a cluster that an operator without the Owned condition was managing. Such
// an operator always left a phase. A failure to reach the cluster at all proves nothing, unless
// something else shows that it was managed before that.
func managedBefore(cluster *v1alpha1.Cluster) bool {
	status := &cluster.Status

	if status.Phase == "" ||
		apimeta.FindStatusCondition(status.Conditions, v1alpha1.ConditionOwned) != nil ||
		(status.LastReconcileTime != nil && status.LastReconcileTime.Before(&cluster.CreationTimestamp)) {
		return false
	}

	ready := apimeta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
	if ready == nil ||
		(ready.Reason != reasonProvisionerError && ready.Reason != reasonExistsCheckFailed) {
		return true
	}

	return cluster.Annotations[LastAppliedSpecAnnotation] != "" ||
		apimeta.FindStatusCondition(status.Conditions, v1alpha1.ConditionIgnoredFields) != nil
}

// settleOwnership records who owns the cluster before a failure overwrites the phase and reasons
// that managedBefore reads.
func settleOwnership(cluster *v1alpha1.Cluster) {
	switch {
	case ownedByRecord(cluster):
	case managedBefore(cluster):
		recordManagedBefore(cluster)
	default:
		setCondition(
			cluster,
			v1alpha1.ConditionOwned,
			metav1.ConditionFalse,
			reasonNotOwned,
			"The operator has not created or adopted a cluster for this resource",
		)
	}
}
