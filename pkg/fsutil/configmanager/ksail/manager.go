package configmanager

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/envvar"
	configmanagerinterface "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/telemetry"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	mapstructure "github.com/go-viper/mapstructure/v2"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// distributionConfigKey and distributionConfigFlag name the distribution's own config in ksail.yaml and
// on the command line.
const (
	distributionConfigKey  = "spec.cluster.distributionConfig"
	distributionConfigFlag = "distribution-config"
)

// ErrDistributionConfigNotFound is returned when a distribution config file is not found.
var ErrDistributionConfigNotFound = errors.New("distribution config file not found")

// ErrDeprecatedFieldConflict is returned when both a deprecated field and its
// replacement are set to different values during config load.
var ErrDeprecatedFieldConflict = errors.New("deprecated field conflicts with its replacement")

// ConfigManager implements configuration management for KSail v1alpha1.Cluster configurations.
type ConfigManager struct {
	Viper                  *viper.Viper
	fieldSelectors         []FieldSelector[v1alpha1.Cluster]
	Config                 *v1alpha1.Cluster
	DistributionConfig     *clusterprovisioner.DistributionConfig
	configLoaded           bool
	configFileFound        bool
	decoded                *capturingDecoder
	typedFlags             map[string]string
	skipTalosMachineConfig bool
	existingCluster        bool
	Writer                 io.Writer
	command                *cobra.Command
	// ConfigFile is the explicit config file path (from --config flag).
	ConfigFile string
	// localRegistryExplicit tracks if config explicitly set the local registry behavior
	localRegistryExplicit bool
	// controlPlanesExplicit and workersExplicit track whether the user set the node counts. If not,
	// they come from kind.yaml or k3d.yaml.
	controlPlanesExplicit bool
	workersExplicit       bool
	// initErr stores any error from Viper initialization (e.g. invalid --config path).
	// It is surfaced on the first call to readConfig / Load.
	initErr error
}

// Compile-time interface compliance verification.
// This ensures ConfigManager properly implements configmanagerinterface.ConfigManager[v1alpha1.Cluster].
var _ configmanagerinterface.ConfigManager[v1alpha1.Cluster] = (*ConfigManager)(nil)

// NewConfigManager creates a new configuration manager with the specified field selectors.
// Initializes Viper with all configuration including paths and environment handling.
// The configFile parameter, when non-empty, specifies an explicit config file path,
// skipping the default name-based discovery and directory traversal.
func NewConfigManager(
	writer io.Writer,
	configFile string,
	fieldSelectors ...FieldSelector[v1alpha1.Cluster],
) *ConfigManager {
	decoded := &capturingDecoder{}

	viperInstance, initErr := initializeViper(configFile, viper.WithDecoderRegistry(decoded))
	if viperInstance == nil {
		// Ensure a valid (empty) Viper so callers never dereference nil.
		viperInstance = viper.New()
	}

	config := v1alpha1.NewCluster()

	manager := &ConfigManager{
		Viper:          viperInstance,
		fieldSelectors: fieldSelectors,
		Config:         config,
		configLoaded:   false,
		Writer:         writer,
		ConfigFile:     configFile,
		initErr:        initErr,
		decoded:        decoded,
	}

	return manager
}

// NewCommandConfigManager constructs a ConfigManager bound to the provided Cobra command.
// It registers the supplied field selectors, binds flags from struct fields, and writes output
// to the command's standard output writer.
// The --config persistent flag value is resolved lazily (during Load) so that it is
// available after cobra has parsed flags.
func NewCommandConfigManager(
	cmd *cobra.Command,
	selectors []FieldSelector[v1alpha1.Cluster],
) *ConfigManager {
	// Do NOT resolve --config here — flags have not been parsed yet during command
	// construction.  The config file path is resolved lazily in readConfig().
	manager := NewConfigManager(cmd.OutOrStdout(), "", selectors...)
	manager.command = cmd
	manager.AddFlagsFromFields(cmd)

	return manager
}

// ForExistingCluster keeps unpinned Docker Talos patches in the legacy
// baseline during loading. The provisioner selects the running nodes'
// version before comparing or applying the desired machine configuration.
func (m *ConfigManager) ForExistingCluster() *ConfigManager {
	m.existingCluster = true

	return m
}

// Load loads the configuration with the specified options.
// Returns the loaded config (either freshly loaded or previously cached) and an error if loading failed.
// Returns nil config on error.
// Configuration priority: defaults < config files < environment variables < flags.
func (m *ConfigManager) Load(opts configmanagerinterface.LoadOptions) (*v1alpha1.Cluster, error) {
	m.skipTalosMachineConfig = opts.SkipValidation && opts.SkipTalosMachineConfig

	cluster, err := m.loadConfigWithOptions(
		opts.Timer,
		opts.Silent,
		opts.IgnoreConfigFile,
		opts.SkipValidation,
		opts.SkipDistributionConfig,
	)

	if m.command != nil {
		telemetry.NoteConfig(m.command.Context(), cluster, err)
	}

	return cluster, err
}

// IsConfigFileFound returns true if a configuration file was found during LoadConfig.
// This should only be called after LoadConfig has been called.
func (m *ConfigManager) IsConfigFileFound() bool {
	return m.configFileFound
}

// ConfigContent is the config file as it was loaded, or nil without one.
func (m *ConfigManager) ConfigContent() []byte {
	if !m.configFileFound {
		return nil
	}

	return m.decoded.content
}

// TypedFlag is the value of a flag as it stood on the command line. Loading the configuration can write another
// value into the flag itself, because many flags share their storage with the configuration.
func (m *ConfigManager) TypedFlag(name string) string {
	return m.typedFlags[name]
}

// ProjectDir is the folder of the config file, or the working directory without one.
func (m *ConfigManager) ProjectDir() (string, error) {
	if m.configFileFound && m.Viper.ConfigFileUsed() != "" {
		return filepath.Dir(m.Viper.ConfigFileUsed()), nil
	}

	workingDir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("failed to get working directory: %w", err)
	}

	return workingDir, nil
}

// shouldSkipValidation determines if validation should be skipped.
// Validation is skipped when:
//   - Explicitly requested via skipValidation parameter.
//   - In silent mode with no config file found (probing for config existence).
func (m *ConfigManager) shouldSkipValidation(silent, skipValidation bool) bool {
	return skipValidation || (silent && !m.configFileFound)
}

// validateOrLoadDistributionConfig runs full validation or, when validation is skipped,
// loads the distribution config so callers can still resolve the cluster name.
func (m *ConfigManager) validateOrLoadDistributionConfig(silent, skipValidation bool) error {
	if !m.shouldSkipValidation(silent, skipValidation) {
		return m.validateAndFinalizeConfig()
	}

	if m.configFileFound {
		// Even when validation is skipped, load distribution config so that
		// callers (e.g. simple lifecycle commands) can resolve the cluster name.
		return m.loadAndCacheDistributionConfig()
	}

	return nil
}

// loadConfigWithOptions is the internal implementation with silent and skip validation options.
func (m *ConfigManager) loadConfigWithOptions(
	tmr timer.Timer,
	silent bool,
	ignoreConfigFile bool,
	skipValidation bool,
	skipDistributionConfig bool,
) (*v1alpha1.Cluster, error) {
	// Check if config was already loaded before outputting any messages
	if m.configLoaded {
		return m.Config, nil
	}

	if !silent {
		m.notifyLoadingStart()
		m.notifyLoadingConfig()
	}

	if !ignoreConfigFile {
		// Use native Viper API to read configuration
		err := m.readConfig(silent)
		if err != nil {
			return nil, err
		}
	}

	// Unmarshal and apply defaults
	// Pass ignoreConfigFile so path resolution knows not to make paths absolute
	// when no config file is being used (e.g., during init command)
	err := m.unmarshalWithFlagOverrides(ignoreConfigFile)
	if err != nil {
		return nil, err
	}

	// Skip distribution config loading entirely when the caller only needs
	// base config fields (e.g., kubeconfig path). This avoids expensive
	// operations like Talos PKI certificate generation.
	if !skipDistributionConfig {
		// Run validation unless skipped
		err = m.validateOrLoadDistributionConfig(silent, skipValidation)
		if err != nil {
			return nil, err
		}
	}

	if !silent {
		if !skipDistributionConfig {
			m.warnMissingDistributionConfig()
		}

		m.notifyLoadingComplete(tmr)
	}

	m.configLoaded = true

	return m.Config, nil
}

// unmarshalWithFlagOverrides unmarshals config and applies all overrides and defaults.
// When ignoreConfigFile is true, paths are kept relative since they'll be joined with
// an explicit output directory later (e.g., during init command scaffolding).
func (m *ConfigManager) unmarshalWithFlagOverrides(ignoreConfigFile bool) error {
	flagOverrides := m.captureChangedFlagValues()
	m.typedFlags = flagOverrides

	err := m.unmarshalAndApplyDefaults(ignoreConfigFile)
	if err != nil {
		return err
	}

	err = m.applyFlagOverrides(flagOverrides)
	if err != nil {
		return err
	}

	err = m.applyKubeconfigEnv(ignoreConfigFile)
	if err != nil {
		return err
	}

	// Re-run migration so that a --node-autoscaling CLI flag override
	// (applied above) is propagated into the canonical autoscaler.node.enabled field.
	err = migrateDeprecatedNodeAutoscaling(
		m.Config,
		m.Viper.IsSet("spec.cluster.autoscaler.node.enabled"),
		m.Writer,
	)
	if err != nil {
		return err
	}

	// Re-run image-verification migration so a deprecated config value still in the
	// Talos-scoped field is reconciled against any --image-verification flag override
	// (which writes the promoted cluster-level field).
	err = migrateDeprecatedImageVerification(m.Config, m.Writer)
	if err != nil {
		return err
	}

	m.applyGitOpsAwareDefaults(flagOverrides)
	m.applyDistributionConfigDefaults()

	return m.makeDistributionConfigAbsolute(ignoreConfigFile)
}

// validateAndFinalizeConfig validates the config and loads distribution-specific configuration.
func (m *ConfigManager) validateAndFinalizeConfig() error {
	err := m.validateConfig()
	if err != nil {
		return err
	}

	// Load distribution config after validation (reuses cached configs from validation)
	return m.loadAndCacheDistributionConfig()
}

// resolveConfigFile resolves the config file path from the --config flag or
// stored initErr. Called once at the start of readConfig.
func (m *ConfigManager) resolveConfigFile() error {
	// Surface any initialization error from NewConfigManager (e.g. invalid --config path).
	if m.initErr != nil {
		return fmt.Errorf("config initialization failed: %w", m.initErr)
	}

	if m.command == nil || m.ConfigFile != "" {
		return nil
	}

	// Lazily resolve the --config flag when a command is bound.
	// This runs inside Load() which is called from RunE — at that point cobra
	// has already parsed all flags, so the value is reliable.
	cfgPath, err := flags.GetConfigPath(m.command)
	if err != nil {
		return fmt.Errorf("resolving --config flag: %w", err)
	}

	if cfgPath == "" {
		return nil
	}

	m.ConfigFile = cfgPath

	// Point the existing Viper at the explicit config file so it skips directory
	// traversal and uses the exact file. Reconfigure in place rather than
	// replacing the instance, so that flag bindings registered via BindPFlag at
	// command construction (e.g. --dry-run, --force) are preserved. Replacing the
	// instance silently dropped those bindings, making
	// such flags revert to their defaults whenever --config was passed — e.g.
	// `cluster update --config <file> --dry-run` applied changes for real (#4934).
	err = configureViperConfigSource(m.Viper, cfgPath)
	if err != nil {
		return fmt.Errorf("invalid --config path: %w", err)
	}

	return nil
}

func (m *ConfigManager) readConfig(silent bool) error {
	err := m.resolveConfigFile()
	if err != nil {
		return err
	}

	if m.ConfigFile == "" {
		err = checkNearestConfig()
		if err != nil {
			return err
		}
	}

	err = m.Viper.ReadInConfig()
	if err != nil {
		if _, ok := errors.AsType[viper.ConfigFileNotFoundError](err); !ok {
			return fmt.Errorf("failed to read config file %s: %w", m.Viper.ConfigFileUsed(), err)
		}

		m.configFileFound = false
		if !silent {
			m.notifyUsingDefaults()
		}

		return nil
	}

	m.configFileFound = true
	if !silent {
		m.notifyConfigFound()
		// Surface keys the decoder is about to drop, so a misspelled or
		// misplaced setting is not mistaken for an applied one.
		m.warnUnknownConfigKeys(m.Writer)

		if m.command != nil {
			markUnknownKeysWarned(m.command)
		}
	}

	return nil
}

// unmarshalError names the config file, when there is one, in an error about its values.
func (m *ConfigManager) unmarshalError(err error) error {
	if m.configFileFound {
		return fmt.Errorf(
			"failed to unmarshal configuration (config file %s): %w", m.Viper.ConfigFileUsed(), err,
		)
	}

	return fmt.Errorf("failed to unmarshal configuration: %w", err)
}

func (m *ConfigManager) unmarshalAndApplyDefaults(ignoreConfigFile bool) error {
	decoderConfig := func(dc *mapstructure.DecoderConfig) {
		dc.DecodeHook = clusterDecodeHook
	}

	// Reset TypeMeta fields only if a config file was found.
	// This allows validation to catch incorrect values from config files
	// while preserving defaults when loading from environment variables only.
	if m.configFileFound {
		m.Config.APIVersion = ""
		m.Config.Kind = ""
	}

	err := m.Viper.Unmarshal(m.Config, decoderConfig)
	if err != nil {
		return m.unmarshalError(err)
	}

	// Expand environment variables in the fields ExpandEnvVars lists.
	// This happens immediately after unmarshaling, before applying defaults
	// or making paths absolute, so that env vars can be used in those paths.
	m.Config.ExpandEnvVars()

	// Do NOT restore defaults for TypeMeta fields - they should be validated as-is.
	// This ensures validation will catch incorrect/missing apiVersion and kind values.

	// Migrate deprecated fields (e.g. spec.cluster.talos.{controlPlanes,workers})
	// into their cluster-level replacements before applying field-selector defaults.
	err = migrateDeprecatedNodeCounts(m.Config, m.Writer)
	if err != nil {
		return err
	}

	// Migrate deprecated spec.cluster.nodeAutoscaling into spec.cluster.autoscaler.node.enabled.
	err = migrateDeprecatedNodeAutoscaling(
		m.Config,
		m.Viper.IsSet("spec.cluster.autoscaler.node.enabled"),
		m.Writer,
	)
	if err != nil {
		return err
	}

	// Migrate deprecated spec.cluster.talos.imageVerification into the promoted
	// cluster-level spec.cluster.imageVerification.
	err = migrateDeprecatedImageVerification(m.Config, m.Writer)
	if err != nil {
		return err
	}

	// Warn about deprecated Talos patch-wrapper fields
	warnDeprecatedTalosPatchFields(m.Config, m.Writer)

	// Track whether local-registry was explicitly set in config
	m.localRegistryExplicit = m.Viper.IsSet("spec.cluster.localRegistry.registry") ||
		m.Viper.IsSet("local-registry")

	// Same for the node counts. The values themselves cannot tell: a command's flags have already
	// written their defaults into them.
	m.controlPlanesExplicit = m.anySet(
		"spec.cluster.controlPlanes", "spec.cluster.talos.controlPlanes", "control-planes",
	)
	m.workersExplicit = m.anySet("spec.cluster.workers", "spec.cluster.talos.workers", "workers")

	// Apply field selector defaults for empty fields
	for _, fieldSelector := range m.fieldSelectors {
		fieldPtr := fieldSelector.Selector(m.Config)
		if fieldPtr != nil && isFieldEmpty(fieldPtr) {
			setFieldValue(fieldPtr, fieldSelector.DefaultValue)
		}
	}

	// Make kubeconfig and source directory paths absolute relative to config file directory.
	// Skip source directory when ignoreConfigFile is true (e.g., during init command scaffolding)
	// because the path will be joined with an explicit output directory later.
	return m.resolvePathDefaults(ignoreConfigFile)
}

// anySet reports whether the user set one of the keys in ksail.yaml, with a flag or in the environment.
func (m *ConfigManager) anySet(keys ...string) bool {
	return slices.ContainsFunc(keys, m.Viper.IsSet)
}

func (m *ConfigManager) resolvePathDefaults(ignoreConfigFile bool) error {
	err := m.makeKubeconfigPathAbsolute()
	if err != nil {
		return fmt.Errorf("failed to resolve kubeconfig path: %w", err)
	}

	if ignoreConfigFile {
		return nil
	}

	err = m.makeSourceDirectoryAbsolute()
	if err != nil {
		return fmt.Errorf("failed to resolve source directory path: %w", err)
	}

	err = m.makeScanExceptionsAbsolute()
	if err != nil {
		return fmt.Errorf("failed to resolve scan exceptions path: %w", err)
	}

	return nil
}

// makePathAbsolute converts a relative path to an absolute path.
// If the path is empty, starts with ~/, or is already absolute, it returns the path unchanged.
// Otherwise, the path is made absolute relative to the config file's directory,
// or the current working directory if no config file was used.
func (m *ConfigManager) makePathAbsolute(relativePath string) (string, error) {
	if relativePath == "" {
		return relativePath, nil
	}

	// If it starts with ~/, that will be handled by ExpandHomePath later
	// If it's already absolute, no change needed
	if strings.HasPrefix(relativePath, "~/") || filepath.IsAbs(relativePath) {
		return relativePath, nil
	}

	basePath, err := m.ProjectDir()
	if err != nil {
		return "", err
	}

	return filepath.Join(basePath, relativePath), nil
}

// makeKubeconfigPathAbsolute converts the kubeconfig path to an absolute path.
// If the path is relative, it's made absolute relative to the config file's directory.
// If the path starts with ~/, it's expanded to the user's home directory.
// If no config file was used, the path is made absolute relative to the current working directory.
func (m *ConfigManager) makeKubeconfigPathAbsolute() error {
	absPath, err := m.makePathAbsolute(m.Config.Spec.Cluster.Connection.Kubeconfig)
	if err != nil {
		return err
	}

	m.Config.Spec.Cluster.Connection.Kubeconfig = absPath

	return nil
}

// applyKubeconfigEnv gives every command the same kubeconfig order: the --kubeconfig flag, the config
// file or a KSail variable for the field, KUBECONFIG, then ~/.kube/config. A path the project names
// wins, so a KUBECONFIG left over in a terminal cannot point its commands at another cluster. Nothing
// is applied while scaffolding, so a new project never records the path of one terminal.
func (m *ConfigManager) applyKubeconfigEnv(ignoreConfigFile bool) error {
	_, typed := m.typedFlags["kubeconfig"]
	if ignoreConfigFile || typed || envvar.Expand(m.Viper.GetString(kubeconfigKey)) != "" {
		return nil
	}

	path, err := k8s.KubeconfigPathFromEnv()
	if err != nil {
		return fmt.Errorf("resolve KUBECONFIG: %w", err)
	}

	if path != "" {
		m.Config.Spec.Cluster.Connection.Kubeconfig = path
	}

	return nil
}

// makeSourceDirectoryAbsolute converts the source directory path to an absolute path.
// If the path is relative, it's made absolute relative to the config file's directory.
// If the path starts with ~/, it's expanded to the user's home directory.
// If no config file was used, the path is made absolute relative to the current working directory.
// This ensures scaffolded clusters can find their k8s/ directory regardless of where the command is run from.
func (m *ConfigManager) makeSourceDirectoryAbsolute() error {
	absPath, err := m.makePathAbsolute(m.Config.Spec.Workload.SourceDirectory)
	if err != nil {
		return err
	}

	m.Config.Spec.Workload.SourceDirectory = absPath

	return nil
}

// makeScanExceptionsAbsolute converts the workload scan exceptions path to an
// absolute path relative to the config file's directory (or the working
// directory when no config file was used), mirroring makeSourceDirectoryAbsolute.
// A relative spec.workload.scan.exceptions (e.g. ".kubescape/exceptions.json")
// then resolves against the ksail.yaml directory regardless of where the command
// is run from. Empty, absolute, and ~/ paths are returned unchanged.
func (m *ConfigManager) makeScanExceptionsAbsolute() error {
	absPath, err := m.makePathAbsolute(m.Config.Spec.Workload.Scan.Exceptions)
	if err != nil {
		return err
	}

	m.Config.Spec.Workload.Scan.Exceptions = absPath

	return nil
}

// makeDistributionConfigAbsolute reads the distribution's own config (kind.yaml, talos/ and so on)
// from the folder of ksail.yaml, so a command finds it from any subfolder of the project. It runs after
// the defaults, which compare the plain file names. A path typed with --distribution-config belongs to
// the working directory, and a new project writes its files elsewhere, so both stay as they are.
func (m *ConfigManager) makeDistributionConfigAbsolute(ignoreConfigFile bool) error {
	if _, typed := m.typedFlags[distributionConfigFlag]; typed || ignoreConfigFile ||
		!m.configFileFound {
		return nil
	}

	absPath, err := m.makePathAbsolute(strings.TrimSpace(m.Config.Spec.Cluster.DistributionConfig))
	if err != nil {
		return fmt.Errorf("failed to resolve distribution config path: %w", err)
	}

	m.Config.Spec.Cluster.DistributionConfig = absPath

	return nil
}

// warnMissingDistributionConfig says that a distribution config the user named does not exist. Without
// a name there is nothing to say: the default files are optional.
func (m *ConfigManager) warnMissingDistributionConfig() {
	if !m.anySet(distributionConfigKey, distributionConfigFlag) {
		return
	}

	path := m.Config.Spec.Cluster.DistributionConfig

	_, err := os.Stat(path)
	if !os.IsNotExist(err) {
		return
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.WarningType,
		Content: "distributionConfig '%s' does not exist, so its settings are not used",
		Args:    []any{path},
		Writer:  m.Writer,
	})
}

func (m *ConfigManager) captureChangedFlagValues() map[string]string {
	if m.command == nil {
		return nil
	}

	flags := m.command.Flags()
	overrides := make(map[string]string)

	flags.Visit(func(f *pflag.Flag) {
		overrides[f.Name] = f.Value.String()
	})

	return overrides
}

func (m *ConfigManager) applyFlagOverrides(overrides map[string]string) error {
	if overrides == nil {
		return nil
	}

	for _, selector := range m.fieldSelectors {
		fieldPtr := selector.Selector(m.Config)
		if fieldPtr == nil {
			continue
		}

		flagName := selector.FlagName

		value, ok := overrides[flagName]
		if !ok {
			continue
		}

		err := setFieldValueFromFlag(fieldPtr, value)
		if err != nil {
			return fmt.Errorf("failed to apply flag override for %s: %w", flagName, err)
		}
	}

	return nil
}

func (m *ConfigManager) applyGitOpsAwareDefaults(flagOverrides map[string]string) {
	if m.Config == nil {
		return
	}

	// Apply default local registry when GitOps engine is configured and no explicit registry was set
	if !m.wasLocalRegistryExplicit(flagOverrides) && m.gitOpsEngineSelected() {
		if m.Config.Spec.Cluster.LocalRegistry.Registry == "" {
			m.Config.Spec.Cluster.LocalRegistry.Registry = clusterupdate.DefaultLocalRegistryAddress
		}
	}
}

func (m *ConfigManager) wasLocalRegistryExplicit(flagOverrides map[string]string) bool {
	if m.localRegistryExplicit {
		return true
	}

	if flagOverrides == nil {
		return false
	}

	_, ok := flagOverrides["local-registry"]

	return ok
}

func (m *ConfigManager) gitOpsEngineSelected() bool {
	if m.Config == nil {
		return false
	}

	switch m.Config.Spec.Cluster.GitOpsEngine {
	case "", v1alpha1.GitOpsEngineNone:
		return false
	case v1alpha1.GitOpsEngineFlux:
		return true
	case v1alpha1.GitOpsEngineArgoCD:
		return true
	default:
		return true
	}
}
