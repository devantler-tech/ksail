package cluster_test

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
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
	// held is the running Kubernetes version that the rest of the update has to keep.
	held string
}

func (f *limitedUpgraderFake) HoldKubernetesVersion(runningVersion string) error {
	f.held = runningVersion

	return nil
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

// KnowsDistributionVersion does not know version 1.15.
func (*limitedUpgraderFake) KnowsDistributionVersion(distribution string) bool {
	return !strings.HasPrefix(distribution, "v1.15.")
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

type autoscalerNodeCase struct {
	name     string
	pin      string
	upgrades []string
	want     string
	held     string
}

func autoscalerNodeCases() []autoscalerNodeCase {
	return []autoscalerNodeCase{
		{
			name:     "newest version they can run",
			upgrades: []string{"distribution v1.14.6", "Kubernetes v1.36.8"},
			want:     "v1.36.8",
		},
		{
			name:     "pinned version they cannot run waits",
			pin:      "v1.37.1",
			upgrades: []string{"distribution v1.14.6"},
			held:     "v1.36.0",
		},
		{
			name:     "pinned version they can run",
			pin:      "v1.36.7",
			upgrades: []string{"distribution v1.14.6", "Kubernetes v1.36.7"},
			want:     "v1.36.7",
		},
	}
}

// An upgrade in place leaves the autoscaler nodes on their version, and the Kubernetes upgrade checks
// them too. Update, its dry run and the diff must all stop at a version those nodes can run.
func TestKubernetesTargetIsSupportedByTheAutoscalerNodes(t *testing.T) {
	t.Parallel()

	for _, testCase := range autoscalerNodeCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			registry := tagRegistry{
				"os":      {"v1.13.10", "v1.14.6"},
				"kubelet": {"v1.36.0", "v1.36.7", "v1.36.8", "v1.37.0", "v1.37.1"},
			}
			cfg := &v1alpha1.Cluster{}
			cfg.Spec.Cluster.KubernetesVersion = testCase.pin

			var out bytes.Buffer

			cmd := &cobra.Command{Use: "update"}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			upgrader := newLimitedUpgrader(true)
			upgrader.current.AutoscalerDistributionVersion = "v1.13.10"

			require.NoError(t, cluster.ExportReconcileVersions(cmd, upgrader, registry, true, cfg))
			assert.Empty(t, upgrader.upgrades)
			assert.Equal(t, testCase.held, upgrader.held)

			compared := newLimitedUpgrader(true)
			compared.current = upgrader.current
			cluster.ExportHoldWaitingPin(cmd, compared, cfg)
			assert.Equal(
				t,
				testCase.held,
				compared.held,
				"diff compares the nodes with another version",
			)
			assert.Equal(
				t,
				testCase.want != "",
				strings.Contains(out.String(), "Kubernetes upgrade "),
			)
			assert.Contains(t, out.String(), testCase.want)

			assert.Equal(t, testCase.want, kubernetesDrift(
				cluster.ExportVersionDrift(cmd, upgrader, registry, &upgrader.current, cfg),
			))

			out.Reset()
			require.NoError(t, cluster.ExportReconcileVersions(cmd, upgrader, registry, false, cfg))
			assert.Equal(t, testCase.upgrades, upgrader.upgrades)
			assert.Equal(t, testCase.pin != "v1.36.7", strings.Contains(out.String(),
				"Autoscaler nodes still run distribution version v1.13.10"))
		})
	}
}

func kubernetesDrift(diff *clusterupdate.UpdateResult) string {
	for _, change := range diff.AllChanges() {
		if strings.Contains(strings.ToLower(change.Field), "kubernetes") {
			return change.NewValue
		}
	}

	return ""
}
