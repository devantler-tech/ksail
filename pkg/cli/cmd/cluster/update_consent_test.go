package cluster_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const localTalosFile = `apiVersion: ksail.io/v1alpha1
kind: Cluster
metadata:
  name: local
spec:
  cluster:
    distribution: Talos
`

func quietCommand(t *testing.T) (*cobra.Command, *bytes.Buffer) {
	t.Helper()

	var out bytes.Buffer

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(&out)
	cmd.SetErr(&out)

	return cmd, &out
}

func configFile(t *testing.T, content string) string {
	t.Helper()

	path := filepath.Join(t.TempDir(), "ksail.yaml")
	require.NoError(t, os.WriteFile(path, []byte(content), 0o600))

	return path
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestUpdateOfAnotherClusterNeedsConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	talos := v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionTalos, Provider: v1alpha1.ProviderDocker,
	}
	hetzner := talos
	hetzner.Provider = v1alpha1.ProviderHetzner
	kind := talos
	kind.Distribution = v1alpha1.DistributionVanilla

	withoutName := strings.Replace(localTalosFile, "  name: local\n", "  labels: {}\n", 1)
	onHetzner := localTalosFile + "    provider: hetzner\n"

	for name, test := range map[string]struct {
		file, target string
		spec         v1alpha1.ClusterSpec
		refusal      string
	}{
		"the described cluster":          {localTalosFile, "local", talos, ""},
		"another case in the file":       {onHetzner, "local", hetzner, ""},
		"a file without a name":          {withoutName, "prod", talos, ""},
		"another name":                   {localTalosFile, "prod", talos, "name is prod, not local"},
		"another provider than default":  {localTalosFile, "local", hetzner, "provider is Hetzner, not Docker"},
		"another provider than the file": {onHetzner, "local", talos, "provider is Docker, not hetzner"},
		"another distribution":           {localTalosFile, "local", kind, "distribution is Vanilla, not Talos"},
	} {
		t.Run(name, func(t *testing.T) {
			cmd, _ := quietCommand(t)
			path := configFile(t, test.file)

			proceed, err := cluster.ExportConfirmOtherCluster(
				cmd,
				path,
				test.target,
				test.spec,
				false,
			)
			assert.Equal(t, test.refusal == "", proceed)

			if test.refusal == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
			require.ErrorContains(t, err, test.refusal)

			proceed, err = cluster.ExportConfirmOtherCluster(
				cmd,
				path,
				test.target,
				test.spec,
				true,
			)
			require.NoError(t, err)
			assert.True(t, proceed, "--yes allows it")
		})
	}
}

func TestUpdateWithoutAConfigFileNeedsNoConsent(t *testing.T) {
	t.Parallel()

	cmd, _ := quietCommand(t)
	proceed, err := cluster.ExportConfirmOtherCluster(
		cmd,
		"",
		"prod",
		v1alpha1.ClusterSpec{},
		false,
	)
	require.NoError(t, err)
	assert.True(t, proceed)
}

func countChange(field, before, after string) *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.InPlaceChanges = []clusterupdate.Change{
		{Field: field, OldValue: before, NewValue: after},
	}

	return diff
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestRemovingNodesNeedsConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	for _, field := range []string{
		"cluster.workers", "workers", "k3d.agents", "cluster.controlPlanes", "controlPlanes",
	} {
		cmd, _ := quietCommand(t)

		_, err := cluster.ExportConfirmNodeRemoval(cmd, countChange(field, "10", "9"), false)
		require.ErrorIs(t, err, cluster.ErrNodeRemovalConsentRequired, field)
		require.ErrorContains(t, err, "10 → 9")

		for _, allowed := range []struct {
			before, after string
			consent       bool
		}{{"10", "9", true}, {"9", "10", false}} {
			proceed, err := cluster.ExportConfirmNodeRemoval(
				cmd, countChange(field, allowed.before, allowed.after), allowed.consent,
			)
			require.NoError(t, err)
			assert.True(t, proceed)
		}
	}
}

//nolint:paralleltest // overrides the process-global TTY checker and stdin.
func TestRemovingNodesAsksOnATerminal(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))

	for answer, want := range map[string]bool{"no\n": false, "yes\n": true} {
		restore := confirm.SetStdinReaderForTests(strings.NewReader(answer))
		cmd, out := quietCommand(t)

		proceed, err := cluster.ExportConfirmNodeRemoval(
			cmd,
			countChange("workers", "3", "1"),
			false,
		)

		restore()
		require.NoError(t, err)
		assert.Equal(t, want, proceed)
		assert.Contains(t, out.String(), "workers: 3 → 1")
	}
}

// The whole command stops before it changes anything.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandStopsWithoutConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	t.Run("another cluster than the file", func(t *testing.T) {
		provisioner := inPlaceUpgraderFake()

		_, _, err := executeUpdateCommand(t, provisioner, "--provider", "Hetzner")
		require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
		assert.Empty(t, provisioner.upgrades, "refused before the version upgrade")
		assert.Zero(t, provisioner.updates)
	})

	t.Run("a dry run of another cluster", func(t *testing.T) {
		_, _, err := executeUpdateCommand(
			t, inPlaceUpgraderFake(), "--provider", "Hetzner", "--dry-run",
		)
		require.NotErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
	})

	for _, test := range []struct {
		args    []string
		updates int
	}{{nil, 0}, {[]string{"--yes"}, 1}} {
		t.Run(strings.Join(append([]string{"fewer nodes"}, test.args...), " "), func(t *testing.T) {
			provisioner := pinnedUpgraderFake()
			provisioner.diff = countChange("workers", "3", "1")

			_, _, err := executeUpdateCommand(t, provisioner, test.args...)
			assert.Equal(t, test.updates, provisioner.updates)

			if test.updates == 0 {
				require.ErrorIs(t, err, cluster.ErrNodeRemovalConsentRequired)
			} else {
				require.NoError(t, err)
			}
		})
	}
}
