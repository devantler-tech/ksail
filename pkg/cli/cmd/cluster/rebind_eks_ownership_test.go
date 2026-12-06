package cluster_test

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/experimental"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

//nolint:paralleltest // mutates process environment, working directory, and shared hooks.
func TestRebindEKSOwnershipIsOffByDefault(t *testing.T) {
	clusterName := "eks-rebind-disabled-6202"
	markerPath, _ := setupStandaloneEKSLifecycleFixture(t, clusterName)
	require.NoError(t, state.DeleteClusterState(clusterName))

	cmd := cluster.NewRebindEKSOwnershipCmd()
	cmd.SetArgs([]string{"--name", clusterName, "--provider", "AWS"})
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	err := cmd.Execute()
	require.ErrorIs(t, err, experimental.ErrDisabled)
	assert.Empty(t, readStandaloneEKSCalls(t, markerPath))
}

// TestRebindEKSOwnershipRecoversWithoutProjectOrCreationState exercises the supported recovery
// command from an empty directory, then proves the recovered record authorizes a guarded stop.
//
//nolint:paralleltest // changes process environment and working directory through the fixture.
func TestRebindEKSOwnershipRecoversWithoutProjectOrCreationState(t *testing.T) {
	const name = "eks-recover-empty-home"

	marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
	removeEKSRecoveryProject(t, name)

	preview := recoveryEKSCommand(t, name, false)

	var output bytes.Buffer
	preview.SetOut(&output)
	require.ErrorContains(t, preview.Execute(), "--yes")
	assert.Contains(t, output.String(), "123456789012")
	assert.Contains(t, output.String(), "ap-southeast-2")

	_, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.ErrorIs(t, err, state.ErrEKSOwnershipStateNotFound)

	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	_, err = state.LoadClusterSpec(name)
	require.ErrorIs(t, err, state.ErrStateNotFound)
	ownership, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.NoError(t, err)
	assert.Equal(t, "ap-southeast-2", ownership.Region)
	assert.Equal(t, "AWS_ACCESS_KEY_ID", ownership.AWSOptions.AccessKeyIDEnvVar)

	home, err := os.UserHomeDir()
	require.NoError(t, err)

	recordPath := filepath.Join(
		home, ".ksail", "clusters", name, "eks-ownership-ap-southeast-2.json",
	)
	require.FileExists(t, recordPath)

	configureStandaloneEKSNodegroupAction(t, "stop")
	runStandaloneEKSCommand(t, cluster.NewStopCmd, "--name", name, "--provider", "AWS")
	assert.Contains(
		t,
		readStandaloneEKSCalls(t, marker),
		"scale nodegroup --cluster "+name+" --name workers --nodes 0 --nodes-min 0 --nodes-max 4 --region ap-southeast-2",
	)
}

// TestReboundEKSRejectsAReplacementCluster proves a recovered record still binds CreatedAt,
// rather than allowing the next incarnation with the same name and ARN to be mutated.
//
//nolint:paralleltest // changes process environment, working directory and SDK hooks.
func TestReboundEKSRejectsAReplacementCluster(t *testing.T) {
	const name = "eks-recovered-replacement"

	marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
	removeEKSRecoveryProject(t, name)
	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	setEKSIdentityClient(t, &fakeEKSIdentityClient{
		accountID: "123456789012",
		cluster:   immutableEKSCluster(name, immutableIdentityTime().Add(time.Hour)),
	})

	cmd := cluster.NewStopCmd()
	cmd.SetArgs([]string{"--name", name, "--provider", "AWS"})
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	require.ErrorContains(t, cmd.Execute(), "identity mismatch")

	for _, call := range readStandaloneEKSCalls(t, marker) {
		assert.NotContains(t, call, "scale nodegroup")
		assert.NotContains(t, call, "delete cluster")
	}
}

// removeEKSRecoveryProject models total local-state loss, retaining only explicit AWS selection.
func removeEKSRecoveryProject(t *testing.T, name string) {
	t.Helper()
	require.NoError(t, state.DeleteClusterState(name))
	require.NoError(t, os.Remove("ksail.yaml"))
	require.NoError(t, os.Remove("eks.yaml"))
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "ap-southeast-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "fixture-session")

	for _, key := range []string{"KSAIL_PROFILE", "KSAIL_ACCESS", "KSAIL_SECRET", "KSAIL_SESSION"} {
		require.NoError(t, os.Unsetenv(key))
	}
}

// recoveryEKSCommand always names the target and provider explicitly and retains the feature gate.
func recoveryEKSCommand(t *testing.T, name string, confirmed bool) *cobra.Command {
	t.Helper()

	cmd := cluster.NewRebindEKSOwnershipCmd()
	cmd.Flags().Bool(flags.ExperimentalFlagName, true, "")

	args := []string{"--name", name, "--provider", "AWS"}
	if confirmed {
		args = append(args, "--yes")
	}

	cmd.SetArgs(args)
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	return cmd
}

// TestEKSRecoveryRefusesConflictingCreationState prevents a rebind from writing an EKS identity
// into another distribution's state directory.
//
//nolint:paralleltest // each fixture changes the process environment and working directory.
func TestEKSRecoveryRefusesConflictingCreationState(t *testing.T) {
	for _, distribution := range []v1alpha1.Distribution{v1alpha1.DistributionVanilla, v1alpha1.DistributionTalos} {
		t.Run(string(distribution), func(t *testing.T) {
			const name = "recovery-name-collision"

			marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
			removeEKSRecoveryProject(t, name)
			require.NoError(t, state.SaveClusterSpec(name, &v1alpha1.ClusterSpec{
				Distribution: distribution, Provider: v1alpha1.ProviderDocker,
			}))
			require.ErrorContains(t, recoveryEKSCommand(t, name, true).Execute(), "local state")
			_, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
			require.ErrorIs(t, err, state.ErrEKSOwnershipStateNotFound)
			assert.Empty(t, readStandaloneEKSCalls(t, marker))
		})
	}
}

// TestEKSRecoveryRequiresExplicitTargetWithoutLocalEvidence prevents the recovery command from
// silently adopting whichever cluster happens to be selected in kubeconfig.
func TestEKSRecoveryRequiresExplicitTargetWithoutLocalEvidence(t *testing.T) {
	const name = "eks-inferred-recovery"

	marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
	removeEKSRecoveryProject(t, name)
	writeStandaloneEKSKubeconfigContexts(t, name, []string{
		"operator@" + name + ".ap-southeast-2.eksctl.io",
	})

	path, err := filepath.Abs("kubeconfig")
	require.NoError(t, err)
	t.Setenv("KUBECONFIG", path)
	cmd := recoveryEKSCommand(t, name, true)
	cmd.SetArgs([]string{"--provider", "AWS", "--yes"})
	require.ErrorContains(t, cmd.Execute(), "explicit --name")
	assert.Empty(t, readStandaloneEKSCalls(t, marker))
}

// TestEKSRecoveryRejectsAnExplicitEmptyName prevents recovery from falling back to an unintended target.
func TestEKSRecoveryRejectsAnExplicitEmptyName(t *testing.T) {
	const name = "eks-empty-name-recovery"

	marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
	removeEKSRecoveryProject(t, name)
	writeStandaloneEKSKubeconfigContexts(t, name, []string{
		"operator@" + name + ".ap-southeast-2.eksctl.io",
	})

	path, err := filepath.Abs("kubeconfig")
	require.NoError(t, err)
	t.Setenv("KUBECONFIG", path)
	cmd := recoveryEKSCommand(t, name, true)
	cmd.SetArgs([]string{"--name", "", "--provider", "AWS", "--yes"})
	require.ErrorContains(t, cmd.Execute(), "explicit --name")
	assert.Empty(t, readStandaloneEKSCalls(t, marker))
}

// TestEKSRecoveryPrefersProfileRegionToStaleKubeconfigContext protects the caller's selected AWS region.
func TestEKSRecoveryPrefersProfileRegionToStaleKubeconfigContext(t *testing.T) {
	const name = "eks-profile-region-recovery"

	marker, _ := setupStandaloneEKSLifecycleFixture(t, name)
	removeEKSRecoveryProject(t, name)
	writeStandaloneEKSKubeconfigContexts(t, name, []string{
		"operator@" + name + ".us-west-2.eksctl.io",
	})

	kubeconfigPath, err := filepath.Abs("kubeconfig")
	require.NoError(t, err)
	t.Setenv("KUBECONFIG", kubeconfigPath)
	configPath := filepath.Join(t.TempDir(), "aws-config")
	require.NoError(t, os.WriteFile(configPath, []byte(`[profile selected]
region = ap-southeast-2
aws_access_key_id = fixture-access
aws_secret_access_key = fixture-secret
aws_session_token = fixture-session
`), 0o600))
	t.Setenv("AWS_CONFIG_FILE", configPath)
	t.Setenv("AWS_SHARED_CREDENTIALS_FILE", filepath.Join(t.TempDir(), "empty-credentials"))
	t.Setenv("AWS_PROFILE", "selected")
	t.Setenv("AWS_REGION", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("AWS_SESSION_TOKEN", "")

	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	_, err = state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.NoError(t, err)
	_, err = state.LoadEKSOwnershipState(name, "us-west-2")
	require.ErrorIs(t, err, state.ErrEKSOwnershipStateNotFound)
	assert.Contains(t, readStandaloneEKSCalls(t, marker),
		"get cluster --name "+name+" --output json --region ap-southeast-2")
}

// TestEKSRecoveryDoesNotBorrowAnotherClustersAWSOptions keeps unrelated project credentials out of recovery.
func TestEKSRecoveryDoesNotBorrowAnotherClustersAWSOptions(t *testing.T) {
	const name = "eks-recovery-explicit-target"

	marker, eksctlPath := setupStandaloneEKSLifecycleFixture(t, name)
	// Aliases belonging to the other project are unrelated environment here.
	// Keep the fixture's assertions on the actual canonical AWS credentials.
	fixture := slices.DeleteFunc(
		strings.Split(standaloneEKSEksctlFixture, "\n"),
		func(line string) bool { return strings.HasPrefix(line, `[ -z "${KSAIL_`) },
	)
	writeExecutableFixture(t, eksctlPath, strings.Join(fixture, "\n"))

	require.NoError(t, state.DeleteClusterState(name))
	require.NoError(t, os.WriteFile("eks.yaml", []byte(standaloneEKSEksConfigFixture), 0o600))
	t.Setenv("KSAIL_REGION", "us-west-2")
	t.Setenv("KSAIL_ACCESS", "other-cluster-access")
	t.Setenv("KSAIL_SECRET", "other-cluster-secret")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "ap-southeast-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "fixture-session")
	writeStandaloneEKSKubeconfigContexts(t, name, []string{
		"operator@" + name + ".us-west-2.eksctl.io",
	})

	kubeconfigPath, err := filepath.Abs("kubeconfig")
	require.NoError(t, err)
	t.Setenv("KUBECONFIG", kubeconfigPath)

	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	ownership, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.NoError(t, err)
	assert.Equal(t, "AWS_ACCESS_KEY_ID", ownership.AWSOptions.AccessKeyIDEnvVar)
	assert.Equal(t, "AWS_REGION", ownership.AWSOptions.RegionEnvVar)
	assert.Contains(t, readStandaloneEKSCalls(t, marker),
		"get cluster --name "+name+" --output json --region ap-southeast-2")
	_, err = state.LoadEKSOwnershipState(name, "us-west-2")
	require.ErrorIs(t, err, state.ErrEKSOwnershipStateNotFound)
}

// A named but unrelated project may define its own EKS region in eks.yaml while its custom
// region variable is unset. Explicit recovery must select the target's canonical AWS_REGION
// before standalone target validation inspects the borrowed config.
func TestEKSRecoveryDiscardsNamedUnrelatedConfigBeforeValidation(t *testing.T) {
	const name = "eks-recovery-other-project-region"

	marker, eksctlPath := setupStandaloneEKSLifecycleFixture(t, name)
	fixture := slices.DeleteFunc(
		strings.Split(standaloneEKSEksctlFixture, "\n"),
		func(line string) bool { return strings.HasPrefix(line, `[ -z "${KSAIL_`) },
	)
	writeExecutableFixture(t, eksctlPath, strings.Join(fixture, "\n"))
	require.NoError(t, state.DeleteClusterState(name))
	require.NoError(t, os.WriteFile("eks.yaml", []byte(standaloneEKSEksConfigFixture), 0o600))

	t.Setenv("KSAIL_REGION", "")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "ap-southeast-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "fixture-session")

	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	_, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.NoError(t, err)
	assert.Contains(t, readStandaloneEKSCalls(t, marker),
		"get cluster --name "+name+" --output json --region ap-southeast-2")
}

// TestEKSRecoveryNamelessConfigUsesExplicitAWSSelection ensures a loaded project with no EKS
// identity cannot lend its credential aliases to an explicitly named recovery target.
func TestEKSRecoveryNamelessConfigUsesExplicitAWSSelection(t *testing.T) {
	const name = "eks-recovery-nameless-config"

	marker, eksctlPath := setupStandaloneEKSLifecycleFixture(t, name)
	fixture := slices.DeleteFunc(
		strings.Split(standaloneEKSEksctlFixture, "\n"),
		func(line string) bool { return strings.HasPrefix(line, `[ -z "${KSAIL_`) },
	)
	writeExecutableFixture(t, eksctlPath, strings.Join(fixture, "\n"))
	require.NoError(t, state.DeleteClusterState(name))
	require.NoError(t, os.Remove("eks.yaml"))

	nameless := strings.Replace(
		standaloneEKSClusterFixture,
		"name: config-file-name",
		`name: ""`,
		1,
	)
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(nameless), 0o600))

	t.Setenv("KSAIL_REGION", "us-west-2")
	t.Setenv("KSAIL_ACCESS", "other-cluster-access")
	t.Setenv("KSAIL_SECRET", "other-cluster-secret")
	t.Setenv("AWS_PROFILE", "")
	t.Setenv("AWS_REGION", "ap-southeast-2")
	t.Setenv("AWS_ACCESS_KEY_ID", "fixture-access")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "fixture-secret")
	t.Setenv("AWS_SESSION_TOKEN", "fixture-session")

	require.NoError(t, recoveryEKSCommand(t, name, true).Execute())
	ownership, err := state.LoadEKSOwnershipState(name, "ap-southeast-2")
	require.NoError(t, err)
	assert.Equal(t, "AWS_ACCESS_KEY_ID", ownership.AWSOptions.AccessKeyIDEnvVar)
	assert.Equal(t, "AWS_REGION", ownership.AWSOptions.RegionEnvVar)
	assert.Contains(t, readStandaloneEKSCalls(t, marker),
		"get cluster --name "+name+" --output json --region ap-southeast-2")
}

//nolint:paralleltest // mutates process environment, working directory, and shared hooks.
func TestRebindEKSOwnershipPrintsIdentityBeforeConfirmation(t *testing.T) {
	clusterName := "eks-rebind-review-6202"
	setupStandaloneEKSLifecycleFixture(t, clusterName)
	require.NoError(t, state.DeleteClusterState(clusterName))

	cmd := cluster.NewRebindEKSOwnershipCmd()
	cmd.Flags().Bool(flags.ExperimentalFlagName, true, "")
	cmd.SetArgs([]string{"--name", clusterName, "--provider", "AWS"})
	cmd.SetContext(t.Context())

	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)

	err := cmd.Execute()
	require.ErrorContains(t, err, "--yes")
	assert.Contains(t, output.String(), "123456789012")
	assert.Contains(
		t,
		output.String(),
		"arn:aws:eks:ap-southeast-2:123456789012:cluster/"+clusterName,
	)
	assert.Contains(t, output.String(), immutableIdentityTime().Format("2006-01-02T15:04:05Z07:00"))

	_, loadErr := state.LoadEKSOwnershipState(clusterName, "ap-southeast-2")
	require.ErrorIs(t, loadErr, state.ErrEKSOwnershipStateNotFound)
}

//nolint:paralleltest // mutates process environment, working directory, and shared hooks.
func TestRebindEKSOwnershipPersistsOnlyAfterExplicitConfirmation(t *testing.T) {
	clusterName := "eks-rebind-confirmed-6202"
	markerPath, _ := setupStandaloneEKSLifecycleFixture(t, clusterName)
	require.NoError(t, state.DeleteClusterState(clusterName))
	require.NoError(t, state.SaveEKSNodegroupState(
		clusterName,
		"ap-southeast-2",
		&state.EKSNodegroupState{
			Version:     state.EKSNodegroupStateVersion,
			ClusterName: clusterName,
			Region:      "ap-southeast-2",
			Nodegroups: []state.EKSNodegroupCapacity{{
				Name:            "workers",
				DesiredCapacity: 3,
				MinSize:         1,
				MaxSize:         5,
			}},
		},
	))

	cmd := cluster.NewRebindEKSOwnershipCmd()
	cmd.Flags().Bool(flags.ExperimentalFlagName, true, "")
	cmd.SetArgs([]string{"--name", clusterName, "--provider", "AWS", "--yes"})
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)

	require.NoError(t, cmd.Execute())

	ownership, err := state.LoadEKSOwnershipState(clusterName, "ap-southeast-2")
	require.NoError(t, err)
	assert.Equal(t, "123456789012", ownership.AccountID)
	assert.Equal(t, immutableIdentityTime(), ownership.CreatedAt)
	assert.Equal(t, v1alpha1.OptionsAWS{
		ProfileEnvVar:         "KSAIL_PROFILE",
		RegionEnvVar:          "KSAIL_REGION",
		AccessKeyIDEnvVar:     "KSAIL_ACCESS",
		SecretAccessKeyEnvVar: "KSAIL_SECRET",
		SessionTokenEnvVar:    "KSAIL_SESSION",
	}, ownership.AWSOptions)

	_, err = state.LoadEKSNodegroupState(clusterName, "ap-southeast-2")
	require.ErrorIs(t, err, state.ErrEKSNodegroupStateNotFound)

	for _, call := range readStandaloneEKSCalls(t, markerPath) {
		assert.NotContains(t, call, "delete cluster")
		assert.NotContains(t, call, "scale nodegroup")
	}
}
