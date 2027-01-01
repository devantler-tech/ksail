package cluster_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var (
	errFixtureUpdateRefused = errors.New("fixture refuses the update")
	errFixtureCreateReached = errors.New("fixture reached replacement creation")
)

// waitingTalosConfig is a Talos cluster whose nodes can take a newer Kubernetes in place.
func waitingTalosConfig(t *testing.T) func(dir string) {
	t.Helper()

	return talosUpdateConfig(t, "    kubernetesVersion: v1.35.0\n")
}

func talosUpdateConfig(t *testing.T, clusterFields string) func(dir string) {
	t.Helper()

	return func(dir string) {
		writeFile(t, dir, "ksail.yaml", configHead+"metadata:\n  name: test\nspec:\n  cluster:\n"+
			"    distribution: Talos\n"+clusterFields+"    metricsServer: Disabled\n"+
			"    localRegistry:\n      enabled: false\n    connection:\n      kubeconfig: ./kubeconfig\n")
		writeFile(t, dir, "kubeconfig",
			"apiVersion: v1\nkind: Config\ncurrent-context: admin@test\nclusters:\n"+
				"- cluster:\n    server: https://127.0.0.1:6443\n  name: test\n"+
				"contexts:\n- context:\n    cluster: test\n    user: test\n  name: admin@test\n"+
				"users:\n- name: test\n  user:\n    token: fake\n")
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

// Everything that can refuse an update refuses it before the version upgrade (#9132).
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestARefusedUpdateUpgradesNothing(t *testing.T) {
	recreate := func() *clusterupdate.UpdateResult {
		diff := clusterupdate.NewEmptyUpdateResult()
		diff.RecreateRequired = countChange("talos.network", "a", "b").InPlaceChanges

		return diff
	}

	for name, test := range map[string]struct {
		diff     *clusterupdate.UpdateResult
		checkErr error
		answer   string
		kernel   string
		refusal  error
	}{
		"recreation without a terminal": {
			diff: recreate(), kernel: "6.15.0", refusal: cluster.ErrRecreateConsentRequired,
		},
		"recreation, declined": {diff: recreate(), kernel: "6.15.0", answer: "no\n"},
		"recreation that Docker cannot run": {
			diff: recreate(), kernel: "6.8.0", refusal: talosprovisioner.ErrDockerHostKernelTooOld,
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

// TestConfirmedConfigRecreationUsesResolvedVersions proves a combined Talos
// update reaches replacement creation without upgrading the old nodes.
func TestConfirmedConfigRecreationUsesResolvedVersions(t *testing.T) {
	const talosTarget, kubernetesTarget = "v1.14.6", "v1.37.1"

	for name, pinned := range map[string]bool{"pinned": true, "from registries": false} {
		t.Run(name, func(t *testing.T) {
			t.Setenv("HOME", t.TempDir())
			t.Cleanup(confirm.SetTTYCheckerForTests(func() bool { return true }))
			t.Cleanup(confirm.SetStdinReaderForTests(strings.NewReader("yes\n")))

			capture := newRecreationVersionCapture(t, talosTarget, kubernetesTarget)
			upgrader := capture.updatableUpgraderFake

			clusterFields := "    provider: Hetzner\n"

			if pinned {
				upgrader.distributionPin = talosTarget
				clusterFields += "    kubernetesVersion: " + kubernetesTarget + "\n"
			} else {
				upgrader.distributionImage = localRegistry(
					t, upgrader.current.DistributionVersion, talosTarget,
				)
				upgrader.kubernetesImage = localRegistry(
					t, upgrader.current.KubernetesVersion, kubernetesTarget,
				)
			}

			stdout, stderr, err := executeUpdateCommandIn(
				t,
				upgrader,
				talosUpdateConfig(t, clusterFields),
			)
			require.ErrorIs(
				t,
				err,
				errFixtureCreateReached,
				"stdout:\n%s\nstderr:\n%s",
				stdout,
				stderr,
			)
			assert.Empty(
				t,
				upgrader.upgrades,
				"recreation must not upgrade either version on the old nodes",
			)
			assert.Zero(t, upgrader.updates, "recreation must not apply config on the old nodes")
			assert.Equal(t, []string{"delete test", "create test"}, capture.operations)
			assert.Equal(t, 1, strings.Count(stdout, "Type \"yes\""))
			assert.Equal(t, strings.TrimPrefix(talosTarget, "v"),
				strings.TrimPrefix(capture.createdVersions.DistributionVersion, "v"))
			assert.Equal(t, strings.TrimPrefix(kubernetesTarget, "v"),
				strings.TrimPrefix(capture.createdVersions.KubernetesVersion, "v"))
		})
	}
}

func newRecreationVersionCapture(
	t *testing.T,
	talosTarget, kubernetesTarget string,
) *recreationVersionCapture {
	t.Helper()

	upgrader := talosUpgrader("")
	upgrader.current.AutoscalerDistributionVersion = "v1.13.9"
	upgrader.inPlace = true
	upgrader.running = &v1alpha1.ClusterSpec{
		Distribution:  v1alpha1.DistributionTalos,
		Provider:      v1alpha1.ProviderHetzner,
		ControlPlanes: 1,
	}
	upgrader.diff = clusterupdate.NewEmptyUpdateResult()
	upgrader.diff.RecreateRequired = []clusterupdate.Change{{
		Field: "talos.network", OldValue: "a", NewValue: "b",
		Category: clusterupdate.ChangeCategoryRecreateRequired,
	}}

	limiter := talosprovisioner.NewProvisioner(nil, nil)
	current := upgrader.current
	require.True(t, limiter.SupportsKubernetesVersion(
		current.AutoscalerDistributionVersion, current.KubernetesVersion,
	), "the old workers must support running Kubernetes")
	require.False(t, limiter.SupportsKubernetesVersion(
		current.AutoscalerDistributionVersion, kubernetesTarget,
	), "the old workers must block the new Kubernetes version during an in-place update")
	require.True(t, limiter.SupportsKubernetesVersion(talosTarget, kubernetesTarget),
		"the replacement Talos must support the new Kubernetes version")

	capture := &recreationVersionCapture{
		updatableUpgraderFake:    upgrader,
		KubernetesVersionLimiter: limiter,
	}
	upgrader.onTargetCheck = func() {
		t.Cleanup(cluster.SetProvisionerFactoryForTests(recreationVersionFactory{capture}))
	}

	return capture
}

type recreationVersionCapture struct {
	*updatableUpgraderFake
	clusterupdate.KubernetesVersionLimiter

	operations      []string
	createdVersions clusterupdate.VersionInfo
}

func (c *recreationVersionCapture) Delete(_ context.Context, name string) error {
	c.operations = append(c.operations, "delete "+name)

	return nil
}

type recreationVersionProvisioner struct {
	*recreationVersionCapture

	target clusterupdate.VersionInfo
}

func (p *recreationVersionProvisioner) Create(_ context.Context, name string) error {
	p.operations = append(p.operations, "create "+name)
	p.createdVersions = p.target

	// The regression ends at the creation boundary, before post-create setup.
	return errFixtureCreateReached
}

type recreationVersionFactory struct{ capture *recreationVersionCapture }

func (f recreationVersionFactory) Create(
	_ context.Context, cfg *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return &recreationVersionProvisioner{
		recreationVersionCapture: f.capture,
		target: clusterupdate.VersionInfo{
			DistributionVersion: cfg.Spec.Cluster.Talos.Version,
			KubernetesVersion:   cfg.Spec.Cluster.KubernetesVersion,
		},
	}, nil, nil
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
