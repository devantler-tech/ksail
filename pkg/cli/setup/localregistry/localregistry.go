package localregistry

import (
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/dockerutil"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	k3dconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/k3d"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/spf13/cobra"
	kindv1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// Registry verification constants.
const (
	registryVerifyTimeout = 30 * time.Second
)

// Option configures local registry dependencies.
type Option func(*Dependencies)

// ServiceFactoryFunc is a function type for creating registry services.
type ServiceFactoryFunc func(cfg registry.Config) (registry.Service, error)

// Dependencies holds injectable dependencies for local registry operations.
type Dependencies struct {
	ServiceFactory ServiceFactoryFunc
	DockerInvoker  func(*cobra.Command, func(dockerclient.Client) error) error
}

// DefaultDependencies returns the default production dependencies.
func DefaultDependencies() Dependencies {
	return Dependencies{
		ServiceFactory: registry.NewService,
		DockerInvoker:  dockerutil.WithDockerClient,
	}
}

// NewDependencies creates dependencies with optional overrides.
func NewDependencies(opts ...Option) Dependencies {
	deps := DefaultDependencies()

	for _, opt := range opts {
		opt(&deps)
	}

	return deps
}

// WithServiceFactory sets a custom service factory.
func WithServiceFactory(factory func(cfg registry.Config) (registry.Service, error)) Option {
	return func(d *Dependencies) {
		d.ServiceFactory = factory
	}
}

// WithDockerInvoker sets a custom Docker client invoker.
func WithDockerInvoker(invoker func(*cobra.Command, func(dockerclient.Client) error) error) Option {
	return func(d *Dependencies) {
		d.DockerInvoker = invoker
	}
}

// Errors for local registry operations.
var (
	ErrNilRegistryContext = errors.New("registry stage context is nil")
	ErrUnsupportedStage   = errors.New("unsupported local registry stage")
	// ErrCloudProviderRequiresExternalRegistry is returned when a cloud provider
	// is used with a Docker-based local registry instead of an external one.
	ErrCloudProviderRequiresExternalRegistry = errors.New(
		"cloud provider requires an external registry\n" +
			"- use --local-registry with an internet-accessible registry (e.g., ghcr.io/myorg)",
	)
)

// StageType represents the type of local registry stage operation.
type StageType int

const (
	// StageProvision creates the local registry container.
	StageProvision StageType = iota
	// StageConnect attaches the local registry to the cluster network.
	StageConnect
	// StageVerify checks write access to the registry.
	StageVerify
)

// Context holds cluster configuration for local registry operations.
type Context struct {
	ClusterCfg *v1alpha1.Cluster
	// ProjectDir is the folder of the project. The local registry keeps the images of each
	// project apart by it.
	ProjectDir     string
	KindConfig     *kindv1alpha4.Cluster
	K3dConfig      *k3dv1alpha5.SimpleConfig
	TalosConfig    *talosconfigmanager.Configs
	VClusterConfig *clusterprovisioner.VClusterConfig
	KWOKConfig     *clusterprovisioner.KWOKConfig
	EKSConfig      *clusterprovisioner.EKSConfig
	GKEConfig      *clusterprovisioner.GKEConfig
	AKSConfig      *clusterprovisioner.AKSConfig
	// AWSResolution pins one credential snapshot across EKS verification and mutation.
	AWSResolution *credentials.AWSResolution
	// AWSOwnershipVerifier rechecks the exact EKS incarnation at each mutation boundary.
	AWSOwnershipVerifier lifecycle.AWSOwnershipVerifier
	// EKSAccountID is the AWS account whose immutable ownership was captured or
	// verified. It scopes the EKS state KSail keeps for the cluster.
	EKSAccountID string
	// EKSEndpoint is the Kubernetes API endpoint AWS reported for that cluster. It binds
	// implicit kubeconfig context selection to the cluster: a kubeconfig names no AWS
	// account, but its cluster entry names the endpoint it talks to.
	EKSEndpoint string
	// MirrorSpecs holds resolved registry mirror specifications for the Kubernetes
	// provider. The nested provisioner sets these up inside the DinD environment so
	// nested clusters pull through authenticated, caching mirrors. Nil for other
	// providers, which handle mirrors via host-level Docker stages.
	MirrorSpecs []registry.MirrorSpec
	// ProvisionerLogWriter receives provisioner progress output. Nil keeps each
	// provisioner's default (stdout); a --output json run points it at stderr so
	// stdout carries only the JSON document.
	ProvisionerLogWriter io.Writer
}

// NewContextFromConfigManager creates a Context from a config manager.
func NewContextFromConfigManager(cfgManager *ksailconfigmanager.ConfigManager) *Context {
	distConfig := cfgManager.DistributionConfig

	// Without a project folder the registry's volume is still separate for each cluster name.
	projectDir, _ := cfgManager.ProjectDir()

	return &Context{
		ClusterCfg:     cfgManager.Config,
		ProjectDir:     projectDir,
		KindConfig:     distConfig.Kind,
		K3dConfig:      distConfig.K3d,
		TalosConfig:    distConfig.Talos,
		VClusterConfig: distConfig.VCluster,
		KWOKConfig:     distConfig.KWOK,
		EKSConfig:      distConfig.EKS,
		GKEConfig:      distConfig.GKE,
		AKSConfig:      distConfig.AKS,
	}
}

// registryContext holds derived values for registry operations.
type registryContext struct {
	clusterName string
	networkName string
	projectDir  string
}

// ProvisionStageInfo returns the stage info for provisioning.
func ProvisionStageInfo() setup.StageInfo {
	return setup.StageInfo{
		Title:         "Create local registry...",
		Emoji:         "🗄️",
		Activity:      "creating local registry",
		Success:       "local registry created",
		FailurePrefix: "failed to create local registry",
	}
}

// ConnectStageInfo returns the stage info for connecting.
func ConnectStageInfo() setup.StageInfo {
	return setup.StageInfo{
		Title:         "Attach local registry...",
		Emoji:         "🔌",
		Activity:      "attaching local registry to cluster",
		Success:       "local registry attached to cluster",
		FailurePrefix: "failed to attach local registry",
	}
}

// VerifyStageInfo returns the stage info for verifying registry access.
func VerifyStageInfo() setup.StageInfo {
	return setup.StageInfo{
		Title:         "Verify registry access...",
		Emoji:         "🔐",
		Activity:      "verifying registry write access",
		Success:       "registry access verified",
		FailurePrefix: "registry access check failed",
	}
}

// ExecuteStage executes the specified local registry stage.
func ExecuteStage(
	cmd *cobra.Command,
	ctx *Context,
	deps lifecycle.Deps,
	stage StageType,
	localDeps Dependencies,
) error {
	info, actionBuilder, err := resolveStage(stage)
	if err != nil {
		return err
	}

	return runStageFromBuilder(
		cmd,
		ctx,
		deps,
		info,
		actionBuilder,
		localDeps,
	)
}

// VerifyRegistryAccess checks if we have write access to the configured registry.
// For external registries, this verifies authentication and permissions.
// For local Docker registries, this is skipped (no auth required).
// This should be called after the provision stage to give early feedback about auth issues.
func VerifyRegistryAccess(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	deps lifecycle.Deps,
) error {
	localRegistry := clusterCfg.Spec.Cluster.LocalRegistry
	if !localRegistry.Enabled() || !localRegistry.IsExternal() {
		return nil
	}

	// Show verification stage
	info := VerifyStageInfo()
	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Content: info.Title,
		Emoji:   info.Emoji,
		Writer:  cmd.OutOrStdout(),
	})

	deps.Timer.NewStage()

	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: info.Activity,
		Writer:  cmd.OutOrStdout(),
	})

	verifyOpts := buildVerifyOptions(clusterCfg)

	err := oci.VerifyRegistryAccessWithTimeout(cmd.Context(), verifyOpts, registryVerifyTimeout)
	if err != nil {
		//nolint:wrapcheck // Error from VerifyRegistryAccessWithTimeout is already well-formatted
		return err
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: info.Success,
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

// WaitForK3dLocalRegistryReady waits for the K3d-managed local registry to be ready.
// This should be called after K3d cluster creation when local registry is enabled,
// to ensure the registry is accepting connections before installing Flux or other
// components that depend on it.
//
// For K3d, the local registry is created during cluster creation via Registries.Create,
// so we need to wait for it to be ready after the cluster is created.
// For Kind and Talos, this is a no-op since they use KSail-managed registries
// which are created and waited for before cluster creation.
func WaitForK3dLocalRegistryReady(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	k3dConfig *k3dv1alpha5.SimpleConfig,
	dockerInvoker func(*cobra.Command, func(dockerclient.Client) error) error,
) error {
	// Only wait for K3d with local registry enabled
	if clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionK3s {
		return nil
	}

	if !clusterCfg.Spec.Cluster.LocalRegistry.Enabled() {
		return nil
	}

	clusterName := k3dconfigmanager.ResolveClusterName(clusterCfg, k3dConfig)
	registryName := registry.BuildLocalRegistryName(clusterName)

	return dockerInvoker(cmd, func(dockerClient dockerclient.Client) error {
		registryMgr, err := dockerclient.NewRegistryManager(dockerClient)
		if err != nil {
			return fmt.Errorf("failed to create registry manager: %w", err)
		}

		// Wait for the K3d-managed local registry to be ready.
		// Use WaitForContainerRegistryReady which doesn't require KSail labels,
		// since K3d creates the registry container without KSail labels.
		err = registryMgr.WaitForContainerRegistryReady(
			cmd.Context(),
			registryName,
			dockerclient.RegistryReadyTimeout,
		)
		if err != nil {
			return fmt.Errorf("local registry not ready: %w", err)
		}

		return nil
	})
}
