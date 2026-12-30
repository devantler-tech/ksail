package cluster

import (
	"bytes"
	"context"
	"errors"
	"io"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"
)

var (
	errWorkloadSyncArtifactForTest = errors.New("initial OCI artifact push failed")
	errWorkloadSyncInstallForTest  = errors.New("unexpected GitOps controller install")
)

func TestWorkloadSyncRecoveryPlan(t *testing.T) {
	t.Parallel()

	const flux = v1alpha1.GitOpsEngineFlux

	cases := []struct {
		name      string
		registry  string
		tag       string
		installed v1alpha1.GitOpsEngine
		sync      workloadSync
		wantSync  bool
	}{
		{
			name:      "missing with registry",
			registry:  "localhost:5000",
			installed: flux,
			wantSync:  true,
		},
		{name: "missing with explicit tag", tag: "v1", installed: flux, wantSync: true},
		{name: "missing without registry or tag", installed: flux},
		{
			name: "present with implicit ref", registry: "localhost:5000", installed: flux,
			sync: workloadSync{exists: true},
		},
		{
			name: "installed engine differs", registry: "localhost:5000",
			installed: v1alpha1.GitOpsEngineArgoCD,
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			spec := &v1alpha1.ClusterSpec{GitOpsEngine: flux}
			spec.LocalRegistry.Registry = testCase.registry
			diff := clusterupdate.NewEmptyUpdateResult()
			recordWorkloadSyncDrift(spec, testCase.tag, testCase.installed, testCase.sync, diff)

			if !testCase.wantSync {
				require.Empty(t, diff.InPlaceChanges)

				return
			}

			require.Len(t, diff.InPlaceChanges, 1)
			require.Equal(t, fieldGitOpsWorkloadSync, diff.InPlaceChanges[0].Field)
			require.Equal(t, clusterupdate.ChangeCategoryInPlace, diff.InPlaceChanges[0].Category)
			require.True(t, isComponentReconcileField(diff.InPlaceChanges[0].Field))
			require.True(t, canApplySpecOnlyDiffInPlace(diff))
		})
	}
}

func TestWorkloadSyncRecoverySkipsFailedLookup(t *testing.T) {
	t.Parallel()

	cfg := workloadSyncRecoveryConfig(t, v1alpha1.GitOpsEngineArgoCD)
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())

	var stderr bytes.Buffer

	cmd.SetErr(&stderr)

	diff := clusterupdate.NewEmptyUpdateResult()
	diffEngine := specdiff.NewEngine(cfg.Spec.Cluster.Distribution, cfg.Spec.Cluster.Provider)
	checkWorkloadTagDrift(cmd, &localregistry.Context{ClusterCfg: cfg},
		cfg.Spec.Cluster.GitOpsEngine, diffEngine, diff,
	)
	require.Contains(t, stderr.String(), "query current GitOps sync ref")
	require.Empty(t, diff.InPlaceChanges)
}

func TestWorkloadSyncRecoveryRetriesSetupWithoutHelm(t *testing.T) {
	t.Parallel()

	cases := []struct {
		engine   v1alpha1.GitOpsEngine
		steps    []string
		followup []clusterupdate.Change
	}{
		{
			engine: v1alpha1.GitOpsEngineFlux,
			steps:  []string{"artifact", "FluxInstance", "Flux readiness"},
			followup: []clusterupdate.Change{
				{Field: specdiff.FluxVerifyField, Category: clusterupdate.ChangeCategoryInPlace},
			},
		},
		{engine: v1alpha1.GitOpsEngineArgoCD, steps: []string{"artifact", "Argo CD Application"}},
	}

	for _, testCase := range cases {
		t.Run(string(testCase.engine), func(t *testing.T) {
			t.Parallel()

			cfg := workloadSyncRecoveryConfig(t, testCase.engine)
			cmd := &cobra.Command{}
			cmd.SetOut(io.Discard)

			probe := &workloadSyncRecoveryProbe{artifactErr: errWorkloadSyncArtifactForTest}
			apply := func() (*clusterupdate.UpdateResult, error) {
				diff := clusterupdate.NewEmptyUpdateResult()
				recordWorkloadSyncDrift(&cfg.Spec.Cluster, cfg.Spec.Workload.Tag,
					testCase.engine, workloadSync{exists: probe.syncExists}, diff,
				)
				require.Len(t, diff.InPlaceChanges, 1)
				diff.InPlaceChanges = append(diff.InPlaceChanges, testCase.followup...)
				require.True(t, canApplySpecOnlyDiffInPlace(diff))

				reconciler := newComponentReconciler(cmd, cfg, "test")
				reconciler.factories = probe.factories()
				result := clusterupdate.NewEmptyUpdateResult()

				return result, reconciler.reconcileComponents(t.Context(), diff, result)
			}

			result, err := apply()
			require.ErrorIs(t, err, errWorkloadSyncArtifactForTest)
			require.Empty(t, result.AppliedChanges)
			require.Len(t, result.FailedChanges, 1+len(testCase.followup))
			require.Equal(t, []string{"artifact"}, probe.steps)
			require.False(t, probe.syncExists)

			probe.artifactErr = nil
			probe.steps = nil
			result, err = apply()
			require.NoError(t, err)
			require.Equal(t, testCase.steps, probe.steps)
			require.True(t, probe.syncExists)
			require.Len(t, result.AppliedChanges, 1+len(testCase.followup))
			require.Equal(t, fieldGitOpsWorkloadSync, result.AppliedChanges[0].Field)
			require.Empty(t, result.FailedChanges)
		})
	}
}

func workloadSyncRecoveryConfig(t *testing.T, engine v1alpha1.GitOpsEngine) *v1alpha1.Cluster {
	t.Helper()

	cfg := v1alpha1.NewCluster()
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	cfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	cfg.Spec.Cluster.GitOpsEngine = engine
	cfg.Spec.Cluster.LocalRegistry.Registry = "localhost:5000"
	cfg.Spec.Cluster.Connection.Context = "kind-test"
	cfg.Spec.Cluster.Connection.Kubeconfig = filepath.Join(t.TempDir(), "missing-kubeconfig")

	return cfg
}

type workloadSyncRecoveryProbe struct {
	steps       []string
	artifactErr error
	syncExists  bool
}

func (p *workloadSyncRecoveryProbe) factories() *setup.InstallerFactories {
	return &setup.InstallerFactories{
		HelmClientFactory: func(*v1alpha1.Cluster) (*helm.Client, string, error) {
			return nil, "", errWorkloadSyncInstallForTest
		},
		ArgoCD: func(*v1alpha1.Cluster) (installer.Installer, error) {
			return nil, errWorkloadSyncInstallForTest
		},
		EnsureOCIArtifact: func(
			context.Context, *cobra.Command, *v1alpha1.Cluster, string, io.Writer,
		) (bool, error) {
			p.steps = append(p.steps, "artifact")

			return p.artifactErr == nil, p.artifactErr
		},
		SetupFluxInstance: func(context.Context, string, *v1alpha1.Cluster, string, string) error {
			p.steps = append(p.steps, "FluxInstance")
			p.syncExists = true

			return nil
		},
		WaitForFluxReady: func(context.Context, string, string) error {
			p.steps = append(p.steps, "Flux readiness")

			return nil
		},
		EnsureArgoCDResources: func(context.Context, string, *v1alpha1.Cluster, string) error {
			p.steps = append(p.steps, "Argo CD Application")
			p.syncExists = true

			return nil
		},
	}
}
