package cluster_test

import (
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type restartingUpgrade struct {
	provisioner *updatableUpgraderFake
	question    string
	upgrade     string
}

// restartingUpgraders are updates that change nothing but what the servers boot.
func restartingUpgraders(t *testing.T) map[string]restartingUpgrade {
	t.Helper()

	newImage := talosUpgrader("")
	newImage.distributionPin = "v1.13.10"
	newImage.imageChanged = true

	pinned := talosUpgrader("")
	pinned.distributionPin = "v1.13.11"

	const question = "distribution.version: v1.13.10 → v1.13.11. Talos upgrade"

	return map[string]restartingUpgrade{
		"a new boot image": {
			newImage,
			"distribution.image: running boot image → configured boot image. new Talos boot image",
			"distribution v1.13.10",
		},
		"a pinned version": {pinned, question, "distribution v1.13.11"},
		"the latest version": {
			talosUpgrader(localRegistry(t, "v1.13.10", "v1.13.11")),
			question, "distribution v1.13.11",
		},
	}
}

// An upgrade that restarts servers says so in the question, even when nothing else changes (#9215).
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAnUpgradeThatRestartsServersIsAskedAbout(t *testing.T) {
	for _, answer := range []string{"yes", "no"} {
		for name, test := range restartingUpgraders(t) {
			t.Run(name+", "+answer, func(t *testing.T) {
				t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))
				t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(answer + "\n")))

				stdout, stderr, err := runTalosUpdate(t, v1alpha1.ProviderHetzner, test.provisioner)
				require.NoError(t, err, stderr)

				output := stdout + stderr
				assert.Contains(t, output, test.question)
				assert.Contains(
					t, output, "the servers restart, and autoscaler servers may be replaced",
				)
				assert.Equal(t, 1, strings.Count(output, "Type \"yes\""))
				assert.Equal(t, 1, strings.Count(output, "Change summary"))

				if answer == "yes" {
					assert.Equal(t, []string{test.upgrade}, test.provisioner.upgrades)
				} else {
					assert.Contains(t, output, "Update cancelled")
					assert.Empty(t, test.provisioner.upgrades)
					assert.Zero(t, test.provisioner.updates)
				}
			})
		}
	}
}

// Upgrades that add a reboot to the plan need --yes when there is no terminal.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAnUpgradeThatRestartsServersNeedsConsentWithoutATerminal(t *testing.T) {
	for _, args := range [][]string{nil, {"--yes"}} {
		for name, test := range restartingUpgraders(t) {
			t.Run(strings.Join(append([]string{name}, args...), " "), func(t *testing.T) {
				t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
				t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader("")))

				stdout, stderr, err := runTalosUpdate(
					t, v1alpha1.ProviderHetzner, test.provisioner, args...,
				)
				assert.NotContains(t, stdout+stderr, "Type \"yes\"")

				if len(args) == 0 {
					require.ErrorIs(t, err, cluster.ErrRebootConsentRequired)
					require.ErrorContains(t, err, test.question)
					assert.Empty(t, test.provisioner.upgrades)
					assert.Zero(t, test.provisioner.updates)
				} else {
					require.NoError(t, err, stderr)
					assert.Equal(t, []string{test.upgrade}, test.provisioner.upgrades)
				}
			})
		}
	}
}

// The provisioner checks its own changes, which the upgrade is not one of.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAnUpgradeThatRestartsServersIsNotACheckedChange(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	provisioner := talosUpgrader("")
	provisioner.distributionPin = "v1.13.11"
	provisioner.diff = rollingChange()

	_, stderr, err := runTalosUpdate(t, v1alpha1.ProviderHetzner, provisioner, "--yes")
	require.NoError(t, err, stderr)
	require.NotEmpty(t, provisioner.checks)
	require.NotNil(t, provisioner.checks[0].Planned)
	assert.Empty(t, provisioner.checks[0].Planned.RebootRequired)
	assert.Equal(t, rollingChange().RollingRecreate, provisioner.checks[0].Planned.RollingRecreate)
}
