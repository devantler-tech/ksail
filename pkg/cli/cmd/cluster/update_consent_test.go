package cluster_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	configHead       = "apiVersion: ksail.io/v1alpha1\nkind: Cluster\n"
	localTalosFile   = configHead + "metadata:\n  name: local\nspec:\n  cluster:\n    distribution: Talos\n"
	hetznerTalosFile = localTalosFile + "    provider: hetzner\n"
	namelessFile     = configHead + "spec:\n  cluster:\n    distribution: Talos\n"
	contextOnlyFile  = namelessFile + "    connection:\n      context: admin@local\n"
	lowercaseFile    = configHead + "spec:\n  cluster:\n    distribution: talos\n" +
		"    connection:\n      context: admin@local\n"
	customContext  = localTalosFile + "    connection:\n      context: my-lab\n"
	namelessCustom = namelessFile + "    connection:\n      context: my-lab\n"
	oldContext     = localTalosFile + "    connection:\n      context: admin@old\n"
	spacedContext  = localTalosFile + "    connection:\n      context: \" admin@old \"\n"
	undistributed  = configHead + "metadata:\n  name: local\nspec:\n  cluster:\n" +
		"    connection:\n      context: admin@local\n"
	customKind = configHead + "metadata:\n  name: local\nspec:\n  cluster:\n    connection:\n      context: lab\n"
	eksFile    = configHead + "metadata:\n  name: my-project\nspec:\n  cluster:\n    distribution: EKS\n"
	aksFile    = configHead + "metadata:\n  name: local\nspec:\n  cluster:\n    distribution: AKS\n" +
		"    provider: Azure\n    connection:\n      context: old\n"
)

func quietCommand(t *testing.T) *cobra.Command {
	t.Helper()

	cmd := &cobra.Command{}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	return cmd
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestUpdateOfAnotherClusterNeedsConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	for name, test := range map[string]struct{ file, args, refusal string }{
		"no options":                    {localTalosFile, "", ""},
		"other options":                 {localTalosFile, "--workers 3 --yes", ""},
		"the described cluster":         {hetznerTalosFile, "--name local --provider Hetzner --distribution talos", ""},
		"the default provider":          {localTalosFile, "--provider Docker", ""},
		"the described context":         {localTalosFile, "--context admin@local", ""},
		"a file without a name":         {namelessFile, "--name prod", ""},
		"a file with only its context":  {contextOnlyFile, "--name local", ""},
		"a custom context, kept":        {customKind, "--provider Docker", ""},
		"EKS, named in its own config":  {eksFile, "--name eks-prod", ""},
		"EKS, the default provider":     {eksFile, "--provider AWS", ""},
		"AKS, the described cluster":    {aksFile, "--name local --provider Azure", ""},
		"AKS, another name":             {aksFile, "--name prod --provider Azure", "name is prod, not local"},
		"another name":                  {localTalosFile, "--name prod", "name is prod, not local"},
		"another provider than default": {localTalosFile, "--provider Hetzner", "provider is Hetzner, not Docker"},
		"another provider":              {hetznerTalosFile, "--provider Docker", "provider is Docker, not Hetzner"},
		"another distribution":          {localTalosFile, "--distribution K3s", "distribution is K3s, not Talos"},
		"another context":               {localTalosFile, "--context admin@prod", "context is admin@prod, not admin@local"},
		"another context than a custom": {customContext, "--context admin@local", "context is admin@local, not my-lab"},
		"another name than the context": {contextOnlyFile, "--name prod", "context is admin@prod, not admin@local"},
		"another name, custom context":  {namelessCustom, "--name prod", "context is admin@prod, not my-lab"},
		"the same name, custom context": {customContext, "--name local", "context is admin@local, not my-lab"},
		"the same name and old context": {oldContext, "--name local --context admin@old", ""},
		"the same name, old context":    {oldContext, "--name local", ""},
		"spaces around the old context": {spacedContext, "--name local", ""},
		"a lowercase distribution":      {lowercaseFile, "--name prod", "context is admin@prod, not admin@local"},
		"another case in the context":   {customContext, "--context My-Lab", "context is My-Lab, not my-lab"},
		"another case in the name":      {localTalosFile, "--name Local", "name is Local, not local"},
		"a cleared custom context":      {customContext, "--context=", "context is admin@local, not my-lab"},
		"a cleared context, no name":    {contextOnlyFile, "--context=", "context is not set, not admin@local"},
		"a cleared default context":     {localTalosFile, "--context=", ""},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "ksail.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.file), 0o600))

			cmd := cluster.NewUpdateCmd()
			require.NoError(t, cmd.ParseFlags(strings.Fields(test.args)))

			proceed, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			assert.Equal(t, test.refusal == "", proceed)

			if test.refusal == "" {
				require.NoError(t, err)

				return
			}

			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
			require.ErrorContains(t, err, test.refusal)

			proceed, err = cluster.ExportConfirmOtherCluster(cmd, path, true)
			require.NoError(t, err)
			assert.True(t, proceed, "--yes allows it")
		})
	}
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestABlankContextSetsTheContextOfTheFileAside(t *testing.T) {
	path := filepath.Join(t.TempDir(), "ksail.yaml")
	require.NoError(t, os.WriteFile(path, []byte(customContext), 0o600))
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	cmd := cluster.NewUpdateCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--context", " "}))

	_, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
	require.ErrorContains(t, err, "context is admin@local, not my-lab")
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestUpdateWithoutAConfigFileNeedsConsentForANamedCluster(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	for args, refused := range map[string]bool{
		"": false, "--workers 3": false, "--name prod": true, "--name prod --provider Hetzner": true,
		"--context admin@prod": true,
	} {
		cmd := cluster.NewUpdateCmd()
		require.NoError(t, cmd.ParseFlags(strings.Fields(args)))

		proceed, err := cluster.ExportConfirmOtherCluster(cmd, "", false)
		assert.Equal(t, !refused, proceed, args)
		assert.Equal(t, refused, errors.Is(err, cluster.ErrNoConfigFileConsentRequired), args)

		proceed, err = cluster.ExportConfirmOtherCluster(cmd, "", true)
		require.NoError(t, err)
		assert.True(t, proceed, "--yes allows it")
	}
}

// An option that agrees with the file needs no question, whatever the shell says.
func TestOptionsMayRepeatTheFileDespiteTheEnvironment(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	for name, test := range map[string]struct{ file, variable, value, args string }{
		"name":     {localTalosFile, "KSAIL_METADATA_NAME", "prod", "--name local"},
		"context":  {contextOnlyFile, "KSAIL_SPEC_CONNECTION_CONTEXT", "lab", "--context admin@local"},
		"provider": {hetznerTalosFile, "KSAIL_SPEC_CLUSTER_PROVIDER", "Docker", "--provider Hetzner"},
		"provider in another case": {
			hetznerTalosFile, "KSAIL_SPEC_CLUSTER_PROVIDER", "hetzner", "--name local",
		},
		"name of the context": {
			contextOnlyFile, "KSAIL_METADATA_NAME", "prod", "--name local",
		},
		"distribution from the environment": {
			undistributed, "KSAIL_SPEC_CLUSTER_DISTRIBUTION", "Talos", "--name local",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearTargetSettings(t)
			t.Setenv(test.variable, test.value)

			path := filepath.Join(t.TempDir(), "ksail.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.file), 0o600))

			cmd := cluster.NewUpdateCmd()
			require.NoError(t, cmd.ParseFlags(strings.Fields(test.args)))

			proceed, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			require.NoError(t, err)
			assert.True(t, proceed)
		})
	}
}

func TestOptionsMayRepeatTheEffectiveConfiguration(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	for name, test := range map[string]struct{ file, variable, value, args string }{
		"context from the environment": {localTalosFile, "KSAIL_SPEC_CONNECTION_CONTEXT", "lab", "--context lab"},
		"a variable in the context": {
			localTalosFile + "    connection:\n      context: ${TEST_CONTEXT}\n", "TEST_CONTEXT", "lab", "--context lab",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearTargetSettings(t)

			path := filepath.Join(t.TempDir(), "ksail.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.file), 0o600))

			cmd := cluster.NewUpdateCmd()
			require.NoError(t, cmd.ParseFlags(strings.Fields(test.args)))

			_, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired, "without the variable")

			t.Setenv(test.variable, test.value)

			proceed, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			require.NoError(t, err)
			assert.True(t, proceed)
		})
	}
}

func TestTheQuestionDoesNotShowTheValueOfAVariable(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	for name, test := range map[string]struct{ value, loaded, args, difference string }{
		"a variable that replaces the context in the file": {
			"lab", "${TEST_OPTION}", "--provider Docker",
			"context is one from the environment, not ${TEST_CONTEXT}",
		},
		"a value that replaces the context in the file": {
			"lab", "hidden-value", "--provider Docker",
			"context is one from the environment, not ${TEST_CONTEXT}",
		},
		"a variable in the option": {
			"admin@local", "", "--context ${TEST_OPTION}",
			"context is ${TEST_OPTION} (KSail expands variables only in the config file), not ${TEST_CONTEXT}",
		},
		"replaced by an option": {
			"hidden-value", "", "--context lab", "context is lab, not ${TEST_CONTEXT}",
		},
		"kept for another distribution": {
			"admin@hidden-value", "", "--distribution K3s", "context is ${TEST_CONTEXT}, not admin@local",
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("TEST_CONTEXT", test.value)
			t.Setenv("TEST_OPTION", "hidden-value")
			t.Setenv("KSAIL_SPEC_CONNECTION_CONTEXT", test.loaded)

			path := filepath.Join(t.TempDir(), "ksail.yaml")
			file := localTalosFile + "    connection:\n      context: ${TEST_CONTEXT}\n"
			require.NoError(t, os.WriteFile(path, []byte(file), 0o600))

			cmd := cluster.NewUpdateCmd()

			var output strings.Builder

			cmd.SetOut(&output)
			cmd.SetErr(&output)
			require.NoError(t, cmd.ParseFlags(strings.Fields(test.args)))

			_, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)

			message := output.String() + err.Error()
			assert.Contains(t, message, test.difference)
			assert.NotContains(t, message, "hidden-value")
		})
	}
}

// A variable that is left over in the shell must not hide that the file was written for another cluster.
func TestTheEnvironmentDoesNotReplaceTheClusterInTheFile(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	for name, test := range map[string]struct{ file, variable, value, args, refusal string }{
		"a name in the file": {
			localTalosFile, "KSAIL_METADATA_NAME", "prod", "--name prod", "name is prod, not local",
		},
		"only a context in the file": {
			contextOnlyFile, "KSAIL_METADATA_NAME", "prod", "--name prod", "context is admin@prod, not admin@local",
		},
		"only a context in the file, a third name": {
			contextOnlyFile, "KSAIL_METADATA_NAME", "prod", "--name other", "context is admin@other, not admin@local",
		},
		"another context in the variable": {
			contextOnlyFile, "KSAIL_SPEC_CONNECTION_CONTEXT", "admin@prod", "--name prod",
			"context is one from the environment, not admin@local",
		},
		"--context repeats the file, another name in the variable": {
			localTalosFile, "KSAIL_METADATA_NAME", "prod", "--context admin@local", "name is prod, not local",
		},
		"--context repeats the only context, another name in the variable": {
			contextOnlyFile, "KSAIL_METADATA_NAME", "prod", "--context admin@local",
			"context is admin@prod, not admin@local",
		},
		"--name repeats the file, another distribution in the variable": {
			localTalosFile, "KSAIL_SPEC_CLUSTER_DISTRIBUTION", "K3s", "--name local", "distribution is K3s, not Talos",
		},
		"--context repeats the variable": {
			contextOnlyFile, "KSAIL_SPEC_CONNECTION_CONTEXT", "lab", "--context lab", "context is lab, not admin@local",
		},
		"--context follows the name in the variable": {
			localTalosFile, "KSAIL_METADATA_NAME", "prod", "--context admin@prod",
			"context is admin@prod, not admin@local",
		},
		"--provider repeats the variable": {
			hetznerTalosFile, "KSAIL_SPEC_CLUSTER_PROVIDER", "Docker", "--provider Docker",
			"provider is Docker, not Hetzner",
		},
		"--distribution repeats the variable": {
			localTalosFile, "KSAIL_SPEC_CLUSTER_DISTRIBUTION", "K3s", "--distribution K3s",
			"distribution is K3s, not Talos",
		},
	} {
		t.Run(name, func(t *testing.T) {
			clearTargetSettings(t)
			t.Setenv(test.variable, test.value)

			path := filepath.Join(t.TempDir(), "ksail.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.file), 0o600))

			cmd := cluster.NewUpdateCmd()
			require.NoError(t, cmd.ParseFlags(strings.Fields(test.args)))

			_, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
			require.ErrorContains(t, err, test.refusal)
		})
	}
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
		cmd := quietCommand(t)
		fewer, more := countChange(field, "10", "9"), countChange(field, "9", "10")

		assert.True(t, fewer.NeedsUserConfirmation(), "the JSON plan says so")
		assert.False(t, more.NeedsUserConfirmation())

		_, err := cluster.ExportConfirmNodeRemoval(cmd, fewer, false)
		require.ErrorIs(t, err, cluster.ErrNodeRemovalConsentRequired, field)
		require.ErrorContains(t, err, field+": 10 → 9")

		proceed, err := cluster.ExportConfirmNodeRemoval(cmd, fewer, true)
		require.NoError(t, err)
		assert.True(t, proceed)

		proceed, err = cluster.ExportConfirmNodeRemoval(cmd, more, false)
		require.NoError(t, err)
		assert.True(t, proceed)
	}
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestEveryKindOfRemovedNodeIsReportedOnce(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	diff := countChange("cluster.workers", "3", "1")
	diff.InPlaceChanges = append(
		diff.InPlaceChanges,
		countChange("workers", "3", "1").InPlaceChanges...)
	diff.InPlaceChanges = append(
		diff.InPlaceChanges,
		countChange("controlPlanes", "3", "1").InPlaceChanges...)

	removals := diff.NodeRemovals()
	require.Len(t, removals, 2)
	assert.Equal(t, "cluster.workers", removals[0].Field)
	assert.Equal(t, "controlPlanes", removals[1].Field)

	cmd := quietCommand(t)
	_, err := cluster.ExportConfirmNodeRemoval(cmd, diff, false)
	require.ErrorContains(t, err, "(cluster.workers: 3 → 1; controlPlanes: 3 → 1)")
}

// The whole command stops before it changes anything.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandAsksFirst(t *testing.T) {
	const (
		other     = "--provider Hetzner"
		declined  = "no\n"
		confirmed = "yes\n"
	)

	reboot := func() *clusterupdate.UpdateResult {
		diff := clusterupdate.NewEmptyUpdateResult()
		diff.RebootRequired = countChange("talos.kubelet", "a", "b").InPlaceChanges

		return diff
	}
	fewer := func() *clusterupdate.UpdateResult { return countChange("workers", "3", "1") }
	more := func() *clusterupdate.UpdateResult { return countChange("workers", "1", "3") }

	for name, test := range map[string]struct {
		diff         func() *clusterupdate.UpdateResult
		args, answer string // Without an answer, there is no terminal.
		updates      int
		refusal      error
	}{
		"more nodes":                      {more, "", "", 1, nil},
		"fewer nodes":                     {fewer, "", "", 0, cluster.ErrNodeRemovalConsentRequired},
		"fewer nodes, consented":          {fewer, "--yes", "", 1, nil},
		"fewer nodes, declined":           {fewer, "", declined, 0, nil},
		"fewer nodes, confirmed":          {fewer, "", confirmed, 1, nil},
		"reboot, no terminal":             {reboot, "", "", 0, cluster.ErrRebootConsentRequired},
		"reboot, consented":               {reboot, "--yes", "", 1, nil},
		"reboot, confirmed":               {reboot, "", confirmed, 1, nil},
		"reboot, declined":                {reboot, "", declined, 0, nil},
		"another cluster":                 {more, other, "", 0, cluster.ErrOtherClusterConsentRequired},
		"another cluster, declined":       {more, other, declined, 0, nil},
		"another cluster, declined, JSON": {more, other + " --output json", declined, 0, cluster.ErrUpdateDeclined},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return test.answer != "" }))
			t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(test.answer)))

			provisioner := waitingUpgraderFake(test.diff())

			_, _, err := executeUpdateCommandIn(
				t, provisioner, waitingTalosConfig(t), strings.Fields(test.args)...,
			)
			require.ErrorIs(t, err, test.refusal)

			if errors.Is(test.refusal, cluster.ErrRebootConsentRequired) {
				require.ErrorContains(t, err, "--yes")
				require.ErrorContains(t, err, "talos.kubelet: a → b")
			}

			assert.Equal(t, test.updates, provisioner.updates)

			assert.Len(t, provisioner.upgrades, test.updates, "stopped before the version upgrade")
		})
	}
}

//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandRunsOnAnotherClusterWithConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	named := func(dir string) {
		writeFile(t, dir, "ksail.yaml", configHead+"metadata:\n  name: local\nspec:\n  cluster:\n"+
			"    distribution: Vanilla\n    distributionConfig: kind.yaml\n    metricsServer: Disabled\n"+
			"    localRegistry:\n      enabled: false\n    connection:\n      kubeconfig: ./kubeconfig\n")
	}

	for args, updates := range map[string]int{
		"--name test": 0, "--name test --yes": 1,
	} {
		provisioner := inPlaceUpgraderFake()

		_, _, err := executeUpdateCommandIn(t, provisioner, named, strings.Fields(args)...)
		assert.Equal(t, updates, provisioner.updates, args)
		assert.Equal(t, updates == 1, err == nil, args)
	}

	t.Run("a dry run compares with any cluster", func(t *testing.T) {
		_, _, err := executeUpdateCommandIn(
			t, inPlaceUpgraderFake(), named, "--name", "test", "--dry-run",
		)
		require.NoError(t, err)
	})

	t.Run("an environment variable that moves the target needs consent", func(t *testing.T) {
		clearTargetSettings(t)
		t.Setenv("KSAIL_METADATA_NAME", "test")

		provisioner := inPlaceUpgraderFake()

		_, _, err := executeUpdateCommandIn(t, provisioner, named, "--context", "kind-local")
		require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
		require.ErrorContains(t, err, "name is test, not local")
		assert.Zero(t, provisioner.updates)
	})

	t.Run("an environment variable is configuration", func(t *testing.T) {
		t.Setenv("KSAIL_METADATA_NAME", "test")

		_, _, err := executeUpdateCommandIn(t, inPlaceUpgraderFake(), named)
		require.NoError(t, err)
	})
}

// A file without a provider is a file for Docker. A variable that is left over in the shell must not lead its
// update to a cloud provider without a question.
//
//nolint:paralleltest // overrides the process-global TTY checker.
func TestAProviderVariableIsAnotherClusterThanAFileWithoutOne(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	run := func(name, distribution, args string) (int, error) {
		clearTargetSettings(t)
		t.Setenv("KSAIL_SPEC_CLUSTER_PROVIDER", "Hetzner")

		provisioner := inPlaceUpgraderFake()

		_, _, err := executeUpdateCommandIn(t, provisioner, func(dir string) {
			writeFile(
				t,
				dir,
				"ksail.yaml",
				configHead+"metadata:\n  name: "+name+"\nspec:\n  cluster:\n"+
					"    distribution: "+distribution+"\n    metricsServer: Disabled\n"+
					"    localRegistry:\n      enabled: false\n    connection:\n      kubeconfig: ./kubeconfig\n",
			)
		}, strings.Fields(args)...)

		return provisioner.updates, err
	}

	updates, err := run("test", "Vanilla", "--name test --provider Docker")
	require.NoError(t, err)
	assert.Equal(t, 1, updates)

	for _, args := range []string{"--name local", "--provider Hetzner"} {
		updates, err := run("local", "Talos", args)
		require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired, args)
		require.ErrorContains(t, err, "provider is Hetzner, not Docker", args)
		assert.Zero(t, updates, args)
	}
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestUpdateCommandJudgesTheConfigFileThatItLoaded(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	write := func(dir, name string) {
		writeFile(
			t,
			dir,
			"ksail.yaml",
			configHead+"metadata:\n  name: "+name+"\nspec:\n  cluster:\n"+
				"    distribution: Vanilla\n    metricsServer: Disabled\n    localRegistry:\n      enabled: false\n"+
				"    connection:\n      kubeconfig: ./kubeconfig\n",
		)
	}

	provisioner := inPlaceUpgraderFake()

	_, _, err := executeUpdateCommandIn(t, provisioner, func(dir string) {
		write(dir, "local")

		provisioner.onTargetCheck = func() { write(dir, "test") }
	}, "--name", "test")
	require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
	require.ErrorContains(t, err, "name is test, not local")
	assert.Zero(t, provisioner.updates)
}

// Loading the configuration writes the resulting context into the option, so only the whole command shows
// whether KSail still knows what the user typed.
//

func TestUpdateCommandJudgesTheContextOptionAsTyped(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	for args, difference := range map[string]string{
		"--context kind-prod":               "context is kind-prod, not kind-test",
		"--name test --context kind-prod":   "context is kind-prod, not kind-test",
		"--name test --context lab":         "context is lab, not kind-test",
		"--name test --context ${TEST_VAR}": "context is ${TEST_VAR}",
		"--context kind-test":               "",
		"--name test --context kind-test":   "",
	} {
		t.Run(args, func(t *testing.T) {
			clearTargetSettings(t)
			t.Setenv("TEST_VAR", "hidden-value")

			provisioner := inPlaceUpgraderFake()

			_, _, err := executeUpdateCommandIn(t, provisioner, func(dir string) {
				writeFile(
					t,
					dir,
					"ksail.yaml",
					configHead+"metadata:\n  name: test\nspec:\n  cluster:\n"+
						"    distribution: Vanilla\n    metricsServer: Disabled\n    localRegistry:\n      enabled: false\n"+
						"    connection:\n      kubeconfig: ./kubeconfig\n",
				)
			}, strings.Fields(args)...)
			if difference == "" {
				require.NoError(t, err)
				assert.Equal(t, 1, provisioner.updates)

				return
			}

			require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
			require.ErrorContains(t, err, difference)
			assert.NotContains(t, err.Error(), "hidden-value")
			assert.Zero(t, provisioner.updates)
		})
	}
}

//nolint:paralleltest // overrides the process-global TTY checker.
func TestAnUnusedVariableInTheNameStillNeedsConsent(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))
	clearTargetSettings(t)

	path := filepath.Join(t.TempDir(), "ksail.yaml")
	require.NoError(t, os.WriteFile(
		path,
		[]byte(strings.Replace(localTalosFile, "name: local", "name: ${UNSET_NAME}", 1)),
		0o600,
	))

	cmd := cluster.NewUpdateCmd()
	require.NoError(t, cmd.ParseFlags([]string{"--name", "prod"}))

	_, err := cluster.ExportConfirmOtherCluster(cmd, path, false)
	require.ErrorIs(t, err, cluster.ErrOtherClusterConsentRequired)
}

//nolint:paralleltest // uses t.Chdir and replaces process-wide stdin/stdout/stderr.
func TestUpdateCommandRefusesWithDevNullStdin(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	require.NoError(t, err)

	t.Cleanup(func() {
		_ = devNull.Close()
	})

	originalStdin := os.Stdin
	os.Stdin = devNull

	t.Cleanup(func() {
		os.Stdin = originalStdin
	})

	provisioner := waitingUpgraderFake(countChange("workers", "2", "1"))

	_, _, err = executeUpdateCommandIn(t, provisioner, waitingTalosConfig(t))
	require.ErrorIs(t, err, cluster.ErrNodeRemovalConsentRequired)
	require.ErrorContains(t, err, "--yes")
	assert.Zero(t, provisioner.updates)
}

// clearTargetSettings keeps the developer's own environment out of a test. KSail ignores empty values.
func clearTargetSettings(t *testing.T) {
	t.Helper()

	for _, variable := range []string{
		"KSAIL_METADATA_NAME", "KSAIL_SPEC_CLUSTER_PROVIDER", "KSAIL_SPEC_CLUSTER_DISTRIBUTION",
		"KSAIL_SPEC_DISTRIBUTION", "KSAIL_SPEC_CONNECTION_CONTEXT",
		"KSAIL_SPEC_CLUSTER_CONNECTION_CONTEXT", "KSAIL_SPEC_PROVIDER", "TEST_CONTEXT",
	} {
		t.Setenv(variable, "")
	}
}
