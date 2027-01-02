package talosprovisioner

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"google.golang.org/grpc"
)

const (
	dockerEtcdPeerPort        = "2380"
	dockerEtcdRecoveryTimeout = 2 * time.Minute
)

type dockerEtcdClient interface {
	etcdObservationClient
	EtcdRemoveMemberByID(
		ctx context.Context,
		request *machineapi.EtcdRemoveMemberByIDRequest,
		options ...grpc.CallOption,
	) error
}

func (p *Provisioner) openDockerEtcdClient(
	ctx context.Context,
	address string,
) (dockerEtcdClient, error) {
	if p.dockerEtcdClientFactory != nil {
		return p.dockerEtcdClientFactory(ctx, address)
	}

	return p.dialTalosClientWithRetry(ctx, address, "Docker etcd recovery connect")
}

// reconcileDockerEtcdSlots checks the addresses that scale-up will reuse. An old
// member at one of those addresses must be removed before its replacement starts.
func (p *Provisioner) reconcileDockerEtcdSlots(
	ctx context.Context,
	clusterName string,
	existing []container.Summary,
	specs []nodeSpec,
) error {
	if len(existing) == 0 || len(specs) == 0 {
		return nil
	}

	ctx, cancel := context.WithTimeout(ctx, dockerEtcdRecoveryTimeout)
	defer cancel()

	survivors, err := dockerEtcdSurvivorAddresses(clusterName, existing)
	if err != nil {
		return err
	}

	open := func(ctx context.Context, address string) (etcdObservationClient, error) {
		return p.openDockerEtcdClient(ctx, address)
	}

	before, err := observeEtcdQuorum(ctx, open, survivors)
	if err != nil {
		return err
	}

	stale, err := dockerEtcdRecoveryTarget(clusterName, specs, before, len(survivors))
	if err != nil || stale.memberID == 0 {
		return err
	}

	err = p.removeStaleDockerEtcdMember(ctx, clusterName, existing, stale, survivors[0])
	if err != nil {
		return err
	}

	after, err := observeEtcdQuorum(ctx, open, survivors)
	if err != nil {
		return err
	}

	err = verifyDockerEtcdRemoval(clusterName, specs, before, after, stale.memberID)
	if err != nil {
		return err
	}

	p.logf("  Confirmed etcd recovery for Docker control-plane slot %s\n", stale.name)

	return nil
}

func dockerEtcdSurvivorAddresses(
	clusterName string,
	existing []container.Summary,
) ([]string, error) {
	addresses := make([]string, 0, len(existing))

	for _, node := range existing {
		if node.NetworkSettings == nil || node.NetworkSettings.Networks[clusterName] == nil {
			return nil, fmt.Errorf("%w: Docker control plane %q is missing its cluster network",
				ErrEtcdObservationIncomplete, containerName(node))
		}

		addresses = append(addresses, node.NetworkSettings.Networks[clusterName].IPAddress)
	}

	return addresses, nil
}

type dockerEtcdSlot struct {
	nodeSpec

	memberID uint64
}

// dockerEtcdRecoveryTarget checks that the stale member can be removed safely.
func dockerEtcdRecoveryTarget(
	clusterName string,
	specs []nodeSpec,
	observation etcdQuorumObservation,
	survivorCount int,
) (dockerEtcdSlot, error) {
	target, err := dockerEtcdReplacementTarget(clusterName, specs, observation)
	if err != nil || target.memberID == 0 {
		return target, err
	}

	err = proveSurvivingQuorum(replacementTarget{
		ServerName: target.name, Role: RoleControlPlane, EtcdMemberID: target.memberID,
	}, observation)
	if err != nil {
		return dockerEtcdSlot{}, err
	}

	view := observation.Views[0]
	if len(view.Members) != survivorCount+1 {
		return dockerEtcdSlot{}, fmt.Errorf(
			"%w: a Docker etcd voter is missing from the surviving inventory",
			ErrEtcdQuorumUnproven,
		)
	}

	if view.Status.GetLeader() == target.memberID {
		return dockerEtcdSlot{}, fmt.Errorf(
			"%w: %q is still reported as leader",
			ErrEtcdQuorumUnproven,
			target.name,
		)
	}

	return target, nil
}

func dockerEtcdReplacementTarget(
	clusterName string,
	specs []nodeSpec,
	observation etcdQuorumObservation,
) (dockerEtcdSlot, error) {
	var target dockerEtcdSlot

	membership, err := consistentMembership(observation.Views)
	if err != nil {
		return target, err
	}

	if len(membership) == 0 {
		return target, fmt.Errorf(
			"%w: Docker etcd reports no members",
			ErrEtcdObservationIncomplete,
		)
	}

	err = validateDockerEtcdPeerAddresses(observation.Views)
	if err != nil {
		return target, err
	}

	for _, spec := range specs {
		member, err := dockerEtcdSlotMember(clusterName, spec, observation.Views)
		if err != nil {
			return dockerEtcdSlot{}, err
		}

		if member == 0 {
			continue
		}

		if target.memberID != 0 {
			return dockerEtcdSlot{}, fmt.Errorf(
				"%w: more than one Docker control-plane slot needs recovery",
				ErrEtcdQuorumUnproven,
			)
		}

		target = dockerEtcdSlot{nodeSpec: spec, memberID: member}
	}

	return target, nil
}

func validateDockerEtcdPeerAddresses(views []etcdMemberView) error {
	for _, view := range views {
		for _, member := range view.Members {
			peers := member.GetPeerUrls()
			if len(peers) == 0 || slices.ContainsFunc(peers, func(peer string) bool {
				return !dockerEtcdPeerAddress(peer).IsValid()
			}) {
				return fmt.Errorf("%w: Docker etcd member %d has no complete peer addresses",
					ErrEtcdObservationIncomplete, member.GetId())
			}
		}
	}

	return nil
}

// Every survivor must agree on both the slot identity and the member ID. Either
// a peer address or a hostname alone could identify a different, live machine.
func dockerEtcdSlotMember(
	clusterName string,
	spec nodeSpec,
	views []etcdMemberView,
) (uint64, error) {
	suffix := strings.TrimPrefix(spec.name, clusterName+"-controlplane-")
	originalName := clusterName + "-" + RoleControlPlane + "-" + suffix
	slotNames := []string{spec.name, originalName}
	expectedPeer := "https://" + net.JoinHostPort(spec.ip.String(), dockerEtcdPeerPort)

	var agreed uint64

	for index, view := range views {
		var candidate uint64

		for _, member := range view.Members {
			nameMatches := slices.Contains(slotNames, member.GetHostname())
			addressMatches := slices.ContainsFunc(member.GetPeerUrls(), func(raw string) bool {
				return dockerEtcdPeerAddress(raw) == spec.ip
			})

			if !nameMatches && !addressMatches {
				continue
			}

			if !nameMatches || !slices.Equal(member.GetPeerUrls(), []string{expectedPeer}) ||
				candidate != 0 {
				return 0, fmt.Errorf(
					"%w: etcd membership does not identify Docker slot %q uniquely",
					ErrEtcdQuorumUnproven,
					spec.name,
				)
			}

			candidate = member.GetId()
		}

		if index > 0 && candidate != agreed {
			return 0, fmt.Errorf(
				"%w: survivors disagree about Docker slot %q",
				ErrEtcdQuorumUnproven,
				spec.name,
			)
		}

		agreed = candidate
	}

	return agreed, nil
}

func dockerEtcdPeerAddress(peerURL string) netip.Addr {
	peer, err := url.Parse(peerURL)
	if err != nil {
		return netip.Addr{}
	}

	address, _ := netip.ParseAddr(peer.Hostname())

	return address.Unmap()
}

func (p *Provisioner) removeStaleDockerEtcdMember(
	ctx context.Context,
	clusterName string,
	existing []container.Summary,
	target dockerEtcdSlot,
	survivor string,
) error {
	client, err := p.openDockerEtcdClient(ctx, survivor)
	if err != nil {
		return fmt.Errorf("connect for Docker etcd recovery: %w", err)
	}

	defer client.Close() //nolint:errcheck

	// Recheck Docker immediately before the single membership write. An
	// attachment from any container can reserve the slot, regardless of labels.
	observedNetwork, err := p.dockerClient.NetworkInspect(
		ctx,
		clusterName,
		network.InspectOptions{},
	)
	if err != nil {
		return fmt.Errorf("inspect Docker recovery network: %w", err)
	}

	err = proveDockerEtcdSlotVacant(clusterName, existing, target, observedNetwork)
	if err != nil {
		return err
	}

	err = client.EtcdRemoveMemberByID(
		ctx,
		&machineapi.EtcdRemoveMemberByIDRequest{MemberId: target.memberID},
	)
	if err != nil {
		return fmt.Errorf("remove stale etcd member for Docker slot %q: %w", target.name, err)
	}

	return nil
}

func proveDockerEtcdSlotVacant(
	clusterName string,
	existing []container.Summary,
	target dockerEtcdSlot,
	observed network.Inspect,
) error {
	if observed.Name != clusterName {
		return fmt.Errorf(
			"%w: inspected an unexpected Docker network",
			ErrEtcdObservationIncomplete,
		)
	}

	for _, node := range existing {
		attachment, found := observed.Containers[node.ID]

		address, err := netip.ParsePrefix(attachment.IPv4Address)
		if !found || err != nil ||
			address.Addr().String() != node.NetworkSettings.Networks[clusterName].IPAddress {
			return fmt.Errorf(
				"%w: Docker control-plane attachments changed",
				ErrEtcdObservationIncomplete,
			)
		}
	}

	for _, endpoint := range observed.Containers {
		address, err := netip.ParsePrefix(endpoint.IPv4Address)
		if err != nil || address.Addr() == target.ip {
			return fmt.Errorf("%w: Docker network cannot prove slot %q is vacant",
				ErrEtcdObservationIncomplete, target.name)
		}
	}

	return nil
}

func verifyDockerEtcdRemoval(
	clusterName string,
	specs []nodeSpec,
	before, after etcdQuorumObservation,
	removed uint64,
) error {
	oldIDs, err := consistentMembership(before.Views)
	if err != nil {
		return err
	}

	want := slices.DeleteFunc(oldIDs, func(id uint64) bool { return id == removed })

	got, err := consistentMembership(after.Views)
	if err != nil {
		return err
	}

	if !slices.Equal(got, want) {
		return fmt.Errorf(
			"%w: Docker etcd membership did not converge after removal",
			ErrEtcdQuorumUnproven,
		)
	}

	_, err = healthySurvivors(after.Views, got, removed)
	if err != nil {
		return err
	}

	err = noActiveAlarms(after.Alarms)
	if err != nil {
		return err
	}

	target, err := dockerEtcdReplacementTarget(clusterName, specs, after)
	if err == nil && target.memberID != 0 {
		return fmt.Errorf(
			"%w: a Docker control-plane slot is still listed in etcd",
			ErrEtcdQuorumUnproven,
		)
	}

	return err
}
