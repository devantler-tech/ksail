package k3dprovisioner_test

import (
	"context"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/runner"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/kubernetes/fake"
)

const observedServerImage = "rancher/k3s:v1.36.1-k3s1"

func stillCurrent(context.Context) error { return nil }

func observedServer() provider.NodeInfo {
	return provider.NodeInfo{
		Name:  "k3d-dev-server-0",
		Role:  "server",
		State: "running",
		Image: observedServerImage,
	}
}

func readyK3dNode(name string) *corev1.Node {
	return &corev1.Node{
		Name: name,
		Status: corev1.NodeStatus{Conditions: []corev1.NodeCondition{
			{Type: corev1.NodeReady, Status: corev1.ConditionTrue},
		}},
	}
}

func TestObserveK3dNodes(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return([]provider.NodeInfo{
		observedServer(),
		{Name: "k3d-dev-agent-0", Role: "agent", State: "exited"},
		{Name: "k3d-dev-serverlb", Role: "loadbalancer", State: "running"},
		{Name: "registry", Role: "registry", State: "running"},
	}, nil).Once()
	prov := k3dprovisioner.NewProvisioner(namedConfig("other"), "").
		WithObservationForTest(infra, nil, nil)
	got, err := prov.ObserveNodes(t.Context(), "dev", &v1alpha1.ClusterSpec{Workers: 9})
	require.NoError(t, err)
	assert.Equal(t, &clusterupdate.NodeObservation{ControlPlanes: 1, Workers: 1, Stopped: 1}, got)
	infra.AssertExpectations(t)
}

func TestK3dAddMissingWorker(t *testing.T) {
	t.Parallel()

	// k3d node create wraps the requested agent name in its own prefix and replica index.
	agent := provider.NodeInfo{
		Name: "k3d-k3d-dev-agent-0-0", Role: "agent", State: "running", Image: observedServerImage,
	}
	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").
		Return([]provider.NodeInfo{observedServer(), agent}, nil).
		Once()

	commands := runner.NewMockCommandRunner(t)
	commands.EXPECT().Run(mock.Anything, mock.MatchedBy(func(cmd *cobra.Command) bool {
		return cmd.Name() == "create"
	}), []string{
		"k3d-dev-agent-1",
		"--cluster",
		"dev",
		"--role",
		"agent",
		"--wait",
		"--image",
		observedServerImage,
	}).Return(runner.CommandResult{}, nil).Once()

	child := fake.NewClientset(readyK3dNode(observedServer().Name), readyK3dNode(agent.Name))
	cfg := &k3dv1alpha5.SimpleConfig{Agents: 2, Image: observedServerImage}
	prov := k3dprovisioner.NewProvisioner(cfg, "").WithObservationForTest(infra, child, commands)
	observed := &v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1}
	desired := &v1alpha1.ClusterSpec{Workers: 2}

	require.NoError(t, prov.AddMissingWorkers(t.Context(), "dev", observed, desired, stillCurrent))
	infra.AssertExpectations(t)
	require.Len(t, child.Actions(), 1)
	assert.True(t, child.Actions()[0].Matches("list", "nodes"))
	assert.Equal(t, observedServerImage, cfg.Image)
}

func TestK3dRefusesUnsafeWorkerChange(t *testing.T) {
	t.Parallel()

	server := observedServer()
	stopped := server
	stopped.State = "exited"

	for name, testCase := range map[string]struct {
		workers int32
		nodes   []provider.NodeInfo
	}{
		"scale down":        {workers: 0},
		"more than one":     {workers: 3},
		"partial inventory": {workers: 1, nodes: []provider.NodeInfo{}},
		"stopped server":    {workers: 1, nodes: []provider.NodeInfo{stopped}},
		"unknown role": {workers: 1, nodes: []provider.NodeInfo{
			server, {Name: "other", State: "running", Role: "unknown"},
		}},
		"already restored": {workers: 1, nodes: []provider.NodeInfo{
			server, {Name: "k3d-dev-agent-0", Role: "agent", State: "running"},
		}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			infra := provider.NewMockProvider()
			if testCase.nodes != nil {
				infra.On("ListNodes", mock.Anything, "dev").Return(testCase.nodes, nil).Once()
			}

			cfg := &k3dv1alpha5.SimpleConfig{
				Agents: int(testCase.workers),
				Image:  observedServerImage,
			}
			commands := runner.NewMockCommandRunner(t)
			prov := k3dprovisioner.NewProvisioner(cfg, "").
				WithObservationForTest(infra, nil, commands)

			observed := &v1alpha1.ClusterSpec{ControlPlanes: 1}
			if testCase.workers == 0 {
				observed.Workers = 1
			}

			err := prov.AddMissingWorkers(
				t.Context(),
				"dev",
				observed,
				&v1alpha1.ClusterSpec{Workers: testCase.workers},
				stillCurrent,
			)
			require.Error(t, err)
			infra.AssertExpectations(t)
			commands.AssertNotCalled(t, "Run", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}

func TestK3dRefusesStaleKubernetesWorker(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").
		Return([]provider.NodeInfo{observedServer()}, nil).
		Once()
	child := fake.NewClientset(readyK3dNode(observedServer().Name), readyK3dNode("k3d-dev-agent-0"))
	commands := runner.NewMockCommandRunner(t)
	cfg := &k3dv1alpha5.SimpleConfig{Agents: 1, Image: observedServerImage}
	prov := k3dprovisioner.NewProvisioner(cfg, "").WithObservationForTest(infra, child, commands)

	err := prov.AddMissingWorkers(t.Context(), "dev",
		&v1alpha1.ClusterSpec{ControlPlanes: 1}, &v1alpha1.ClusterSpec{Workers: 1}, stillCurrent)
	require.Error(t, err)
	infra.AssertExpectations(t)
	require.Len(t, child.Actions(), 1)
	commands.AssertNotCalled(t, "Run", mock.Anything, mock.Anything, mock.Anything)
}

func TestK3dRechecksSpecBeforeCreate(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").
		Return([]provider.NodeInfo{observedServer()}, nil).
		Once()
	child := fake.NewClientset(readyK3dNode(observedServer().Name))
	commands := runner.NewMockCommandRunner(t)
	cfg := &k3dv1alpha5.SimpleConfig{Agents: 1, Image: observedServerImage}
	prov := k3dprovisioner.NewProvisioner(cfg, "").WithObservationForTest(infra, child, commands)

	rechecks := 0
	err := prov.AddMissingWorkers(t.Context(), "dev",
		&v1alpha1.ClusterSpec{ControlPlanes: 1}, &v1alpha1.ClusterSpec{Workers: 1},
		func(context.Context) error {
			rechecks++

			require.Len(t, child.Actions(), 1, "check the spec after both inventories")

			return context.Canceled
		},
	)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 1, rechecks)
	infra.AssertExpectations(t)
	commands.AssertNotCalled(t, "Run", mock.Anything, mock.Anything, mock.Anything)
}

func TestK3dDoesNotReuseAgentIdentities(t *testing.T) {
	t.Parallel()

	infra := provider.NewMockProvider()
	infra.On("ListNodes", mock.Anything, "dev").Return([]provider.NodeInfo{
		observedServer(),
		{Name: "k3d-dev-agent-1", Role: "agent", State: "running", Image: observedServerImage},
	}, nil).Once()
	cfg := &k3dv1alpha5.SimpleConfig{Agents: 2, Image: observedServerImage}
	commands := runner.NewMockCommandRunner(t)
	prov := k3dprovisioner.NewProvisioner(cfg, "").WithObservationForTest(infra, nil, commands)

	err := prov.AddMissingWorkers(t.Context(), "dev",
		&v1alpha1.ClusterSpec{ControlPlanes: 1, Workers: 1},
		&v1alpha1.ClusterSpec{Workers: 2},
		stillCurrent,
	)
	require.Error(t, err, "missing agent-0 must not be re-created in place")
	infra.AssertExpectations(t)
	commands.AssertNotCalled(t, "Run", mock.Anything, mock.Anything, mock.Anything)
}

func TestK3kDoesNotObserveLocalDocker(t *testing.T) {
	t.Parallel()

	// The operator creates K3k without an embedded Docker provisioner.
	p := &k3dprovisioner.K3kProvisioner{}
	got, err := p.ObserveNodes(t.Context(), "dev", &v1alpha1.ClusterSpec{})
	require.NoError(t, err)
	assert.Nil(t, got)
}

func TestK3dRejectsUncertainWorkerIdentityOrVersion(t *testing.T) {
	t.Parallel()

	const otherImage = "rancher/k3s:v1.36.2-k3s1"

	for name, test := range map[string]struct {
		pin, serverImage, agentImage, secondName string
	}{
		"no pin":          {"", observedServerImage, observedServerImage, "k3d-dev-agent-1"},
		"different pin":   {otherImage, observedServerImage, observedServerImage, "k3d-dev-agent-1"},
		"unknown server":  {observedServerImage, "", observedServerImage, "k3d-dev-agent-1"},
		"mixed servers":   {observedServerImage, otherImage, observedServerImage, "k3d-dev-agent-1"},
		"unknown worker":  {observedServerImage, observedServerImage, "", "k3d-dev-agent-1"},
		"mixed workers":   {observedServerImage, observedServerImage, otherImage, "k3d-dev-agent-1"},
		"duplicate index": {observedServerImage, observedServerImage, observedServerImage, "k3d-k3d-dev-agent-0-0"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			infra := provider.NewMockProvider()
			infra.On("ListNodes", mock.Anything, "dev").Return([]provider.NodeInfo{
				observedServer(),
				{
					Name:  "k3d-dev-server-1",
					Role:  "server",
					State: "running",
					Image: test.serverImage,
				},
				{
					Name:  "k3d-dev-agent-0",
					Role:  "agent",
					State: "running",
					Image: observedServerImage,
				},
				{Name: test.secondName, Role: "agent", State: "running", Image: test.agentImage},
			}, nil).Once()

			cfg := &k3dv1alpha5.SimpleConfig{Servers: 2, Agents: 3, Image: test.pin}
			commands := runner.NewMockCommandRunner(t)
			prov := k3dprovisioner.NewProvisioner(cfg, "").
				WithObservationForTest(infra, nil, commands)
			err := prov.AddMissingWorkers(t.Context(), "dev",
				&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 2},
				&v1alpha1.ClusterSpec{ControlPlanes: 2, Workers: 3},
				stillCurrent,
			)
			require.Error(t, err)
			infra.AssertExpectations(t)
			commands.AssertNotCalled(t, "Run", mock.Anything, mock.Anything, mock.Anything)
		})
	}
}
