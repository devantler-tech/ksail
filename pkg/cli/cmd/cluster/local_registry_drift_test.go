package cluster_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errPortTaken = errors.New("port 5050 is taken")

// recordedInstaller notes when it installs.
type recordedInstaller struct {
	fakeInstaller

	steps *[]string
}

func (r *recordedInstaller) Install(context.Context) error {
	*r.steps = append(*r.steps, "install Flux")

	return nil
}

func recordingFluxFactories(steps *[]string) *setup.InstallerFactories {
	return &setup.InstallerFactories{
		HelmClientFactory: func(*v1alpha1.Cluster) (*helm.Client, string, error) {
			return &helm.Client{}, "", nil
		},
		Flux: func(helm.Interface, time.Duration, string) installer.Installer {
			return &recordedInstaller{steps: steps}
		},
		SetupFluxInstance: func(_ context.Context, _ string, _ *v1alpha1.Cluster, name, _ string) error {
			*steps = append(*steps, "point Flux at "+name)

			return nil
		},
		EnsureOCIArtifact: func(
			context.Context, *cobra.Command, *v1alpha1.Cluster, string, io.Writer,
		) (bool, error) {
			*steps = append(*steps, "push")

			return true, nil
		},
		WaitForFluxReady: func(context.Context, string, string) error {
			*steps = append(*steps, "wait for Flux")

			return nil
		},
	}
}

func fluxWithRegistryDiff() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = []clusterupdate.Change{
		{Field: specdiff.LocalRegistryField, OldValue: "missing", NewValue: "localhost:5050"},
		{
			Field:    "cluster.gitOpsEngine",
			OldValue: string(v1alpha1.GitOpsEngineNone),
			NewValue: string(v1alpha1.GitOpsEngineFlux),
		},
	}

	return diff
}

func reconcileFluxWithRegistry(
	t *testing.T,
	steps *[]string,
	addLocalRegistry func() error,
) *clusterupdate.UpdateResult {
	t.Helper()

	clusterCfg := newReconcileTestClusterCfg()
	clusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	clusterCfg.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineFlux

	cmd := newReconcileTestCmd()
	cmd.SetOut(&bytes.Buffer{})

	result := clusterupdate.NewEmptyUpdateResult()

	err := cluster.ExportReconcileWithRegistry(
		cmd, clusterCfg, recordingFluxFactories(steps), addLocalRegistry,
		fluxWithRegistryDiff(), result,
	)
	if result.HasFailedChanges() {
		require.Error(t, err)
	} else {
		require.NoError(t, err)
	}

	return result
}

// Installing the operator alone delivers nothing (ksail#9558).
func TestUpdateAddsTheRegistryAndPointsFluxAtIt(t *testing.T) {
	t.Parallel()

	var steps []string

	result := reconcileFluxWithRegistry(t, &steps, func() error {
		steps = append(steps, "add registry")

		return nil
	})

	assert.Len(t, result.AppliedChanges, 2)
	assert.Equal(t, []string{
		"add registry", "install Flux", "push", "point Flux at test-cluster", "wait for Flux",
	}, steps)
}

// Without its own registry the first push could reach the registry of another cluster.
func TestUpdateLeavesTheGitOpsEngineOutWithoutItsRegistry(t *testing.T) {
	t.Parallel()

	var steps []string

	result := reconcileFluxWithRegistry(t, &steps, func() error { return errPortTaken })

	assert.Empty(t, steps)
	assert.Empty(t, result.AppliedChanges)
	require.Len(t, result.FailedChanges, 2)
	assert.Contains(t, result.FailedChanges[0].Reason, errPortTaken.Error())
}
