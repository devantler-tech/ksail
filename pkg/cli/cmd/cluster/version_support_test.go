package cluster_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// limitedUpgraderFake is an operating system whose version 1.13 cannot run Kubernetes 1.37, and whose
// version 1.14 needs Kubernetes 1.32 or newer. Version 1.11 cannot run Kubernetes 1.32.
type limitedUpgraderFake struct {
	versionUpgraderFake

	inPlace bool
}

func (*limitedUpgraderFake) DistributionImageRef() string { return "os" }

func (f *limitedUpgraderFake) UpgradesDistributionInPlace() bool { return f.inPlace }

func (*limitedUpgraderFake) SupportsKubernetesVersion(distribution, kubernetes string) bool {
	if strings.HasPrefix(distribution, "v1.14.") {
		return !strings.HasPrefix(kubernetes, "v1.31.")
	}

	if strings.HasPrefix(distribution, "v1.11.") {
		return !strings.HasPrefix(kubernetes, "v1.32.")
	}

	return !strings.HasPrefix(distribution, "v1.13.") || !strings.HasPrefix(kubernetes, "v1.37.")
}

type tagRegistry map[string][]string

func (r tagRegistry) ListVersions(
	_ context.Context, imageRef string,
) ([]versionresolver.Version, error) {
	versions := make([]versionresolver.Version, 0, len(r[imageRef]))

	for _, tag := range r[imageRef] {
		version, err := versionresolver.ParseVersion(tag)
		if err != nil {
			return nil, fmt.Errorf("parse %q: %w", tag, err)
		}

		versions = append(versions, version)
	}

	return versions, nil
}

type supportedVersionCase struct {
	name       string
	pin        string
	osVersions []string
	upgrades   []string
	kubernetes string
}

func supportedVersionCases() []supportedVersionCase {
	return []supportedVersionCase{
		{
			name:       "operating system stays",
			osVersions: []string{"v1.13.10"},
			upgrades:   []string{"Kubernetes v1.36.8"},
			kubernetes: "v1.36.8",
		},
		{
			name:       "operating system is upgraded first",
			osVersions: []string{"v1.13.10", "v1.14.6"},
			upgrades: []string{
				"distribution v1.14.6", "Kubernetes v1.36.8", "Kubernetes v1.37.1",
			},
			kubernetes: "v1.37.1",
		},
		{
			name:       "operating system is pinned to a newer version",
			pin:        "v1.14.6",
			osVersions: []string{"v1.13.10"},
			upgrades: []string{
				"distribution v1.14.6", "Kubernetes v1.36.8", "Kubernetes v1.37.1",
			},
			kubernetes: "v1.37.1",
		},
	}
}

func newLimitedUpgrader(inPlace bool) *limitedUpgraderFake {
	return &limitedUpgraderFake{
		current: clusterupdate.VersionInfo{
			DistributionVersion: "v1.13.10", KubernetesVersion: "v1.36.0",
		},
		kubernetesImage: "kubelet",
		inPlace:         inPlace,
	}
}

// Update, its dry run and the diff must agree on the Kubernetes version, also when update
// first moves the operating system to a version that supports more.
func TestKubernetesTargetIsSupportedByTheDistribution(t *testing.T) {
	t.Parallel()

	for _, testCase := range supportedVersionCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			registry := tagRegistry{
				"os":      testCase.osVersions,
				"kubelet": {"v1.36.0", "v1.36.7", "v1.36.8", "v1.37.0", "v1.37.1"},
			}

			var out bytes.Buffer

			cmd := &cobra.Command{Use: "update"}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)

			dryRun := newLimitedUpgrader(true)
			dryRun.distributionPin = testCase.pin
			require.NoError(t, cluster.ExportReconcileVersions(cmd, dryRun, registry, true))
			assert.Empty(t, dryRun.upgrades)
			assert.Contains(t, out.String(),
				"Kubernetes upgrade path: v1.36.0 → "+testCase.kubernetes)

			update := newLimitedUpgrader(true)
			update.distributionPin = testCase.pin
			require.NoError(t, cluster.ExportReconcileVersions(cmd, update, registry, false))
			assert.Equal(t, testCase.upgrades, update.upgrades)

			diff := newLimitedUpgrader(true)
			diff.distributionPin = testCase.pin
			assert.Equal(t, testCase.kubernetes, kubernetesDrift(
				cluster.ExportVersionDrift(cmd, diff, registry, &diff.current),
			))
		})
	}
}

// An upgrade that this cluster cannot do in place, such as one that Omni manages, does not
// make more Kubernetes versions available.
func TestKubernetesTargetIgnoresAnUpgradeItCannotDo(t *testing.T) {
	t.Parallel()

	registry := tagRegistry{
		"os": {"v1.13.10", "v1.14.6"}, "kubelet": {"v1.36.0", "v1.36.8", "v1.37.1"},
	}

	var out bytes.Buffer

	cmd := &cobra.Command{Use: "update"}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)

	upgrader := newLimitedUpgrader(false)
	assert.Equal(t, "v1.36.8", kubernetesDrift(
		cluster.ExportVersionDrift(cmd, upgrader, registry, &upgrader.current),
	))

	require.NoError(t, cluster.ExportReconcileVersions(cmd, upgrader, registry, true))
	assert.Contains(t, out.String(), "Kubernetes upgrade path: v1.36.0 → v1.36.8")
}

func kubernetesDrift(diff *clusterupdate.UpdateResult) string {
	for _, change := range diff.AllChanges() {
		if strings.Contains(strings.ToLower(change.Field), "kubernetes") {
			return change.NewValue
		}
	}

	return ""
}
