package cluster_test

import (
	"bytes"
	"fmt"
	"slices"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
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
			name: "someone else manages the versions",
			fake: skippingUpgraderFake{
				skipDistribution: []string{"v1.13.10", "v1.14.6"},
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
		"os": {"v1.13.10", "v1.14.6"}, "kubelet": {"v1.36.0", "v1.36.8"},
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

// On Docker a new Talos version recreates the cluster. Create then picks the Kubernetes version,
// so the dry run and the diff must show that one and not what the old Talos version supports.
func TestPreviewShowsTheKubernetesVersionOfARecreatedCluster(t *testing.T) {
	t.Parallel()

	registry := tagRegistry{"kubelet": {"v1.30.0", "v1.30.9"}}
	want := "v" + talosconfigmanager.DefaultKubernetesVersion

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker

	fake := &skippingUpgraderFake{
		kubernetesImage: "kubelet",
		distributionPin: "v1.14.6",
		current: clusterupdate.VersionInfo{
			DistributionVersion: "v1.13.10", KubernetesVersion: "v1.30.0",
		},
	}

	var out bytes.Buffer

	cmd := &cobra.Command{Use: "update"}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)

	require.NoError(t, cluster.ExportReconcileVersions(cmd, fake, registry, true, cfg))
	assert.Contains(t, out.String(), "The recreated cluster gets Kubernetes "+want)
	assert.NotContains(t, out.String(), "v1.30.9")

	diff := cluster.ExportVersionDrift(cmd, fake, registry, &fake.current, cfg)
	assert.ElementsMatch(t, []string{"v1.14.6", want}, newVersions(diff))
	assert.Len(t, diff.RecreateRequired, 2)

	// Without a new Talos version the cluster stays, and Kubernetes is upgraded on it.
	fake.distributionPin = "v1.13.10"
	diff = cluster.ExportVersionDrift(cmd, fake, registry, &fake.current, cfg)
	assert.Equal(t, []string{"v1.30.9"}, newVersions(diff))
}
