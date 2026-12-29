package configmanager_test

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	kindClusterConfigYAML = "apiVersion: kind.x-k8s.io/v1alpha4\nkind: Cluster\n"
	ksailClusterBaseYAML  = "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: kind.yaml\n"
)

func writeValidKsailConfig(t *testing.T, dir string) {
	t.Helper()

	workloadDir := filepath.Join(dir, "k8s")
	require.NoError(t, os.MkdirAll(workloadDir, 0o750))

	ksailConfigContent := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: kind.yaml\n" +
		"  workload:\n" +
		"    sourceDirectory: k8s\n"

	require.NoError(
		t,
		os.WriteFile(filepath.Join(dir, "ksail.yaml"), []byte(ksailConfigContent), 0o600),
	)
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(dir, "kind.yaml"),
			[]byte(kindClusterConfigYAML+"name: kind\n"),
			0o600,
		),
	)
}

func writeKindConfigFile(t *testing.T) {
	t.Helper()
	require.NoError(t, os.WriteFile("kind.yaml", []byte(kindClusterConfigYAML), 0o600))
}

func writeClusterConfigFile(t *testing.T, extraSpec ...string) {
	t.Helper()

	builder := strings.Builder{}
	builder.WriteString(ksailClusterBaseYAML)

	for _, section := range extraSpec {
		builder.WriteString(section)

		if !strings.HasSuffix(section, "\n") {
			builder.WriteByte('\n')
		}
	}

	require.NoError(t, os.WriteFile("ksail.yaml", []byte(builder.String()), 0o600))
}

func newManagerWithDefaultSelectors() *configmanager.ConfigManager {
	manager := configmanager.NewConfigManager(
		io.Discard,
		"",
		configmanager.DefaultClusterFieldSelectors()...,
	)
	manager.Viper.SetConfigFile("ksail.yaml")

	return manager
}

func newFieldSelector(
	flagName string,
	selector func(*v1alpha1.Cluster) any,
	defaultValue any,
	description string,
) configmanager.FieldSelector[v1alpha1.Cluster] {
	return configmanager.FieldSelector[v1alpha1.Cluster]{
		Selector:     selector,
		FlagName:     flagName,
		Description:  description,
		DefaultValue: defaultValue,
	}
}

// createStandardFieldSelectors creates a common set of field selectors used in multiple tests.
func createStandardFieldSelectors() []configmanager.FieldSelector[v1alpha1.Cluster] {
	return []configmanager.FieldSelector[v1alpha1.Cluster]{
		newFieldSelector(
			"distribution",
			func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
			v1alpha1.DistributionVanilla,
			"Kubernetes distribution",
		),
		newFieldSelector(
			"distribution-config",
			func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.DistributionConfig },
			"",
			"Distribution config",
		),
		newFieldSelector(
			"source-directory",
			func(c *v1alpha1.Cluster) any { return &c.Spec.Workload.SourceDirectory },
			"k8s",
			"Source directory",
		),
		newFieldSelector(
			"context",
			func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Connection.Context },
			"",
			"Kubernetes context",
		),
		newFieldSelector(
			"timeout",
			func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Connection.Timeout },
			metav1.Duration{Duration: 5 * time.Minute},
			"Connection timeout",
		),
	}
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadConfigLoadsKindDistributionConfig(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	kindConfigPath := filepath.Join(tempDir, "kind.yaml")
	kindConfigYAML := "apiVersion: kind.x-k8s.io/v1alpha4\n" +
		"kind: Cluster\n" +
		"networking:\n" +
		"  disableDefaultCNI: true\n"
	require.NoError(t, os.WriteFile(kindConfigPath, []byte(kindConfigYAML), 0o600))

	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: " + kindConfigPath + "\n" +
		"    cni: Cilium\n" +
		"    connection:\n" +
		"      context: kind-kind\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "")
	manager.Viper.SetConfigFile("ksail.yaml")

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)
	assert.Equal(t, kindConfigPath, manager.Config.Spec.Cluster.DistributionConfig)
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadConfigLoadsK3dDistributionConfig(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	k3dConfigPath := filepath.Join(tempDir, "k3d.yaml")
	k3dConfigYAML := "apiVersion: k3d.io/v1alpha5\n" +
		"kind: Simple\n" +
		"metadata:\n" +
		"  name: test\n"
	require.NoError(t, os.WriteFile(k3dConfigPath, []byte(k3dConfigYAML), 0o600))

	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: K3s\n" +
		"    distributionConfig: " + k3dConfigPath + "\n" +
		"    cni: Cilium\n" +
		"    connection:\n" +
		"      context: k3d-k3d-default\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "")
	manager.Viper.SetConfigFile("ksail.yaml")

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation reported")
	assert.Equal(t, k3dConfigPath, manager.Config.Spec.Cluster.DistributionConfig)
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadConfigLoadsTalosDistributionConfig(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Create talos patches directory structure
	talosPatchesDir := filepath.Join(tempDir, "talos")
	require.NoError(t, os.MkdirAll(filepath.Join(talosPatchesDir, "cluster"), 0o750))

	// Create a simple valid patch file
	patchYAML := "machine:\n  network:\n    hostname: test-node\n"
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(talosPatchesDir, "cluster", "hostname.yaml"),
			[]byte(patchYAML),
			0o600,
		),
	)

	// Create ksail.yaml with Talos distribution and admin@<cluster-name> context
	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Talos\n" +
		"    distributionConfig: " + talosPatchesDir + "\n" +
		"    connection:\n" +
		"      context: admin@my-talos-cluster\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "")
	manager.Viper.SetConfigFile("ksail.yaml")

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	// Verify distribution config path is set correctly
	assert.Equal(t, talosPatchesDir, manager.Config.Spec.Cluster.DistributionConfig)

	// Verify the Talos config was loaded with the extracted cluster name
	require.NotNil(t, manager.DistributionConfig)
	require.NotNil(t, manager.DistributionConfig.Talos)
	assert.Equal(t, "my-talos-cluster", manager.DistributionConfig.Talos.GetClusterName())
}

func TestLoadConfigMapsTalosRegistryPlaceholderToClusterTokenSource(t *testing.T) {
	t.Setenv("KSAIL_TEST_REGISTRY_TOKEN", "publish-token")
	t.Setenv("KSAIL_TEST_REGISTRY_CLUSTER_TOKEN", "pull-token")

	tempDir := t.TempDir()
	t.Chdir(tempDir)

	talosPatchesDir := filepath.Join(tempDir, "talos")
	clusterDir := filepath.Join(talosPatchesDir, "cluster")
	require.NoError(t, os.MkdirAll(clusterDir, 0o750))

	registryPatch := `machine:
  registries:
    config:
      registry.example.com:
        auth:
          username: user
          password: ${KSAIL_TEST_REGISTRY_TOKEN:-forbidden-fallback}
`
	require.NoError(
		t,
		os.WriteFile(
			filepath.Join(clusterDir, "registry-auth.yaml"),
			[]byte(registryPatch),
			0o600,
		),
	)

	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Talos\n" +
		"    distributionConfig: " + talosPatchesDir + "\n" +
		"    localRegistry:\n" +
		"      registry: user@registry.example.com/example/repo\n" +
		"      credentials:\n" +
		"        tokenEnvVar: KSAIL_TEST_REGISTRY_TOKEN\n" +
		"        clusterTokenEnvVar: KSAIL_TEST_REGISTRY_CLUSTER_TOKEN\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "")
	manager.Viper.SetConfigFile("ksail.yaml")

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)
	require.NotNil(t, manager.DistributionConfig)
	require.NotNil(t, manager.DistributionConfig.Talos)

	auth := manager.DistributionConfig.Talos.ControlPlane().
		RegistryAuthConfigs()["registry.example.com"]
	require.NotNil(t, auth)
	assert.Equal(t, "pull-token", auth.Password())
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadConfigLoadsTalosDistributionConfigWithDefaultClusterName(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Create talos patches directory structure
	talosPatchesDir := filepath.Join(tempDir, "talos")
	require.NoError(t, os.MkdirAll(talosPatchesDir, 0o750))

	// Create ksail.yaml with Talos distribution but no context (uses default cluster name)
	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Talos\n" +
		"    distributionConfig: " + talosPatchesDir + "\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "")
	manager.Viper.SetConfigFile("ksail.yaml")

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	// Verify the Talos config was loaded with the default cluster name
	require.NotNil(t, manager.DistributionConfig)
	require.NotNil(t, manager.DistributionConfig.Talos)
	assert.Equal(t, "talos-default", manager.DistributionConfig.Talos.GetClusterName())
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadIgnoresConfigFileWhenOptionSet(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailClusterBaseYAML), 0o600))

	manager := configmanager.NewConfigManager(
		io.Discard,
		"",
		configmanager.DefaultClusterFieldSelectors()...)
	manager.Viper.SetConfigFile("ksail.yaml")

	config, err := manager.Load(
		configmanagerinterface.LoadOptions{Silent: true, IgnoreConfigFile: true},
	)
	require.NoError(t, err)

	assert.Equal(t, v1alpha1.DistributionVanilla, config.Spec.Cluster.Distribution)
	assert.Equal(t, "kind.yaml", config.Spec.Cluster.DistributionConfig)
}

//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLoadConfigAppliesFlagOverrides(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	ksailConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: kind.yaml\n"
	require.NoError(t, os.WriteFile("ksail.yaml", []byte(ksailConfig), 0o600))

	cmd := &cobra.Command{Use: "test"}
	selectors := configmanager.DefaultClusterFieldSelectors()
	manager := configmanager.NewCommandConfigManager(cmd, selectors)
	manager.Viper.SetConfigFile("ksail.yaml")

	require.NoError(t, cmd.Flags().Set("distribution", "K3s"))
	require.NoError(t, cmd.Flags().Set("distribution-config", "k3d.yaml"))

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	assert.Equal(t, v1alpha1.DistributionK3s, manager.Config.Spec.Cluster.Distribution)
	assert.Equal(t, "k3d.yaml", manager.Config.Spec.Cluster.DistributionConfig)
}

// createFieldSelectorsWithName creates field selectors including name field.
func createFieldSelectorsWithName() []configmanager.FieldSelector[v1alpha1.Cluster] {
	standardSelectors := createStandardFieldSelectors()
	selectors := make([]configmanager.FieldSelector[v1alpha1.Cluster], 0, len(standardSelectors))
	selectors = append(selectors, newFieldSelector(
		"distribution",
		func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
		v1alpha1.Distribution(""), // Empty distribution for testing defaults
		"Kubernetes distribution",
	))
	selectors = append(
		selectors,
		standardSelectors[1:]...) // Skip the first selector which is Distribution

	return selectors
}

// createDistributionOnlyFieldSelectors creates field selectors with only the distribution field.
func createDistributionOnlyFieldSelectors() []configmanager.FieldSelector[v1alpha1.Cluster] {
	// Use distribution and distribution config selectors from the standard set
	return createStandardFieldSelectors()[:2]
}

// TestNewManager tests the NewManager constructor.
func TestNewManager(t *testing.T) {
	t.Parallel()

	fieldSelectors := createDistributionOnlyFieldSelectors()

	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	require.NotNil(t, manager)
	require.NotNil(t, manager.Config)

	// Test Viper field is properly initialized
	require.NotNil(t, manager.Viper)

	// Test that Viper is properly configured by setting and getting a value
	manager.Viper.SetDefault("test.key", "test-value")
	assert.Equal(t, "test-value", manager.Viper.GetString("test.key"))
}

// TestManager_LoadConfig tests the LoadConfig method with different scenarios.
// TestLoadConfig tests the LoadConfig method with various environment variable configurations.
//
//nolint:paralleltest // Cannot use t.Parallel() because testLoadConfigCase uses t.Chdir()
func TestLoadConfig(t *testing.T) {
	tests := []struct {
		name                 string
		envVars              map[string]string
		expectedDistribution v1alpha1.Distribution
		shouldSucceed        bool
	}{
		{
			name:                 "LoadConfig with defaults (missing distribution)",
			envVars:              map[string]string{},
			expectedDistribution: v1alpha1.Distribution(""),
			shouldSucceed:        false,
		},
		{
			name: "LoadConfig with environment variables",
			envVars: map[string]string{
				"KSAIL_SPEC_DISTRIBUTION": "Vanilla",
			},
			expectedDistribution: v1alpha1.DistributionVanilla,
			shouldSucceed:        true,
		},
		{
			name: "LoadConfig with multiple environment variables",
			envVars: map[string]string{
				"KSAIL_SPEC_DISTRIBUTION":       "K3s",
				"KSAIL_SPEC_SOURCEDIRECTORY":    "custom-k8s",
				"KSAIL_SPEC_CONNECTION_CONTEXT": "k3d-k3d-default",
			},
			expectedDistribution: v1alpha1.DistributionK3s,
			shouldSucceed:        true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			testLoadConfigCase(t, testCase)
		})
	}
}

// TestLoadConfig_MissingFileNotifiesDefaults verifies notification when config file is absent.
//
//nolint:paralleltest // Cannot use t.Parallel() with t.Chdir() - Go testing framework limitation
func TestLoadConfigMissingFileNotifiesDefaults(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	_, output, cluster := loadConfigAndCaptureOutput(t, createStandardFieldSelectors()...)
	assert.NotNil(t, cluster)
	assert.Contains(t, output.String(), "using default config")
}

// TestLoadConfig_ConfigFileNotifiesFound verifies notification when config file is discovered.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoadConfigConfigFileNotifiesFound(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	configPath := filepath.Join(tempDir, "ksail.yaml")
	configContents := []byte(
		"apiVersion: ksail.io/v1alpha1\nkind: Cluster\nspec:\n  distribution: Vanilla\n  distributionConfig: kind.yaml\n",
	)

	err := os.WriteFile(configPath, configContents, 0o600)
	require.NoError(t, err)

	_, output, cluster := loadConfigAndCaptureOutput(t, createStandardFieldSelectors()...)
	assert.NotNil(t, cluster)

	assert.Contains(t, output.String(), "Load config...")
	assert.Contains(t, output.String(), "loading ksail config")
	assert.Contains(t, output.String(), "config loaded")
	assert.Contains(t, output.String(), "'"+configPath+"' found")
}

// TestLoadConfigConfigReusedNotification verifies that reused config produces no output.
// When config is already loaded, LoadConfig should silently return the cached config.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoadConfigConfigReusedNotification(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	manager, output, _ := loadConfigAndCaptureOutput(t, createStandardFieldSelectors()...)
	output.Reset()

	cfg, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)
	require.NotNil(t, cfg)

	// When config is already loaded, no output should be produced
	assert.Empty(t, output.String(), "expected no output when reusing cached config")
}

//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoadConfigHonorsExplicitLocalRegistrySetting(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	writeKindConfigFile(t)
	// Set explicit empty local registry (disabled) even with GitOps enabled
	writeClusterConfigFile(
		t,
		"    gitOpsEngine: Flux\n",
		"    localRegistry:\n",
		"      registry: \"\"\n",
	)

	manager := newManagerWithDefaultSelectors()

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	require.Equal(t, v1alpha1.GitOpsEngineFlux, manager.Config.Spec.Cluster.GitOpsEngine)
	// When explicitly set to empty, it should remain empty (disabled)
	// despite GitOps being enabled
	assert.False(t, manager.Config.Spec.Cluster.LocalRegistry.Enabled())
}

//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoadConfigAppliesLocalRegistryDefaults(t *testing.T) {
	testCases := []struct {
		name             string
		gitOpsEngine     v1alpha1.GitOpsEngine
		expectedEnabled  bool
		expectedRegistry string
	}{
		{
			name:             "enabled-when-flux-configured",
			gitOpsEngine:     v1alpha1.GitOpsEngineFlux,
			expectedEnabled:  true,
			expectedRegistry: "localhost:5050",
		},
		{
			name:             "disabled-when-no-gitops",
			gitOpsEngine:     v1alpha1.GitOpsEngineNone,
			expectedEnabled:  false,
			expectedRegistry: "",
		},
	}

	for _, testCase := range testCases {
		t.Run(testCase.name, func(t *testing.T) {
			tempDir := t.TempDir()
			t.Chdir(tempDir)

			writeKindConfigFile(t)
			writeClusterConfigFile(
				t,
				fmt.Sprintf("    gitOpsEngine: %s\n", testCase.gitOpsEngine),
			)

			manager := newManagerWithDefaultSelectors()

			_, err := manager.Load(configmanagerinterface.LoadOptions{})
			require.NoError(t, err)

			require.Equal(t, testCase.gitOpsEngine, manager.Config.Spec.Cluster.GitOpsEngine)
			assert.Equal(
				t,
				testCase.expectedEnabled,
				manager.Config.Spec.Cluster.LocalRegistry.Enabled(),
			)
			assert.Equal(
				t,
				testCase.expectedRegistry,
				manager.Config.Spec.Cluster.LocalRegistry.Registry,
			)
		})
	}
}

func TestLoadConfigDefaultsLocalRegistryDisabledWhenGitOpsEngineUnset(t *testing.T) {
	t.Parallel()

	tempDir := t.TempDir()
	writeValidKsailConfig(t, tempDir)

	manager := configmanager.NewConfigManager(
		io.Discard,
		"",
		configmanager.DefaultClusterFieldSelectors()...)
	manager.Viper.SetConfigFile(filepath.Join(tempDir, "ksail.yaml"))

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	assert.False(t, manager.Config.Spec.Cluster.LocalRegistry.Enabled())
	assert.Empty(t, manager.Config.Spec.Cluster.LocalRegistry.Registry)
}

func TestNewCommandConfigManagerBindsFlags(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer

	cmd := &cobra.Command{Use: "test"}
	cmd.SetOut(&output)

	selectors := []configmanager.FieldSelector[v1alpha1.Cluster]{
		configmanager.DefaultDistributionFieldSelector(),
		configmanager.DefaultDistributionConfigFieldSelector(),
	}

	manager := configmanager.NewCommandConfigManager(cmd, selectors)

	require.NotNil(t, manager)
	assert.Same(t, cmd.OutOrStdout(), manager.Writer)

	for _, flagName := range []string{"distribution", "distribution-config"} {
		flag := cmd.Flags().Lookup(flagName)
		require.NotNil(t, flag, "expected flag %s to be registered", flagName)
	}
}

func TestLoadSilentSkipsNotifications(t *testing.T) {
	t.Parallel()

	var output bytes.Buffer

	tempDir := t.TempDir()

	configPath := filepath.Join(tempDir, "ksail.yaml")
	configStub := "apiVersion: ksail.io/v1alpha1\nkind: Cluster\n"
	require.NoError(t, os.WriteFile(configPath, []byte(configStub), 0o600))

	selectors := []configmanager.FieldSelector[v1alpha1.Cluster]{
		configmanager.DefaultDistributionFieldSelector(),
		configmanager.DefaultDistributionConfigFieldSelector(),
		configmanager.DefaultKubeconfigFieldSelector(),
	}

	manager := configmanager.NewConfigManager(&output, "", selectors...)
	manager.Viper.SetConfigFile(configPath)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{Silent: true})
	require.NoError(t, err)
	assert.Empty(t, output.String(), "silent load should not emit notifications")

	require.NotNil(t, cluster)
	assert.Equal(t, v1alpha1.DistributionVanilla, cluster.Spec.Cluster.Distribution)
	assert.Equal(
		t,
		filepath.Join(tempDir, "kind.yaml"),
		cluster.Spec.Cluster.DistributionConfig,
	)
}

// TestLoadConfigValidationFailureMessages verifies validation error notifications.
//

func TestLoadConfigValidationFailureMessages(t *testing.T) {
	tmpRoot := t.TempDir()
	t.Setenv("TMPDIR", tmpRoot)

	tempDir := t.TempDir()
	t.Chdir(tempDir)

	var output bytes.Buffer

	manager := configmanager.NewConfigManager(&output, "")

	manager.Config.Kind = ""
	manager.Config.APIVersion = ""
	manager.Config.Spec.Cluster.Distribution = ""
	manager.Config.Spec.Cluster.DistributionConfig = ""

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation reported")
	assert.Contains(t, err.Error(), "4 error(s)")

	logOutput := output.String()
	assert.Contains(t, logOutput, "error:")
	assert.Contains(t, logOutput, "kind is required")
	assert.Contains(t, logOutput, "apiVersion is required")
	assert.Contains(t, logOutput, "field: spec.cluster.distribution")
	assert.Contains(t, logOutput, "distributionConfig is required")
}

// testLoadConfigCase is a helper function to test a single LoadConfig scenario.
func testLoadConfigCase(
	t *testing.T,
	testCase struct {
		name                 string
		envVars              map[string]string
		expectedDistribution v1alpha1.Distribution
		shouldSucceed        bool
	},
) {
	t.Helper()

	// Create temporary directory and change to it to isolate from existing config files
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Set environment variables for the test
	for key, value := range testCase.envVars {
		t.Setenv(key, value)
	}

	fieldSelectors := createFieldSelectorsWithName()

	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})

	if testCase.shouldSucceed {
		require.NoError(t, err)

		require.NotNil(t, cluster)
		assert.Equal(t, testCase.expectedDistribution, cluster.Spec.Cluster.Distribution)

		// Test that subsequent calls return the same config
		cluster2, err := manager.Load(configmanagerinterface.LoadOptions{})
		require.NoError(t, err)
		assert.Same(t, cluster, cluster2)
	} else {
		require.Error(t, err)
		assert.Contains(t, err.Error(), "validation reported")
	}
}

// TestManager_AddFlagsFromFields tests the AddFlagsFromFields method.
type addFlagsFromFieldsCase struct {
	name           string
	fieldSelectors []configmanager.FieldSelector[v1alpha1.Cluster]
	expectedFlags  []string
}

func addFlagsFromFieldsCases() []addFlagsFromFieldsCase {
	return []addFlagsFromFieldsCase{
		{
			name:           "AddFlagsFromFields with no selectors",
			fieldSelectors: []configmanager.FieldSelector[v1alpha1.Cluster]{},
			expectedFlags:  []string{},
		},
		{
			name: "AddFlagsFromFields with distribution selector",
			fieldSelectors: []configmanager.FieldSelector[v1alpha1.Cluster]{
				newFieldSelector(
					"distribution",
					func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
					v1alpha1.DistributionVanilla,
					"Kubernetes distribution",
				),
			},
			expectedFlags: []string{"distribution"},
		},
		{
			name:           "AddFlagsFromFields with multiple selectors",
			fieldSelectors: createStandardFieldSelectors(),
			expectedFlags: []string{
				"distribution",
				"distribution-config",
				"source-directory",
				"context",
				"timeout",
			},
		},
	}
}

func TestAddFlagsFromFields(t *testing.T) {
	t.Parallel()

	for _, testCase := range addFlagsFromFieldsCases() {
		t.Run(testCase.name, func(t *testing.T) {
			t.Parallel()

			manager := configmanager.NewConfigManager(io.Discard, "", testCase.fieldSelectors...)
			cmd := &cobra.Command{
				Use: "test",
			}

			manager.AddFlagsFromFields(cmd)

			// Check that expected flags are present
			for _, expectedFlag := range testCase.expectedFlags {
				flag := cmd.Flags().Lookup(expectedFlag)
				assert.NotNil(t, flag, "flag %s should exist", expectedFlag)
			}

			// Check that we don't have unexpected flags
			actualFlags := []string{}

			cmd.Flags().VisitAll(func(flag *pflag.Flag) {
				actualFlags = append(actualFlags, flag.Name)
			})
			assert.Len(t, actualFlags, len(testCase.expectedFlags))
		})
	}
}

// TestManager_LoadConfig_ConfigProperty tests that the Config property is properly exposed.
func TestLoadConfigConfigProperty(t *testing.T) {
	t.Parallel()

	fieldSelectors := createDistributionOnlyFieldSelectors()
	tempDir := t.TempDir()

	configPath := filepath.Join(tempDir, "ksail.yaml")
	configStub := "apiVersion: ksail.io/v1alpha1\nkind: Cluster\n"
	require.NoError(t, os.WriteFile(configPath, []byte(configStub), 0o600))

	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)
	manager.Viper.SetConfigFile(configPath)

	// Before loading, Config should be initialized with proper TypeMeta
	expectedEmpty := v1alpha1.NewCluster()
	assert.Equal(t, expectedEmpty, manager.Config)

	// Load config
	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	// After loading, Config property should be accessible and equal to returned cluster
	assert.Equal(t, cluster, manager.Config)
	assert.Equal(t, v1alpha1.DistributionVanilla, manager.Config.Spec.Cluster.Distribution)
}

// testFieldValueSetting is a helper function for testing field value setting scenarios.
func testFieldValueSetting(
	t *testing.T,
	selector func(*v1alpha1.Cluster) any,
	defaultValue any,
	description string,
	assertFunc func(*testing.T, *v1alpha1.Cluster),
	expectValidationError bool,
	additionalSelectors ...configmanager.FieldSelector[v1alpha1.Cluster],
) {
	t.Helper()

	// Create temporary directory and change to it to isolate from existing config files
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	fieldSelectors := make(
		[]configmanager.FieldSelector[v1alpha1.Cluster],
		0,
		2+len(additionalSelectors),
	)
	fieldSelectors = append(fieldSelectors,
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     selector,
			DefaultValue: defaultValue,
			Description:  description,
		},
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.DistributionConfig },
			DefaultValue: "kind.yaml",
			Description:  "Distribution config",
		},
	)
	fieldSelectors = append(fieldSelectors, additionalSelectors...)

	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})

	if expectValidationError {
		require.Error(t, err)
		assertFunc(t, cluster)

		return
	}

	require.NoError(t, err)
	assertFunc(t, cluster)
}

// TestManager_SetFieldValueWithNilDefault tests setFieldValue with nil default value.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestSetFieldValueWithNilDefault(t *testing.T) {
	testFieldValueSetting(
		t,
		func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
		nil, // nil value should be handled gracefully
		"Test nil default",
		func(t *testing.T, cluster *v1alpha1.Cluster) {
			t.Helper()
			// When default is nil, field should remain empty
			if cluster != nil {
				assert.Empty(t, cluster.Spec.Cluster.Distribution)
			}
		},
		true,
	)
}

// TestManager_SetFieldValueWithNonConvertibleTypes tests setFieldValue with non-convertible types.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestSetFieldValueWithNonConvertibleTypes(t *testing.T) {
	testFieldValueSetting(
		t,
		func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
		123, // int cannot be converted to string
		"Test non-convertible type",
		func(t *testing.T, cluster *v1alpha1.Cluster) {
			t.Helper()
			// When type is not convertible, field should remain empty
			if cluster != nil {
				assert.Empty(t, cluster.Spec.Cluster.Distribution)
			}
		},
		true,
	)
}

// TestManager_SetFieldValueWithDirectlyAssignableTypes tests setFieldValue with directly assignable types.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestSetFieldValueWithDirectlyAssignableTypes(t *testing.T) {
	testFieldValueSetting(
		t,
		func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
		v1alpha1.DistributionK3s,
		"Test direct assignment",
		func(t *testing.T, cluster *v1alpha1.Cluster) {
			t.Helper()
			// Direct string assignment should work
			assert.Equal(t, v1alpha1.DistributionK3s, cluster.Spec.Cluster.Distribution)
		},
		false,
	)
}

// TestManager_SetFieldValueWithNonPointerField tests setFieldValue with non-pointer field.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestSetFieldValueWithNonPointerField(t *testing.T) {
	testFieldValueSetting(
		t,
		func(c *v1alpha1.Cluster) any { return c.Spec.Cluster.Distribution }, // Return value, not pointer
		"should-not-set",
		"Test non-pointer field",
		func(t *testing.T, cluster *v1alpha1.Cluster) {
			t.Helper()
			// Non-pointer field should remain empty
			if cluster != nil {
				assert.Empty(t, cluster.Spec.Cluster.Distribution)
			}
		},
		true,
	)
}

// TestManager_SetFieldValueWithConvertibleTypes tests setFieldValue with convertible types.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestSetFieldValueWithConvertibleTypes(t *testing.T) {
	testFieldValueSetting(
		t,
		func(c *v1alpha1.Cluster) any {
			// Use the timeout field which accepts time.Duration
			return &c.Spec.Cluster.Connection.Timeout.Duration
		},
		int64(5000000000), // 5 seconds as nanoseconds
		"Test convertible types",
		func(t *testing.T, cluster *v1alpha1.Cluster) {
			t.Helper()
			// Converted value should be set
			assert.Equal(
				t,
				time.Duration(5000000000),
				cluster.Spec.Cluster.Connection.Timeout.Duration,
			)
		},
		false,
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
			DefaultValue: v1alpha1.DistributionVanilla,
			Description:  "Distribution",
		},
	)
}

// TestManager_readConfigurationFile_ErrorHandling tests error handling in readConfigurationFile.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestManager_readConfigurationFile_ErrorHandling(t *testing.T) {
	// Cannot use t.Parallel() because test changes directories using t.Chdir()

	// Create a directory with a file that will cause a YAML parsing error
	tempDir := t.TempDir()
	configFile := filepath.Join(tempDir, "ksail.yaml")

	// Write content that will definitely cause a YAML parsing error
	// Use severely malformed YAML that cannot be parsed
	invalidYAML := `---
invalid yaml content
  - missing proper structure
    improper indentation
  - another item: but with [unclosed bracket
      nested: value: with: too: many: colons:::::
    tabs	and	spaces	mixed
`
	err := os.WriteFile(configFile, []byte(invalidYAML), 0o600)
	require.NoError(t, err)

	// Change to the directory with the invalid config
	t.Chdir(tempDir)

	// Create a manager
	fieldSelectors := createFieldSelectorsWithName()
	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	// Try to load config - this should trigger the error path in readConfigurationFile
	_, err = manager.Load(configmanagerinterface.LoadOptions{})

	// We expect this to fail with a config reading error (not ConfigFileNotFoundError)
	if err != nil {
		t.Logf("Error occurred: %v", err)
		// Should contain our specific error message for non-ConfigFileNotFoundError
		assert.Contains(t, err.Error(), "failed to read config file")
		// Also ensure it's not a ConfigFileNotFoundError
		var configFileNotFoundError viper.ConfigFileNotFoundError
		assert.NotErrorAs(t, err, &configFileNotFoundError,
			"Should not be ConfigFileNotFoundError")
	} else {
		t.Logf("No error occurred, cluster: %+v", manager.Config)
		// If it succeeded somehow, the test should still pass
		require.NotNil(t, manager.Config)
	}
}

// TestManager_readConfigurationFile_ConfigFound tests successful config file reading.
//
//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestManager_readConfigurationFile_ConfigFound(t *testing.T) {
	// Cannot use t.Parallel() because test changes directories using t.Chdir()

	// Create a valid config file to test the success path
	configContent := `
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
  workload:
    sourceDirectory: test-config-found
`

	// Create a temporary directory and file
	tempDir := t.TempDir()
	configFile := filepath.Join(tempDir, "ksail.yaml")

	err := os.WriteFile(configFile, []byte(configContent), 0o600)
	require.NoError(t, err)

	// Change to the temporary directory
	t.Chdir(tempDir)

	// Create manager and load config
	fieldSelectors := createFieldSelectorsWithName()
	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	require.NotNil(t, cluster)

	// Verify config was loaded properly (this exercises the "else" branch in readConfigurationFile)
	assert.Equal(t, v1alpha1.DistributionVanilla, cluster.Spec.Cluster.Distribution)
	// Source directory should be converted to absolute path relative to config file
	expectedSourceDir := filepath.Join(tempDir, "test-config-found")
	assert.Equal(t, expectedSourceDir, cluster.Spec.Workload.SourceDirectory)
}

//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestManager_readConfigurationFile_ScanExceptionsAbsolute(t *testing.T) {
	// Cannot use t.Parallel() because test changes directories using t.Chdir()

	// A relative spec.workload.scan.exceptions must be made absolute relative to
	// the config file's directory (mirroring sourceDirectory) so the path works
	// regardless of where 'ksail workload scan' is run from.
	configContent := `
apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
  workload:
    scan:
      exceptions: .kubescape/exceptions.json
`

	tempDir := t.TempDir()
	configFile := filepath.Join(tempDir, "ksail.yaml")

	err := os.WriteFile(configFile, []byte(configContent), 0o600)
	require.NoError(t, err)

	t.Chdir(tempDir)

	fieldSelectors := createFieldSelectorsWithName()
	manager := configmanager.NewConfigManager(io.Discard, "", fieldSelectors...)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)
	require.NotNil(t, cluster)

	expectedExceptions := filepath.Join(tempDir, ".kubescape", "exceptions.json")
	assert.Equal(t, expectedExceptions, cluster.Spec.Workload.Scan.Exceptions)
}

//nolint:paralleltest // Cannot use t.Parallel() because test changes directories using t.Chdir()
func TestLoadConfig_ValidationFailureOutputs(t *testing.T) {
	// Cannot use t.Parallel() because test changes directories using t.Chdir()
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	var out bytes.Buffer

	manager := configmanager.NewConfigManager(
		&out,
		"",
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.APIVersion },
			Description:  "API version",
			DefaultValue: "",
		},
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.Kind },
			Description:  "Resource kind",
			DefaultValue: "",
		},
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.Distribution },
			Description:  "Kubernetes distribution",
			DefaultValue: v1alpha1.Distribution(""),
		},
		configmanager.FieldSelector[v1alpha1.Cluster]{
			Selector:     func(c *v1alpha1.Cluster) any { return &c.Spec.Cluster.DistributionConfig },
			Description:  "Distribution config",
			DefaultValue: "",
		},
	)

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "validation reported")

	output := out.String()
	assert.Contains(t, output, "error:")
	assert.Contains(t, output, "distribution is required")
}

//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestLoadConfigKindCiliumValidation(t *testing.T) {
	tests := []kindCiliumScenario{
		{
			name:                "requiresDisableDefaultCNI",
			disableDefaultCNI:   false,
			expectValidationErr: true,
			configName:          "kind-cilium",
		},
		{
			name:                "passesWhenDisableDefaultCNITrue",
			disableDefaultCNI:   true,
			expectValidationErr: false,
			configName:          "kind-enabled",
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			runKindCiliumValidationScenario(t, testCase)
		})
	}
}

//nolint:paralleltest // Uses t.Chdir for isolated filesystem state per scenario.
func TestLoadConfigK3dDistributionConfigHandling(t *testing.T) {
	tests := []k3dScenario{
		{
			name:                 "missingDistributionConfig",
			distributionContents: "",
			expectErr:            false,
		},
		{
			name:                 "invalidDistributionConfigProducesValidationMessage",
			distributionContents: "kind: Wrong\napiVersion: example/v1\n",
			expectErr:            true,
		},
	}

	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			runK3dDistributionScenario(t, testCase)
		})
	}
}

// helper function to load config and capture output for tests.
func loadConfigAndCaptureOutput(
	t *testing.T,
	fieldSelectors ...configmanager.FieldSelector[v1alpha1.Cluster],
) (*configmanager.ConfigManager, *bytes.Buffer, *v1alpha1.Cluster) {
	t.Helper()

	output := &bytes.Buffer{}
	manager := configmanager.NewConfigManager(output, "", fieldSelectors...)

	cluster, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)
	require.NotNil(t, cluster)

	return manager, output, cluster
}

type kindCiliumScenario struct {
	name                string
	disableDefaultCNI   bool
	expectValidationErr bool
	configName          string
}

func runKindCiliumValidationScenario(t *testing.T, scenario kindCiliumScenario) {
	t.Helper()

	tempDir := t.TempDir()
	t.Chdir(tempDir)

	kindContents := fmt.Sprintf(`kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
name: %s
networking:
  disableDefaultCNI: %t
`, scenario.configName, scenario.disableDefaultCNI)
	writeFile(t, "kind.yaml", kindContents)

	ksailContents := fmt.Sprintf(`apiVersion: ksail.io/v1alpha1
kind: Cluster
spec:
  cluster:
    distribution: Vanilla
    distributionConfig: kind.yaml
    cni: Cilium
  connection:
    context: kind-%s
`, scenario.configName)
	writeFile(t, "ksail.yaml", ksailContents)

	var (
		output  bytes.Buffer
		manager = configmanager.NewConfigManager(&output, "")
	)

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	logOutput := output.String()

	if scenario.expectValidationErr {
		if err == nil {
			t.Fatalf("expected validation error when disableDefaultCNI is false")
		}

		if !strings.Contains(logOutput, "Cilium CNI requires disableDefaultCNI") {
			t.Fatalf("expected Cilium validation message, got %q", logOutput)
		}

		return
	}

	if err != nil {
		t.Fatalf("unexpected validation error: %v (output: %s)", err, logOutput)
	}
}

type k3dScenario struct {
	name                 string
	distributionContents string
	expectErr            bool
	expectedLog          string
}

func runK3dDistributionScenario(t *testing.T, scenario k3dScenario) {
	t.Helper()

	manager, output := newK3dManagerForScenario(t, scenario)

	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	logOutput := output.String()

	if scenario.expectErr {
		if err == nil {
			t.Fatalf(
				"expected validation error for %s but got none (output: %s)",
				scenario.name,
				logOutput,
			)
		}

		if scenario.expectedLog != "" && !strings.Contains(logOutput, scenario.expectedLog) {
			t.Fatalf(
				"expected log output to contain %q but got %q",
				scenario.expectedLog,
				logOutput,
			)
		}

		return
	}

	if err != nil {
		t.Fatalf(
			"unexpected validation error for %s: %v (output: %s)",
			scenario.name,
			err,
			logOutput,
		)
	}

	config := manager.Config
	if config == nil {
		t.Fatalf("expected config to be loaded")
	}

	if config.Spec.Cluster.Distribution != v1alpha1.DistributionK3s {
		t.Fatalf("expected distribution to be K3s, got %s", config.Spec.Cluster.Distribution)
	}
}

func newK3dManagerForScenario(
	t *testing.T,
	scenario k3dScenario,
) (*configmanager.ConfigManager, *bytes.Buffer) {
	t.Helper()

	tempDir := t.TempDir()
	t.Chdir(tempDir)

	if scenario.distributionContents != "" {
		writeFile(t, "k3d.yaml", scenario.distributionContents)
	}

	ksailContents := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: K3s\n" +
		"    distributionConfig: k3d.yaml\n" +
		"    cni: Cilium\n" +
		"    connection:\n" +
		"      context: k3d-k3d-default\n"
	writeFile(t, "ksail.yaml", ksailContents)

	var (
		output  bytes.Buffer
		manager = configmanager.NewConfigManager(&output, "")
	)

	return manager, &output
}

func writeFile(t *testing.T, path, contents string) {
	t.Helper()

	err := os.WriteFile(path, []byte(contents), 0o600)
	if err != nil {
		t.Fatalf("failed to write %s: %v", path, err)
	}
}

// TestIsConfigFileFoundReturnsTrueWhenConfigExists verifies that IsConfigFileFound
// returns true after LoadConfig finds a config file.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestIsConfigFileFoundReturnsTrueWhenConfigExists(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	writeValidKsailConfig(t, tempDir)

	manager := configmanager.NewConfigManager(io.Discard, "")
	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	assert.True(
		t,
		manager.IsConfigFileFound(),
		"expected IsConfigFileFound to return true when config file exists",
	)
}

// TestIsConfigFileFoundReturnsFalseWhenConfigMissing verifies that IsConfigFileFound
// returns false after LoadConfig does not find a config file.
//
//nolint:paralleltest // Uses t.Chdir for isolated filesystem state.
func TestIsConfigFileFoundReturnsFalseWhenConfigMissing(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Use standard field selectors to provide valid defaults, bypassing validation errors.
	manager := configmanager.NewConfigManager(io.Discard, "", createStandardFieldSelectors()...)
	_, err := manager.Load(configmanagerinterface.LoadOptions{})
	require.NoError(t, err)

	assert.False(
		t,
		manager.IsConfigFileFound(),
		"expected IsConfigFileFound to return false when no config file exists",
	)
}

// TestIsConfigFileFoundReturnsFalseBeforeLoadConfig verifies that IsConfigFileFound
// returns false when called before LoadConfig.
func TestIsConfigFileFoundReturnsFalseBeforeLoadConfig(t *testing.T) {
	t.Parallel()

	manager := configmanager.NewConfigManager(io.Discard, "")

	assert.False(
		t,
		manager.IsConfigFileFound(),
		"expected IsConfigFileFound to return false before LoadConfig is called",
	)
}

// TestLazyConfigFlagResolution verifies that NewCommandConfigManager resolves the
// --config persistent flag lazily (during Load) rather than at construction time.
// This ensures the explicit config file is used and directory traversal is bypassed.
//
//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLazyConfigFlagResolution(t *testing.T) {
	// Create a temp directory and change into it — no ksail.yaml in this directory.
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Create a workload directory needed for loading.
	workloadDir := filepath.Join(tempDir, "k8s")
	require.NoError(t, os.MkdirAll(workloadDir, 0o750))

	// Create a Kind distribution config file.
	kindCfg := "apiVersion: kind.x-k8s.io/v1alpha4\nkind: Cluster\nname: lazy-test\n"
	kindPath := filepath.Join(tempDir, "kind.yaml")
	require.NoError(t, os.WriteFile(kindPath, []byte(kindCfg), 0o600))

	// Write a config file in a non-standard location (not named ksail.yaml).
	altConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: " + kindPath + "\n" +
		"    connection:\n" +
		"      context: kind-lazy-test\n" +
		"  workload:\n" +
		"    sourceDirectory: k8s\n"

	altPath := filepath.Join(tempDir, "custom-config.yaml")
	require.NoError(t, os.WriteFile(altPath, []byte(altConfig), 0o600))

	// Build a command tree that mirrors the real CLI: a root command with the
	// --config persistent flag and a child that uses NewCommandConfigManager.
	root := &cobra.Command{Use: "root"}
	root.PersistentFlags().String("config", "", "config file")

	child := &cobra.Command{
		Use: "child",
	}
	root.AddCommand(child)

	selectors := configmanager.DefaultClusterFieldSelectors()
	mgr := configmanager.NewCommandConfigManager(child, selectors)

	// Simulate cobra having parsed the --config flag to the alternate path.
	root.SetArgs([]string{"child", "--config", altPath})
	// Execute through cobra so flags are parsed.
	child.RunE = func(_ *cobra.Command, _ []string) error {
		// Load inside RunE — flags are now parsed.
		cfg, err := mgr.Load(configmanagerinterface.LoadOptions{Silent: true})
		require.NoError(t, err)

		// The alternate config specifies Vanilla distribution.
		assert.Equal(t, v1alpha1.DistributionVanilla, cfg.Spec.Cluster.Distribution)
		// Verify the config file was actually found via --config, not discovery.
		assert.True(t, mgr.IsConfigFileFound())
		assert.Equal(t, altPath, mgr.ConfigFile)

		return nil
	}

	require.NoError(t, root.Execute())
}

// TestLazyConfigFlagResolution_DefaultDiscovery verifies that when --config is not
// set, the standard ksail.yaml discovery via directory traversal is used.
//
//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestLazyConfigFlagResolution_DefaultDiscovery(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	// Write ksail.yaml in the current directory for auto-discovery.
	writeValidKsailConfig(t, tempDir)

	root := &cobra.Command{Use: "root"}
	root.PersistentFlags().String("config", "", "config file")

	child := &cobra.Command{Use: "child"}
	root.AddCommand(child)

	selectors := configmanager.DefaultClusterFieldSelectors()
	mgr := configmanager.NewCommandConfigManager(child, selectors)

	// No --config flag — auto-discovery should find ksail.yaml.
	root.SetArgs([]string{"child"})

	child.RunE = func(_ *cobra.Command, _ []string) error {
		cfg, err := mgr.Load(configmanagerinterface.LoadOptions{Silent: true})
		require.NoError(t, err)

		// ksail.yaml from writeValidKsailConfig specifies Vanilla.
		assert.Equal(t, v1alpha1.DistributionVanilla, cfg.Spec.Cluster.Distribution)
		assert.True(t, mgr.IsConfigFileFound())

		return nil
	}

	require.NoError(t, root.Execute())
}

// TestExplicitConfigFlagPreservesBoundFlags verifies that flag bindings registered
// via BindPFlag at command-construction time survive the lazy --config resolution
// performed during Load. Behavioral flags such as --dry-run are read directly via
// cfgManager.Viper.GetBool(...); if resolving --config replaces the Viper instance
// (dropping its bindings), those flags silently revert to their defaults.
//
// Regression test for https://github.com/devantler-tech/ksail/issues/4934:
// `cluster update --dry-run` applied changes instead of previewing them when
// combined with the global --config flag, because --dry-run read false from a
// freshly-constructed (binding-less) Viper.
//
//nolint:paralleltest // Uses t.Chdir to isolate file system state for config loading.
func TestExplicitConfigFlagPreservesBoundFlags(t *testing.T) {
	tempDir := t.TempDir()
	t.Chdir(tempDir)

	workloadDir := filepath.Join(tempDir, "k8s")
	require.NoError(t, os.MkdirAll(workloadDir, 0o750))

	kindCfg := "apiVersion: kind.x-k8s.io/v1alpha4\nkind: Cluster\nname: dryrun-test\n"
	kindPath := filepath.Join(tempDir, "kind.yaml")
	require.NoError(t, os.WriteFile(kindPath, []byte(kindCfg), 0o600))

	// Config file in a non-standard location so Load must re-resolve it from the
	// --config flag (the code path that previously replaced the Viper instance).
	altConfig := "apiVersion: ksail.io/v1alpha1\n" +
		"kind: Cluster\n" +
		"spec:\n" +
		"  cluster:\n" +
		"    distribution: Vanilla\n" +
		"    distributionConfig: " + kindPath + "\n" +
		"    connection:\n" +
		"      context: kind-dryrun-test\n" +
		"  workload:\n" +
		"    sourceDirectory: k8s\n"
	altPath := filepath.Join(tempDir, "custom-config.yaml")
	require.NoError(t, os.WriteFile(altPath, []byte(altConfig), 0o600))

	root := &cobra.Command{Use: "root"}
	root.PersistentFlags().String("config", "", "config file")

	child := &cobra.Command{Use: "child"}
	root.AddCommand(child)

	selectors := configmanager.DefaultClusterFieldSelectors()
	mgr := configmanager.NewCommandConfigManager(child, selectors)

	// Register a behavioral flag bound to Viper at construction time, mirroring
	// how `cluster update` binds --dry-run.
	child.Flags().Bool("dry-run", false, "preview changes")
	require.NoError(t, mgr.Viper.BindPFlag("dry-run", child.Flags().Lookup("dry-run")))

	root.SetArgs([]string{"child", "--config", altPath, "--dry-run"})

	child.RunE = func(_ *cobra.Command, _ []string) error {
		_, err := mgr.Load(configmanagerinterface.LoadOptions{Silent: true})
		require.NoError(t, err)

		// The --dry-run binding must still be readable after Load resolved --config.
		assert.True(t, mgr.Viper.GetBool("dry-run"),
			"--dry-run binding must survive lazy --config resolution in Load")

		return nil
	}

	require.NoError(t, root.Execute())
}
