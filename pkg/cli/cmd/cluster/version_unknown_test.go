package cluster_test

import (
	"bytes"
	"fmt"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const unknownVersionNotice = "does not know distribution version v1.15.0"

type unknownVersionCase struct {
	name       string
	running    string
	kubernetes string
	pin        string
	osVersions []string
	// wantError is empty when the update goes ahead.
	wantError    string
	wantNotice   bool
	wantUpgrades []string
}

func unknownVersionCases() []unknownVersionCase {
	return []unknownVersionCase{
		{
			name:       "the upgrade ends before the unknown version",
			running:    "v1.13.10",
			kubernetes: "v1.36.0",
			osVersions: []string{"v1.13.10", "v1.14.6", "v1.15.0"},
			wantNotice: true,
			wantUpgrades: []string{
				"distribution v1.14.6",
			},
		},
		{
			name:       "a known version on the way does not fit",
			running:    "v1.13.10",
			kubernetes: "v1.31.4",
			osVersions: []string{"v1.13.10", "v1.14.6", "v1.15.0"},
			wantError:  "Talos v1.14.6 needs Kubernetes v1.32.0 or newer",
			wantNotice: true,
		},
		{
			name:       "only the version in between does not fit",
			running:    "v1.13.10",
			kubernetes: "v1.31.4",
			osVersions: []string{"v1.13.10", "v1.14.6", "v1.16.0"},
			wantError:  "Talos v1.14.6 needs Kubernetes v1.32.0 or newer",
		},
		{
			name:       "the unknown version is pinned",
			running:    "v1.14.6",
			kubernetes: "v1.36.0",
			pin:        "v1.15.0",
			wantError:  "this KSail version does not know Talos v1.15.0",
		},
		{
			name:         "a patch release of the unknown version that already runs",
			running:      "v1.15.0",
			kubernetes:   "v1.36.0",
			osVersions:   []string{"v1.15.0", "v1.15.1"},
			wantUpgrades: []string{"distribution v1.15.1"},
		},
		{
			name:         "a pinned patch release of the unknown version that already runs",
			running:      "v1.15.0",
			kubernetes:   "v1.36.0",
			pin:          "v1.15.1",
			wantUpgrades: []string{"distribution v1.15.1"},
		},
	}
}

// Nodes must not be upgraded to an operating system when this build cannot tell whether it runs the
// cluster's Kubernetes (#9294).
func TestUnknownOperatingSystemVersion(t *testing.T) {
	t.Parallel()

	for _, testCase := range unknownVersionCases() {
		for _, dryRun := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, dry run %t", testCase.name, dryRun), func(t *testing.T) {
				t.Parallel()

				var out bytes.Buffer

				cmd := &cobra.Command{Use: "update"}
				cmd.SetContext(t.Context())
				cmd.SetOut(&out)
				cmd.SetErr(&out)

				upgrader := newLimitedUpgrader(true)
				upgrader.current = clusterupdate.VersionInfo{
					DistributionVersion: testCase.running, KubernetesVersion: testCase.kubernetes,
				}
				upgrader.distributionPin = testCase.pin

				cfg := &v1alpha1.Cluster{}
				cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
				registry := tagRegistry{
					"os": testCase.osVersions, "kubelet": {testCase.kubernetes},
				}

				err := cluster.ExportReconcileVersions(cmd, upgrader, registry, dryRun, cfg)
				assertUpgradeResult(t, testCase, upgrader.upgrades, dryRun, err)
				assert.Equal(t, testCase.wantNotice, bytes.Contains(
					out.Bytes(), []byte(unknownVersionNotice),
				))
			})
		}
	}
}

func assertUpgradeResult(
	t *testing.T, testCase unknownVersionCase, upgrades []string, dryRun bool, err error,
) {
	t.Helper()

	if testCase.wantError != "" {
		require.ErrorIs(t, err, cluster.ErrKubernetesNotSupported)
		require.ErrorContains(t, err, testCase.wantError)
		assert.Empty(t, upgrades)

		return
	}

	require.NoError(t, err)

	if dryRun {
		assert.Empty(t, upgrades)
	} else {
		assert.Equal(t, testCase.wantUpgrades, upgrades)
	}
}

// The diff names the same version as update.
func TestDiffEndsBeforeAnUnknownOperatingSystemVersion(t *testing.T) {
	t.Parallel()

	var out bytes.Buffer

	cmd := &cobra.Command{Use: "diff"}
	cmd.SetContext(t.Context())
	cmd.SetErr(&out)

	upgrader := newLimitedUpgrader(true)
	registry := tagRegistry{
		"os": {"v1.13.10", "v1.14.6", "v1.15.0"}, "kubelet": {"v1.36.0"},
	}

	versions := make([]string, 0, 1)
	for _, change := range cluster.ExportVersionDrift(
		cmd, upgrader, registry, &upgrader.current,
	).AllChanges() {
		versions = append(versions, change.NewValue)
	}

	assert.Equal(t, []string{"v1.14.6"}, versions)
	assert.Contains(t, out.String(), unknownVersionNotice)
}
