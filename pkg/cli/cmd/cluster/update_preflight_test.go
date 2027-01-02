package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var errFixtureUpdateRefused = errors.New("fixture refuses the update")

// writeReachableUpdateKubeconfig serves discovery for the ordinary update path.
func writeReachableUpdateKubeconfig(t *testing.T, dir, kubeContext, version string) {
	t.Helper()

	mux := http.NewServeMux()
	mux.HandleFunc("GET /version", func(writer http.ResponseWriter, _ *http.Request) {
		writer.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(writer).Encode(map[string]string{"gitVersion": version}))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)

	writeFile(t, dir, "kubeconfig",
		"apiVersion: v1\nkind: Config\ncurrent-context: "+kubeContext+"\nclusters:\n"+
			"- cluster:\n    server: "+server.URL+"\n  name: test\n"+
			"contexts:\n- context:\n    cluster: test\n    user: test\n  name: "+kubeContext+"\n"+
			"users:\n- name: test\n  user:\n    token: fake\n")
}

// waitingTalosConfig is a Talos cluster whose nodes can take a newer Kubernetes in place.
func waitingTalosConfig(t *testing.T) func(dir string) {
	t.Helper()

	return func(dir string) {
		writeFile(t, dir, "ksail.yaml", configHead+"metadata:\n  name: test\nspec:\n  cluster:\n"+
			"    distribution: Talos\n    kubernetesVersion: v1.35.0\n    metricsServer: Disabled\n"+
			"    localRegistry:\n      enabled: false\n    connection:\n      kubeconfig: ./kubeconfig\n")
		writeReachableUpdateKubeconfig(t, dir, "admin@test", "v1.34.0")
	}
}

// waitingUpgraderFake runs an older Kubernetes than waitingTalosConfig asks for.
func waitingUpgraderFake(diff *clusterupdate.UpdateResult) *updatableUpgraderFake {
	provisioner := pinnedUpgraderFake()
	provisioner.distributionPin = provisioner.current.DistributionVersion
	provisioner.diff = diff
	provisioner.running = &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionTalos,
		Provider:     v1alpha1.ProviderDocker,
	}

	return provisioner
}

func rollingChange() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.RollingRecreate = countChange("hetzner.workerServerType", "a", "b").InPlaceChanges

	return diff
}

func recreateChange() *clusterupdate.UpdateResult {
	diff := clusterupdate.NewEmptyUpdateResult()
	diff.RecreateRequired = countChange("talos.network", "a", "b").InPlaceChanges

	return diff
}

// An earlier update left servers to replace, and this one recreates the cluster. It must not replace
// servers of the cluster that it deletes.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestARecreationSkipsTheDistributionImage(t *testing.T) {
	t.Cleanup(cluster.SetDockerClientInvokerForTests(kernelInvoker(t, "6.15.0")))

	provisioner := waitingUpgraderFake(recreateChange())
	provisioner.imageChanged = true
	provisioner.pendingServers = true
	// Stops the recreation right before it deletes the cluster.
	provisioner.createErr = errFixtureUpdateRefused

	_, _, err := executeUpdateCommandIn(t, provisioner, waitingTalosConfig(t), "--yes")
	require.ErrorIs(t, err, errFixtureUpdateRefused)
	assert.Equal(t, []string{"Kubernetes v1.35.0"}, provisioner.upgrades)
	assert.Empty(t, provisioner.allowed)
}

// Everything that can refuse an update refuses it before the version upgrade (#9132).
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestARefusedUpdateUpgradesNothing(t *testing.T) {
	for name, test := range map[string]struct {
		diff     *clusterupdate.UpdateResult
		checkErr error
		answer   string
		kernel   string
		refusal  error
	}{
		"recreation without a terminal": {
			diff: recreateChange(), kernel: "6.15.0", refusal: cluster.ErrRecreateConsentRequired,
		},
		"recreation, declined": {diff: recreateChange(), kernel: "6.15.0", answer: "no\n"},
		"recreation that Docker cannot run": {
			diff: recreateChange(), kernel: "6.8.0", refusal: talosprovisioner.ErrDockerHostKernelTooOld,
		},
		"rolling replacement, declined": {diff: rollingChange(), answer: "no\n"},
		"disk wipe without --force-drain": {
			diff: wipeDiff(), refusal: clusterupdate.ErrWipeRequired,
		},
		"the provisioner refuses": {
			diff: countChange("workers", "1", "3"), checkErr: errFixtureUpdateRefused,
			refusal: errFixtureUpdateRefused,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return test.answer != "" }))
			t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader(test.answer)))
			t.Cleanup(cluster.SetDockerClientInvokerForTests(kernelInvoker(t, test.kernel)))

			provisioner := waitingUpgraderFake(test.diff)
			provisioner.checkErr = test.checkErr

			_, _, err := executeUpdateCommandIn(t, provisioner, waitingTalosConfig(t))
			require.ErrorIs(t, err, test.refusal)
			assert.Empty(t, provisioner.upgrades)
			assert.Zero(t, provisioner.updates)
		})
	}
}

// A Kubernetes version that cannot be reached is refused before the distribution is upgraded.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAnUnreachableKubernetesVersionUpgradesNoNode(t *testing.T) {
	for name, pathErr := range map[string]error{"unreachable": errFixtureUpdateRefused, "reachable": nil} {
		t.Run(name, func(t *testing.T) {
			// An update that wrongly wants to recreate the cluster fails on this Docker host.
			t.Cleanup(cluster.SetDockerClientInvokerForTests(kernelInvoker(t, "6.8.0")))

			provisioner := waitingUpgraderFake(nil)
			provisioner.distributionPin = "v1.13.0"
			provisioner.inPlace = true
			provisioner.pathErr = pathErr

			_, _, err := executeUpdateCommandIn(t, provisioner, waitingTalosConfig(t))
			require.ErrorIs(t, err, pathErr)

			if pathErr != nil {
				assert.Empty(t, provisioner.upgrades)
			} else {
				assert.Equal(t, []string{"distribution v1.13.0"}, provisioner.upgrades)
			}
		})
	}
}

// One answer covers the upgrade and the changes after it. The reader holds only one.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAConfirmedUpdateAsksOnce(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))
	t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader("yes\n")))

	provisioner := waitingUpgraderFake(rollingChange())

	stdout, _, err := executeUpdateCommandIn(t, provisioner, waitingTalosConfig(t))
	require.NoError(t, err)
	assert.Equal(t, []string{"Kubernetes v1.35.0"}, provisioner.upgrades)
	assert.Equal(t, 1, provisioner.updates)
	assert.Equal(t, 1, strings.Count(stdout, "Type \"yes\""))
	assert.Equal(t, 1, strings.Count(stdout, "Change summary"))
	assert.Less(t, strings.Index(stdout, "Change summary"), strings.Index(stdout, "Type \"yes\""))
	require.Len(t, provisioner.checks, 1)
	assert.True(t, provisioner.checks[0].AllowRollingRecreate, "the answer allows it")
	assert.False(t, provisioner.checks[0].Force, "the answer allows no partition wipe")
	require.NotNil(t, provisioner.checks[0].Planned)
	assert.Equal(t, rollingChange().RollingRecreate, provisioner.checks[0].Planned.RollingRecreate)
}

// An answer from before the upgrade covers a disk wipe only when the wipe was in the question.
func TestAnEarlierAnswerCoversOnlyAWipeThatItNamed(t *testing.T) {
	t.Parallel()

	assert.True(t, cluster.ExportAgreementCovers(wipeDiff(), wipeDiff()))
	assert.False(t, cluster.ExportAgreementCovers(rollingChange(), wipeDiff()))
}

// A change that shows up only after the upgrade still needs its own answer.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAChangeThatTheUpgradeRevealsIsAskedAbout(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return false }))

	provisioner := &revealingUpgraderFake{
		updatableUpgraderFake: *waitingUpgraderFake(countChange("workers", "1", "3")),
		revealed:              countChange("workers", "3", "1"),
	}

	cmd := &cobra.Command{Use: "update"}
	cmd.SetContext(t.Context())
	cmd.SetOut(io.Discard)
	cmd.SetErr(io.Discard)
	cmd.Flags().String("output", "text", "")

	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	cfg.Spec.Cluster.Provider = v1alpha1.ProviderDocker
	cfg.Spec.Cluster.KubernetesVersion = "v1.35.0"

	err := cluster.ExportRunVerifiedUpdate(cmd, cfg, provisioner, false)
	require.ErrorIs(t, err, cluster.ErrNodeRemovalConsentRequired)
	assert.Len(t, provisioner.upgrades, 1)
	assert.Zero(t, provisioner.updates)
}

//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestAnEarlyQuestionLeavesOneJSONDocument(t *testing.T) {
	t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))
	t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader("yes\n")))

	provisioner := waitingUpgraderFake(rollingChange())

	stdout, _, err := executeUpdateCommandIn(
		t, provisioner, waitingTalosConfig(t), "--output", "json",
	)
	require.NoError(t, err)

	var document map[string]any

	require.NoError(t, json.Unmarshal([]byte(stdout), &document), stdout)
	assert.Equal(t, true, document["requiresConfirmation"])
}

// revealingUpgraderFake reports other changes once it has upgraded.
type revealingUpgraderFake struct {
	updatableUpgraderFake

	revealed *clusterupdate.UpdateResult
}

func (f *revealingUpgraderFake) UpgradeKubernetes(
	ctx context.Context, name, from, target string,
) error {
	f.diff = f.revealed

	return f.updatableUpgraderFake.UpgradeKubernetes(ctx, name, from, target)
}
