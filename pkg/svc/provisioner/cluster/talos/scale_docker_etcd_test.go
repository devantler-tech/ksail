package talosprovisioner_test

import (
	"context"
	"errors"
	"net"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/network"
	ocispec "github.com/opencontainers/image-spec/specs-go/v1"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
)

var errDockerEtcdRemovalUncertain = errors.New("membership response lost")

type dockerEtcdFixture struct {
	members  []*machineapi.EtcdMember
	removed  []uint64
	leader   uint64
	editView func(uint64, []*machineapi.EtcdMember) []*machineapi.EtcdMember
	remove   func(uint64) error
}

type dockerEtcdTestPeer struct {
	fixture *dockerEtcdFixture
	id      uint64
}

func (peer dockerEtcdTestPeer) EtcdMemberList(
	_ context.Context, request *machineapi.EtcdMemberListRequest, _ ...grpc.CallOption,
) (*machineapi.EtcdMemberListResponse, error) {
	if !request.GetQueryLocal() {
		return nil, errDockerEtcdRemovalUncertain
	}

	members := slices.Clone(peer.fixture.members)
	if peer.fixture.editView != nil {
		members = peer.fixture.editView(peer.id, members)
	}

	return &machineapi.EtcdMemberListResponse{
		Messages: []*machineapi.EtcdMembers{{Members: members}},
	}, nil
}

func (peer dockerEtcdTestPeer) EtcdStatus(
	context.Context, ...grpc.CallOption,
) (*machineapi.EtcdStatusResponse, error) {
	return &machineapi.EtcdStatusResponse{Messages: []*machineapi.EtcdStatus{{
		MemberStatus: &machineapi.EtcdMemberStatus{MemberId: peer.id, Leader: peer.fixture.leader},
	}}}, nil
}

func (dockerEtcdTestPeer) EtcdAlarmList(
	context.Context, ...grpc.CallOption,
) (*machineapi.EtcdAlarmListResponse, error) {
	return &machineapi.EtcdAlarmListResponse{Messages: []*machineapi.EtcdAlarm{{}}}, nil
}

func (peer dockerEtcdTestPeer) EtcdRemoveMemberByID(
	_ context.Context, request *machineapi.EtcdRemoveMemberByIDRequest, _ ...grpc.CallOption,
) error {
	memberID := request.GetMemberId()
	peer.fixture.removed = append(peer.fixture.removed, memberID)

	if peer.fixture.remove != nil {
		return peer.fixture.remove(memberID)
	}

	peer.fixture.members = slices.DeleteFunc(
		peer.fixture.members,
		func(member *machineapi.EtcdMember) bool {
			return member.GetId() == memberID
		},
	)

	return nil
}

func (dockerEtcdTestPeer) Close() error { return nil }

func (fixture *dockerEtcdFixture) open(
	_ context.Context, ip string,
) (talosprovisioner.DockerEtcdClientForTest, error) {
	for _, member := range fixture.members {
		if slices.Contains(member.GetPeerUrls(), dockerEtcdTestPeerURL(ip)) {
			return dockerEtcdTestPeer{fixture: fixture, id: member.GetId()}, nil
		}
	}

	return nil, errDockerDaemonUnavailable
}

func dockerEtcdTestPeerURL(ip string) string {
	return "https://" + net.JoinHostPort(ip, "2380")
}

func dockerEtcdTestMember(id uint64, name, ip string) *machineapi.EtcdMember {
	return &machineapi.EtcdMember{
		Id: id, Hostname: "scale-cluster-" + name, PeerUrls: []string{dockerEtcdTestPeerURL(ip)},
	}
}

func dockerEtcdRecoveryFixture() *dockerEtcdFixture {
	return &dockerEtcdFixture{
		leader: 2,
		members: []*machineapi.EtcdMember{
			dockerEtcdTestMember(1, "control-plane-1", "10.5.3.2"),
			dockerEtcdTestMember(2, "control-plane-2", "10.5.3.3"),
			dockerEtcdTestMember(3, "control-plane-3", "10.5.3.4"),
		},
	}
}

func dockerEtcdRecoveryNetwork() network.Inspect {
	return network.Inspect{
		Name: "scale-cluster",
		Containers: map[string]network.EndpointResource{
			"control-plane-2": {IPv4Address: "10.5.3.3/24"},
			"control-plane-3": {IPv4Address: "10.5.3.4/24"},
		},
	}
}

func TestAddDockerControlPlaneReconcilesStaleEtcdSlot(t *testing.T) {
	t.Parallel()

	client := scaleDockerClient(
		t, map[string]string{"scale-cluster": "10.5.3.0/24"}, "control-plane-2", "control-plane-3",
	)
	client.EXPECT().NetworkInspect(mock.Anything, "scale-cluster", network.InspectOptions{}).
		Return(dockerEtcdRecoveryNetwork(), nil).Once()

	fixture := dockerEtcdRecoveryFixture()

	client.EXPECT().ContainerCreate(
		mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, "scale-cluster-controlplane-1",
	).
		Run(func(context.Context, *container.Config, *container.HostConfig, *network.NetworkingConfig,
			*ocispec.Platform, string,
		) {
			assert.Equal(t, []uint64{1}, fixture.removed)
			assert.Len(t, fixture.members, 2)
		}).
		Return(container.CreateResponse{ID: "replacement-id"}, nil).Once()
	client.EXPECT().
		ContainerStart(mock.Anything, "replacement-id", container.StartOptions{}).
		Return(nil).
		Once()

	result := clusterupdate.NewEmptyUpdateResult()
	provisioner := newScaleProvisioner(t, client).WithDockerEtcdClientFactoryForTest(fixture.open)
	err := provisioner.AddDockerNodesForTest(
		t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1, result,
	)
	require.NoError(t, err)
	require.Len(t, result.AppliedChanges, 1)
}

func disagreeOnDockerEtcdSlot(fixture *dockerEtcdFixture, _ *network.Inspect) {
	fixture.editView = func(memberID uint64, members []*machineapi.EtcdMember) []*machineapi.EtcdMember {
		if memberID == 3 {
			members[0] = dockerEtcdTestMember(1, "control-plane-1", "10.5.3.9")
		}

		return members
	}
}

type dockerEtcdRefusalCase struct {
	name     string
	change   func(*dockerEtcdFixture, *network.Inspect)
	inspects bool
	removes  bool
}

func dockerEtcdRefusalCases() []dockerEtcdRefusalCase {
	return []dockerEtcdRefusalCase{
		{name: "disagreeing slot identity", change: disagreeOnDockerEtcdSlot},
		{
			name: "insufficient surviving quorum",
			change: func(f *dockerEtcdFixture, _ *network.Inspect) {
				f.members = append(
					f.members,
					dockerEtcdTestMember(4, "control-plane-4", "10.5.3.5"),
				)
			},
		},
		{name: "stale member still leads", change: func(f *dockerEtcdFixture, _ *network.Inspect) {
			f.leader = 1
		}},
		{
			name:     "slot already attached",
			inspects: true,
			change: func(_ *dockerEtcdFixture, observed *network.Inspect) {
				observed.Containers["unexpected-container"] = network.EndpointResource{
					IPv4Address: "10.5.3.2/24",
				}
			},
		},
		{
			name:     "uncertain removal",
			inspects: true,
			removes:  true,
			change: func(f *dockerEtcdFixture, _ *network.Inspect) {
				f.remove = func(uint64) error { return errDockerEtcdRemovalUncertain }
			},
		},
		{
			name: "membership unchanged after removal", inspects: true, removes: true,
			change: func(f *dockerEtcdFixture, _ *network.Inspect) {
				f.remove = func(uint64) error { return nil }
			},
		},
	}
}

func TestAddDockerControlPlaneRefusesUnprovenEtcdRecovery(t *testing.T) {
	t.Parallel()

	for _, testCase := range dockerEtcdRefusalCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			client := scaleDockerClient(
				t,
				map[string]string{"scale-cluster": "10.5.3.0/24"},
				"control-plane-2",
				"control-plane-3",
			)
			observedNetwork := dockerEtcdRecoveryNetwork()
			fixture := dockerEtcdRecoveryFixture()
			testCase.change(fixture, &observedNetwork)

			if testCase.inspects {
				client.EXPECT().
					NetworkInspect(mock.Anything, "scale-cluster", network.InspectOptions{}).
					Return(observedNetwork, nil).
					Once()
			}

			result := clusterupdate.NewEmptyUpdateResult()
			provisioner := newScaleProvisioner(
				t,
				client,
			).WithDockerEtcdClientFactoryForTest(fixture.open)

			err := provisioner.AddDockerNodesForTest(
				t.Context(), "scale-cluster", talosprovisioner.RoleControlPlane, 1, result,
			)
			require.Error(t, err)
			assert.Empty(t, result.AppliedChanges)

			if testCase.removes {
				assert.Equal(t, []uint64{1}, fixture.removed)
			} else {
				assert.Empty(t, fixture.removed)
			}
		})
	}
}
