package configmanager

import (
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	"github.com/spf13/viper"
)

const (
	// DefaultConfigFileName is the default configuration file name (without extension).
	DefaultConfigFileName = "ksail"
	// EnvPrefix is the prefix for environment variables.
	EnvPrefix = "KSAIL"
	// kubeconfigKey is the config file's kubeconfig path.
	kubeconfigKey = "spec.cluster.connection.kubeconfig"
	// SuggestionsMinimumDistance represents the minimum levenshtein distance for command suggestions.
	SuggestionsMinimumDistance = 2
)

var errConfigIsFolder = errors.New("it is a folder, not a file")

// InitializeViper creates a new Viper instance with basic KSail configuration settings.
// This function handles only the essential Viper setup and delegates specific concerns
// to other functions. Configuration priority is: defaults < config files < environment variables < flags.
// When configFilePath is non-empty, the exact file is used and directory traversal is skipped.
// The path is canonicalized (home-expanded, absolute, symlink-resolved) to prevent
// symlink-escape issues.
func InitializeViper(configFilePath string) (*viper.Viper, error) {
	return initializeViper(configFilePath)
}

func initializeViper(configFilePath string, options ...viper.Option) (*viper.Viper, error) {
	viperInstance := viper.NewWithOptions(options...)

	err := configureViperConfigSource(viperInstance, configFilePath)
	if err != nil {
		return nil, err
	}

	// Setup environment variable handling (higher precedence than config files)
	configureViperEnvironment(viperInstance)

	return viperInstance, nil
}

// configureViperConfigSource points the given Viper instance at its configuration
// source. When configFilePath is non-empty the exact (canonicalized) file is used
// and directory discovery is skipped; otherwise standard name-based discovery and
// parent-directory traversal are configured.
//
// It operates on an existing instance — rather than constructing a fresh one — so
// callers can switch an already-bound Viper to an explicit --config file without
// dropping flag bindings registered via BindPFlag.
func configureViperConfigSource(viperInstance *viper.Viper, configFilePath string) error {
	if configFilePath != "" {
		// Canonicalize the user-supplied path: expand ~, make absolute, resolve symlinks.
		expanded, err := fsutil.ExpandHomePath(configFilePath)
		if err != nil {
			return fmt.Errorf("expanding config path %q: %w", configFilePath, err)
		}

		canonical, err := fsutil.EvalCanonicalPath(expanded)
		if err != nil {
			return fmt.Errorf("canonicalizing config path %q: %w", configFilePath, err)
		}

		// Use the explicit config file path — skip name/type/path discovery.
		// Still set config type so Viper can decode files without a .yaml/.yml extension.
		viperInstance.SetConfigFile(canonical)
		viperInstance.SetConfigType("yaml")

		return nil
	}

	// Configure file settings first (highest precedence after flags/env)
	configureViperFileSettings(viperInstance)

	// Add standard configuration paths
	configureViperPaths(viperInstance)

	// Setup directory traversal for parent directories
	addParentDirectoriesToViperPaths(viperInstance)

	return nil
}

// configureViperFileSettings sets up file-related configuration for Viper.
func configureViperFileSettings(v *viper.Viper) {
	v.SetConfigName(DefaultConfigFileName)
	v.SetConfigType("yaml")
}

// configureViperPaths adds default configuration search paths to Viper.
func configureViperPaths(viperInstance *viper.Viper) {
	// Get user home directory using os/user instead of $HOME
	usr, err := user.Current()
	if err == nil {
		viperInstance.AddConfigPath(filepath.Join(usr.HomeDir, ".ksail"))
	}

	viperInstance.AddConfigPath("/etc/ksail")
}

// configureViperEnvironment sets up environment variable handling for Viper.
// Every scalar setting follows its documented variable, such as KSAIL_SPEC_CLUSTER_CNI. The names that are
// spelled out below are older or shorter ones that keep working.
func configureViperEnvironment(viperInstance *viper.Viper) {
	viperInstance.SetEnvPrefix(EnvPrefix)
	viperInstance.SetEnvKeyReplacer(strings.NewReplacer(".", "_", "-", "_"))
	viperInstance.AutomaticEnv()

	// AutomaticEnv alone only replaces a value that the config file already has: viper leaves out a key that
	// it doesn't know when it fills in the configuration.
	for _, key := range scalarSettings() {
		_ = viperInstance.BindEnv(key)
	}

	_ = viperInstance.BindEnv("metadata.name", "KSAIL_METADATA_NAME")
	_ = viperInstance.BindEnv("spec.cluster.distribution", "KSAIL_SPEC_DISTRIBUTION")
	_ = viperInstance.BindEnv("spec.workload.sourcedirectory", "KSAIL_SPEC_SOURCEDIRECTORY")
	_ = viperInstance.BindEnv("spec.cluster.connection.context", "KSAIL_SPEC_CONNECTION_CONTEXT")
	_ = viperInstance.BindEnv(
		kubeconfigKey,
		"KSAIL_SPEC_CONNECTION_KUBECONFIG",
	)
	_ = viperInstance.BindEnv("spec.cluster.connection.timeout", "KSAIL_SPEC_CONNECTION_TIMEOUT")
	_ = viperInstance.BindEnv(
		"spec.cluster.omni.machineclass",
		"KSAIL_SPEC_CLUSTER_OMNI_MACHINECLASS",
	)
	_ = viperInstance.BindEnv(
		"spec.cluster.kubernetesversion",
		"KSAIL_SPEC_CLUSTER_KUBERNETES_VERSION",
	)
	_ = viperInstance.BindEnv("spec.cluster.talos.version", "KSAIL_SPEC_CLUSTER_TALOS_VERSION")
	_ = viperInstance.BindEnv(
		"spec.cluster.controlplanes",
		"KSAIL_SPEC_CLUSTER_CONTROLPLANES", "KSAIL_CONTROL_PLANES",
	)
	_ = viperInstance.BindEnv(
		"spec.cluster.workers",
		"KSAIL_SPEC_CLUSTER_WORKERS", "KSAIL_WORKERS",
	)
}

// addParentDirectoriesToViperPaths adds parent directories containing ksail.yaml to Viper's search paths.
// This enables directory traversal functionality similar to how Git finds .git directories.
func addParentDirectoriesToViperPaths(viperInstance *viper.Viper) {
	currentDir, err := filepath.Abs(".")
	if err != nil {
		return
	}

	// Walk up the directory tree and add each directory to Viper's search paths
	// but only if a ksail.yaml file actually exists in that directory.
	// No duplicate-detection map is needed: upward traversal always visits unique directories.
	for dir := currentDir; ; dir = filepath.Dir(dir) {
		_, statErr := os.Stat(filepath.Join(dir, "ksail.yaml"))
		if statErr == nil {
			viperInstance.AddConfigPath(dir)
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
	}
}

// checkNearestConfig fails when the nearest ksail.yaml, in the working directory or above it, is a link
// that leads nowhere, or a folder: Docker creates one when it mounts a file that does not exist.
// Discovery would skip both like a missing file, although the project may name another cluster than the
// active kubeconfig does (#9261).
func checkNearestConfig() error {
	dir, err := filepath.Abs(".")
	if err != nil {
		return nil //nolint:nilerr // Discovery finds no project either then.
	}

	for ; ; dir = filepath.Dir(dir) {
		configFile := filepath.Join(dir, "ksail.yaml")

		_, linkErr := os.Lstat(configFile)
		if linkErr == nil {
			info, err := os.Stat(configFile)
			if err != nil {
				return fmt.Errorf("failed to read config file %s: %w", configFile, err)
			}

			if info.IsDir() {
				return fmt.Errorf(
					"failed to read config file %s: %w",
					configFile,
					errConfigIsFolder,
				)
			}

			return nil
		}

		if filepath.Dir(dir) == dir {
			return nil
		}
	}
}
