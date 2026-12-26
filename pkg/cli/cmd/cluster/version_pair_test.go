package cluster_test

import (
	"fmt"
	"io"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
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

// The operating system is upgraded before Kubernetes, so its new version must run what the cluster has
// now, whatever Kubernetes is pinned to (#9294).
func TestOperatingSystemTooNewForKubernetesUpgradesNothing(t *testing.T) {
	t.Parallel()

	for name, testCase := range map[string]struct {
		distributionPin string
		kubernetesPin   string
	}{
		"equal pin":                   {distributionPin: "v1.14.6", kubernetesPin: "1.31.4"},
		"older pin":                   {distributionPin: "v1.14.6", kubernetesPin: "1.31.1"},
		"newer pin":                   {distributionPin: "v1.14.6", kubernetesPin: "1.32.0"},
		"no Kubernetes pin":           {distributionPin: "v1.14.6"},
		"the newest operating system": {kubernetesPin: "1.31.4"},
		"nothing is pinned":           {},
	} {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, dry run %t", name, dryRun), func(t *testing.T) {
				t.Parallel()

				upgrader := newLimitedUpgrader(true)
				upgrader.current.KubernetesVersion = "v1.31.4"
				upgrader.distributionPin = testCase.distributionPin

				err := reconcileTalos(t, upgrader, testCase.kubernetesPin, dryRun)

				require.ErrorIs(t, err, cluster.ErrKubernetesNotSupported)
				require.ErrorContains(t, err, "Talos v1.14.6 needs Kubernetes v1.32.0 or newer")
				require.ErrorContains(t, err, "the cluster runs v1.31.4")
				require.ErrorContains(t, err, "pin Talos v1.13.10")
				assert.Empty(t, upgrader.upgrades)
			})
		}
	}
}

// The operating system of a cluster that is far behind cannot run the Kubernetes version that the new one
// needs, so the way there goes through a version in between.
func TestOperatingSystemFarBehindIsUpgradedInSteps(t *testing.T) {
	t.Parallel()

	upgrader := newLimitedUpgrader(true)
	upgrader.current = clusterupdate.VersionInfo{
		DistributionVersion: "v1.11.0", KubernetesVersion: "v1.31.4",
	}
	upgrader.distributionPin = "v1.14.6"

	err := reconcileTalos(t, upgrader, "", false)

	require.ErrorIs(t, err, cluster.ErrKubernetesNotSupported)
	require.ErrorContains(t, err, "pin a Talos version between v1.11.0 and v1.14.6 first")
	assert.Empty(t, upgrader.upgrades)
}

// An operating system that is not upgraded cannot break the cluster, so Kubernetes can still be upgraded.
func TestOperatingSystemThatStaysAllowsAKubernetesUpgrade(t *testing.T) {
	t.Parallel()

	for _, distributionPin := range []string{"v1.14.6", "1.14.6", "v1.13.10"} {
		upgrader := newLimitedUpgrader(true)
		upgrader.current = clusterupdate.VersionInfo{
			DistributionVersion: "v1.14.6", KubernetesVersion: "v1.31.4",
		}
		upgrader.distributionPin = distributionPin

		require.NoError(t, reconcileTalos(t, upgrader, "1.32.0", false), distributionPin)
		assert.Equal(t, []string{"Kubernetes v1.32.0"}, upgrader.upgrades, distributionPin)
	}
}

func reconcileTalos(
	t *testing.T, upgrader *limitedUpgraderFake, kubernetesPin string, dryRun bool,
) error {
	t.Helper()

	cmd := &cobra.Command{Use: "update"}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cfg.Spec.Cluster.KubernetesVersion = kubernetesPin

	registry := tagRegistry{
		"os":      {"v1.13.10", "v1.14.6"},
		"kubelet": {"v1.31.4", "v1.32.0"},
	}

	//nolint:wrapcheck // The test checks the error itself.
	return cluster.ExportReconcileVersions(cmd, upgrader, registry, dryRun, cfg)
}
