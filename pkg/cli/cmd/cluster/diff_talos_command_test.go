package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/require"
)

var errNodesUnreadable = errors.New("the nodes cannot be read")

// unreadableNodesFactory creates provisioners that cannot read the running cluster.
type unreadableNodesFactory struct{}

type unreadableNodesProvisioner struct{ *updatableUpgraderFake }

func (unreadableNodesFactory) Create(
	context.Context, *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return unreadableNodesProvisioner{&updatableUpgraderFake{}}, nil, nil
}

func (unreadableNodesProvisioner) GetCurrentConfig(
	context.Context, string,
) (*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error) {
	return nil, nil, errNodesUnreadable
}

// runningTalosNodes creates provisioners for a running Talos cluster of that size.
func runningTalosNodes(controlPlanes, workers int32) updatableUpgraderFactory {
	return updatableUpgraderFactory{&updatableUpgraderFake{running: &v1alpha1.ClusterSpec{
		Distribution:  v1alpha1.DistributionTalos,
		Provider:      v1alpha1.ProviderDocker,
		ControlPlanes: controlPlanes,
		Workers:       workers,
	}}}
}

const (
	controlPlanesField = "cluster.controlPlanes"
	workersField       = "cluster.workers"
)

// talosNodeDrift runs the command for a project with one control plane and one worker, and returns
// the running value of each node count that it reports.
func talosNodeDrift(t *testing.T, factory clusterprovisioner.Factory) map[string]string {
	t.Helper()

	setUpDiffProject(t)
	writeFile(t, ".", "ksail.yaml", `apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Talos
    distributionConfig: talos
    provider: Docker
    controlPlanes: 1
    workers: 1
    connection:
      kubeconfig: ./kubeconfig
      context: admin@test
`)
	t.Cleanup(cluster.SetProvisionerFactoryForTests(factory))

	cmd := cluster.NewDiffCmd()
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"--output", "json"})

	var stdout, stderr bytes.Buffer

	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	require.NoError(t, cmd.Execute(), "stderr: %s", stderr.String())

	output := decodeDiff(t, stdout.String())
	drift := map[string]string{}

	for _, change := range slices.Concat(output.InPlaceChanges, output.UnknownBaseline) {
		if change.Field == controlPlanesField || change.Field == workersField {
			drift[change.Field] = change.OldValue
		}
	}

	return drift
}

// The command compares with the nodes that run, never with a cluster of 0 nodes (ksail#9461).
//
//nolint:paralleltest // changes the project directory and overrides the provisioner factory.
func TestDiffCommandComparesWithTheRunningTalosNodes(t *testing.T) {
	for _, testCase := range []struct {
		name    string
		factory clusterprovisioner.Factory
		want    map[string]string
	}{
		{name: "healthy", factory: runningTalosNodes(1, 1), want: map[string]string{}},
		{
			name:    "one worker too many",
			factory: runningTalosNodes(1, 2),
			want:    map[string]string{workersField: "2"},
		},
		{
			name:    "the nodes cannot be read",
			factory: unreadableNodesFactory{},
			want: map[string]string{
				controlPlanesField: clusterupdate.UnknownBaselineValue,
				workersField:       clusterupdate.UnknownBaselineValue,
			},
		},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			require.Equal(t, testCase.want, talosNodeDrift(t, testCase.factory))
		})
	}
}

type talosLiveDiffProvisioner struct {
	*updatableUpgraderFake

	preview       *clusterupdate.UpdateResult
	liveCalls     int
	standardCalls int
}

func (p *talosLiveDiffProvisioner) DiffLiveConfig(
	context.Context, string, *v1alpha1.ClusterSpec, *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	p.liveCalls++

	return p.preview, nil
}

func (p *talosLiveDiffProvisioner) DiffConfig(
	context.Context, string, *v1alpha1.ClusterSpec, *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	p.standardCalls++

	return clusterupdate.NewEmptyUpdateResult(), nil
}

type talosLiveDiffFactory struct{ provisioner *talosLiveDiffProvisioner }

func (f talosLiveDiffFactory) Create(
	context.Context, *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return f.provisioner, nil, nil
}

func runTalosLiveDiff(t *testing.T, preview *clusterupdate.UpdateResult) cluster.DiffJSONOutput {
	t.Helper()

	setUpDiffProject(t)
	writeFile(t, ".", "ksail.yaml", `apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Talos
    distributionConfig: talos
    provider: Hetzner
    controlPlanes: 1
    workers: 1
    connection:
      kubeconfig: ./kubeconfig
      context: admin@test
  provider:
    hetzner:
      workerServerType: cx33
`)

	provisioner := &talosLiveDiffProvisioner{
		updatableUpgraderFake: &updatableUpgraderFake{running: &v1alpha1.ClusterSpec{
			Distribution:  v1alpha1.DistributionTalos,
			Provider:      v1alpha1.ProviderHetzner,
			ControlPlanes: 1,
			Workers:       1,
		}},
		preview: preview,
	}
	t.Cleanup(cluster.SetProvisionerFactoryForTests(talosLiveDiffFactory{provisioner}))

	cmd := cluster.NewDiffCmd()
	cmd.SetContext(t.Context())
	cmd.SetArgs([]string{"--output", "json", "--exit-code"})

	var stdout, stderr bytes.Buffer

	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := cmd.Execute()

	require.Equal(t, 1, provisioner.liveCalls)
	require.Zero(t, provisioner.standardCalls)

	var driftErr *cluster.DriftExitError

	require.ErrorAs(t, err, &driftErr, "stdout: %s\nstderr: %s", stdout.String(), stderr.String())
	require.Equal(t, 2, driftErr.KSailExitCode())

	return decodeDiff(t, stdout.String())
}

//nolint:paralleltest // changes the project directory and overrides the provisioner factory.
func TestDiffCommandReportsTalosLivePreview(t *testing.T) {
	t.Run("worker server type needs rolling replacement", func(t *testing.T) {
		const field = "provider.hetzner.workerServerType"

		preview := &clusterupdate.UpdateResult{
			RollingRecreate: []clusterupdate.Change{{
				Field:    field,
				OldValue: "cx23",
				NewValue: "cx33",
				Category: clusterupdate.ChangeCategoryRollingRecreate,
			}},
		}
		output := runTalosLiveDiff(t, preview)
		require.Contains(t, output.RollingRecreate, cluster.ChangeJSON{
			Field:    field,
			OldValue: "cx23",
			NewValue: "cx33",
			Category: "rolling-recreate",
		})
	})

	t.Run("running machine config cannot be read", func(t *testing.T) {
		const (
			field  = "talos.config"
			reason = "the live control-plane machine configuration could not be read"
		)

		preview := &clusterupdate.UpdateResult{
			UnknownBaseline: []clusterupdate.Change{{
				Field:    field,
				OldValue: clusterupdate.UnknownBaselineValue,
				Category: clusterupdate.ChangeCategoryUnknown,
				Reason:   reason,
			}},
		}
		output := runTalosLiveDiff(t, preview)
		require.Contains(t, output.UnknownBaseline, cluster.ChangeJSON{
			Field:    field,
			OldValue: clusterupdate.UnknownBaselineValue,
			Category: "unknown",
			Reason:   reason,
		})
	})
}
