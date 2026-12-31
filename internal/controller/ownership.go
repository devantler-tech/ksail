package controller

import (
	"context"
	"errors"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	vclusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/vcluster"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// Reasons of the Owned condition.
const (
	reasonNotOwned      = "NotOwned"
	reasonNotCreated    = "NotCreated"
	reasonOtherCluster  = "OtherCluster"
	reasonCreating      = "CreatedByOperator"
	reasonAdopted       = "Adopted"
	reasonManagedBefore = "ManagedBefore"
)

// Failure reasons that say nothing about the underlying cluster, because it was never reached.
const (
	reasonProvisionerError  = "ProvisionerError"
	reasonExistsCheckFailed = "ExistsCheckFailed"
)

// errPartlyGone is reported when a delete cannot find the cluster, but parts of it still exist.
var errPartlyGone = errors.New("parts of the cluster still exist, delete them with your provider")

// errNotOwned is reported when the expected name belongs to something the operator did not create.
var errNotOwned = errors.New("this name is taken by something the operator did not create")

func adoptRequested(cluster *v1alpha1.Cluster) bool {
	return cluster.Annotations[v1alpha1.AdoptAnnotation] == "true"
}

// ensureOwned records that the underlying cluster belongs to the operator before anything touches
// it, so an operator that stops during a create still recognises its cluster. It returns errNotOwned
// for an existing cluster that is neither recorded nor explicitly adopted.
func (r *ClusterReconciler) ensureOwned(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	exists bool,
) error {
	before := cluster.Status.DeepCopy()

	if ownedByRecord(cluster) {
		return r.completeRecord(ctx, cluster)
	}

	if managedBefore(cluster) {
		recordManagedBefore(cluster)

		return r.updateStatusIfChanged(ctx, cluster, before)
	}

	taken, err := r.takenBy(ctx, cluster, exists)
	if err != nil {
		return err
	}

	switch {
	case taken == "":
		recordOwned(cluster, reasonCreating, "The operator creates this cluster")
	case adoptRequested(cluster):
		err := r.dropBaselines(ctx, cluster)
		if err != nil {
			return err
		}

		recordOwned(cluster, reasonAdopted, "The operator was asked to adopt this cluster")
	default:
		return fmt.Errorf(
			"%w: the %s is left alone. Rename this resource, or set the annotation %s=true to hand "+
				"it over. The operator then changes it to match the spec, and deletes it with "+
				"everything in it when this resource is deleted",
			errNotOwned,
			taken,
			v1alpha1.AdoptAnnotation,
		)
	}

	return r.updateStatusIfChanged(ctx, cluster, before)
}

// completeRecord writes down which cluster the operator owns when an earlier version recorded less,
// or an outdated Cluster definition dropped it. The spec was checked against what is there. A plain
// update leaves the time of the last reconcile alone: with an outdated definition a new time would
// be the only change, and start the next reconcile at once, without end.
func (r *ClusterReconciler) completeRecord(ctx context.Context, cluster *v1alpha1.Cluster) error {
	identity, place := clusterIdentity(cluster), clusterPlace(cluster)
	if cluster.Status.OwnedCluster == identity && cluster.Status.OwnedPlace == place {
		return nil
	}

	cluster.Status.OwnedCluster, cluster.Status.OwnedPlace = identity, place

	return r.updateStatus(ctx, cluster)
}

// takenBy names what already exists under the name of the cluster, or returns "" when the name is
// free. A nested cluster lives in a namespace of its own, which is deleted with the cluster, so a
// namespace that was there before the first create counts too. After a failed create the namespace is
// the operator's own.
func (r *ClusterReconciler) takenBy(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	exists bool,
) (string, error) {
	if exists {
		return fmt.Sprintf("cluster %q", ProvisionedName(cluster)), nil
	}

	name := nestedNamespace(cluster)
	if name == "" || createFailed(cluster) {
		return "", nil
	}

	err := r.reader().Get(ctx, client.ObjectKey{Name: name}, &corev1.Namespace{})
	if apierrors.IsNotFound(err) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("look for the namespace %s: %w", name, err)
	}

	return fmt.Sprintf("namespace %q", name), nil
}

// nestedNamespace returns the namespace that holds the cluster when it runs inside Kubernetes, or "".
func nestedNamespace(cluster *v1alpha1.Cluster) string {
	switch {
	case ResolveProvider(cluster) != v1alpha1.ProviderKubernetes:
		return ""
	case cluster.Spec.Cluster.Distribution == v1alpha1.DistributionVCluster:
		return vclusterprovisioner.NamespacePrefix + ProvisionedName(cluster)
	case cluster.Spec.Cluster.Distribution == v1alpha1.DistributionK3s:
		// Its Exists already looks for the namespace.
		return ""
	default:
		return kubernetesprovider.NamespaceName(ProvisionedName(cluster))
	}
}

// dropBaselines removes what was recorded as applied. In a restored or copied resource that describes
// another cluster, and comparing an adopted cluster with it would change or uninstall the wrong
// things.
func (r *ClusterReconciler) dropBaselines(ctx context.Context, cluster *v1alpha1.Cluster) error {
	updated := cluster.DeepCopy()
	delete(updated.Annotations, LastAppliedSpecAnnotation)
	delete(updated.Annotations, v1alpha1.LastAppliedComponentsAnnotation)

	if len(updated.Annotations) == len(cluster.Annotations) {
		return nil
	}

	err := r.Update(ctx, updated)
	if err != nil {
		return fmt.Errorf("remove the last-applied records before adopting: %w", err)
	}

	cluster.ObjectMeta = updated.ObjectMeta

	return nil
}

// withdrawAfterFailedCreate takes the ownership record back when a failed create left no cluster.
// Otherwise a cluster that someone else creates later under the same name would count as the
// operator's. The record stays when the provider does not answer: the cluster may be there.
func (r *ClusterReconciler) withdrawAfterFailedCreate(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
) error {
	exists, err := provisioner.Exists(ctx, ProvisionedName(cluster))
	if err != nil || exists {
		return nil //nolint:nilerr // The failed create is reported; the record must stay.
	}

	setOwned(
		cluster, metav1.ConditionFalse, reasonNotCreated, "The create failed and left no cluster",
	)

	return r.storeOwned(ctx, cluster)
}

// storeOwned writes the Owned condition to the stored resource, also when that was changed since it
// was read. A create takes minutes, and a plain status update would then be refused.
func (r *ClusterReconciler) storeOwned(ctx context.Context, cluster *v1alpha1.Cluster) error {
	owned := apimeta.FindStatusCondition(cluster.Status.Conditions, v1alpha1.ConditionOwned)

	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		stored := &v1alpha1.Cluster{}

		err := r.reader().Get(ctx, client.ObjectKeyFromObject(cluster), stored)
		if err != nil {
			return err //nolint:wrapcheck // Wrapped below; the retry reads the plain error.
		}

		if stored.UID != cluster.UID {
			return nil
		}

		apimeta.RemoveStatusCondition(&stored.Status.Conditions, v1alpha1.ConditionOwned)
		apimeta.SetStatusCondition(&stored.Status.Conditions, *owned)

		err = r.Status().Update(ctx, stored)
		if err != nil {
			return err //nolint:wrapcheck // Wrapped below; the retry reads the plain error.
		}

		// The caller reports the failure next, on top of this write. The generation stays: this
		// attempt was for the spec that was read.
		cluster.ResourceVersion = stored.ResourceVersion
		stored.Status.DeepCopyInto(&cluster.Status)

		return nil
	})
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("withdraw the ownership record: %w", err)
	}

	return nil
}

// deleteLeftovers removes what a failed create may have left behind, such as a network. It does
// nothing when a cluster with the name exists by now: that one is not the operator's.
func (r *ClusterReconciler) deleteLeftovers(ctx context.Context, cluster *v1alpha1.Cluster) error {
	provisioner, err := r.NewProvisioner(ctx, cluster)
	if err != nil {
		return fmt.Errorf("build provisioner for deletion: %w", err)
	}

	exists, err := provisioner.Exists(ctx, ProvisionedName(cluster))
	if err != nil {
		return fmt.Errorf("look for a cluster before deletion: %w", err)
	}

	if exists {
		return nil
	}

	err = deleteIfPresent(ctx, provisioner, cluster)
	if err != nil {
		return fmt.Errorf("delete what the failed create left: %w", err)
	}

	return nil
}

// deleteIfPresent deletes the cluster. One that is already gone counts as deleted, or its resource
// could never be removed. A delete may look at one part only, such as the network, so the cluster
// counts as gone only when its lookup finds nothing either.
func deleteIfPresent(
	ctx context.Context,
	provisioner clusterprovisioner.Provisioner,
	cluster *v1alpha1.Cluster,
) error {
	name := ProvisionedName(cluster)

	err := provisioner.Delete(ctx, name)
	if !errors.Is(err, clustererr.ErrClusterNotFound) {
		return err //nolint:wrapcheck // The callers say what was being deleted.
	}

	exists, existsErr := provisioner.Exists(ctx, name)
	if existsErr != nil {
		return fmt.Errorf("look for the cluster after %w: %w", err, existsErr)
	}

	if exists {
		return fmt.Errorf("%w: %w", errPartlyGone, err)
	}

	logf.FromContext(ctx).Info("the cluster is already gone", "cluster", name)

	return nil
}

// createFailed reports whether the operator's last create failed without leaving a cluster. It counts
// only for the cluster that the spec still stands for: another one has another namespace, which may
// be someone else's. A record from a backup says nothing about what is there now.
func createFailed(cluster *v1alpha1.Cluster) bool {
	owned := apimeta.FindStatusCondition(cluster.Status.Conditions, v1alpha1.ConditionOwned)
	if owned == nil || owned.Status != metav1.ConditionFalse || owned.Reason != reasonNotCreated ||
		owned.LastTransitionTime.Before(&cluster.CreationTimestamp) {
		return false
	}

	// An outdated Cluster definition drops the record, and an earlier version wrote no place. The spec
	// is then the same if nothing in the resource was changed.
	if cluster.Status.OwnedCluster == "" ||
		(cluster.Status.OwnedPlace == "" && clusterPlace(cluster) != "") {
		return owned.ObservedGeneration == cluster.Generation
	}

	return standsForOwned(cluster)
}

// refuse reports a cluster that is not the operator's. Any other error is only retried, because the
// ownership record could not be written and nothing was done to the cluster.
func (r *ClusterReconciler) refuse(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	err error,
) (ctrl.Result, error) {
	if errors.Is(err, errNotOwned) {
		// After a failed create this withdraws the permission to clean up: the name is taken now.
		setCondition(
			cluster,
			v1alpha1.ConditionOwned,
			metav1.ConditionFalse,
			reasonNotOwned,
			"The operator has not created or adopted a cluster for this resource",
		)

		return r.fail(ctx, cluster, reasonNotOwned, err)
	}

	return ctrl.Result{}, err
}

func recordOwned(cluster *v1alpha1.Cluster, reason, message string) {
	cluster.Status.OwnedCluster = clusterIdentity(cluster)
	cluster.Status.OwnedPlace = clusterPlace(cluster)
	setOwned(cluster, metav1.ConditionTrue, reason, message)
}

// setOwned writes the Owned condition as of now.
func setOwned(
	cluster *v1alpha1.Cluster,
	status metav1.ConditionStatus,
	reason, message string,
) {
	// Readers compare this time with the creation time, which comes from the API server's clock. An
	// operator whose clock is behind must not disown its own cluster.
	recordedAt := metav1.Now()
	if recordedAt.Before(&cluster.CreationTimestamp) {
		recordedAt = cluster.CreationTimestamp
	}

	// A condition keeps its old time while its status stays the same, so a restored one is replaced.
	apimeta.RemoveStatusCondition(&cluster.Status.Conditions, v1alpha1.ConditionOwned)
	apimeta.SetStatusCondition(&cluster.Status.Conditions, metav1.Condition{
		Type:               v1alpha1.ConditionOwned,
		Status:             status,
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
// something else shows that it was managed before that. The reason of such a failure stays while a
// create runs, so it only counts in the phase Failed.
func managedBefore(cluster *v1alpha1.Cluster) bool {
	status := &cluster.Status

	if status.Phase == "" ||
		apimeta.FindStatusCondition(status.Conditions, v1alpha1.ConditionOwned) != nil ||
		(status.LastReconcileTime != nil && status.LastReconcileTime.Before(&cluster.CreationTimestamp)) {
		return false
	}

	ready := apimeta.FindStatusCondition(status.Conditions, v1alpha1.ConditionReady)
	if status.Phase != v1alpha1.ClusterPhaseFailed || ready == nil ||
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
	case ownedByRecord(cluster), createFailed(cluster):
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
