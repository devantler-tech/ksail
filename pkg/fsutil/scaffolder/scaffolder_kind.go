package scaffolder

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	kindconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/kind"
	yamlgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/yaml"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	v1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// GetKindMirrorsDir returns the configured mirrors directory or the default.
func (s *Scaffolder) GetKindMirrorsDir() string {
	return kindconfigmanager.ResolveMirrorsDir(&s.KSailConfig)
}

// kindConfigFile resolves a configuration to generate relative to the project.
// An existing configuration outside the project is used as a reference.
func (s *Scaffolder) kindConfigFile(output string) (string, error) {
	configured := strings.TrimSpace(s.KSailConfig.Spec.Cluster.DistributionConfig)
	if configured == "" || configured == KindConfigFile {
		return KindConfigFile, nil
	}

	root, err := filepath.Abs(output)
	if err != nil {
		return "", fmt.Errorf("%w: resolve project directory: %w", ErrKindConfigGeneration, err)
	}

	destination := configured
	if !filepath.IsAbs(destination) {
		destination = filepath.Join(root, destination)
	}

	info, statErr := os.Stat(destination)
	if statErr == nil && !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %q is not a regular file", ErrKindConfigGeneration, configured)
	}

	file, err := filepath.Rel(root, destination)
	if err == nil && filepath.IsLocal(file) && fsutil.IsPathWithinDirectory(destination, root) {
		if file == "." || strings.EqualFold(file, "ksail.yaml") {
			return "", fmt.Errorf("%w: invalid Kind configuration file %q", ErrKindConfigGeneration, configured)
		}

		return file, nil
	}

	if statErr != nil {
		return "", fmt.Errorf(
			"%w: configuration outside the project must already exist: %w", ErrKindConfigGeneration, statErr,
		)
	}

	return "", nil
}

// generateKindConfig generates the selected Kind configuration file.
func (s *Scaffolder) generateKindConfig(output, file string, force bool) error {
	if file == "" {
		return nil
	}

	kindConfig, err := s.buildKindConfig(output)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrKindConfigGeneration, err)
	}

	if file != KindConfigFile {
		return s.generateCustomKindConfig(output, file, kindConfig, force)
	}

	opts := yamlgenerator.Options{
		Output: filepath.Join(output, KindConfigFile),
		Force:  force,
	}

	return generateWithFileHandling(
		s,
		GenerationParams[*v1alpha4.Cluster]{
			Gen:         s.KindGenerator,
			Model:       kindConfig,
			Opts:        opts,
			DisplayName: "kind.yaml",
			Force:       force,
			WrapErr: func(err error) error {
				return fmt.Errorf("%w: %w", ErrKindConfigGeneration, err)
			},
		},
	)
}

func (s *Scaffolder) generateCustomKindConfig(output, file string, cfg *v1alpha4.Cluster, force bool) error {
	destination := filepath.Join(output, file)
	if info, err := os.Stat(destination); err == nil {
		projectConfig, statErr := os.Stat(filepath.Join(output, "ksail.yaml"))
		if statErr == nil && os.SameFile(info, projectConfig) {
			return fmt.Errorf("%w: invalid Kind configuration file %q", ErrKindConfigGeneration, file)
		}
	}

	skip, existed, _ := s.checkFileExistsAndSkip(destination, file, force)
	if skip {
		return nil
	}

	yaml, err := s.KindGenerator.Generate(cfg, yamlgenerator.Options{})
	if err != nil {
		return fmt.Errorf("%w: %w", ErrKindConfigGeneration, err)
	}

	written, err := fsutil.TryWriteFileWithin(output, file, yaml, force)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrKindConfigGeneration, err)
	}

	if written {
		s.notifyFileAction(file, existed)
	}

	return nil
}

// buildKindConfig creates the Kind cluster configuration object.
// Node counts can be set via --control-planes and --workers CLI flags.
func (s *Scaffolder) buildKindConfig(output string) (*v1alpha4.Cluster, error) {
	// Determine cluster name - use explicit ClusterName if set, otherwise default
	clusterName := kindconfigmanager.DefaultClusterName
	if s.ClusterName != "" {
		clusterName = s.ClusterName
	}

	kindConfig := &v1alpha4.Cluster{
		APIVersion: "kind.x-k8s.io/v1alpha4",
		Kind:       "Cluster",
		Name:       clusterName,
	}

	// Disable default CNI if using a non-default CNI (Cilium or Calico)
	if s.KSailConfig.Spec.Cluster.CNI == v1alpha1.CNICilium ||
		s.KSailConfig.Spec.Cluster.CNI == v1alpha1.CNICalico {
		kindConfig.Networking.DisableDefaultCNI = true
	}

	// Enable kubelet certificate rotation when metrics-server is explicitly enabled.
	// This is required for secure TLS communication between metrics-server and kubelets.
	if s.KSailConfig.Spec.Cluster.MetricsServer == v1alpha1.MetricsServerEnabled {
		kindconfigmanager.ApplyKubeletCertRotationPatches(kindConfig)
	}

	// Enable CDI when explicitly enabled. Kind does not enable CDI by default,
	// so we apply a containerd config patch to turn it on.
	if s.KSailConfig.Spec.Cluster.CDI == v1alpha1.CDIEnabled {
		kindconfigmanager.ApplyCDIPatches(kindConfig)
	}

	// Enable containerd image verifier plugin when image verification is enabled.
	if s.KSailConfig.Spec.Cluster.ImageVerification == v1alpha1.ImageVerificationEnabled {
		kindconfigmanager.ApplyImageVerificationPatches(kindConfig)
	}

	// Apply OIDC API server configuration when OIDC is enabled.
	if s.KSailConfig.Spec.Cluster.OIDC.Enabled() {
		err := kindconfigmanager.ApplyOIDCPatches(kindConfig, &s.KSailConfig.Spec.Cluster.OIDC)
		if err != nil {
			return nil, fmt.Errorf("applying OIDC patches: %w", err)
		}
	}

	// Apply node counts from CLI flags (stored in Talos options)
	s.applyKindNodeCounts(kindConfig)

	s.addMirrorMountsToKindConfig(kindConfig, output)

	return kindConfig, nil
}

// applyKindNodeCounts sets up Kind nodes based on --control-planes and --workers CLI flags.
func (s *Scaffolder) applyKindNodeCounts(kindConfig *v1alpha4.Cluster) {
	controlPlanes := int(s.KSailConfig.Spec.Cluster.ControlPlanes)
	workers := int(s.KSailConfig.Spec.Cluster.Workers)

	// Only generate nodes if explicitly configured
	if controlPlanes <= 0 && workers <= 0 {
		return
	}

	// Default to 1 control-plane if workers specified but not control-planes
	if controlPlanes <= 0 {
		controlPlanes = 1
	}

	// Build nodes slice
	nodes := make([]v1alpha4.Node, 0, controlPlanes+workers)

	for range controlPlanes {
		nodes = append(nodes, v1alpha4.Node{
			Role:  v1alpha4.ControlPlaneRole,
			Image: kindconfigmanager.DefaultKindNodeImage,
		})
	}

	for range workers {
		nodes = append(nodes, v1alpha4.Node{
			Role:  v1alpha4.WorkerRole,
			Image: kindconfigmanager.DefaultKindNodeImage,
		})
	}

	kindConfig.Nodes = nodes
}

// addMirrorMountsToKindConfig adds extraMounts for mirror registries to the Kind config.
func (s *Scaffolder) addMirrorMountsToKindConfig(kindConfig *v1alpha4.Cluster, output string) {
	specs := registry.ParseMirrorSpecs(s.MirrorRegistries)
	if len(specs) == 0 {
		return
	}

	kindMirrorsDir := s.GetKindMirrorsDir()
	mirrorsDir := filepath.Join(output, kindMirrorsDir)

	absHostsDir, err := filepath.Abs(mirrorsDir)
	if err != nil {
		absHostsDir = mirrorsDir
	}

	if len(kindConfig.Nodes) == 0 {
		kindConfig.Nodes = []v1alpha4.Node{{
			Role:  v1alpha4.ControlPlaneRole,
			Image: kindconfigmanager.DefaultKindNodeImage,
		}}
	}

	for _, spec := range specs {
		host := strings.TrimSpace(spec.Host)
		if host == "" {
			continue
		}

		mount := v1alpha4.Mount{
			HostPath:      filepath.Join(absHostsDir, host),
			ContainerPath: "/etc/containerd/certs.d/" + host,
			Readonly:      true,
		}

		for i := range kindConfig.Nodes {
			kindConfig.Nodes[i].ExtraMounts = append(kindConfig.Nodes[i].ExtraMounts, mount)
		}
	}
}

// generateKindMirrorsConfig generates hosts.toml files for Kind registry mirrors.
// Each mirror registry specification creates a subdirectory under the configured mirrors directory
// (default: kind/mirrors) with a hosts.toml file that configures containerd to use the specified upstream.
func (s *Scaffolder) generateKindMirrorsConfig(output string, force bool) error {
	if s.KSailConfig.Spec.Cluster.Distribution != v1alpha1.DistributionVanilla {
		return nil
	}

	specs := registry.ParseMirrorSpecs(s.MirrorRegistries)
	if len(specs) == 0 {
		return nil
	}

	kindMirrorsDir := s.GetKindMirrorsDir()
	mirrorsDir := filepath.Join(output, kindMirrorsDir)

	for _, spec := range specs {
		registryDir := filepath.Join(mirrorsDir, spec.Host)
		hostsPath := filepath.Join(registryDir, "hosts.toml")
		displayName := filepath.Join(kindMirrorsDir, spec.Host, "hosts.toml")

		skip, existed, previousModTime := s.checkFileExistsAndSkip(hostsPath, displayName, force)
		if skip {
			continue
		}

		// Create directory structure
		err := os.MkdirAll(registryDir, dirPerm)
		if err != nil {
			return fmt.Errorf("failed to create mirror directory %s: %w", registryDir, err)
		}

		// Generate hosts.toml content
		content := registry.GenerateScaffoldedHostsToml(spec)

		// Write hosts.toml file
		err = os.WriteFile(hostsPath, []byte(content), filePerm)
		if err != nil {
			return fmt.Errorf("failed to write hosts.toml to %s: %w", hostsPath, err)
		}

		if force && existed {
			err = ensureOverwriteModTime(hostsPath, previousModTime)
			if err != nil {
				return fmt.Errorf("failed to update mod time for %s: %w", displayName, err)
			}
		}

		s.notifyFileAction(displayName, existed)
	}

	return nil
}
