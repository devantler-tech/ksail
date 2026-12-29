package talosprovisioner_test

import (
	"context"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestObserveNodesDocker(t *testing.T) {
	t.Parallel()

	const running = "ghcr.io/siderolabs/talos:v1.14.6"

	controlPlane := container.Summary{
		Names: []string{"/test-control-plane-1"}, State: "running", Image: running,
		Labels: map[string]string{"talos.type": "controlplane"},
	}
	worker := func(image string) container.Summary {
		return container.Summary{
			Names: []string{"/test-worker-1"}, State: "exited", Image: image,
			Labels: map[string]string{"talos.type": "worker"},
		}
	}

	for _, test := range []struct {
		name  string
		nodes []container.Summary
		want  clusterupdate.NodeObservation
	}{
		{
			"removed worker",
			[]container.Summary{controlPlane},
			clusterupdate.NodeObservation{ControlPlanes: 1, TalosVersion: "v1.14.6"},
		},
		{
			"stopped worker",
			[]container.Summary{controlPlane, worker(running)},
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1, TalosVersion: "v1.14.6"},
		},
		{
			"unknown tag",
			[]container.Summary{controlPlane, worker("sha256:abc")},
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1},
		},
		{
			"mixed tags",
			[]container.Summary{controlPlane, worker(talosprovisioner.NodeImage("v1.14.5"))},
			clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1},
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			prov := observeDockerFixture(t, test.nodes)
			desired := &v1alpha1.ClusterSpec{
				Workers:           2,
				KubernetesVersion: "v1.37.1",
				Talos:             v1alpha1.OptionsTalos{Version: "v1.14.9"},
			}
			got, err := prov.ObserveNodes(t.Context(), "test", desired)
			require.NoError(t, err)
			assert.Equal(t, &test.want, got)
		})
	}
}

func observeDockerFixture(t *testing.T, nodes []container.Summary) *talosprovisioner.Provisioner {
	t.Helper()

	client := docker.NewMockAPIClient(t)
	client.EXPECT().ContainerList(mock.Anything, mock.Anything).
		Run(func(_ context.Context, opts container.ListOptions) {
			assert.True(t, opts.All)
			assert.ElementsMatch(
				t,
				[]string{"talos.cluster.name=test", "talos.owned=true"},
				opts.Filters.Get("label"),
			)
		}).
		Return(nodes, nil).Once()

	return talosprovisioner.NewProvisioner(nil, nil).WithDockerClient(client)
}

func TestObserveNodesDockerUnknownRole(t *testing.T) {
	t.Parallel()

	prov := observeDockerFixture(t, []container.Summary{
		{
			Names:  []string{"/cp"},
			Labels: map[string]string{"talos.type": "controlplane"},
			State:  "running",
		},
		{Names: []string{"/test-worker-1"}, State: "running"},
	})
	got, err := prov.ObserveNodes(t.Context(), "test", &v1alpha1.ClusterSpec{})
	require.Error(t, err, "a name cannot stand in for a role label")
	assert.Nil(t, got)
}

func TestObserveNodesHetzner(t *testing.T) {
	t.Parallel()

	for _, test := range []struct {
		name, secondType, wantType string
	}{
		{"uniform", "cx22", "cx22"},
		{"missing", "", ""},
		{"mixed", "cx33", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			infra := provider.NewMockProvider()
			infra.On("ListNodes", mock.Anything, "test").Return([]provider.NodeInfo{
				{Name: "cp1", Role: "control-plane", State: "running", ServerType: "cx22"},
				{Name: "cp2", Role: "control-plane", State: "running", ServerType: test.secondType},
				{Name: "worker", Role: "worker", State: "off", ServerType: "cx32"},
			}, nil).Once()

			prov := talosprovisioner.NewProvisioner(nil, nil).WithInfraProvider(infra).
				WithHetznerOptions(v1alpha1.OptionsHetzner{ControlPlaneServerType: "cx23"})
			got, err := prov.ObserveNodes(t.Context(), "test", &v1alpha1.ClusterSpec{})
			require.NoError(t, err)
			assert.Equal(t, &clusterupdate.NodeObservation{
				ControlPlanes: 2, Workers: 1, Stopped: 1,
				ControlPlaneServerType: test.wantType, WorkerServerType: "cx32",
			}, got)
			infra.AssertExpectations(t)
		})
	}
}

func TestObserveNodesOmni(t *testing.T) {
	t.Parallel()

	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", ctx, "test").Return([]provider.NodeInfo{
		{Name: "cp1", Role: "control-plane", State: "RUNNING"},
		{Name: "worker", Role: "worker", State: "POWERED_OFF"},
	}, nil).Once()

	prov := talosprovisioner.NewProvisioner(nil, nil).WithInfraProvider(infra).
		WithOmniOptions(v1alpha1.OptionsOmni{TalosVersion: "v1.14.6", KubernetesVersion: "v1.37.1"})
	got, err := prov.ObserveNodes(ctx, "test", &v1alpha1.ClusterSpec{})
	require.NoError(t, err)
	assert.Equal(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1}, got)
	infra.AssertExpectations(t)
}

func TestObserveNodesCloudRejectsIncompleteInventory(t *testing.T) {
	t.Parallel()

	controlPlane := provider.NodeInfo{Name: "cp1", Role: "control-plane", State: "RUNNING"}
	for name, nodes := range map[string][]provider.NodeInfo{
		"empty":            nil,
		"no control plane": {{Name: "worker", Role: "worker", State: "RUNNING"}},
		"duplicate name":   {controlPlane, controlPlane},
		"unknown role":     {controlPlane, {Name: "new", State: "RUNNING"}},
		"changing":         {controlPlane, {Name: "worker", Role: "worker", State: "BOOTING"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			infra := provider.NewMockProvider()
			infra.On("ListNodes", mock.Anything, "test").Return(nodes, nil).Once()

			prov := talosprovisioner.NewProvisioner(nil, nil).WithInfraProvider(infra).
				WithOmniOptions(v1alpha1.OptionsOmni{})
			got, err := prov.ObserveNodes(t.Context(), "test", &v1alpha1.ClusterSpec{})
			require.Error(t, err)
			assert.Nil(t, got)
			infra.AssertExpectations(t)
		})
	}
}

func TestObserveNodesProviderReadFailed(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "test").Return(nil, context.DeadlineExceeded).Once()
	prov := talosprovisioner.NewProvisioner(nil, nil).WithInfraProvider(infra).
		WithHetznerOptions(v1alpha1.OptionsHetzner{})

	got, err := prov.ObserveNodes(t.Context(), "test", &v1alpha1.ClusterSpec{ControlPlanes: 1})
	require.ErrorIs(t, err, context.DeadlineExceeded)
	assert.Nil(t, got)
	infra.AssertExpectations(t)
}
