package cluster_test

import (
	"bytes"
	"context"
	"io"
	"strconv"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type imageUpgraderFake struct {
	versionUpgraderFake

	changed bool
	readErr error
	reads   int
}

func (f *imageUpgraderFake) DistributionImageChanged(context.Context, string) (bool, error) {
	f.reads++

	return f.changed, f.readErr
}

type distributionImageCase struct {
	name        string
	pin         string
	changed     bool
	dryRun      bool
	readErr     error
	upgradeErr  error
	wantRead    bool
	wantUpgrade bool
}

func distributionImageCases() []distributionImageCase {
	return []distributionImageCase{
		{
			name:        "changed image same version",
			pin:         "v1.13.10",
			changed:     true,
			wantRead:    true,
			wantUpgrade: true,
		},
		{name: "matching image", pin: "v1.13.10", wantRead: true},
		{name: "dry run", pin: "v1.13.10", changed: true, dryRun: true, wantRead: true},
		{
			name:        "missing v prefix",
			pin:         "1.13.10",
			changed:     true,
			wantRead:    true,
			wantUpgrade: true,
		},
		{
			name:     "unknown image fails closed",
			pin:      "v1.13.10",
			readErr:  io.ErrUnexpectedEOF,
			wantRead: true,
		},
		{
			name: "failed rollout is not success", pin: "v1.13.10", changed: true,
			upgradeErr: io.ErrClosedPipe, wantRead: true, wantUpgrade: true,
		},
		{name: "downgrade remains skipped", pin: "v1.13.9", changed: true},
	}
}

func TestReconcileDistributionImage(t *testing.T) {
	t.Parallel()

	for _, testCase := range distributionImageCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			prov := &imageUpgraderFake{
				current: clusterupdate.VersionInfo{
					DistributionVersion: "v1.13.10",
					KubernetesVersion:   "v1.35.0",
				},
				distributionPin: testCase.pin,
				upgradeErr:      testCase.upgradeErr,
				changed:         testCase.changed, readErr: testCase.readErr,
			}
			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())

			var stdout, stderr bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			cmd.Flags().String("output", "json", "")

			_, err := cluster.ExportReconcileClusterVersions(
				cmd,
				&v1alpha1.Cluster{},
				prov,
				testCase.dryRun,
			)
			switch {
			case testCase.readErr != nil:
				require.ErrorIs(t, err, testCase.readErr)
			case testCase.upgradeErr != nil:
				require.ErrorIs(t, err, testCase.upgradeErr)
				assert.NotContains(t, stderr.String(), "Distribution image reconciled")
			default:
				require.NoError(t, err)
			}

			assert.Equal(t, testCase.wantRead, prov.reads > 0)
			assert.Empty(t, stdout.String(), "progress must not corrupt JSON output")

			if testCase.wantUpgrade {
				assert.Equal(t, []string{"distribution v1.13.10"}, prov.upgrades)
			} else {
				assert.Empty(t, prov.upgrades)
			}

			if testCase.dryRun {
				assert.Contains(t, stderr.String(), "Would reconcile distribution image")
			}
		})
	}
}

type drainingUpgraderFake struct {
	imageUpgraderFake

	drains []string
	force  bool
}

func (f *drainingUpgraderFake) SetForceDrain(force bool) { f.force = force }

func (f *drainingUpgraderFake) UpgradeDistribution(
	context.Context, string, string, string,
) error {
	f.drains = append(f.drains, strconv.FormatBool(f.force))

	return nil
}

// Version reconciliation drains nodes before the changes are applied, so it needs the
// --force-drain setting as well.
func TestReconcileDistributionImagePassesForceDrain(t *testing.T) {
	t.Parallel()

	for _, force := range []bool{true, false} {
		t.Run(strconv.FormatBool(force), func(t *testing.T) {
			t.Parallel()

			prov := &drainingUpgraderFake{force: !force}
			prov.current = clusterupdate.VersionInfo{
				DistributionVersion: "v1.13.10", KubernetesVersion: "v1.35.0",
			}
			prov.distributionPin = "v1.13.10"
			prov.changed = true

			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)

			require.NoError(
				t, cluster.ExportReconcileClusterVersionsWithForceDrain(cmd, prov, force),
			)
			assert.Equal(t, []string{strconv.FormatBool(force)}, prov.drains)
		})
	}
}

func TestDistributionImageDrift(t *testing.T) {
	t.Parallel()

	prov := &imageUpgraderFake{
		distributionPin: "v1.13.10",
		changed:         true,
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	result := cluster.ExportPlannedVersionDrift(cmd, &v1alpha1.Cluster{}, prov,
		&clusterupdate.VersionInfo{DistributionVersion: "v1.13.10"})
	require.Len(t, result.RebootRequired, 1)
	assert.Equal(t, "distribution.image", result.RebootRequired[0].Field)
	assert.Empty(t, prov.upgrades, "diff must not install an image")
}

func TestDistributionImageDriftUnavailable(t *testing.T) {
	t.Parallel()

	prov := &imageUpgraderFake{
		distributionPin: "v1.13.10",
		readErr:         io.ErrUnexpectedEOF,
	}
	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetErr(io.Discard)
	result := cluster.ExportPlannedVersionDrift(cmd, &v1alpha1.Cluster{}, prov,
		&clusterupdate.VersionInfo{DistributionVersion: "v1.13.10"})
	require.True(t, result.HasUnknownBaseline(), "unreadable image must not look clean")
	assert.Empty(t, result.RebootRequired)
	assert.Empty(t, prov.upgrades)
}

type currentImageResolver struct{}

func (currentImageResolver) ListVersions(
	context.Context,
	string,
) ([]versionresolver.Version, error) {
	return versionresolver.ParseTags([]string{"v1.13.10"}), nil
}

func TestCurrentVersionFallbackIsDistributionOnly(t *testing.T) {
	t.Parallel()

	for _, label := range []string{"distribution", "Kubernetes"} {
		t.Run(label, func(t *testing.T) {
			t.Parallel()

			cmd := &cobra.Command{}
			cmd.SetContext(t.Context())
			cmd.SetErr(io.Discard)

			planner := &imageUpgraderFake{changed: true}

			target, reason, targetResolved := cluster.ExportResolveDimensionTarget(
				cmd, currentImageResolver{}, label, "v1.13.10", planner,
			)
			if label == "distribution" {
				require.True(t, targetResolved)
				assert.Equal(t, "v1.13.10", target)
				assert.Equal(t, "current stable version", reason)
			} else {
				assert.False(
					t,
					targetResolved,
					"an image planner must not invent a Kubernetes target",
				)
				assert.Empty(t, target)
				assert.Empty(t, reason)
			}

			assert.Zero(t, planner.reads, "target discovery must remain read-only")
		})
	}
}
