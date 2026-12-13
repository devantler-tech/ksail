package scaffolder

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	yamlgenerator "github.com/devantler-tech/ksail/v7/pkg/fsutil/generator/yaml"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
)

const serverNodeFilter = "server:*"

// GenerateK3dRegistryConfig generates K3d registry configuration for mirror registry.
// Input format: "name=upstream" (e.g., "docker.io=https://registry-1.docker.io")
// K3d requires one registry per proxy, so we generate multiple create configs.
// Registry containers are prefixed with the cluster name to avoid Docker DNS collisions.
func (s *Scaffolder) GenerateK3dRegistryConfig() k3dv1alpha5.SimpleConfigRegistries {
	registryConfig := k3dv1alpha5.SimpleConfigRegistries{}

	if s.KSailConfig.Spec.Cluster.Distribution != v1alpha1.DistributionK3s {
		return registryConfig
	}

	specs := registry.ParseMirrorSpecs(s.MirrorRegistries)

	// Resolve cluster name for registry container prefixing.
	// This ensures registry containers are named like "k3d-ghcr.io" instead of "ghcr.io"
	// to avoid Docker DNS collisions when running multiple clusters.
	clusterName := k3dconfigmanager.ResolveClusterName(&s.KSailConfig, nil)

	hostEndpoints, updated := registry.BuildHostEndpointMap(specs, clusterName, nil)
	if len(hostEndpoints) == 0 || !updated {
		return registryConfig
	}

	registryConfig.Config = registry.RenderK3dMirrorConfig(hostEndpoints)

	return registryConfig
}

// CreateK3dConfig creates a K3d configuration with distribution-specific settings.
// Node counts can be set via --control-planes and --workers CLI flags.
func (s *Scaffolder) CreateK3dConfig(output string) (k3dv1alpha5.SimpleConfig, error) {
	// Resolve cluster name - use explicit ClusterName if set, otherwise resolve from config
	var clusterName string
	if s.ClusterName != "" {
		clusterName = s.ClusterName
	} else {
		clusterName = k3dconfigmanager.ResolveClusterName(&s.KSailConfig, nil)
	}

	config := k3dv1alpha5.SimpleConfig{
		APIVersion: "k3d.io/v1alpha5",
		Kind:       "Simple",
		Name:       clusterName,
	}

	// Apply node counts from CLI flags (stored in Talos options)
	// These values are used across all distributions for consistency
	controlPlanes := int(s.KSailConfig.Spec.Cluster.ControlPlanes)
	workers := int(s.KSailConfig.Spec.Cluster.Workers)

	if controlPlanes > 0 {
		config.Servers = controlPlanes
	}

	if workers > 0 {
		config.Agents = workers
	}

	if extraArgs := s.buildK3dExtraArgs(); len(extraArgs) > 0 {
		config.Options.K3sOptions.ExtraArgs = extraArgs
	}

	// Add registry configuration for mirror registries
	if len(s.MirrorRegistries) > 0 {
		config.Registries = s.GenerateK3dRegistryConfig()
	}

	// Configure K3d-native local registry when enabled.
	// K3d's Registries.Create automatically manages the registry container,
	// including DNS resolution, network connectivity, and lifecycle management.
	if s.KSailConfig.Spec.Cluster.LocalRegistry.Enabled() {
		config.Registries = s.addK3dLocalRegistryConfig(config.Registries)
	}

	// Add volume mount for the containerd config template when image verification is enabled.
	s.applyK3dImageVerificationVolumes(&config, output)

	// Mount the host OIDC CA file into K3d node containers when configured.
	// The API server references OIDCCAContainerPath, so the host file must be
	// available at that path inside the containers.
	if s.KSailConfig.Spec.Cluster.OIDC.Enabled() && s.KSailConfig.Spec.Cluster.OIDC.CAFile != "" {
		err := k3dconfigmanager.ApplyOIDCCAVolume(&config, s.KSailConfig.Spec.Cluster.OIDC.CAFile)
		if err != nil {
			return k3dv1alpha5.SimpleConfig{}, fmt.Errorf("applying OIDC CA volume: %w", err)
		}
	}

	return config, nil
}

// applyK3dImageVerificationVolumes mounts the containerd config template into
// K3d node containers so K3s uses it with the image verifier plugin enabled.
func (s *Scaffolder) applyK3dImageVerificationVolumes(
	config *k3dv1alpha5.SimpleConfig,
	output string,
) {
	if s.KSailConfig.Spec.Cluster.ImageVerification != v1alpha1.ImageVerificationEnabled {
		return
	}

	templatePath := filepath.Join(
		output,
		k3dconfigmanager.DefaultImageVerifierDir,
		"config.toml.tmpl",
	)

	relativeTemplatePath, err := filepath.Rel(output, templatePath)
	if err != nil {
		relativeTemplatePath = filepath.Join(
			k3dconfigmanager.DefaultImageVerifierDir,
			"config.toml.tmpl",
		)
	}

	k3dconfigmanager.ApplyImageVerificationVolumes(config, relativeTemplatePath)
}

// ciliumDisabledK3sComponents returns the K3s server arguments that disable the packaged
// components conflicting with the Gateway API CRDs KSail installs for Cilium:
//   - Traefik claims ownership of the same CRDs (e.g. backendtlspolicies.gateway.networking.k8s.io),
//     causing helm-install-traefik to enter CrashLoopBackOff.
//   - The bundled Gateway API CRD chart (gateway-api-crd) installs, from K3s v1.37.3, a newer
//     Gateway API release whose admission policy rejects the release KSail installs for Cilium.
func ciliumDisabledK3sComponents() []k3dv1alpha5.K3sArgWithNodeFilters {
	return []k3dv1alpha5.K3sArgWithNodeFilters{
		{Arg: "--disable=traefik", NodeFilters: []string{serverNodeFilter}},
		{Arg: "--disable=gateway-api-crd", NodeFilters: []string{serverNodeFilter}},
	}
}

// buildK3dExtraArgs constructs K3s server arguments that disable built-in
// components when the KSail configuration specifies alternative or disabled values.
func (s *Scaffolder) buildK3dExtraArgs() []k3dv1alpha5.K3sArgWithNodeFilters {
	var extraArgs []k3dv1alpha5.K3sArgWithNodeFilters

	// Disable default CNI (Flannel) if using a non-default CNI (Cilium or Calico)
	if s.KSailConfig.Spec.Cluster.CNI == v1alpha1.CNICilium ||
		s.KSailConfig.Spec.Cluster.CNI == v1alpha1.CNICalico {
		extraArgs = append(extraArgs,
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         "--flannel-backend=none",
				NodeFilters: []string{serverNodeFilter},
			},
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         "--disable-network-policy",
				NodeFilters: []string{serverNodeFilter},
			},
		)
	}

	// Disable the K3s components that conflict with the Gateway API CRDs Cilium uses.
	if s.KSailConfig.Spec.Cluster.CNI == v1alpha1.CNICilium {
		extraArgs = append(extraArgs, ciliumDisabledK3sComponents()...)
	}

	// Disable metrics-server if explicitly disabled (K3s includes it by default)
	if s.KSailConfig.Spec.Cluster.MetricsServer == v1alpha1.MetricsServerDisabled {
		extraArgs = append(extraArgs,
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         "--disable=metrics-server",
				NodeFilters: []string{serverNodeFilter},
			},
		)
	}

	// Disable local-storage if explicitly disabled (K3s includes it by default)
	if s.KSailConfig.Spec.Cluster.CSI == v1alpha1.CSIDisabled {
		extraArgs = append(extraArgs,
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         "--disable=local-storage",
				NodeFilters: []string{serverNodeFilter},
			},
		)
	}

	// Disable servicelb if explicitly disabled (K3s includes it by default)
	if s.KSailConfig.Spec.Cluster.LoadBalancer == v1alpha1.LoadBalancerDisabled {
		extraArgs = append(extraArgs,
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         "--disable=servicelb",
				NodeFilters: []string{serverNodeFilter},
			},
		)
	}

	// Configure API server OIDC flags when OIDC is enabled
	if s.KSailConfig.Spec.Cluster.OIDC.Enabled() {
		extraArgs = append(extraArgs, buildK3dOIDCArgs(&s.KSailConfig.Spec.Cluster.OIDC)...)
	}

	return extraArgs
}

// buildK3dOIDCArgs constructs OIDC-related K3s API server arguments.
func buildK3dOIDCArgs(oidc *v1alpha1.OIDCSpec) []k3dv1alpha5.K3sArgWithNodeFilters {
	oidcArgs := []string{
		"--kube-apiserver-arg=--oidc-issuer-url=" + oidc.IssuerURL,
		"--kube-apiserver-arg=--oidc-client-id=" + oidc.ClientID,
	}

	if oidc.UsernameClaim != "" {
		oidcArgs = append(
			oidcArgs,
			"--kube-apiserver-arg=--oidc-username-claim="+oidc.UsernameClaim,
		)
	}

	if oidc.UsernamePrefix != "" {
		oidcArgs = append(
			oidcArgs,
			"--kube-apiserver-arg=--oidc-username-prefix="+oidc.UsernamePrefix,
		)
	}

	if oidc.GroupsClaim != "" {
		oidcArgs = append(oidcArgs, "--kube-apiserver-arg=--oidc-groups-claim="+oidc.GroupsClaim)
	}

	if oidc.GroupsPrefix != "" {
		oidcArgs = append(oidcArgs, "--kube-apiserver-arg=--oidc-groups-prefix="+oidc.GroupsPrefix)
	}

	if oidc.CAFile != "" {
		oidcArgs = append(
			oidcArgs,
			"--kube-apiserver-arg=--oidc-ca-file="+v1alpha1.OIDCCAContainerPath,
		)
	}

	result := make([]k3dv1alpha5.K3sArgWithNodeFilters, 0, len(oidcArgs))
	for _, arg := range oidcArgs {
		result = append(result,
			k3dv1alpha5.K3sArgWithNodeFilters{
				Arg:         arg,
				NodeFilters: []string{"server:*"},
			},
		)
	}

	return result
}

// addK3dLocalRegistryConfig adds K3d-native local registry configuration.
// K3d's Registries.Create automatically manages the registry container,
// including DNS resolution, network connectivity, and lifecycle management.
func (s *Scaffolder) addK3dLocalRegistryConfig(
	registryConfig k3dv1alpha5.SimpleConfigRegistries,
) k3dv1alpha5.SimpleConfigRegistries {
	// Resolve cluster name to build the registry container name.
	// K3d creates the registry with the exact name specified.
	clusterName := k3dconfigmanager.ResolveClusterName(&s.KSailConfig, nil)
	registryName := registry.BuildLocalRegistryName(clusterName)

	// Determine the host port from config or use default
	hostPort := s.KSailConfig.Spec.Cluster.LocalRegistry.ResolvedPort()

	// Configure K3d to create and manage the local registry.
	// K3d will create a registry container named "k3d-<registryName>"
	registryConfig.Create = &k3dv1alpha5.SimpleConfigRegistryCreateConfig{
		Name:     registryName,
		Host:     dockerclient.RegistryHostIP,
		HostPort: strconv.FormatInt(int64(hostPort), 10),
	}

	// Also configure the containerd mirror so nodes can pull images.
	// K3d Registries.Create uses the name directly (without k3d- prefix).
	registryHost := net.JoinHostPort(
		registryName,
		strconv.Itoa(dockerclient.DefaultRegistryPort),
	)
	registryEndpoint := "http://" + registryHost

	// Parse existing config and add local registry endpoint
	hostEndpoints := k3dconfigmanager.ParseRegistryConfig(registryConfig.Config)
	if hostEndpoints == nil {
		hostEndpoints = make(map[string][]string)
	}

	hostEndpoints[registryHost] = []string{registryEndpoint}

	registryConfig.Config = registry.RenderK3dMirrorConfig(hostEndpoints)

	return registryConfig
}

// generateK3dConfig generates the k3d.yaml configuration file.
func (s *Scaffolder) generateK3dConfig(output string, force bool) error {
	k3dConfig, err := s.CreateK3dConfig(output)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrK3dConfigGeneration, err)
	}

	opts := yamlgenerator.Options{
		Output: filepath.Join(output, "k3d.yaml"),
		Force:  force,
	}

	return generateWithFileHandling(
		s,
		GenerationParams[*k3dv1alpha5.SimpleConfig]{
			Gen:         s.K3dGenerator,
			Model:       &k3dConfig,
			Opts:        opts,
			DisplayName: "k3d.yaml",
			Force:       force,
			WrapErr: func(err error) error {
				return fmt.Errorf("%w: %w", ErrK3dConfigGeneration, err)
			},
		},
	)
}

// generateK3dContainerdConfig generates the K3d containerd config template file.
// This file enables the containerd image verifier plugin for K3s nodes.
// The template is mounted into K3d node containers via volume mounts configured
// in k3d.yaml (see CreateK3dConfig).
func (s *Scaffolder) generateK3dContainerdConfig(output string, force bool) error {
	if s.KSailConfig.Spec.Cluster.Distribution != v1alpha1.DistributionK3s {
		return nil
	}

	if s.KSailConfig.Spec.Cluster.ImageVerification != v1alpha1.ImageVerificationEnabled {
		return nil
	}

	containerdDir := filepath.Join(output, k3dconfigmanager.DefaultImageVerifierDir)
	templatePath := filepath.Join(containerdDir, "config.toml.tmpl")
	displayName := filepath.Join(k3dconfigmanager.DefaultImageVerifierDir, "config.toml.tmpl")

	// Check if the target already exists and ensure it is a regular file.
	fileInfo, statErr := os.Stat(templatePath)
	switch {
	case statErr == nil:
		if !fileInfo.Mode().IsRegular() {
			return fmt.Errorf(
				"%w: path exists but is not a regular file: %s",
				ErrK3dContainerdConfigGeneration,
				templatePath,
			)
		}

		if !force {
			return nil
		}
	case os.IsNotExist(statErr):
		// Continue and create the file.
	default:
		return fmt.Errorf("%w: stat file: %w", ErrK3dContainerdConfigGeneration, statErr)
	}

	// Create directory structure
	err := os.MkdirAll(containerdDir, dirPerm)
	if err != nil {
		return fmt.Errorf("%w: create directory: %w", ErrK3dContainerdConfigGeneration, err)
	}

	// Write the containerd config template
	err = os.WriteFile(
		templatePath,
		[]byte(k3dconfigmanager.ImageVerificationConfigTemplate),
		filePerm,
	)
	if err != nil {
		return fmt.Errorf("%w: write file: %w", ErrK3dContainerdConfigGeneration, err)
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.GenerateType,
		Content: "created '%s'",
		Args:    []any{displayName},
		Writer:  s.Writer,
	})

	return nil
}
