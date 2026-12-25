package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
)

const (
	removalSettleTimeout  = time.Minute
	removalPassTimeout    = time.Minute
	removalCatchUpTimeout = 10 * time.Second
	removalSettleInterval = 500 * time.Millisecond
)

var (
	errRemovalTargetLeads  = errors.New("target is the current etcd leader")
	errRemovalMemberBehind = errors.New("etcd member is not caught up")
)

// removalTiming bounds how long read-only removal checks may be repeated. A zero timeout
// runs a check exactly once.
type removalTiming struct {
	// settle covers a whole proof: after the leave, stopping on a momentary failure would
	// strand a server that etcd has already dropped.
	settle time.Duration
	// pass limits one attempt. Not every client sets a limit of its own, and a read that is
	// never answered must not hold the removal lock forever.
	pass time.Duration
	// catchUp covers a member that has committed an entry but not applied it yet, which a
	// healthy member taking writes shows for a moment.
	catchUp  time.Duration
	interval time.Duration
}

func defaultRemovalTiming() removalTiming {
	return removalTiming{
		settle:   removalSettleTimeout,
		pass:     removalPassTimeout,
		catchUp:  removalCatchUpTimeout,
		interval: removalSettleInterval,
	}
}

// settleRemoval repeats a read-only check until it passes or the timeout is spent, and then
// returns its last refusal. The check must never change anything.
func (p *Provisioner) settleRemoval(
	ctx context.Context,
	timeout time.Duration,
	check func(context.Context) error,
) error {
	deadline := time.Now().Add(timeout)

	for {
		passCtx, cancel := context.WithTimeout(ctx, p.removalTiming.pass)
		err := check(passCtx)

		cancel()

		if err == nil {
			return nil
		}

		if !time.Now().Add(p.removalTiming.interval).Before(deadline) {
			return err
		}

		select {
		case <-ctx.Done():
			return errors.Join(err, ctx.Err())
		case <-time.After(p.removalTiming.interval):
		}
	}
}

func removalViewsCaughtUp(quorum etcdQuorumObservation) error {
	for _, view := range quorum.Views {
		if view.Status.GetRaftAppliedIndex() != view.Status.GetRaftIndex() {
			return fmt.Errorf("%w: %w", ErrControlPlaneScaleDownUnsafe, errRemovalMemberBehind)
		}
	}

	return nil
}

// readRemovalMember reads the target's own status until it proves the planned nonleader
// member, allowing it the catch-up time to apply what it has committed.
func (p *Provisioner) readRemovalMember(
	ctx context.Context,
	reader etcdObservationClient,
	target replacementTarget,
) error {
	return p.settleRemoval(ctx, p.removalTiming.catchUp, func(ctx context.Context) error {
		status, err := reader.EtcdStatus(ctx)
		if err != nil {
			return fmt.Errorf("read removal member identity: %w", err)
		}

		if len(status.GetMessages()) != 1 || status.GetMessages()[0].GetMemberStatus() == nil {
			return fmt.Errorf(
				"%w: target did not report one local member",
				ErrControlPlaneScaleDownUnsafe,
			)
		}

		if !removalMemberReady(status.GetMessages()[0].GetMemberStatus(), target) {
			return fmt.Errorf(
				"%w: membership client does not prove the planned nonleader target",
				ErrControlPlaneScaleDownUnsafe,
			)
		}

		return nil
	})
}

// readTarget proves one selected server can be removed. When the only thing in the way is
// that it leads etcd, it hands leadership to a proven survivor and proves everything again.
// Leadership is stable, so refusing would refuse every later run too.
func (removal *controlPlaneRemoval) readTarget(
	ctx context.Context,
	expected []*hcloud.Server,
	server *hcloud.Server,
) (controlPlaneRemovalState, error) {
	var state controlPlaneRemovalState

	read := func(ctx context.Context) error {
		var err error

		state, err = removal.provisioner.readControlPlaneRemoval(
			ctx, removal.cloud, removal.clientset, expected,
			removal.floating, removal.clusterName, server.Name,
		)

		return err
	}

	err := read(ctx)
	if !errors.Is(err, errRemovalTargetLeads) {
		return state, err
	}

	err = removal.moveLeadership(ctx, server)
	if err != nil {
		return controlPlaneRemovalState{}, err
	}

	err = removal.provisioner.settleRemoval(ctx, removal.provisioner.removalTiming.settle, read)

	return state, err
}

func (removal *controlPlaneRemoval) moveLeadership(
	ctx context.Context,
	server *hcloud.Server,
) error {
	ctx, cancel := context.WithTimeout(ctx, removalReadTimeout)
	defer cancel()

	address, err := removal.provisioner.hetznerNodeAddress(server)
	if err != nil {
		return err
	}

	client, err := removal.provisioner.openEtcdMembershipClient(ctx, address)
	if err != nil {
		return err
	}
	defer client.Close() //nolint:errcheck

	_, err = client.EtcdForfeitLeadership(ctx, &machineapi.EtcdForfeitLeadershipRequest{})
	if err != nil {
		return fmt.Errorf("move etcd leadership off removal target: %w", err)
	}

	return nil
}
