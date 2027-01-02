package cluster_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// updatableUpgraderFake adds the Updater surface to versionUpgraderFake, so the
// whole `cluster update` command can run against it without a real cluster.
type updatableUpgraderFake struct {
	versionUpgraderFake

	// diff is the provisioner-level diff DiffConfig reports; nil reports none.
	diff *clusterupdate.UpdateResult
	// updates counts the calls of Update.
	updates int
	// reads counts the calls of GetCurrentConfig.
	reads int
	// readTargets records the cluster names passed to GetCurrentConfig.
	readTargets []string
	// imageChanged reports a new distribution image at an unchanged version.
	imageChanged bool
	// onTargetCheck runs after the command loaded the configuration, and before it asks anything.
	onTargetCheck func()
	// skipReason is why distribution upgrades are skipped.
	skipReason error
	// running is the live configuration; nil reports the one that writeTestConfigFiles declares.
	running *v1alpha1.ClusterSpec
	// checkErr is why CheckUpdate refuses, and checks holds the options of its calls.
	checkErr error
	checks   []clusterupdate.UpdateOptions
	// inPlace upgrades the distribution on the running nodes, and pathErr is why Kubernetes cannot
	// be upgraded to its pinned version.
	inPlace bool
	pathErr error
}

func (f *updatableUpgraderFake) UpgradesDistributionInPlace() bool { return f.inPlace }

func (f *updatableUpgraderFake) CheckKubernetesPath(string, string) error { return f.pathErr }

func (f *updatableUpgraderFake) CheckDistributionUpgrade(context.Context, string) error {
	return f.skipReason
}

func (f *updatableUpgraderFake) CheckUpdate(
	_ context.Context, _ string, _, _ *v1alpha1.ClusterSpec, opts clusterupdate.UpdateOptions,
) error {
	f.checks = append(f.checks, opts)

	return f.checkErr
}

func (*updatableUpgraderFake) CheckKubernetesUpgrade(context.Context, string) error { return nil }

func (f *updatableUpgraderFake) DistributionImageChanged(context.Context, string) (bool, error) {
	return f.imageChanged, nil
}

func (f *updatableUpgraderFake) Update(
	context.Context, string, *v1alpha1.ClusterSpec, *v1alpha1.ClusterSpec,
	clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	f.updates++

	result := clusterupdate.NewEmptyUpdateResult()

	if f.diff != nil {
		result.AppliedChanges = append(result.AppliedChanges, f.diff.InPlaceChanges...)
	}

	return result, nil
}

func (f *updatableUpgraderFake) DiffConfig(
	context.Context, string, *v1alpha1.ClusterSpec, *v1alpha1.ClusterSpec,
) (*clusterupdate.UpdateResult, error) {
	if f.diff != nil {
		return f.diff, nil
	}

	return clusterupdate.NewEmptyUpdateResult(), nil
}

func (f *updatableUpgraderFake) GetCurrentConfig(
	_ context.Context, name string,
) (*v1alpha1.ClusterSpec, *v1alpha1.ProviderSpec, error) {
	f.reads++
	f.readTargets = append(f.readTargets, name)

	if f.running != nil {
		return f.running, nil, nil
	}

	// Match the distribution and provider writeTestConfigFiles declares, so the
	// spec diff reports no recreation and only the fake's own diff remains.
	return &v1alpha1.ClusterSpec{
		Distribution: v1alpha1.DistributionVanilla,
		Provider:     v1alpha1.ProviderDocker,
	}, nil, nil
}

type updatableUpgraderFactory struct{ provisioner *updatableUpgraderFake }

func (f updatableUpgraderFactory) Create(
	context.Context, *v1alpha1.Cluster,
) (clusterprovisioner.Provisioner, any, error) {
	return f.provisioner, nil, nil
}

// redirectProcessOutput points the process's stdout and stderr at files for the
// rest of the test and returns their paths. The update command is then built
// and run without SetOut/SetErr, so every writer resolves to the same streams a
// user's shell would see — including writers captured when the command is
// constructed, which a per-command buffer cannot observe.
func redirectProcessOutput(t *testing.T) (string, string) {
	t.Helper()

	dir := t.TempDir()
	stdoutPath := filepath.Join(dir, "stdout")
	stderrPath := filepath.Join(dir, "stderr")

	stdoutFile, err := os.Create(stdoutPath) //nolint:gosec // path is under t.TempDir
	require.NoError(t, err)

	stderrFile, err := os.Create(stderrPath) //nolint:gosec // path is under t.TempDir
	require.NoError(t, err)

	origStdout, origStderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = stdoutFile, stderrFile

	t.Cleanup(func() {
		os.Stdout, os.Stderr = origStdout, origStderr

		_ = stdoutFile.Close()
		_ = stderrFile.Close()
	})

	return stdoutPath, stderrPath
}

// runUpdateCommand executes the real `ksail cluster update` command — flag
// parsing, config loading, the managed-target guard, provisioner verification,
// version reconciliation, the diff, and the dry-run report — against an
// in-place upgrader fake whose distribution version is pinned one release ahead,
// and returns what reached stdout and stderr.
func runUpdateCommand(t *testing.T, args ...string) (string, string) {
	t.Helper()

	return runUpdateCommandWith(t, pinnedUpgraderFake(), args...)
}

// runUpdateCommandWith runs the real `ksail cluster update` command against
// the given provisioner fake and returns what reached stdout and stderr.
func runUpdateCommandWith(
	t *testing.T,
	provisioner *updatableUpgraderFake,
	args ...string,
) (string, string) {
	t.Helper()

	stdout, stderr, err := executeUpdateCommand(t, provisioner, args...)
	require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)

	return stdout, stderr
}

// executeUpdateCommand is runUpdateCommandWith for a command that may fail.
func executeUpdateCommand(
	t *testing.T,
	provisioner *updatableUpgraderFake,
	args ...string,
) (string, string, error) {
	t.Helper()

	return executeUpdateCommandIn(t, provisioner, func(string) {}, args...)
}

// executeUpdateCommandIn lets a test change the config files before the command runs.
func executeUpdateCommandIn(
	t *testing.T,
	provisioner *updatableUpgraderFake,
	configure func(dir string),
	args ...string,
) (string, string, error) {
	t.Helper()

	workingDir := t.TempDir()
	t.Chdir(workingDir)
	writeTestConfigFiles(t, workingDir)
	configure(workingDir)

	useFakeIdentityMarker(t)
	t.Cleanup(cluster.SetProvisionerFactoryForTests(updatableUpgraderFactory{provisioner}))
	t.Cleanup(cluster.ExportSetUpdateUnmanagedGuard(
		func(context.Context, *lifecycle.ResolvedClusterInfo) error {
			if provisioner.onTargetCheck != nil {
				provisioner.onTargetCheck()
			}

			return nil
		},
	))

	stdoutPath, stderrPath := redirectProcessOutput(t)

	cmd := cluster.NewUpdateCmd()
	cmd.SetContext(t.Context())
	cmd.SetArgs(args)

	execErr := cmd.Execute()

	stdout, err := os.ReadFile(stdoutPath) //nolint:gosec // path is under t.TempDir
	require.NoError(t, err)

	stderr, err := os.ReadFile(stderrPath) //nolint:gosec // path is under t.TempDir
	require.NoError(t, err)

	return string(stdout), string(stderr), execErr
}

// `ksail cluster update --dry-run --output json` is the preview the docs pipe
// into jq: the whole command must leave exactly one JSON document on stdout,
// with config loading and version reconciliation reported on stderr.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandDryRunJSONLeavesOneDocumentOnStdout(t *testing.T) {
	stdout, stderr := runUpdateCommand(t, "--dry-run", "--output", "json")

	var decoded map[string]any

	require.NoError(t, json.Unmarshal([]byte(stdout), &decoded),
		"stdout must be exactly one JSON document: %q", stdout)
	assert.Contains(t, decoded, "totalChanges")
	assert.Contains(t, stderr, "config loaded")
	assert.Contains(t, stderr, "Would upgrade distribution to pinned version v1.13.0")
}

func TestUpdateCommandDryRunEnvironmentTarget(t *testing.T) {
	const (
		configuredName = "preview-configured"
		overrideName   = "preview-override"
	)

	clearTargetSettings(t)
	t.Setenv("KSAIL_SPEC_CLUSTER_CONNECTION_KUBECONFIG", "")
	t.Setenv("KSAIL_SPEC_CONNECTION_KUBECONFIG", "")

	preview := func(scenario, envName, wantTarget string, args ...string) map[string]any {
		t.Helper()

		var result map[string]any

		t.Run(scenario, func(t *testing.T) {
			t.Setenv("KSAIL_NAME", envName)

			provisioner := pinnedUpgraderFake()

			stdout, stderr, err := executeUpdateCommandIn(t, provisioner, func(dir string) {
				writeUpdatePreviewTargetConfig(t, dir, configuredName, overrideName)
			}, append([]string{"--dry-run", "--output", "json"}, args...)...)
			require.NoError(t, err, "stdout:\n%s\nstderr:\n%s", stdout, stderr)
			require.NotEmpty(t, provisioner.readTargets, "the preview must read its target")

			for _, target := range provisioner.readTargets {
				assert.Equal(t, wantTarget, target)
			}

			assert.Zero(t, provisioner.updates)
			assert.Empty(t, provisioner.upgrades)
			result = decodeOneDocument(t, stdout)
		})

		return result
	}

	preview("configured target", "", configuredName)
	flagPreview := preview("name flag", "", overrideName, "--name", overrideName)
	envPreview := preview("environment name", overrideName, overrideName)
	assert.Equal(t, flagPreview, envPreview, "KSAIL_NAME and --name must produce the same preview")
	assert.Equal(
		t,
		flagPreview,
		preview("flag takes precedence", configuredName, overrideName, "--name", overrideName),
	)
}

func writeUpdatePreviewTargetConfig(t *testing.T, dir, configuredName, overrideName string) {
	t.Helper()

	writeFile(
		t,
		dir,
		"ksail.yaml",
		configHead+"metadata:\n  name: "+configuredName+"\n"+`spec:
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
    metricsServer: Disabled
    localRegistry:
      enabled: false
    connection:
      kubeconfig: ./kubeconfig
`,
	)

	// Declare both contexts without an API server so only the fake can read cluster state.
	writeFile(t, dir, "kubeconfig", "apiVersion: v1\nkind: Config\ncontexts:\n"+
		"- name: kind-"+configuredName+"\n  context: {cluster: offline}\n"+
		"- name: kind-"+overrideName+"\n  context: {cluster: offline}\n")
}

// The counterpart: in text mode the same run keeps reporting on stdout.
//
//nolint:paralleltest // uses t.Chdir and replaces the process's stdout/stderr.
func TestUpdateCommandDryRunTextReportsOnStdout(t *testing.T) {
	stdout, stderr := runUpdateCommand(t, "--dry-run")

	assert.Contains(t, stdout, "config loaded")
	assert.Contains(t, stdout, "Would upgrade distribution to pinned version v1.13.0")
	assert.NotContains(t, stderr, "Would upgrade distribution")
}
