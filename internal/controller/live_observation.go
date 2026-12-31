package controller

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const pollTimeout = 10 * time.Second

var (
	errPollBusy        = errors.New("a provider read is already running")
	errStalePoll       = errors.New("the Cluster changed during observation")
	errPartialPoll     = errors.New("incomplete node observation")
	errInvalidBaseline = errors.New("cannot compare the last-applied spec")
)

// A nil observation without an error means this provider has no live comparison.
type nodeObserver interface {
	ObserveNodes(
		ctx context.Context,
		name string,
		desired *v1alpha1.ClusterSpec,
	) (*clusterupdate.NodeObservation, error)
}

type inventory struct {
	exists   bool
	nodes    *clusterupdate.NodeObservation
	specEdit bool
}

func checkExists(
	ctx context.Context,
	provisioner clusterprovisioner.Provisioner,
	name string,
) (inventory, error) {
	exists, err := provisioner.Exists(ctx, name)
	if err != nil {
		return inventory{}, fmt.Errorf("check cluster existence: %w", err)
	}

	return inventory{exists: exists}, nil
}

func inspectProvider(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
) (inventory, error) {
	name := ProvisionedName(cluster)

	// Decide before asking for nodes. The updater does its own discovery.
	edited, err := pendingSpecEdit(cluster)
	if err != nil {
		return inventory{}, err
	}

	observer, supported := provisioner.(nodeObserver)
	if edited || !supported {
		view, err := checkExists(ctx, provisioner, name)
		view.specEdit = edited

		return view, err
	}

	// An owned cluster with a complete inventory needs no second Exists
	// lookup. Creation and adoption still require the normal ownership check.
	if !isOwned(cluster) {
		view, err := checkExists(ctx, provisioner, name)
		if err != nil || !view.exists || !adoptRequested(cluster) {
			return view, err
		}

		return observeInventory(ctx, observer, name, &cluster.Spec.Cluster)
	}

	view, err := observeInventory(ctx, observer, name, &cluster.Spec.Cluster)
	if err != nil || view.nodes != nil {
		return view, err
	}

	return checkExists(ctx, provisioner, name)
}

func observeInventory(
	ctx context.Context,
	observer nodeObserver,
	name string,
	spec *v1alpha1.ClusterSpec,
) (inventory, error) {
	if ctx.Err() != nil {
		return inventory{}, fmt.Errorf("read inventory: %w", ctx.Err())
	}

	nodes, err := observer.ObserveNodes(ctx, name, spec)
	if err != nil {
		return inventory{}, fmt.Errorf("observe cluster nodes: %w", err)
	}

	if nodes != nil && (nodes.Workers < 0 || nodes.Stopped < 0 ||
		(!nodes.SkipCounts && nodes.ControlPlanes < 1) ||
		int64(nodes.Stopped) > int64(nodes.ControlPlanes)+int64(nodes.Workers)) {
		return inventory{}, errPartialPoll
	}

	return inventory{exists: true, nodes: nodes}, nil
}

// Share a deadline across Exists and the optional inventory. A driver that
// ignores cancellation keeps its slot until it returns, never a queue of reads.
func (r *ClusterReconciler) inspect(
	ctx context.Context,
	cluster *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
) (inventory, error) {
	if !cluster.Spec.Cluster.ExperimentalLiveDrift {
		return checkExists(ctx, provisioner, ProvisionedName(cluster))
	}

	key := client.ObjectKeyFromObject(cluster)
	if _, busy := r.polls.LoadOrStore(key, struct{}{}); busy {
		return inventory{}, errPollBusy
	}

	ctx, cancel := context.WithTimeout(ctx, pollTimeout)
	defer cancel()

	copyOfCluster := cluster.DeepCopy()
	done := make(chan struct{})

	var (
		view inventory
		err  error
	)

	go func() {
		defer close(done)
		defer r.polls.Delete(key)

		view, err = inspectProvider(ctx, copyOfCluster, provisioner)
	}()

	select {
	case <-ctx.Done():
		return inventory{}, fmt.Errorf("read inventory: %w", ctx.Err())
	case <-done:
		if err != nil {
			return inventory{}, err
		}

		return view, r.stillCurrent(ctx, cluster)
	}
}

// Use the uncached API reader. Status writes also use resourceVersion as a
// compare-and-swap, including the claim made before any worker addition.
func (r *ClusterReconciler) stillCurrent(ctx context.Context, cluster *v1alpha1.Cluster) error {
	var fresh v1alpha1.Cluster

	err := r.reader().Get(ctx, client.ObjectKeyFromObject(cluster), &fresh)
	if err != nil {
		return fmt.Errorf("check current Cluster: %w", err)
	}

	if fresh.UID != cluster.UID || fresh.Generation != cluster.Generation ||
		fresh.ResourceVersion != cluster.ResourceVersion || !fresh.DeletionTimestamp.IsZero() {
		return errStalePoll
	}

	err = ctx.Err()
	if err != nil {
		return fmt.Errorf("check freshness: %w", err)
	}

	return nil
}
