package cluster_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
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

func (f *skippingUpgraderFake) CheckDistributionUpgrade(_ context.Context, version string) error {
	if slices.Contains(f.skipDistribution, version) {
		return fmt.Errorf("cannot provision %s: %w", version, clustererr.ErrUpgradeSkipped)
	}

	return nil
}

func (f *skippingUpgraderFake) CheckKubernetesUpgrade(context.Context, string) error {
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

				assert.NotContains(
					t, out.String(), "This distribution upgrade deletes and recreates",
				)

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

	// A pin older than the running version is no downgrade to skip: the new cluster gets it.
	cfg.Spec.Cluster.KubernetesVersion = "v1.29.0"

	out.Reset()
	require.NoError(t, cluster.ExportReconcileVersions(cmd, fake, registry, true, cfg))
	assert.Contains(t, out.String(), "The recreated cluster gets Kubernetes v1.29.0")

	diff = cluster.ExportVersionDrift(cmd, fake, registry, &fake.current, cfg)
	assert.ElementsMatch(t, []string{"v1.14.6", "v1.29.0"}, newVersions(diff))

	cfg.Spec.Cluster.KubernetesVersion = ""

	// Without a new Talos version the cluster stays, and Kubernetes is upgraded on it.
	fake.distributionPin = "v1.13.10"
	diff = cluster.ExportVersionDrift(cmd, fake, registry, &fake.current, cfg)
	assert.Equal(t, []string{"v1.30.9"}, newVersions(diff))
}

// A configured version that is skipped is not a change to the cluster, so the summary must not
// list it. Everything else stays.
func TestSkippedVersionIsNotListedAsAChange(t *testing.T) {
	t.Parallel()

	fake := &skippingUpgraderFake{skipDistribution: []string{"v1.14.6"}}
	diff := &clusterupdate.UpdateResult{InPlaceChanges: []clusterupdate.Change{
		{Field: "cluster.talos.version", NewValue: "1.14.6"},
		{Field: "cluster.kubernetesVersion", NewValue: "1.36.8"},
		{Field: "cluster.workers", NewValue: "v1.14.6"},
	}}

	var out bytes.Buffer

	cluster.ExportDropSkippedVersions(t.Context(), &out, fake, diff)
	assert.Contains(t, out.String(), "distribution upgrade skipped: cannot provision v1.14.6")
	assert.Equal(t, []string{"1.36.8", "v1.14.6"}, newVersions(diff))
}

// Someone else manages the versions, so a running version that could not be read is not drift.
func TestSkippedVersionIsNotListedAsUnknown(t *testing.T) {
	t.Parallel()

	fake := &skippingUpgraderFake{skipKubernetes: true}
	workers := clusterupdate.Change{Field: "cluster.workers", NewValue: "1"}
	diff := &clusterupdate.UpdateResult{UnknownBaseline: []clusterupdate.Change{
		{Field: "cluster.kubernetesVersion", NewValue: "1.36.8"}, workers,
	}}

	var out bytes.Buffer

	cluster.ExportDropSkippedVersions(t.Context(), &out, fake, diff)
	assert.Contains(t, out.String(), "Kubernetes upgrade skipped: managed by someone else")
	assert.Equal(t, []clusterupdate.Change{workers}, diff.UnknownBaseline)
}

// tooNewUpgraderFake is a cluster whose configured version is skipped, with one other change.
func tooNewUpgraderFake() *updatableUpgraderFake {
	fake := pinnedUpgraderFake()
	fake.skipReason = fmt.Errorf("version is too new: %w", clustererr.ErrUpgradeSkipped)
	fake.diff = clusterupdate.NewEmptyUpdateResult()
	fake.diff.InPlaceChanges = []clusterupdate.Change{
		{Field: "cluster.talos.version", OldValue: "v1.12.0", NewValue: "v1.13.0"},
		{Field: "cluster.workers", OldValue: "0", NewValue: "1"},
	}

	return fake
}

// The whole command says that the version is skipped, and does not list it as a change.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandDoesNotListASkippedVersion(t *testing.T) {
	stdout, _ := runUpdateCommandWith(t, tooNewUpgraderFake(), "--dry-run")

	assert.Contains(t, stdout, "distribution upgrade skipped: version is too new")
	assert.Contains(t, stdout, "cluster.workers")
	assert.NotContains(t, stdout, "cluster.talos.version")
}

// Diff says once why the version is skipped, with and without the version drift.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestDiffCommandDoesNotListASkippedVersion(t *testing.T) {
	for _, args := range [][]string{nil, {"--include-version-drift"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			setUpDiffProject(t)
			t.Cleanup(cluster.SetProvisionerFactoryForTests(
				updatableUpgraderFactory{tooNewUpgraderFake()},
			))

			var stdout, stderr bytes.Buffer

			cmd := cluster.NewDiffCmd()
			cmd.SetContext(t.Context())
			cmd.SetArgs(append([]string{}, args...))
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			require.NoError(t, cmd.Execute())

			assert.Equal(t, 1, strings.Count(stderr.String(), "distribution upgrade skipped"))
			assert.Contains(t, stdout.String(), "cluster.workers")
			assert.NotContains(t, stdout.String(), "cluster.talos.version")
		})
	}
}
