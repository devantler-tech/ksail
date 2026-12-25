package cluster_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// skippingUpgraderFake skips the versions it has a reason for.
type skippingUpgraderFake struct {
	versionUpgraderFake

	skipDistribution []string
	skipKubernetes   bool
}

func (*skippingUpgraderFake) DistributionImageRef() string { return "os" }

func (f *skippingUpgraderFake) CheckDistributionUpgrade(version string) error {
	if slices.Contains(f.skipDistribution, version) {
		return fmt.Errorf("cannot provision %s: %w", version, clustererr.ErrUpgradeSkipped)
	}

	return nil
}

func (f *skippingUpgraderFake) CheckKubernetesUpgrade(string) error {
	if f.skipKubernetes {
		return fmt.Errorf("managed by someone else: %w", clustererr.ErrUpgradeSkipped)
	}

	return nil
}

type skippedUpgradeCase struct {
	name     string
	fake     skippingUpgraderFake
	messages []string
	upgrades []string
	drift    []string
}

func skippedUpgradeCases() []skippedUpgradeCase {
	return []skippedUpgradeCase{
		{
			name: "pinned version is too new",
			fake: skippingUpgraderFake{
				distributionPin:  "v1.14.6",
				skipDistribution: []string{"v1.14.6"},
			},
			messages: []string{"distribution upgrade skipped: cannot provision v1.14.6"},
			upgrades: []string{"Kubernetes v1.36.8"},
			drift:    []string{"v1.36.8"},
		},
		{
			name:     "latest version is too new",
			fake:     skippingUpgraderFake{skipDistribution: []string{"v1.14.6"}},
			upgrades: []string{"distribution v1.13.11", "Kubernetes v1.36.8"},
			drift:    []string{"v1.13.11", "v1.36.8"},
		},
		{
			name: "someone else manages the versions",
			fake: skippingUpgraderFake{
				skipDistribution: []string{"v1.13.10", "v1.13.11", "v1.14.6"},
				skipKubernetes:   true,
			},
			messages: []string{
				"distribution upgrade skipped: cannot provision",
				"Kubernetes upgrade skipped: managed by someone else",
			},
		},
	}
}

// An upgrade that will be skipped is reported as skipped, with the reason. Update, its dry run
// and the diff do not announce it as a change.
func TestSkippedUpgradeIsNotAnnounced(t *testing.T) {
	t.Parallel()

	registry := tagRegistry{
		"os": {"v1.13.10", "v1.13.11", "v1.14.6"}, "kubelet": {"v1.36.0", "v1.36.8"},
	}

	for _, testCase := range skippedUpgradeCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			var out bytes.Buffer

			cmd := &cobra.Command{Use: "update"}
			cmd.SetContext(t.Context())
			cmd.SetOut(&out)
			cmd.SetErr(&out)

			fake := testCase.fake
			fake.kubernetesImage = "kubelet"
			fake.current = clusterupdate.VersionInfo{
				DistributionVersion: "v1.13.10", KubernetesVersion: "v1.36.0",
			}

			check := func() {
				t.Helper()

				for _, message := range testCase.messages {
					assert.Contains(t, out.String(), message)
				}

				assert.NotContains(t, out.String(), "v1.14.6 (")

				if len(testCase.upgrades) == 0 {
					assert.NotContains(t, out.String(), "deletes and recreates")
				}

				out.Reset()
			}

			require.NoError(t, cluster.ExportReconcileVersions(cmd, &fake, registry, true))
			assert.Empty(t, fake.upgrades)
			check()

			diff := cluster.ExportVersionDrift(cmd, &fake, registry, &fake.current)
			assert.ElementsMatch(t, testCase.drift, newVersions(diff))
			check()

			require.NoError(t, cluster.ExportReconcileVersions(cmd, &fake, registry, false))
			assert.Equal(t, testCase.upgrades, fake.upgrades)
			check()
		})
	}
}

func newVersions(diff *clusterupdate.UpdateResult) []string {
	changes := diff.AllChanges()

	versions := make([]string, 0, len(changes))
	for _, change := range changes {
		versions = append(versions, change.NewValue)
	}

	return versions
}
