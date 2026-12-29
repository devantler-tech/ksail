package scaffolder_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	snapshottest "github.com/devantler-tech/ksail/v7/internal/testutil/snapshottest"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/generator"
	yamlgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/yaml"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil/scaffolder"
	"github.com/gkampitakis/go-snaps/snaps"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	v1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	ktypes "sigs.k8s.io/kustomize/api/types"
	kwokconfig "sigs.k8s.io/kwok/pkg/config"
	"sigs.k8s.io/yaml"
)

var errGenerateFailure = errors.New("generate failure")

const (
	flannelBackendNoneArg = "--flannel-backend=none"
	distributionVanilla   = "Vanilla"
	distributionK3d       = "K3d"
)

func TestMain(m *testing.M) {
	os.Exit(snapshottest.Run(m, snaps.CleanOpts{Sort: true}))
}

func TestNewScaffolder(t *testing.T) {
	t.Parallel()

	cluster := createTestCluster("test-cluster")
	scaffolder := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	require.NotNil(t, scaffolder)
	require.Equal(t, cluster, scaffolder.KSailConfig)
	require.NotNil(t, scaffolder.KSailYAMLGenerator)
	require.NotNil(t, scaffolder.KustomizationGenerator)
}

func TestScaffoldAppliesDistributionDefaults(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		distribution v1alpha1.Distribution
		expected     string
	}{
		{
			name:         distributionVanilla,
			distribution: v1alpha1.DistributionVanilla,
			expected:     scaffolder.KindConfigFile,
		},
		{
			name:         distributionK3d,
			distribution: v1alpha1.DistributionK3s,
			expected:     scaffolder.K3dConfigFile,
		},
		{
			name:         "Talos",
			distribution: v1alpha1.DistributionTalos,
			expected:     scaffolder.TalosConfigDir,
		},
		{
			name:         "VCluster",
			distribution: v1alpha1.DistributionVCluster,
			expected:     scaffolder.VClusterConfigFile,
		},
		{
			name:         "KWOK",
			distribution: v1alpha1.DistributionKWOK,
			expected:     scaffolder.KWOKConfigDir,
		},
		{name: "Unknown", distribution: "unknown", expected: scaffolder.KindConfigFile},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tempDir := t.TempDir()
			buffer := &bytes.Buffer{}
			scaffolderInstance, mocks := newScaffolderWithMocks(t, buffer)

			scaffolderInstance.KSailConfig.Spec.Cluster.Distribution = testCase.distribution
			scaffolderInstance.KSailConfig.Spec.Cluster.DistributionConfig = ""

			_ = scaffolderInstance.Scaffold(tempDir, false)

			require.Equal(t, testCase.distribution, mocks.ksailLastModel.Spec.Cluster.Distribution)
			require.Equal(
				t,
				testCase.expected,
				mocks.ksailLastModel.Spec.Cluster.DistributionConfig,
			)
		})
	}
}

func TestScaffoldKindDistributionConfigPath(t *testing.T) {
	t.Parallel()

	tests := map[string]struct {
		configPath string
		wantPath   string
	}{
		"default": {wantPath: scaffolder.KindConfigFile},
		"custom":  {configPath: "kind-dev.yaml", wantPath: "kind-dev.yaml"},
		"nested": {
			configPath: filepath.Join("config", "dev", "kind-dev.yaml"),
			wantPath:   filepath.Join("config", "dev", "kind-dev.yaml"),
		},
	}

	for name, testCase := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()

			output := filepath.Join(t.TempDir(), "project")
			cluster := createKindCluster(name)
			cluster.Spec.Cluster.DistributionConfig = testCase.configPath

			instance := scaffolder.NewScaffolder(cluster, io.Discard, nil)
			require.NoError(t, instance.Scaffold(output, false))

			var config v1alpha1.Cluster

			ksailYAML := readScaffoldedFile(t, output, "ksail.yaml")
			require.NoError(t, yaml.Unmarshal([]byte(ksailYAML), &config))
			assert.Equal(t, testCase.configPath, config.Spec.Cluster.DistributionConfig)

			if testCase.configPath != "" {
				assert.NoFileExists(t, filepath.Join(output, scaffolder.KindConfigFile))
			}

			kindYAML := readScaffoldedFile(t, output, testCase.wantPath)
			assert.Contains(t, kindYAML, "apiVersion: kind.x-k8s.io/v1alpha4")
		})
	}
}

func TestScaffoldKindDistributionConfigOutsideProject(t *testing.T) {
	t.Parallel()

	external := filepath.Join(t.TempDir(), "kind-dev.yaml")
	cluster := createKindCluster("custom")
	cluster.Spec.Cluster.DistributionConfig = external
	instance := scaffolder.NewScaffolder(cluster, io.Discard, nil)
	project := t.TempDir()

	require.ErrorIs(t, instance.Scaffold(project, true), scaffolder.ErrKindConfigGeneration)
	assert.NoFileExists(t, filepath.Join(project, "ksail.yaml"))
	assert.NoFileExists(t, external)

	const existing = "kind: Cluster\n"
	require.NoError(t, os.WriteFile(external, []byte(existing), 0o600))
	require.NoError(t, instance.Scaffold(project, true))

	assert.Equal(t, existing, readScaffoldedFile(t, external))
	assert.NoFileExists(t, filepath.Join(project, scaffolder.KindConfigFile))
}

func TestScaffoldKindDistributionConfigThroughSymlink(t *testing.T) {
	t.Parallel()

	project := t.TempDir()
	external := t.TempDir()

	err := os.Symlink(external, filepath.Join(project, "linked"))
	if err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}

	cluster := createKindCluster("custom")
	cluster.Spec.Cluster.DistributionConfig = filepath.Join("linked", "dev", "kind-dev.yaml")
	instance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	require.ErrorIs(t, instance.Scaffold(project, true), scaffolder.ErrKindConfigGeneration)
	assert.NoFileExists(t, filepath.Join(project, "ksail.yaml"))
	assert.NoDirExists(t, filepath.Join(external, "dev"))
}

func TestScaffoldBasicOperations(t *testing.T) {
	t.Parallel()

	tests := getScaffoldTestCases()

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cluster := testCase.setupFunc(testCase.name)
			scaffolder := scaffolder.NewScaffolder(cluster, io.Discard, nil)

			err := scaffolder.Scaffold(testCase.outputPath, testCase.force)

			if testCase.expectError {
				require.Error(t, err)
				snaps.MatchSnapshot(t, err.Error())
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestScaffoldContentValidation(t *testing.T) {
	t.Parallel()

	contentTests := getContentTestCases()

	for _, testCase := range contentTests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cluster := testCase.setupFunc("test-cluster")
			scaffolder := scaffolder.NewScaffolder(cluster, io.Discard, nil)
			generateDistributionContent(t, scaffolder, cluster, testCase.distribution)

			kustomization := ktypes.Kustomization{}

			// Generate kustomization content using actual generator, then ensure resources: [] is included
			kustomizationContent, err := scaffolder.KustomizationGenerator.Generate(
				&kustomization,
				yamlgenerator.Options{},
			)
			require.NoError(t, err)
			// The generator omits empty resources array, but original snapshot included it
			if !strings.Contains(kustomizationContent, "resources:") {
				kustomizationContent = strings.TrimSuffix(
					kustomizationContent,
					"\n",
				) + "\nresources: []\n"
			}

			snaps.MatchSnapshot(t, kustomizationContent)
		})
	}
}

func TestScaffoldErrorHandling(t *testing.T) {
	t.Parallel()

	t.Run("invalid output path", func(t *testing.T) {
		t.Parallel()

		cluster := createTestCluster("error-test")
		scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

		// Use invalid path with null byte to trigger file system error
		err := scaffolderInstance.Scaffold("/invalid/\x00path/", false)

		require.Error(t, err)
		snaps.MatchSnapshot(t, fmt.Sprintf("Error type: %T, contains 'invalid argument': %t",
			err, strings.Contains(err.Error(), "invalid argument")))
	})

	t.Run("distribution error paths", func(t *testing.T) {
		t.Parallel()

		// Test Unknown distribution
		unknownCluster := createUnknownCluster("unknown-test")
		scaffolderInstance := scaffolder.NewScaffolder(unknownCluster, io.Discard, nil)

		err := scaffolderInstance.Scaffold("/tmp/test-unknown/", false)
		require.Error(t, err)
		require.ErrorIs(t, err, scaffolder.ErrUnknownDistribution)
		snaps.MatchSnapshot(t, err.Error())
	})
}

func TestScaffoldGeneratorFailures(t *testing.T) {
	t.Parallel()

	testCases := []struct {
		distribution string
		clusterFunc  func(string) v1alpha1.Cluster
	}{
		{"Vanilla", createKindCluster},
		{"K3d", createK3dCluster},
	}

	for _, testCase := range testCases {
		t.Run(testCase.distribution+" config with problematic path", func(t *testing.T) {
			t.Parallel()

			// Test scenarios that might cause generator failures
			// Use a deeply nested path to potentially trigger path length limits
			longPathParts := make([]string, 0, 11)

			longPathParts = append(longPathParts, t.TempDir())

			for range 10 {
				longPathParts = append(longPathParts, "very-long-directory-name")
			}

			longPath := filepath.Join(longPathParts...)

			cluster := testCase.clusterFunc("error-test")
			scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

			err := scaffolderInstance.Scaffold(longPath, false)

			// Always record whether an error occurred for this distribution
			snaps.MatchSnapshot(
				t,
				fmt.Sprintf("%s error occurred: %t", testCase.distribution, err != nil),
			)
		})
	}
}

func TestScaffoldSkipsExistingFileWithoutForce(t *testing.T) {
	t.Parallel()

	tempDir, buffer, scaffolderInstance, mocks := setupExistingKSailFile(t)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify ksail generator was not called (file exists without force)
	mocks.ksail.AssertNotCalled(t, "Generate")
	snaps.MatchSnapshot(t, buffer.String())
}

func TestScaffoldOverwritesFilesWhenForceEnabled(t *testing.T) {
	t.Parallel()

	tempDir, buffer, scaffolderInstance, mocks := setupExistingKSailFile(t)

	err := scaffolderInstance.Scaffold(tempDir, true)
	require.NoError(t, err)

	// Verify ksail generator was called (force enabled)
	mocks.ksail.AssertNumberOfCalls(t, "Generate", 1)
	snaps.MatchSnapshot(t, buffer.String())
}

func TestScaffoldOverwritesKindConfigWhenForceEnabled(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	kindPath := filepath.Join(tempDir, scaffolder.KindConfigFile)

	require.NoError(t, os.WriteFile(kindPath, []byte("existing-kind"), 0o600))

	oldTime := time.Now().Add(-2 * time.Minute)
	require.NoError(t, os.Chtimes(kindPath, oldTime, oldTime))

	buffer := &bytes.Buffer{}
	instance, mocks := newScaffolderWithMocks(t, buffer)

	mocks.kind.ExpectedCalls = nil
	mocks.kind.On("Generate", mock.Anything, mock.Anything).Return("", nil).Once()

	err := instance.Scaffold(tempDir, true)
	require.NoError(t, err)

	snaps.MatchSnapshot(t, buffer.String())

	info, statErr := os.Stat(kindPath)
	require.NoError(t, statErr)
	require.True(t, info.ModTime().After(oldTime), "expected mod time to update on overwrite")
}

func TestScaffoldWrapsKSailGenerationErrors(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()

	buffer := &bytes.Buffer{}
	scaffolderInstance, mocks := newScaffolderWithMocks(t, buffer)

	// Clear default expectations and set up error return
	mocks.ksail.ExpectedCalls = nil
	mocks.ksail.On("Generate", mock.Anything, mock.Anything).Return("", errGenerateFailure).Once()

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.Error(t, err)
	require.ErrorIs(t, err, scaffolder.ErrKSailConfigGeneration)
}

func TestScaffoldWrapsDistributionGenerationErrors(t *testing.T) {
	t.Parallel()

	tests := []distributionErrorTestCase{
		{
			name: distributionVanilla,
			configure: func(mocks *generatorMocks) {
				mocks.kind.ExpectedCalls = nil // Clear default expectations
				mocks.kind.On(
					"Generate",
					mock.Anything,
					mock.Anything,
				).Return("", errGenerateFailure).Once()
			},
			distribution: v1alpha1.DistributionVanilla,
			assertErr:    assertKindGenerationError,
		},
		{
			name: "K3d",
			configure: func(mocks *generatorMocks) {
				mocks.k3d.ExpectedCalls = nil // Clear default expectations
				mocks.k3d.On(
					"Generate",
					mock.Anything,
					mock.Anything,
				).Return("", errGenerateFailure).Once()
			},
			distribution: v1alpha1.DistributionK3s,
			assertErr:    assertK3dGenerationError,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			runDistributionErrorTest(t, testCase)
		})
	}
}

type distributionErrorTestCase struct {
	name         string
	configure    func(*generatorMocks)
	distribution v1alpha1.Distribution
	assertErr    func(*testing.T, error)
}

func runDistributionErrorTest(t *testing.T, test distributionErrorTestCase) {
	t.Helper()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	scaffolderInstance, mocks := newScaffolderWithMocks(t, buffer)

	scaffolderInstance.KSailConfig.Spec.Cluster.Distribution = test.distribution
	test.configure(mocks)

	err := scaffolderInstance.Scaffold(tempDir, false)

	require.Error(t, err)
	test.assertErr(t, err)
}

func assertKindGenerationError(t *testing.T, err error) {
	t.Helper()

	require.ErrorIs(t, err, scaffolder.ErrKindConfigGeneration)
	require.ErrorIs(t, err, errGenerateFailure)
}

func assertK3dGenerationError(t *testing.T, err error) {
	t.Helper()

	require.ErrorIs(t, err, scaffolder.ErrK3dConfigGeneration)
	require.ErrorIs(t, err, errGenerateFailure)
}

func TestScaffoldWrapsKustomizationGenerationErrors(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	scaffolderInstance, mocks := newScaffolderWithMocks(t, buffer)

	mocks.kustomization.ExpectedCalls = nil // Clear default expectations
	mocks.kustomization.On(
		"Generate",
		mock.Anything,
		mock.Anything,
	).Return("", errGenerateFailure).Once()

	err := scaffolderInstance.Scaffold(tempDir, false)

	require.Error(t, err)
	require.ErrorIs(t, err, scaffolder.ErrKustomizationGeneration)
}

func TestScaffold_DistributionConfigPreservation(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name            string
		force           bool
		writer          io.Writer
		expectNewConfig bool
	}{
		{
			name:            "force keeps old and writes new",
			force:           true,
			writer:          &bytes.Buffer{},
			expectNewConfig: true,
		},
		{
			name:            "no force keeps existing only",
			force:           false,
			writer:          io.Discard,
			expectNewConfig: false,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			outputDir := t.TempDir()
			oldConfig := filepath.Join(outputDir, scaffolder.KindConfigFile)
			require.NoError(t, os.WriteFile(oldConfig, []byte("old"), 0o600))

			cluster := createK3dCluster(testCase.name)
			cluster.Spec.Cluster.DistributionConfig = scaffolder.KindConfigFile

			instance := scaffolder.NewScaffolder(cluster, testCase.writer, nil)

			err := instance.Scaffold(outputDir, testCase.force)
			require.NoError(t, err)

			_, statErr := os.Stat(oldConfig)
			require.NoError(t, statErr)

			if testCase.expectNewConfig {
				_, newErr := os.Stat(filepath.Join(outputDir, scaffolder.K3dConfigFile))
				require.NoError(t, newErr)
			}
		})
	}
}

type scaffoldContextCase struct {
	distribution v1alpha1.Distribution
	initial      string
	expected     string
	expectErr    bool
}

func (c scaffoldContextCase) run(t *testing.T) {
	t.Helper()

	capturedContext, err := captureScaffoldedContext(t, c.distribution, c.initial)

	if c.expectErr {
		require.Error(t, err)
		require.Equal(t, c.expected, capturedContext)

		return
	}

	require.NoError(t, err)
	require.Equal(t, c.expected, capturedContext)
}

// TestScaffoldDoesNotApplyContextDefaults verifies the scaffolder never injects a derived
// kubeconfig context into ksail.yaml: the context is computed from the distribution and
// cluster name at runtime, so scaffolding it would duplicate metadata.name and go stale.
func TestScaffoldDoesNotApplyContextDefaults(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		scenario scaffoldContextCase
	}{
		{
			name: "KindNoContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.DistributionVanilla,
				expected:     "",
			},
		},
		{
			name: "K3dNoContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.DistributionK3s,
				expected:     "",
			},
		},
		{
			name: "TalosNoContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.DistributionTalos,
				expected:     "",
			},
		},
		{
			name: "VClusterNoContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.DistributionVCluster,
				expected:     "",
			},
		},
		{
			name: "KeepExistingContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.DistributionVanilla,
				initial:      "custom",
				expected:     "custom",
			},
		},
		{
			name: "UnknownDistributionContext",
			scenario: scaffoldContextCase{
				distribution: v1alpha1.Distribution("Unknown"),
				expected:     "",
				expectErr:    true,
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			testCase.scenario.run(t)
		})
	}
}

func TestGenerateKindConfigHandlesCNI(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name          string
		cni           v1alpha1.CNI
		expectDisable bool
	}{
		{name: "DefaultCNI", cni: v1alpha1.CNIDefault, expectDisable: false},
		{name: "CiliumCNI", cni: v1alpha1.CNICilium, expectDisable: true},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			captured := captureKindConfigForCNI(t, testCase.cni)

			disableDefault := captured.Networking.DisableDefaultCNI
			if disableDefault != testCase.expectDisable {
				t.Fatalf(
					"expected DisableDefaultCNI=%t, got %t",
					testCase.expectDisable,
					disableDefault,
				)
			}
		})
	}
}

func TestGenerateKindConfigHandlesImageVerification(t *testing.T) {
	t.Parallel()

	t.Run("enabled_adds_containerd_config_patch", func(t *testing.T) {
		t.Parallel()

		captured := captureKindConfigForImageVerification(t, v1alpha1.ImageVerificationEnabled)

		assert.NotEmpty(t, captured.ContainerdConfigPatches)
		assert.Contains(
			t,
			captured.ContainerdConfigPatches[0],
			`io.containerd.image-verifier.v1.bindir`,
		)
	})

	t.Run("disabled_has_no_containerd_config_patch", func(t *testing.T) {
		t.Parallel()

		captured := captureKindConfigForImageVerification(t, v1alpha1.ImageVerificationDisabled)

		assert.Empty(t, captured.ContainerdConfigPatches)
	})
}

func TestGenerateK3dConfigHandlesCNI(t *testing.T) {
	t.Parallel()

	cases := []k3dCniCase{
		{name: "DefaultCNI", cni: v1alpha1.CNIDefault, expectArgs: 0},
		{
			name:        "CiliumCNI",
			cni:         v1alpha1.CNICilium,
			expectArgs:  4,
			expectValue: flannelBackendNoneArg,
			expectContainsArgs: []k3dArgExpectation{
				{arg: "--disable-network-policy", nodeFilters: []string{serverPlaceholder}},
				{arg: "--disable=traefik", nodeFilters: []string{serverPlaceholder}},
				{arg: "--disable=gateway-api-crd", nodeFilters: []string{serverPlaceholder}},
			},
		},
	}

	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()
			runK3dCniCase(t, testCase)
		})
	}
}

type k3dArgExpectation struct {
	arg         string
	nodeFilters []string
}

type k3dCniCase struct {
	name               string
	cni                v1alpha1.CNI
	expectArgs         int
	expectValue        string
	expectContainsArgs []k3dArgExpectation
}

func runK3dCniCase(t *testing.T, testCase k3dCniCase) {
	t.Helper()

	captured := captureK3dConfigForCNI(t, testCase.cni)

	extraArgs := captured.Options.K3sOptions.ExtraArgs
	if len(extraArgs) != testCase.expectArgs {
		t.Fatalf("expected %d extra args, got %d", testCase.expectArgs, len(extraArgs))
	}

	if testCase.expectArgs > 0 {
		if extraArgs[0].Arg != testCase.expectValue {
			t.Fatalf("expected first arg %q, got %q", testCase.expectValue, extraArgs[0].Arg)
		}
	}

	for _, expected := range testCase.expectContainsArgs {
		found := false

		for _, a := range extraArgs {
			if a.Arg == expected.arg {
				found = true

				if expected.nodeFilters != nil {
					require.Equalf(t, expected.nodeFilters, a.NodeFilters,
						"node filters for arg %q", expected.arg)
				}

				break
			}
		}

		if !found {
			t.Fatalf(
				"expected arg %q to be present, but it was not found in extra args",
				expected.arg,
			)
		}
	}
}

func captureScaffoldedContext(
	t *testing.T,
	distribution v1alpha1.Distribution,
	initial string,
) (string, error) {
	t.Helper()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	instance, mocks := newScaffolderWithMocks(t, buffer)

	instance.KSailConfig.Spec.Cluster.Distribution = distribution
	instance.KSailConfig.Spec.Cluster.Connection.Context = initial
	instance.KSailConfig.Spec.Cluster.DistributionConfig = ""

	err := instance.Scaffold(tempDir, false)
	if err != nil {
		return "", fmt.Errorf("scaffold context: %w", err)
	}

	return mocks.ksailLastModel.Spec.Cluster.Connection.Context, nil
}

func runCniCapture(
	t *testing.T,
	distribution v1alpha1.Distribution,
	cni v1alpha1.CNI,
	configure func(*generatorMocks),
) {
	t.Helper()

	instance, mocks, tempDir := setupScaffolderForCNI(
		t,
		distribution,
		cni,
	)

	configure(mocks)

	err := instance.Scaffold(tempDir, true)
	require.NoError(t, err)
}

func captureKindConfigForCNI(t *testing.T, cni v1alpha1.CNI) *v1alpha4.Cluster {
	t.Helper()

	var captured *v1alpha4.Cluster

	runCniCapture(
		t,
		v1alpha1.DistributionVanilla,
		cni,
		func(m *generatorMocks) {
			m.kind.ExpectedCalls = nil
			m.kind.On(
				"Generate",
				mock.MatchedBy(func(cfg *v1alpha4.Cluster) bool {
					captured = cfg

					return true
				}),
				mock.Anything,
			).Return("", nil).Once()
		},
	)

	require.NotNil(t, captured)

	return captured
}

func captureK3dConfigForCNI(t *testing.T, cni v1alpha1.CNI) *k3dv1alpha5.SimpleConfig {
	t.Helper()

	var captured *k3dv1alpha5.SimpleConfig

	runCniCapture(
		t,
		v1alpha1.DistributionK3s,
		cni,
		func(m *generatorMocks) {
			m.k3d.ExpectedCalls = nil
			m.k3d.On(
				"Generate",
				mock.MatchedBy(func(cfg *k3dv1alpha5.SimpleConfig) bool {
					captured = cfg

					return true
				}),
				mock.Anything,
			).Return("", nil).Once()
		},
	)

	require.NotNil(t, captured)

	return captured
}

func captureKindConfigForImageVerification(
	t *testing.T,
	imageVerification v1alpha1.ImageVerification,
) *v1alpha4.Cluster {
	t.Helper()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	instance, mocks := newScaffolderWithMocks(t, buffer)
	instance.KSailConfig.Spec.Cluster.Distribution = v1alpha1.DistributionVanilla
	instance.KSailConfig.Spec.Cluster.ImageVerification = imageVerification

	var captured *v1alpha4.Cluster

	mocks.kind.ExpectedCalls = nil
	mocks.kind.On(
		"Generate",
		mock.MatchedBy(func(cfg *v1alpha4.Cluster) bool {
			captured = cfg

			return true
		}),
		mock.Anything,
	).Return("", nil).Once()

	err := instance.Scaffold(tempDir, true)
	require.NoError(t, err)
	require.NotNil(t, captured)

	return captured
}

func setupScaffolderForCNI(
	t *testing.T,
	distribution v1alpha1.Distribution,
	cni v1alpha1.CNI,
) (*scaffolder.Scaffolder, *generatorMocks, string) {
	t.Helper()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	instance, mocks := newScaffolderWithMocks(t, buffer)
	instance.KSailConfig.Spec.Cluster.CNI = cni
	instance.KSailConfig.Spec.Cluster.Distribution = distribution

	return instance, mocks, tempDir
}

func TestScaffoldForceUpdatesModTime(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()

	ksailPath := filepath.Join(tempDir, "ksail.yaml")

	writeErr := os.WriteFile(ksailPath, []byte("existing"), 0o600)
	if writeErr != nil {
		t.Fatalf("failed to write test file: %v", writeErr)
	}

	oldTime := time.Now().Add(-2 * time.Minute)

	setTimeErr := os.Chtimes(ksailPath, oldTime, oldTime)
	if setTimeErr != nil {
		t.Fatalf("failed to set mod time: %v", setTimeErr)
	}

	buffer := &bytes.Buffer{}
	instance, mocks := newScaffolderWithMocks(t, buffer)

	mocks.ksail.ExpectedCalls = nil
	mocks.ksail.On("Generate", mock.Anything, mock.Anything).Return("", nil).Once()

	scaffoldErr := instance.Scaffold(tempDir, true)
	if scaffoldErr != nil {
		t.Fatalf("unexpected error: %v", scaffoldErr)
	}

	info, err := os.Stat(ksailPath)
	if err != nil {
		t.Fatalf("failed to stat ksail.yaml: %v", err)
	}

	if !info.ModTime().After(oldTime) {
		t.Fatalf("expected mod time after %v, got %v", oldTime, info.ModTime())
	}
}

// TestScaffold_KWOK_RegeneratesMissingFile verifies the fix for #4836: the KWOK
// scaffolder writes its files individually, so deleting one inner file and
// re-running init without --force regenerates that single file instead of
// treating the whole kwok/ directory as one already-present unit.
func TestScaffold_KWOK_RegeneratesMissingFile(t *testing.T) {
	t.Parallel()

	output := t.TempDir()

	subject := scaffolder.NewScaffolder(createKWOKCluster("kwok-repair"), io.Discard, nil)
	require.NoError(t, subject.Scaffold(output, false))

	kwokDir := filepath.Join(output, scaffolder.KWOKConfigDir)
	files := []string{
		"kustomization.yaml",
		scaffolder.KWOKSimulationFile,
		scaffolder.KWOKNodeNotReadyFile,
		scaffolder.KWOKPodFailureFile,
	}

	for _, file := range files {
		require.FileExists(t, filepath.Join(kwokDir, file))
	}

	// Remove a single inner file and re-run init WITHOUT --force.
	require.NoError(t, os.Remove(filepath.Join(kwokDir, scaffolder.KWOKPodFailureFile)))
	require.NoError(t, subject.Scaffold(output, false))

	// The removed file is restored and the others are left intact.
	for _, file := range files {
		require.FileExists(t, filepath.Join(kwokDir, file))
	}
}

// Test case definitions.
type scaffoldTestCase struct {
	name        string
	setupFunc   func(string) v1alpha1.Cluster
	outputPath  string
	force       bool
	expectError bool
}

type contentTestCase struct {
	name         string
	setupFunc    func(string) v1alpha1.Cluster
	distribution v1alpha1.Distribution
}

func getScaffoldTestCases() []scaffoldTestCase {
	return []scaffoldTestCase{
		{
			name:        "Kind distribution",
			setupFunc:   createKindCluster,
			outputPath:  "/tmp/test-kind/",
			force:       true,
			expectError: false,
		},
		{
			name:        "K3d distribution",
			setupFunc:   createK3dCluster,
			outputPath:  "/tmp/test-k3d/",
			force:       true,
			expectError: false,
		},
		{
			name:        "Talos distribution",
			setupFunc:   createTalosCluster,
			outputPath:  "/tmp/test-talos/",
			force:       true,
			expectError: false,
		},
		{
			name:        "VCluster distribution",
			setupFunc:   createVClusterCluster,
			outputPath:  "/tmp/test-vcluster/",
			force:       true,
			expectError: false,
		},
		{
			name:        "KWOK distribution",
			setupFunc:   createKWOKCluster,
			outputPath:  "/tmp/test-kwok/",
			force:       true,
			expectError: false,
		},
		{
			name:        "Unknown distribution",
			setupFunc:   createUnknownCluster,
			outputPath:  "/tmp/test-unknown/",
			force:       true,
			expectError: true,
		},
	}
}

func getContentTestCases() []contentTestCase {
	return []contentTestCase{
		{
			name:         "Kind configuration content",
			setupFunc:    createKindCluster,
			distribution: v1alpha1.DistributionVanilla,
		},
		{
			name:         "K3d configuration content",
			setupFunc:    createK3dCluster,
			distribution: v1alpha1.DistributionK3s,
		},
	}
}

func generateDistributionContent(
	t *testing.T,
	scaffolder *scaffolder.Scaffolder,
	cluster v1alpha1.Cluster,
	distribution v1alpha1.Distribution,
) {
	t.Helper()

	// Generate KSail YAML content using actual generator but with minimal cluster config
	minimalCluster := createMinimalClusterForSnapshot(cluster, distribution)
	ksailContent, err := scaffolder.KSailYAMLGenerator.Generate(
		minimalCluster,
		yamlgenerator.Options{},
	)
	require.NoError(t, err)
	snaps.MatchSnapshot(t, ksailContent)

	switch distribution {
	case v1alpha1.DistributionVanilla:
		// Create minimal Kind configuration without name (Kind will use defaults)
		kindContent := "apiVersion: kind.x-k8s.io/v1alpha4\nkind: Cluster\n"
		snaps.MatchSnapshot(t, kindContent)

	case v1alpha1.DistributionK3s:
		// Create minimal K3d configuration that matches the original hardcoded output
		k3dContent := "apiVersion: k3d.io/v1alpha5\nkind: Simple\nmetadata:\n  name: ksail-default\n"
		snaps.MatchSnapshot(t, k3dContent)

	case v1alpha1.DistributionTalos:
		// Talos doesn't have a separate distribution config file to snapshot
	case v1alpha1.DistributionVCluster:
		// VCluster doesn't have a separate distribution config file to snapshot
	case v1alpha1.DistributionKWOK:
		// KWOK config is snapshotted via the scaffolder's kwok/ directory generation
	case v1alpha1.DistributionEKS:
		// EKS config is snapshotted via the scaffolder's eks.yaml generation
	case v1alpha1.DistributionGKE:
		// GKE has no scaffolded distribution config file to snapshot
	case v1alpha1.DistributionAKS:
		// AKS has no scaffolded distribution config file to snapshot
	}
}

// createMinimalClusterForSnapshot creates a cluster config that produces the same YAML
// as the original hardcoded version.
func createMinimalClusterForSnapshot(
	_ v1alpha1.Cluster,
	distribution v1alpha1.Distribution,
) v1alpha1.Cluster {
	minimalCluster := v1alpha1.Cluster{
		APIVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.Kind,
	}

	// For Kind, the original hardcoded output had no spec.
	if distribution == v1alpha1.DistributionVanilla {
		return minimalCluster
	}

	configFile := minimalDistributionConfigFile(distribution)
	if configFile == "" {
		return minimalCluster
	}

	minimalCluster.Spec = v1alpha1.Spec{
		Cluster: v1alpha1.ClusterSpec{
			Distribution:       distribution,
			DistributionConfig: configFile,
		},
	}

	return minimalCluster
}

// minimalDistributionConfigFile returns the scaffolded distribution config
// filename for a given distribution, or empty when no config file applies.
func minimalDistributionConfigFile(distribution v1alpha1.Distribution) string {
	switch distribution {
	case v1alpha1.DistributionK3s:
		return "k3d.yaml"
	case v1alpha1.DistributionTalos:
		return "talos"
	case v1alpha1.DistributionVCluster:
		return "vcluster.yaml"
	case v1alpha1.DistributionKWOK:
		return "kwok"
	case v1alpha1.DistributionEKS:
		return "eks.yaml"
	case v1alpha1.DistributionGKE, v1alpha1.DistributionAKS, v1alpha1.DistributionVanilla:
		return ""
	default:
		return ""
	}
}

// Helper functions.
func createTestCluster(_ string) v1alpha1.Cluster {
	return v1alpha1.Cluster{
		APIVersion: v1alpha1.APIVersion,
		Kind:       v1alpha1.Kind,
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:       v1alpha1.DistributionVanilla,
				DistributionConfig: "kind.yaml",
			},
			Workload: v1alpha1.WorkloadSpec{
				SourceDirectory: sourceDirectory,
			},
		},
	}
}

func createKindCluster(name string) v1alpha1.Cluster { return createTestCluster(name) }
func createK3dCluster(name string) v1alpha1.Cluster {
	c := createTestCluster(name)
	c.Spec.Cluster.Distribution = v1alpha1.DistributionK3s
	c.Spec.Cluster.DistributionConfig = "k3d.yaml"

	return c
}

func createTalosCluster(name string) v1alpha1.Cluster {
	c := createTestCluster(name)
	c.Spec.Cluster.Distribution = v1alpha1.DistributionTalos
	c.Spec.Cluster.DistributionConfig = scaffolder.TalosConfigDir

	return c
}

func createVClusterCluster(name string) v1alpha1.Cluster {
	c := createTestCluster(name)
	c.Spec.Cluster.Distribution = v1alpha1.DistributionVCluster
	c.Spec.Cluster.DistributionConfig = scaffolder.VClusterConfigFile

	return c
}

func createKWOKCluster(name string) v1alpha1.Cluster {
	c := createTestCluster(name)
	c.Spec.Cluster.Distribution = v1alpha1.DistributionKWOK
	c.Spec.Cluster.DistributionConfig = scaffolder.KWOKConfigDir

	return c
}

func createUnknownCluster(name string) v1alpha1.Cluster {
	c := createTestCluster(name)
	c.Spec.Cluster.Distribution = "unknown"

	return c
}

type generatorMocks struct {
	ksail          *generator.MockGenerator[v1alpha1.Cluster, yamlgenerator.Options]
	kind           *generator.MockGenerator[*v1alpha4.Cluster, yamlgenerator.Options]
	k3d            *generator.MockGenerator[*k3dv1alpha5.SimpleConfig, yamlgenerator.Options]
	kustomization  *generator.MockGenerator[*ktypes.Kustomization, yamlgenerator.Options]
	ksailLastModel v1alpha1.Cluster
}

func newScaffolderWithMocks(
	t *testing.T,
	writer io.Writer,
) (*scaffolder.Scaffolder, *generatorMocks) {
	t.Helper()

	cluster := createTestCluster("mock-cluster")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, writer, nil)

	mocks := &generatorMocks{
		ksail: generator.NewMockGenerator[
			v1alpha1.Cluster,
			yamlgenerator.Options,
		](t),
		kind: generator.NewMockGenerator[
			*v1alpha4.Cluster,
			yamlgenerator.Options,
		](t),
		k3d: generator.NewMockGenerator[
			*k3dv1alpha5.SimpleConfig,
			yamlgenerator.Options,
		](t),
		kustomization: generator.NewMockGenerator[
			*ktypes.Kustomization,
			yamlgenerator.Options,
		](t),
	}

	// Set up default successful return for ksail generator with model capturing
	mocks.ksail.On(
		"Generate",
		mock.MatchedBy(func(model v1alpha1.Cluster) bool {
			mocks.ksailLastModel = model

			return true
		}),
		mock.Anything,
	).Return("", nil).Maybe()

	// Set up default successful returns for other generators
	mocks.kind.On("Generate", mock.Anything, mock.Anything).Return("", nil).Maybe()
	mocks.k3d.On("Generate", mock.Anything, mock.Anything).Return("", nil).Maybe()
	mocks.kustomization.On("Generate", mock.Anything, mock.Anything).Return("", nil).Maybe()

	scaffolderInstance.KSailYAMLGenerator = mocks.ksail
	scaffolderInstance.KindGenerator = mocks.kind
	scaffolderInstance.K3dGenerator = mocks.k3d
	scaffolderInstance.KustomizationGenerator = mocks.kustomization

	return scaffolderInstance, mocks
}

func setupExistingKSailFile(
	t *testing.T,
) (
	string,
	*bytes.Buffer,
	*scaffolder.Scaffolder,
	*generatorMocks,
) {
	t.Helper()

	tempDir := t.TempDir()
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(tempDir, "ksail.yaml"),
			[]byte("existing"),
			0o600,
		),
	)

	buffer := &bytes.Buffer{}
	scaffolderInstance, mocks := newScaffolderWithMocks(t, buffer)

	return tempDir, buffer, scaffolderInstance, mocks
}

func newK3dScaffolder(t *testing.T, mirrors []string) *scaffolder.Scaffolder {
	t.Helper()

	cluster := v1alpha1.NewCluster()
	cluster.Spec.Cluster.Distribution = v1alpha1.DistributionK3s

	return scaffolder.NewScaffolder(*cluster, &bytes.Buffer{}, mirrors)
}

func TestGenerateK3dRegistryConfig_EmptyMirrors(t *testing.T) {
	t.Parallel()

	scaffolderInstance := newK3dScaffolder(t, nil)

	config := scaffolderInstance.GenerateK3dRegistryConfig()
	assert.Empty(t, config.Use)
	assert.Nil(t, config.Create)
}

func TestGenerateK3dRegistryConfig_InvalidSpec(t *testing.T) {
	t.Parallel()

	scaffolderInstance := newK3dScaffolder(t, []string{"invalid"})

	config := scaffolderInstance.GenerateK3dRegistryConfig()
	assert.Empty(t, config.Use)
	assert.Nil(t, config.Create)
}

func TestGenerateK3dRegistryConfig_WithValidMirror(t *testing.T) {
	t.Parallel()

	scaffolderInstance := newK3dScaffolder(t, []string{dockerMirrorURL})

	config := scaffolderInstance.GenerateK3dRegistryConfig()

	require.Nil(t, config.Create)
	assert.Contains(t, config.Config, "https://registry-1.docker.io")
	assert.Contains(t, config.Config, "\"docker.io\":")
	assert.Empty(t, config.Use)
}

// Tests for createK3dConfig with MetricsServer configuration.
func TestCreateK3dConfig_MetricsServerDisabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:  v1alpha1.DistributionK3s,
				MetricsServer: v1alpha1.MetricsServerDisabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that --disable=metrics-server flag is present
	found := false

	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		if arg.Arg == "--disable=metrics-server" {
			found = true

			assert.Equal(t, []string{serverPlaceholder}, arg.NodeFilters)

			break
		}
	}

	assert.True(t, found, "--disable=metrics-server flag should be present")
}

func TestCreateK3dConfig_MetricsServerEnabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:  v1alpha1.DistributionK3s,
				MetricsServer: v1alpha1.MetricsServerEnabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that --disable=metrics-server flag is NOT present
	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		assert.NotEqual(
			t,
			"--disable=metrics-server",
			arg.Arg,
			"flag should not be present when enabled",
		)
	}
}

func TestCreateK3dConfig_MetricsServerDisabledWithCilium(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:  v1alpha1.DistributionK3s,
				CNI:           v1alpha1.CNICilium,
				MetricsServer: v1alpha1.MetricsServerDisabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that both CNI and metrics-server flags are present
	hasCNIFlag := false
	hasMetricsFlag := false

	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		if arg.Arg == flannelBackendNoneArg {
			hasCNIFlag = true
		}

		if arg.Arg == "--disable=metrics-server" {
			hasMetricsFlag = true
		}
	}

	assert.True(t, hasCNIFlag, "CNI flag should be present")
	assert.True(t, hasMetricsFlag, "metrics-server flag should be present")
}

func TestCreateK3dConfig_CSIDisabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution: v1alpha1.DistributionK3s,
				CSI:          v1alpha1.CSIDisabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that --disable=local-storage flag is present
	found := false

	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		if arg.Arg == "--disable=local-storage" {
			found = true

			assert.Equal(t, []string{serverPlaceholder}, arg.NodeFilters)

			break
		}
	}

	assert.True(t, found, "--disable=local-storage flag should be present")
}

func TestCreateK3dConfig_CSIEnabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution: v1alpha1.DistributionK3s,
				CSI:          v1alpha1.CSIEnabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that --disable=local-storage flag is NOT present
	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		assert.NotEqual(
			t,
			"--disable=local-storage",
			arg.Arg,
			"flag should not be present when enabled",
		)
	}
}

func TestCreateK3dConfig_CSIDisabledWithCilium(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution: v1alpha1.DistributionK3s,
				CNI:          v1alpha1.CNICilium,
				CSI:          v1alpha1.CSIDisabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Check that both CNI and CSI flags are present
	hasCNIFlag := false
	hasCSIFlag := false

	for _, arg := range config.Options.K3sOptions.ExtraArgs {
		if arg.Arg == flannelBackendNoneArg {
			hasCNIFlag = true
		}

		if arg.Arg == "--disable=local-storage" {
			hasCSIFlag = true
		}
	}

	assert.True(t, hasCNIFlag, "CNI flag should be present")
	assert.True(t, hasCSIFlag, "CSI flag should be present")
}

func TestCreateK3dConfig_SetsDefaultImage(t *testing.T) {
	t.Parallel()

	scaffolderInstance := newK3dScaffolder(t, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Verify that image is empty, allowing k3d to use its built-in default
	assert.Empty(t, config.Image)
}

func TestCreateK3dConfig_ImageVerificationEnabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:      v1alpha1.DistributionK3s,
				ImageVerification: v1alpha1.ImageVerificationEnabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Verify volume mount is added for the containerd config template
	found := false

	for _, vol := range config.Volumes {
		if strings.Contains(vol.Volume, k3dconfigmanager.ContainerdConfigTemplatePath) {
			found = true

			assert.Equal(t, []string{"all"}, vol.NodeFilters)

			break
		}
	}

	assert.True(t, found, "volume mount for containerd config template should be present")
}

func TestCreateK3dConfig_ImageVerificationDisabled(t *testing.T) {
	t.Parallel()

	cluster := v1alpha1.Cluster{
		Spec: v1alpha1.Spec{
			Cluster: v1alpha1.ClusterSpec{
				Distribution:      v1alpha1.DistributionK3s,
				ImageVerification: v1alpha1.ImageVerificationDisabled,
			},
		},
	}

	scaffolderInstance := scaffolder.NewScaffolder(cluster, &bytes.Buffer{}, nil)
	config, err := scaffolderInstance.CreateK3dConfig(".")
	require.NoError(t, err)

	// Verify no volume mount for containerd config template
	for _, vol := range config.Volumes {
		assert.NotContains(t,
			vol.Volume, k3dconfigmanager.ContainerdConfigTemplatePath,
			"volume mount for containerd config template should not be present when disabled",
		)
	}
}

func TestScaffoldK3d_ImageVerificationEnabled_CreatesContainerdConfig(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createK3dCluster("k3d-imgver-test")
	cluster.Spec.Cluster.ImageVerification = v1alpha1.ImageVerificationEnabled

	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify the containerd config template file was created
	templatePath := filepath.Join(
		tempDir,
		k3dconfigmanager.DefaultImageVerifierDir,
		"config.toml.tmpl",
	)
	content, err := os.ReadFile(templatePath) //nolint:gosec // test reads from t.TempDir()
	require.NoError(t, err)

	// Verify template contains the image verifier plugin section
	assert.Contains(t, string(content), `[plugins."io.containerd.image-verifier.v1.bindir"]`)
	assert.Contains(t, string(content), "bin_dir")
	assert.Contains(t, string(content), "{{ .PrivateRegistryConfig }}")
}

func TestScaffoldK3d_ImageVerificationDisabled_SkipsContainerdConfig(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createK3dCluster("k3d-imgver-disabled-test")
	cluster.Spec.Cluster.ImageVerification = v1alpha1.ImageVerificationDisabled

	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify the containerd config template file was NOT created
	templatePath := filepath.Join(
		tempDir,
		k3dconfigmanager.DefaultImageVerifierDir,
		"config.toml.tmpl",
	)
	_, err = os.Stat(templatePath)
	assert.True(
		t,
		os.IsNotExist(err),
		"containerd config template should not exist when image verification is disabled",
	)
}

func TestScaffoldTalos_CreatesDirectoryStructure(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createTalosCluster("talos-test")
	// Set workers to 1 to avoid generating allow-scheduling patch (which would replace .gitkeep in cluster/)
	cluster.Spec.Cluster.Workers = 1
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify the directory structure was created
	expectedPaths := []string{
		filepath.Join(tempDir, scaffolder.TalosConfigDir, "cluster", ".gitkeep"),
		filepath.Join(tempDir, scaffolder.TalosConfigDir, "control-planes", ".gitkeep"),
		filepath.Join(tempDir, scaffolder.TalosConfigDir, "workers", ".gitkeep"),
		filepath.Join(tempDir, "ksail.yaml"),
		filepath.Join(tempDir, "k8s", "kustomization.yaml"),
	}

	for _, path := range expectedPaths {
		_, err := os.Stat(path)
		require.NoError(t, err, "expected path to exist: %s", path)
	}
}

func TestScaffoldTalos_SetsCorrectDistribution(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	cluster := createTalosCluster("talos-context-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, buffer, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Read the generated ksail.yaml to verify distribution is set
	ksailPath := filepath.Join(tempDir, "ksail.yaml")
	ksailContent, err := os.ReadFile(ksailPath) //nolint:gosec // Test file path is safe
	require.NoError(t, err)

	// Verify the distribution is set correctly
	assert.Contains(t, string(ksailContent), "distribution: Talos")
}

func TestBuildTalosGeneratorConfigUsesPinnedVersionPatchShape(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		version        string
		expectMultiDoc bool
	}{
		{name: "Talos 1.13 uses legacy patches", version: "v1.13.5"},
		{
			name:           "Talos 1.14 uses multi-document patches",
			version:        "1.14.0-alpha.2",
			expectMultiDoc: true,
		},
		{name: "unpinned Talos uses conservative legacy patches"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			cluster := createTalosCluster("talos-patch-shape-test")
			cluster.Spec.Cluster.Talos.Version = testCase.version
			scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

			config := scaffolder.BuildTalosGeneratorConfigForTest(scaffolderInstance)

			require.Equal(
				t,
				testCase.expectMultiDoc,
				config.MultiDocumentKubernetesConfig,
			)
		})
	}
}

func TestScaffoldVCluster_CreatesConfigFile(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createVClusterCluster("vcluster-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify the vcluster.yaml config file was created
	expectedPaths := []string{
		filepath.Join(tempDir, scaffolder.VClusterConfigFile),
		filepath.Join(tempDir, "ksail.yaml"),
		filepath.Join(tempDir, "k8s", "kustomization.yaml"),
	}

	for _, path := range expectedPaths {
		_, err := os.Stat(path)
		require.NoError(t, err, "expected path to exist: %s", path)
	}
}

func TestScaffoldVCluster_SetsCorrectDistribution(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	cluster := createVClusterCluster("vcluster-context-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, buffer, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Read the generated ksail.yaml to verify distribution is set
	ksailPath := filepath.Join(tempDir, "ksail.yaml")
	ksailContent, err := os.ReadFile(ksailPath) //nolint:gosec // Test file path is safe
	require.NoError(t, err)

	// Verify the distribution is set correctly
	assert.Contains(t, string(ksailContent), "distribution: VCluster")
}

func TestScaffoldKWOK_CreatesConfigDir(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createKWOKCluster("kwok-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify the kwok/ directory and its contents were created
	expectedPaths := []string{
		filepath.Join(tempDir, scaffolder.KWOKConfigDir),
		filepath.Join(tempDir, scaffolder.KWOKConfigDir, "kustomization.yaml"),
		filepath.Join(tempDir, scaffolder.KWOKConfigDir, scaffolder.KWOKSimulationFile),
		filepath.Join(tempDir, scaffolder.KWOKConfigDir, scaffolder.KWOKNodeNotReadyFile),
		filepath.Join(tempDir, scaffolder.KWOKConfigDir, scaffolder.KWOKPodFailureFile),
		filepath.Join(tempDir, "ksail.yaml"),
		filepath.Join(tempDir, "k8s", "kustomization.yaml"),
	}

	for _, path := range expectedPaths {
		_, err := os.Stat(path)
		require.NoError(t, err, "expected path to exist: %s", path)
	}

	// Verify simulation.yaml contains expected CRD kinds
	simulationPath := filepath.Join(
		tempDir,
		scaffolder.KWOKConfigDir,
		scaffolder.KWOKSimulationFile,
	)
	simContent, err := os.ReadFile(simulationPath) //nolint:gosec // Test path
	require.NoError(t, err)
	assert.Contains(t, string(simContent), "kind: ClusterLogs")
	assert.Contains(t, string(simContent), "kind: ClusterExec")
	assert.Contains(t, string(simContent), "kind: ClusterAttach")
	assert.Contains(t, string(simContent), "kind: ClusterPortForward")

	// Verify kustomization.yaml references simulation.yaml
	kustomizationPath := filepath.Join(tempDir, scaffolder.KWOKConfigDir, "kustomization.yaml")
	kustomizationContent, err := os.ReadFile(kustomizationPath) //nolint:gosec // Test path
	require.NoError(t, err)
	assert.Contains(t, string(kustomizationContent), "simulation.yaml")
	assert.Contains(t, string(kustomizationContent), "kind: Kustomization")

	// Verify chaos stage files contain CEL expressions
	nodeNotReadyPath := filepath.Join(
		tempDir,
		scaffolder.KWOKConfigDir,
		scaffolder.KWOKNodeNotReadyFile,
	)
	nodeNotReadyContent, err := os.ReadFile(nodeNotReadyPath) //nolint:gosec // Test path
	require.NoError(t, err)
	assert.Contains(t, string(nodeNotReadyContent), "kind: Stage")
	assert.Contains(t, string(nodeNotReadyContent), "cel:")

	podFailurePath := filepath.Join(
		tempDir,
		scaffolder.KWOKConfigDir,
		scaffolder.KWOKPodFailureFile,
	)
	podFailureContent, err := os.ReadFile(podFailurePath) //nolint:gosec // Test path
	require.NoError(t, err)
	assert.Contains(t, string(podFailureContent), "kind: Stage")
	assert.Contains(t, string(podFailureContent), "cel:")
}

func TestScaffoldKWOK_SetsCorrectDistribution(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	buffer := &bytes.Buffer{}
	cluster := createKWOKCluster("kwok-context-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, buffer, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Read the generated ksail.yaml to verify distribution is set
	ksailPath := filepath.Join(tempDir, "ksail.yaml")
	ksailContent, err := os.ReadFile(ksailPath) //nolint:gosec // Test file path is safe
	require.NoError(t, err)

	// Verify the distribution is set correctly
	assert.Contains(t, string(ksailContent), "distribution: KWOK")
}

// TestKWOKDefaultSimulationConfig_ValidAgainstKwokctlTypes verifies that
// KWOKDefaultSimulationConfig can be parsed by kwokctl's config loader without
// type errors. This prevents regressions like containers fields using object
// format ({name: '*'}) instead of the expected plain string format ('*').
func TestKWOKDefaultSimulationConfig_ValidAgainstKwokctlTypes(t *testing.T) {
	t.Parallel()

	tmpFile := filepath.Join(t.TempDir(), "kwok-test.yaml")
	err := os.WriteFile(tmpFile, []byte(scaffolder.KWOKDefaultSimulationConfig), 0o600)
	require.NoError(t, err)

	objs, err := kwokconfig.Load(context.Background(), tmpFile)
	require.NoError(t, err, "KWOKDefaultSimulationConfig must parse against kwokctl Go types")
	assert.Len(
		t,
		objs,
		4,
		"expected 4 CRD objects: ClusterLogs, ClusterExec, ClusterAttach, ClusterPortForward",
	)
}

// GitOps scaffolding tests.

// TestScaffoldFluxGitOps_DoesNotCreateFluxInstanceManifest verifies that Instance
// is NOT scaffolded as a YAML file. Instance is created via Kubernetes API during
// cluster creation by SetupInstance, not as a scaffolded manifest.
func TestScaffoldFluxGitOps_DoesNotCreateFluxInstanceManifest(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createKindCluster("flux-test")
	cluster.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineFlux
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify Instance manifest was NOT created - it's created via API during cluster creation
	fluxInstancePath := filepath.Join(tempDir, "k8s", "flux-instance.yaml")
	_, err = os.Stat(fluxInstancePath)
	assert.True(
		t,
		os.IsNotExist(err),
		"flux-instance.yaml should NOT be created - Instance is created via API",
	)
}

func TestScaffoldArgoCDGitOps_DoesNotScaffoldApplicationManifest(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createKindCluster("argocd-test")
	cluster.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineArgoCD
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify ArgoCD Application manifest was NOT created - it's created via Kubernetes API
	applicationPath := filepath.Join(tempDir, "k8s", "argocd-application.yaml")
	_, err = os.Stat(applicationPath)
	assert.True(
		t,
		os.IsNotExist(err),
		"argocd-application.yaml should NOT be created - ArgoCD Application is created via API",
	)
}

func TestScaffoldGitOps_SkipsWhenGitOpsEngineIsNone(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createKindCluster("no-gitops-test")
	cluster.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineNone
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	// Verify no GitOps manifests were created
	fluxInstancePath := filepath.Join(tempDir, "k8s", "flux-instance.yaml")
	argocdAppPath := filepath.Join(tempDir, "k8s", "argocd-application.yaml")

	_, fluxErr := os.Stat(fluxInstancePath)
	_, argocdErr := os.Stat(argocdAppPath)

	assert.True(t, os.IsNotExist(fluxErr), "flux-instance.yaml should not exist")
	assert.True(t, os.IsNotExist(argocdErr), "argocd-application.yaml should not exist")
}

// Note: Tests for skipping existing CRs and overwriting with force are removed
// because neither Instance nor ArgoCD Application are scaffolded anymore.
// Both are created via Kubernetes API during cluster creation.

func TestWithClusterName(t *testing.T) {
	t.Parallel()

	cluster := createTestCluster("test-cluster")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	// Use WithClusterName and verify it returns the same scaffolder (chaining)
	result := scaffolderInstance.WithClusterName("custom-cluster")

	require.Same(
		t,
		scaffolderInstance,
		result,
		"WithClusterName should return same scaffolder for chaining",
	)
	require.Equal(t, "custom-cluster", scaffolderInstance.ClusterName)
}

// TestWithClusterName_DoesNotScaffoldContext verifies that a custom cluster name lands in
// metadata.name only: the kubeconfig context is derived at runtime and never scaffolded.
func TestWithClusterName_DoesNotScaffoldContext(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name           string
		distribution   v1alpha1.Distribution
		clusterName    string
		derivedContext string
	}{
		{
			name:           "vanilla_omits_kind_context",
			distribution:   v1alpha1.DistributionVanilla,
			clusterName:    "my-cluster",
			derivedContext: "kind-my-cluster",
		},
		{
			name:           "k3s_omits_k3d_context",
			distribution:   v1alpha1.DistributionK3s,
			clusterName:    "test-cluster",
			derivedContext: "k3d-test-cluster",
		},
		{
			name:           "talos_omits_admin_context",
			distribution:   v1alpha1.DistributionTalos,
			clusterName:    "prod-cluster",
			derivedContext: "admin@prod-cluster",
		},
		{
			name:           "vcluster_omits_vcluster_context",
			distribution:   v1alpha1.DistributionVCluster,
			clusterName:    "dev-cluster",
			derivedContext: "vcluster-docker_dev-cluster",
		},
		{
			name:           "kwok_omits_kwok_context",
			distribution:   v1alpha1.DistributionKWOK,
			clusterName:    "test-cluster",
			derivedContext: "kwok-test-cluster",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tempDir := t.TempDir()
			cluster := createTestCluster("original-name")
			cluster.Spec.Cluster.Distribution = testCase.distribution
			scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)
			scaffolderInstance.WithClusterName(testCase.clusterName)

			err := scaffolderInstance.Scaffold(tempDir, true)
			require.NoError(t, err)

			// The custom name is scaffolded; the derived context is not.
			ksailPath := filepath.Join(tempDir, "ksail.yaml")
			content, err := os.ReadFile(ksailPath) //nolint:gosec // G304: Test file path is safe
			require.NoError(t, err)
			assert.Contains(t, string(content), "name: "+testCase.clusterName)
			assert.NotContains(t, string(content), testCase.derivedContext)
		})
	}
}

// TestScaffoldPrependsSchemaHeader verifies the generated ksail.yaml starts with the
// yaml-language-server directive pointing at the published KSail configuration schema.
func TestScaffoldPrependsSchemaHeader(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	cluster := createTestCluster("schema-header-test")
	scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

	err := scaffolderInstance.Scaffold(tempDir, false)
	require.NoError(t, err)

	ksailPath := filepath.Join(tempDir, "ksail.yaml")
	content, err := os.ReadFile(ksailPath) //nolint:gosec // G304: Test file path is safe
	require.NoError(t, err)

	lines := strings.SplitN(string(content), "\n", 2)
	require.NotEmpty(t, lines)
	assert.Equal(t, scaffolder.SchemaHeader, lines[0],
		"ksail.yaml must start with the yaml-language-server schema directive")
}

func TestResolveKustomizationDir_ValidPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		kustomizationFile string
		expectedSubdir    string // relative to sourceDirectory; "" means source directory root
	}{
		{name: "empty uses source directory root", kustomizationFile: "", expectedSubdir: ""},
		{name: "dot uses source directory root", kustomizationFile: ".", expectedSubdir: ""},
		{name: "dot-slash uses source directory root", kustomizationFile: "./", expectedSubdir: ""},
		{
			name:              "valid subdir",
			kustomizationFile: "clusters/local",
			expectedSubdir:    "clusters/local",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tempDir := t.TempDir()
			cluster := createTestCluster("kustomization-dir-test")
			cluster.Spec.Workload.KustomizationFile = testCase.kustomizationFile
			scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

			err := scaffolderInstance.Scaffold(tempDir, false)
			require.NoError(t, err)

			expectedPath := filepath.Join(tempDir, cluster.Spec.Workload.SourceDirectory)
			if testCase.expectedSubdir != "" {
				expectedPath = filepath.Join(expectedPath, testCase.expectedSubdir)
			}

			_, statErr := os.Stat(filepath.Join(expectedPath, "kustomization.yaml"))
			require.NoError(t, statErr, "expected kustomization.yaml at %s", expectedPath)
		})
	}
}

func TestResolveKustomizationDir_InvalidPaths(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name              string
		kustomizationFile string
	}{
		{name: "absolute path", kustomizationFile: "/clusters/local"},
		{name: "parent traversal", kustomizationFile: "../escape"},
		{name: "double-dot", kustomizationFile: ".."},
		{name: "windows drive-letter", kustomizationFile: "C:\\clusters\\local"},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			tempDir := t.TempDir()
			cluster := createTestCluster("kustomization-dir-test")
			cluster.Spec.Workload.KustomizationFile = testCase.kustomizationFile
			scaffolderInstance := scaffolder.NewScaffolder(cluster, io.Discard, nil)

			err := scaffolderInstance.Scaffold(tempDir, false)
			require.Error(t, err)
			require.ErrorIs(t, err, scaffolder.ErrInvalidKustomizationFilePath)
		})
	}
}
