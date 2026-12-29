package talos

import (
	"fmt"
	"os"
	"path/filepath"

	"github.com/devantler-tech/ksail/v7/pkg/envvar"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	talosconstants "github.com/siderolabs/talos/pkg/machinery/constants"
	"sigs.k8s.io/yaml"
)

// Compile-time interface compliance check.
var _ configmanager.ConfigManager[Configs] = (*ConfigManager)(nil)

// DefaultTalosImage is the default Talos container image.
// This value is read from the Dockerfile in this package which is updated by Dependabot.
// NOTE: This MUST match the Talos pkg/machinery version to ensure
// generated machine configs are compatible with the running container.
//
//nolint:gochecknoglobals // Exported constant initialized from embedded Dockerfile
var DefaultTalosImage = talosImage()

// DefaultKubernetesVersion is the Kubernetes version supported by the embedded
// Talos machinery. Keeping one source of truth lets Dependabot's Talos updates
// advance the default compatibility pair without a copied KSail literal.
//
//nolint:gochecknoglobals // Talos machinery exposes its default as a variable
var DefaultKubernetesVersion = talosconstants.DefaultKubernetesVersion

// Default configuration values for Talos clusters.
const (
	// DefaultPatchesDir is the default directory for Talos patches.
	DefaultPatchesDir = "talos"
	// DefaultNetworkCIDR is the default CIDR for the cluster network.
	DefaultNetworkCIDR = "10.5.0.0/24"
	// DefaultClusterName is the default cluster name for Talos clusters.
	DefaultClusterName = "talos-default"
)

// ConfigManager implements configuration management for Talos cluster patches.
// Unlike Kind and K3d which load from a single YAML file, Talos patches are
// loaded from multiple directories and merged into machine configurations.
//
// This implements configmanager.ConfigManager[Configs] interface.
type ConfigManager struct {
	patchesDir        string
	clusterName       string
	kubernetesVersion string
	networkCIDR       string
	config            *Configs
	configLoaded      bool
	// additionalPatches are runtime patches added programmatically.
	additionalPatches []Patch
	// nodePortsOnEveryAddress makes kube-proxy serve NodePorts on every address of a node.
	nodePortsOnEveryAddress bool
	// versionContract controls which Talos version-gated config fields are generated.
	// Defaults to the version contract for the tracked Hetzner bootstrap ISO.
	versionContract *talosconfig.VersionContract
	factory         factoryConfig
	// envLookup expands environment placeholders in machine config patches.
	envLookup func(string) (string, bool)
}

// NewConfigManager creates a new configuration manager for Talos patches.
// Parameters:
//   - patchesDir: root directory containing talos/cluster, talos/control-planes, talos/workers
//   - clusterName: name for the Talos cluster
//   - kubernetesVersion: Kubernetes version to deploy
//   - networkCIDR: network CIDR for the cluster (e.g., "10.5.0.0/24")
func NewConfigManager(
	patchesDir, clusterName, kubernetesVersion, networkCIDR string,
) *ConfigManager {
	if patchesDir == "" {
		patchesDir = DefaultPatchesDir
	}

	if kubernetesVersion == "" {
		kubernetesVersion = DefaultKubernetesVersion
	}

	if networkCIDR == "" {
		networkCIDR = DefaultNetworkCIDR
	}

	return &ConfigManager{
		patchesDir:        patchesDir,
		clusterName:       clusterName,
		kubernetesVersion: kubernetesVersion,
		networkCIDR:       networkCIDR,
		configLoaded:      false,
		envLookup:         os.LookupEnv,
	}
}

// WithVersionContract sets the Talos version contract used during config generation.
// The version contract controls which version-gated fields are included in the generated
// machine config. Use this to opt into features introduced in newer Talos versions.
//
// The default follows the tracked Hetzner bootstrap ISO. Version contracts greater
// than the booted machine's version generate fields it does not recognise (e.g.
// machine.install.grubUseUKICmdline), causing bootstrap failures.
// Set a higher contract only when all bootstrap paths support the required Talos version.
func (m *ConfigManager) WithVersionContract(contract *talosconfig.VersionContract) *ConfigManager {
	m.versionContract = contract
	m.config = nil
	m.configLoaded = false

	return m
}

// WithAdditionalPatches adds runtime patches to be applied after file patches.
// This is useful for programmatic patches like CNI disable or mirror registries.
func (m *ConfigManager) WithAdditionalPatches(patches []Patch) *ConfigManager {
	m.additionalPatches = append(m.additionalPatches, patches...)

	return m
}

// WithNodePortsOnEveryAddress lets kube-proxy serve NodePorts on every address of a node and lets
// them through the Talos ingress firewall, unless the project's own patches already choose the
// addresses.
func (m *ConfigManager) WithNodePortsOnEveryAddress() *ConfigManager {
	m.nodePortsOnEveryAddress = true
	m.config = nil
	m.configLoaded = false

	return m
}

// WithExtensions sets the official extensions included in the Image Factory installer.
func (m *ConfigManager) WithExtensions(extensions []string) *ConfigManager {
	m.factory.extensions = extensions
	m.config = nil
	m.configLoaded = false

	return m
}

// WithInstallerVersion sets the exact Talos release for the Image Factory installer.
// The version contract separately controls the shape of the machine configuration.
func (m *ConfigManager) WithInstallerVersion(version string) *ConfigManager {
	m.factory.version = version
	m.config = nil
	m.configLoaded = false

	return m
}

// WithEnvLookup sets the environment lookup used to expand Talos patch
// placeholders. A nil lookup restores the process environment. Changing the
// lookup invalidates any cached configuration.
func (m *ConfigManager) WithEnvLookup(lookup func(string) (string, bool)) *ConfigManager {
	if lookup == nil {
		lookup = os.LookupEnv
	}

	m.envLookup = lookup
	m.config = nil
	m.configLoaded = false

	return m
}

// Load loads Talos patches from directories and creates the config bundle.
// Returns the loaded Configs, either freshly loaded or previously cached.
// Timer, Silent, IgnoreConfigFile, and SkipValidation options are not currently used.
func (m *ConfigManager) Load(_ configmanager.LoadOptions) (*Configs, error) {
	// Return cached config if already loaded
	if m.configLoaded {
		return m.config, nil
	}

	// Load patches from directories
	patches, err := loadPatchesWithLookup(m.patchesDir, m.envLookup)
	if err != nil {
		return nil, fmt.Errorf("failed to load patches: %w", err)
	}

	// Append additional runtime patches
	patches = append(patches, m.additionalPatches...)

	versionContract, err := resolveVersionContract(m.versionContract)
	if err != nil {
		return nil, err
	}

	patches, err = migrateKubernetesPatchesForContract(patches, versionContract)
	if err != nil {
		return nil, fmt.Errorf("failed to migrate Kubernetes patches: %w", err)
	}

	if m.nodePortsOnEveryAddress {
		patches = withNodePortsOnEveryAddress(patches, versionContract)
	}

	// Create Configs from patches (with extensions if configured)
	configs, err := newConfigsWithFactory(
		m.clusterName,
		m.kubernetesVersion,
		m.networkCIDR,
		patches,
		versionContract,
		m.factory,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create Talos configs: %w", err)
	}

	m.config = configs
	m.configLoaded = true

	return m.config, nil
}

// ValidatePatchDirectory validates that patch directories exist and contain valid YAML files.
// Returns a warning message if the talos directory doesn't exist (patches are optional),
// or an error if YAML files are invalid.
func (m *ConfigManager) ValidatePatchDirectory() (string, error) {
	// Check if patches directory exists
	_, statErr := os.Stat(m.patchesDir)
	if os.IsNotExist(statErr) {
		return "Patch directory '" + m.patchesDir + "/' not found. " +
			"Create it or run 'ksail project init --distribution Talos'.", nil
	}

	// Validate YAML files in each subdirectory
	subdirs := []string{
		filepath.Join(m.patchesDir, PatchSubdirCluster),
		filepath.Join(m.patchesDir, PatchSubdirControlPlanes),
		filepath.Join(m.patchesDir, PatchSubdirWorkers),
	}

	for _, dir := range subdirs {
		_, dirStatErr := os.Stat(dir)
		if os.IsNotExist(dirStatErr) {
			continue // Subdirectory doesn't exist, skip
		}

		validateErr := validateYAMLFilesInDir(dir, m.envLookup)
		if validateErr != nil {
			return "", validateErr
		}
	}

	return "", nil
}

// ValidateConfigs performs semantic validation by actually loading patches.
// This catches issues that YAML syntax checking alone misses.
func (m *ConfigManager) ValidateConfigs() (*Configs, error) {
	// First do basic YAML validation
	warning, err := m.ValidatePatchDirectory()
	if err != nil {
		return nil, err
	}

	// If patches directory doesn't exist, that's just a warning
	if warning != "" {
		// Still try to create base config
		return m.Load(configmanager.LoadOptions{})
	}

	// Actually load and apply patches
	configs, err := m.Load(configmanager.LoadOptions{})
	if err != nil {
		return nil, fmt.Errorf("failed to validate Talos configuration: %w", err)
	}

	return configs, nil
}

// forEachYAMLFile iterates over YAML files in a directory and calls the callback
// for each, with environment variables expanded in the file content. It delegates
// directory walking and path-safe reads to fsutil.ForEachYAMLFile so the traversal
// logic is shared across the codebase.
func forEachYAMLFile(
	dir string,
	lookup func(string) (string, bool),
	callback func(filePath string, content []byte) error,
) error {
	// Thin adapter: fsutil.ForEachYAMLFile wraps its own traversal errors and the
	// callbacks supplied by talos callers wrap theirs, so this pass-through does
	// not re-wrap.
	//nolint:wrapcheck // pass-through adapter; fsutil and callbacks wrap their own errors
	return fsutil.ForEachYAMLFile(dir, func(filePath string, content []byte) error {
		// Expand environment variables in file content before handing to the caller.
		expanded := envvar.ExpandWithLookup(string(content), lookup)

		return callback(filePath, []byte(expanded))
	})
}

// validateYAMLFilesInDir checks that all .yaml and .yml files in a directory are valid YAML.
func validateYAMLFilesInDir(dir string, lookup func(string) (string, bool)) error {
	return forEachYAMLFile(dir, lookup, func(filePath string, content []byte) error {
		var parsed any

		yamlErr := yaml.Unmarshal(content, &parsed)
		if yamlErr != nil {
			return fmt.Errorf("failed to parse patch file '%s': %w", filePath, yamlErr)
		}

		return nil
	})
}
