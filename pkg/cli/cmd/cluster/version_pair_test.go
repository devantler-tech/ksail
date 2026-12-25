package cluster_test

import (
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type versionPairCase struct {
	name            string
	distributionPin string
	osVersions      []string
	// recreates replaces the cluster instead of upgrading its nodes.
	recreates     bool
	kubernetesPin string
	wantRefused   bool
	wantUpgrades  []string
}

func versionPairCases() []versionPairCase {
	return []versionPairCase{
		{
			name:            "both pinned and they do not fit",
			distributionPin: "v1.13.12",
			kubernetesPin:   "v1.37.0",
			wantRefused:     true,
		},
		{
			name:            "both pinned and the operating system stays",
			distributionPin: "v1.13.10",
			kubernetesPin:   "v1.37.0",
			wantRefused:     true,
		},
		{
			name:            "the operating system is newer than its pin",
			distributionPin: "v1.13.9",
			kubernetesPin:   "v1.37.0",
			wantRefused:     true,
		},
		{
			name:          "the newest operating system does not fit",
			osVersions:    []string{"v1.13.10", "v1.13.12"},
			kubernetesPin: "v1.37.0",
			wantRefused:   true,
		},
		{
			name:          "the operating system is already the newest and does not fit",
			osVersions:    []string{"v1.13.10"},
			kubernetesPin: "v1.37.0",
			wantRefused:   true,
		},
		{
			name:            "both pinned and they fit",
			distributionPin: "v1.14.6",
			kubernetesPin:   "v1.37.0",
			wantUpgrades:    []string{"distribution v1.14.6", "Kubernetes v1.37.0"},
		},
		{
			name:          "the newest operating system fits",
			osVersions:    []string{"v1.13.10", "v1.14.6"},
			kubernetesPin: "v1.37.0",
			wantUpgrades:  []string{"distribution v1.14.6", "Kubernetes v1.37.0"},
		},
		{
			name:            "Kubernetes is already at its pin",
			distributionPin: "v1.13.12",
			kubernetesPin:   "v1.36.0",
			wantUpgrades:    []string{"distribution v1.13.12"},
		},
		{
			name:            "the cluster is not upgraded in place",
			distributionPin: "v1.13.12",
			recreates:       true,
			kubernetesPin:   "v1.37.0",
			wantUpgrades:    []string{"distribution v1.13.12", "Kubernetes v1.37.0"},
		},
	}
}

// Nodes must not be upgraded to an operating system that cannot run the pinned Kubernetes version.
func TestVersionsThatDoNotFitUpgradeNothing(t *testing.T) {
	t.Parallel()

	for _, testCase := range versionPairCases() {
		for _, dryRun := range []bool{false, true} {
			name := testCase.name
			if dryRun {
				name += " in a dry run"
			}

			t.Run(name, func(t *testing.T) {
				t.Parallel()

				cmd := &cobra.Command{Use: "update"}
				cmd.SetContext(t.Context())
				cmd.SetOut(io.Discard)

				upgrader := newLimitedUpgrader(!testCase.recreates)
				upgrader.distributionPin = testCase.distributionPin

				cfg := &v1alpha1.Cluster{}
				cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
				cfg.Spec.Cluster.KubernetesVersion = testCase.kubernetesPin

				err := cluster.ExportReconcileVersions(
					cmd, upgrader, tagRegistry{"os": testCase.osVersions}, dryRun, cfg,
				)

				if testCase.wantRefused {
					require.ErrorIs(t, err, cluster.ErrKubernetesNotSupported)
					require.ErrorContains(t, err, "cannot run Kubernetes v1.37.0")
					assert.Empty(t, upgrader.upgrades)

					return
				}

				require.NoError(t, err)

				if dryRun {
					assert.Empty(t, upgrader.upgrades)
				} else {
					assert.Equal(t, testCase.wantUpgrades, upgrader.upgrades)
				}
			})
		}
	}
}
