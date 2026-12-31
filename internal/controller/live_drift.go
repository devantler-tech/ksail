package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	ctrl "sigs.k8s.io/controller-runtime"
)

const (
	liveDrift         = "LiveDrift"
	annotationOnly    = "AnnotationOnly"
	workerAttempt     = "WorkerAdditionAttempted"
	reasonUnavailable = "ObservationUnavailable"
	reasonDifference  = "ObservedDifference"
)

// Deliberately narrower than Updater. Update may also remove nodes, replace
// machines or wipe partitions. A new provider has to opt into this capability.
type workerAdder interface {
	AddMissingWorkers(
		ctx context.Context,
		name string,
		observed, desired *v1alpha1.ClusterSpec,
		stillCurrent func(context.Context) error,
	) error
}

func (r *ClusterReconciler) waitForInventory(ctx context.Context, cluster *v1alpha1.Cluster,
	before *v1alpha1.ClusterStatus, reason, message string,
) (ctrl.Result, error) {
	drift, ready := metav1.ConditionUnknown, metav1.ConditionUnknown
	if reason == reasonDifference {
		drift, ready = metav1.ConditionTrue, metav1.ConditionFalse
	}
	// Preserve ownership before replacing the phase and reasons used to
	// recognize clusters managed by an earlier operator.
	settleOwnership(cluster)
	cluster.Status.ObservedGeneration = cluster.Generation

	if cluster.Status.Phase == v1alpha1.ClusterPhaseReady {
		cluster.Status.Phase = v1alpha1.ClusterPhaseFailed
	}

	setCondition(cluster, liveDrift, drift, reason, message)
	setCondition(cluster, v1alpha1.ConditionReady, ready, reason, message)

	result := ctrl.Result{RequeueAfter: r.readyRequeue()}

	return result, r.updateStatusIfChanged(ctx, cluster, before)
}

func (r *ClusterReconciler) unknownObservation(ctx context.Context, cluster *v1alpha1.Cluster,
	before *v1alpha1.ClusterStatus,
) (ctrl.Result, error) {
	const message = "Could not read a complete provider inventory. No changes made. Retrying on the next poll."

	return r.waitForInventory(ctx, cluster, before, reasonUnavailable, message)
}

func (r *ClusterReconciler) report(ctx context.Context, cluster *v1alpha1.Cluster,
	before *v1alpha1.ClusterStatus, message string,
) (ctrl.Result, error) {
	return r.waitForInventory(ctx, cluster, before, reasonDifference, message)
}

func (r *ClusterReconciler) reconcileLive(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
	nodes *clusterupdate.NodeObservation,
	before *v1alpha1.ClusterStatus,
) (ctrl.Result, error) {
	if nodes == nil {
		return r.annotationOnly(ctx, cluster)
	}

	check := compareLive(cluster, nodes)
	if len(check.changes) != 0 {
		return r.handleDifference(ctx, cluster, provisioner, nodes, check, before)
	}

	message := "Checked " + strings.Join(check.fields, ", ") + "."
	if len(check.unknown) != 0 {
		message += " Could not verify " + strings.Join(check.unknown, ", ") + ". No changes made."

		return r.waitForInventory(ctx, cluster, before, "PartialObservation", message)
	}

	if cluster.Annotations[LastAppliedSpecAnnotation] == "" {
		err := r.recordAppliedSpec(ctx, cluster)
		if err != nil {
			return ctrl.Result{}, err
		}
	}

	setCondition(cluster, liveDrift, metav1.ConditionFalse, "ObservedFieldsMatch", message)

	return ctrl.Result{}, nil
}

func inTransition(cluster *v1alpha1.Cluster) bool {
	phase := cluster.Status.Phase

	return phase == v1alpha1.ClusterPhaseProvisioning || phase == v1alpha1.ClusterPhaseUpdating ||
		phase == v1alpha1.ClusterPhaseDeleting || phase == v1alpha1.ClusterPhaseStopped ||
		apimeta.IsStatusConditionTrue(cluster.Status.Conditions, v1alpha1.ConditionProgressing)
}

// Reuse Cluster.MarshalJSON's default pruning on both sides. A switch change
// alone is not permission to run the updater against a live cluster.
func comparableSpec(spec v1alpha1.ClusterSpec) ([]byte, error) {
	spec.ExperimentalLiveDrift = false
	wrapper := v1alpha1.Cluster{Spec: v1alpha1.Spec{Cluster: spec}}
	wrapper.Spec.Cluster.Provider = ResolveProvider(&wrapper)

	data, err := json.Marshal(wrapper)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidBaseline, err)
	}

	return data, nil
}

func pendingSpecEdit(cluster *v1alpha1.Cluster) (bool, error) {
	// Adoption drops any annotation from the previous owner.
	if !isOwned(cluster) {
		return false, nil
	}

	old, err := lastAppliedSpec(cluster)
	if err != nil {
		return false, fmt.Errorf("%w: %w", errInvalidBaseline, err)
	}

	if old == nil {
		return false, nil
	}

	applied, err := comparableSpec(*old)
	if err != nil {
		return false, err
	}

	wanted, err := comparableSpec(cluster.Spec.Cluster)
	if err != nil {
		return false, err
	}

	return !bytes.Equal(applied, wanted), nil
}

func noteSpecEdit(cluster *v1alpha1.Cluster, provisioner clusterprovisioner.Provisioner) {
	reason := "SpecChanged"
	if _, supported := provisioner.(nodeObserver); !supported {
		reason = annotationOnly
	}

	setCondition(
		cluster,
		liveDrift,
		metav1.ConditionUnknown,
		reason,
		"Compared only the last-applied annotation. Check again on the poll after the new spec is recorded.",
	)
}

func (r *ClusterReconciler) annotationOnly(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
) (ctrl.Result, error) {
	const prefix = "Live inventory unsupported. Using the last-applied annotation. "

	message := prefix + "No recorded changes."

	if cluster.Annotations[LastAppliedSpecAnnotation] == "" {
		err := r.recordAppliedSpec(ctx, cluster)
		if err != nil {
			return ctrl.Result{}, err
		}

		message = prefix + "Recorded an initial baseline."
	}

	setCondition(cluster, liveDrift, metav1.ConditionUnknown, annotationOnly, message)

	return ctrl.Result{}, nil
}

func canAddWorker(
	cluster *v1alpha1.Cluster,
	check comparison,
	nodes *clusterupdate.NodeObservation,
) bool {
	spec := &cluster.Spec.Cluster

	return spec.Distribution == v1alpha1.DistributionK3s &&
		ResolveProvider(cluster) == v1alpha1.ProviderDocker && mayRepair(cluster) &&
		len(check.unknown) == 0 && len(check.changes) == 1 &&
		check.changes[0].Field == workerField &&
		!nodes.SkipCounts &&
		nodes.Workers == spec.Workers-1 &&
		spec.Workers > 0
}

func mayRepair(cluster *v1alpha1.Cluster) bool {
	attempt := apimeta.FindStatusCondition(cluster.Status.Conditions, workerAttempt)
	if attempt != nil && attempt.ObservedGeneration == cluster.Generation {
		return false
	}

	if cluster.Annotations[LastAppliedSpecAnnotation] == "" {
		return false
	}

	if cluster.Status.Phase == v1alpha1.ClusterPhaseReady {
		return true
	}

	ready := apimeta.FindStatusCondition(cluster.Status.Conditions, v1alpha1.ConditionReady)

	return cluster.Status.Phase == v1alpha1.ClusterPhaseFailed && ready != nil &&
		(ready.Reason == reasonUnavailable || ready.Reason == reasonDifference)
}

func (r *ClusterReconciler) handleDifference(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
	nodes *clusterupdate.NodeObservation,
	check comparison,
	before *v1alpha1.ClusterStatus,
) (ctrl.Result, error) {
	message := describeChanges(check.changes) + ". "
	if len(check.unknown) != 0 {
		message += "Could not verify " + strings.Join(check.unknown, ", ") + ". "
	}

	adder, ok := provisioner.(workerAdder)
	if !ok || !canAddWorker(cluster, check, nodes) {
		return r.report(ctx, cluster, before, message+"Review manually. No automatic change.")
	}

	// Claim this generation before the external side effect. A conflict, lost
	// reply or process restart can never make a second replica repeat it.
	setCondition(
		cluster,
		workerAttempt,
		metav1.ConditionTrue,
		"Claimed",
		"At most one worker addition for this generation.",
	)

	_, err := r.report(ctx, cluster, before, message+"Checking whether one worker can be added.")
	if err != nil {
		return ctrl.Result{}, err
	}

	before = cluster.Status.DeepCopy()
	observed := cluster.Spec.Cluster.DeepCopy()
	observed.Workers, observed.ControlPlanes = nodes.Workers, nodes.ControlPlanes

	updateCtx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()

	err = adder.AddMissingWorkers(
		updateCtx,
		ProvisionedName(cluster),
		observed,
		cluster.Spec.Cluster.DeepCopy(),
		func(ctx context.Context) error { return r.stillCurrent(ctx, cluster) },
	)
	if err != nil {
		return r.report(
			ctx,
			cluster,
			before,
			message+"Worker addition unconfirmed. Verify the cluster manually.",
		)
	}

	return r.report(
		ctx,
		cluster,
		before,
		message+"Requested one worker. Waiting for the next observation.",
	)
}
