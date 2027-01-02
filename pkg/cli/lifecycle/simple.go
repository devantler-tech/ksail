package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/eksidentity"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	k3dprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/k3d"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/spf13/cobra"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// Lifecycle errors.
var (
	// ErrClusterNameRequired indicates that a cluster name is required but was not provided.
	ErrClusterNameRequired = errors.New(
		"cluster name is required: use --name flag, create a ksail.yaml config, or set a kubeconfig context",
	)
	// ErrAWSTargetConfigMismatch indicates that a resolved EKS target would inherit the region
	// from a local EKS config describing a different cluster.
	ErrAWSTargetConfigMismatch = errors.New("resolved EKS target does not match local config")
	errOrphanGrantTarget       = errors.New(
		"select an exact nested namespace and explicit Kubernetes host context",
	)
)

const (
	namespaceKsailPrefix    = "ksail-"
	namespaceK3kPrefix      = "k3k-"
	namespaceVClusterPrefix = "vcluster-"

	// podStopRequestTimeout limits the requests that only make a deletion faster, so that a host that
	// does not answer them cannot hold up the deletion itself.
	podStopRequestTimeout = 5 * time.Second
)

// SimpleLifecycleConfig defines the configuration for a simple lifecycle command.
// Simple lifecycle commands auto-detect the cluster from the kubeconfig context
// and don't require a ksail.yaml configuration file.
type SimpleLifecycleConfig struct {
	Use          string
	Short        string
	Long         string
	TitleEmoji   string
	TitleContent string
	Activity     string
	Success      string
	Action       func(
		ctx context.Context,
		provisioner clusterprovisioner.Provisioner,
		clusterName string,
	) error
	// Prepare, when non-nil, adjusts a resolved target before standalone AWS validation.
	// Recovery uses it to discard settings borrowed from a different named project.
	Prepare func(resolved *ResolvedClusterInfo)
	// Guard, when non-nil, runs after cluster resolution and before the provisioner is created. It
	// lets a caller refuse the action for a resolved cluster — e.g. an unmanaged, ksail-unprovisioned
	// cluster — with a clear error. A nil Guard is a no-op.
	Guard func(ctx context.Context, resolved *ResolvedClusterInfo) error
}

// NewSimpleLifecycleCmd creates a simple lifecycle command (start/stop) with --name and --provider flags.
// The cluster is resolved in the following priority order:
//  1. From --name flag (required if no config or context available)
//  2. From ksail.yaml config file (if present)
//  3. From current kubeconfig context (if detectable)
//
// The provider is resolved in the following priority order:
//  1. From --provider flag
//  2. From ksail.yaml config file (if present)
//  3. Defaults to Docker
func NewSimpleLifecycleCmd(config SimpleLifecycleConfig) *cobra.Command {
	var (
		nameFlag     string
		providerFlag v1alpha1.Provider
	)

	cmd := &cobra.Command{
		Use:          config.Use,
		Short:        config.Short,
		Long:         config.Long,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runSimpleLifecycleAction(cmd, nameFlag, providerFlag, config)
		},
	}

	BindNameAndProviderFlags(cmd, &nameFlag, &providerFlag)

	return cmd
}

// BindNameAndProviderFlags registers the shared --name and --provider flags used
// by cluster-targeting commands (start, stop, info, diagnose).
func BindNameAndProviderFlags(
	cmd *cobra.Command,
	nameFlag *string,
	providerFlag *v1alpha1.Provider,
) {
	cmd.Flags().StringVarP(nameFlag, "name", "n", "", "Name of the cluster to target")
	cmd.Flags().VarP(
		providerFlag,
		"provider",
		"p",
		fmt.Sprintf("Provider to use (%s)", strings.Join(providerFlag.ValidValues(), ", ")),
	)
}

// ResolvedClusterInfo contains the resolved cluster name, provider, and kubeconfig path.
type ResolvedClusterInfo struct {
	ClusterName       string
	ConfigClusterName string
	// ConfigSource reports that a real ksail.yaml was loaded. Empty AWS option names from a loaded
	// config deliberately select canonical defaults and must not be overwritten by persisted aliases.
	ConfigSource bool
	// EKSConfigSource reports that ConfigClusterName came from an actual loaded eks.yaml, rather
	// than another distribution config or a synthetic fallback.
	EKSConfigSource bool
	Provider        v1alpha1.Provider
	KubeconfigPath  string
	OmniOpts        v1alpha1.OptionsOmni
	KubernetesOpts  v1alpha1.OptionsKubernetes
	// AWSRegion is the resolved AWS region for EKS operations.
	// Empty defers region resolution to eksctl (AWS_REGION env / active profile).
	AWSRegion string
	// AWSContextRegion is the region of the context that supplied ClusterName. The ownership
	// guard uses it as a fallback after restoring the target's saved AWS environment mappings.
	AWSContextRegion string
	// AWSRegionFromConfig reports that AWSRegion came from the loaded EKS config rather than the
	// configured region environment variable. Mutating standalone commands use this provenance to
	// avoid applying one config's region to a different resolved target.
	AWSRegionFromConfig bool
	// AWSOpts retains the credential environment-variable mappings from the loaded cluster config.
	AWSOpts v1alpha1.OptionsAWS
	// AWSResolution pins the concrete credentials selected by the EKS ownership guard for the
	// provisioner that performs the authorized mutation. It is never persisted.
	AWSResolution *credentials.AWSResolution
	// AWSOwnershipVerifier rechecks the persisted/live EKS incarnation immediately before mutation.
	AWSOwnershipVerifier AWSOwnershipVerifier
}

// AWSOwnershipVerifier is a read-only immutable EKS identity check captured by the initial guard.
type AWSOwnershipVerifier = eksidentity.Verifier

// awsRegionEnvVarDefault is the fallback environment variable name for the AWS
// region when spec.provider.aws.regionEnvVar is unset (mirrors the OptionsAWS
// default so the info path resolves the region the same way create does).
const awsRegionEnvVarDefault = "AWS_REGION"

// ResolveAWSRegion determines the AWS region for EKS operations,
// honoring the documented precedence from OptionsAWS: the environment variable
// named by RegionEnvVar (default AWS_REGION) overrides the region declared in
// eks.yaml. An empty result tells eksctl to fall back to its own resolution, so
// this never regresses the previous always-empty behavior.
func ResolveAWSRegion(
	awsOpts v1alpha1.OptionsAWS,
	distCfg *clusterprovisioner.DistributionConfig,
) string {
	region, _ := resolveAWSRegion(awsOpts, distCfg)

	return region
}

// resolveAWSRegion returns the resolved region together with whether it came from eks.yaml.
func resolveAWSRegion(
	awsOpts v1alpha1.OptionsAWS,
	distCfg *clusterprovisioner.DistributionConfig,
) (string, bool) {
	envVar := awsOpts.RegionEnvVar
	if envVar == "" {
		envVar = awsRegionEnvVarDefault
	}

	if region := os.Getenv(envVar); region != "" {
		return region, false
	}

	// A declarative region is safe to reuse only when the same actual eks.yaml also named the
	// cluster it describes. ConfigManager can load a nameless file and synthesize a target name;
	// treating that file's region as target-bound could redirect a standalone mutation.
	if distCfg != nil && distCfg.EKS != nil && distCfg.EKS.NameFromConfig {
		return distCfg.EKS.Region, distCfg.EKS.Region != ""
	}

	return "", false
}

// ResolveClusterInfo resolves the cluster name, provider, and kubeconfig from flags, config, or kubeconfig.
// Priority for cluster name: flag > config > kubeconfig context.
// Priority for provider: flag > config > default (Docker).
// Priority for kubeconfig: flag > config > env (KUBECONFIG) > default (~/.kube/config).
//
// When cmd is non-nil, the --config persistent flag is honored for config loading.
//
// A config that is present but unreadable is tolerated: resolution falls back to flags and the
// kubeconfig context so read-only commands (cluster info, diagnose, connect) keep working while
// local project configuration is broken. Callers that are about to MUTATE a cluster must use
// ResolveClusterInfoStrict instead, so a malformed config can never silently drop credential
// aliases or region bindings ahead of a destructive operation.
func ResolveClusterInfo(
	cmd *cobra.Command,
	nameFlag string,
	providerFlag v1alpha1.Provider,
	kubeconfigFlag string,
) (*ResolvedClusterInfo, error) {
	return resolveClusterInfo(cmd, nameFlag, providerFlag, kubeconfigFlag, false)
}

// ResolveClusterInfoStrict resolves cluster info like ResolveClusterInfo but fails closed when a
// present config cannot be loaded. Mutating lifecycle commands use it so a malformed ksail.yaml or
// distribution config aborts before any cluster is changed, rather than proceeding on partially
// resolved identity.
func ResolveClusterInfoStrict(
	cmd *cobra.Command,
	nameFlag string,
	providerFlag v1alpha1.Provider,
	kubeconfigFlag string,
) (*ResolvedClusterInfo, error) {
	return resolveClusterInfo(cmd, nameFlag, providerFlag, kubeconfigFlag, true)
}

func resolveClusterInfo(
	cmd *cobra.Command,
	nameFlag string,
	providerFlag v1alpha1.Provider,
	kubeconfigFlag string,
	strict bool,
) (*ResolvedClusterInfo, error) {
	resolved := ResolvedClusterInfo{
		ClusterName:    nameFlag,
		Provider:       providerFlag,
		KubeconfigPath: kubeconfigFlag,
	}

	// Always load config to fill missing fields and extract provider options: even when --name is
	// provided, provider-specific settings are still needed.
	err := resolveFromConfig(cmd, &resolved)
	if err != nil {
		if strict {
			return nil, err
		}

		slog.Warn(
			"ignoring unreadable configuration; resolving from flags and kubeconfig instead",
			"error", err,
		)
	}

	// Fall back to kubeconfig context detection
	if resolved.ClusterName == "" {
		resolveFromKubecontext(commandContext(cmd), &resolved)
	}

	if resolved.ClusterName == "" {
		return nil, ErrClusterNameRequired
	}

	if resolved.Provider == "" {
		resolved.Provider = v1alpha1.ProviderDocker
	}

	resolvedPath, err := clusterdetector.ResolveKubeconfigPath(resolved.KubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	resolved.KubeconfigPath = resolvedPath

	return &resolved, nil
}

// loadConfig loads the ksail.yaml config, honoring the --config flag when cmd is non-nil. A
// genuinely absent default config is a supported standalone-command case; a present, explicit, or
// discovered config that cannot be loaded is returned as an error so destructive callers fail
// closed instead of falling back to ambient provider credentials.
func loadConfig(
	cmd *cobra.Command,
) (*v1alpha1.Cluster, *clusterprovisioner.DistributionConfig, error) {
	var configFile string

	if cmd != nil {
		cfgPath, err := flags.GetConfigPath(cmd)
		if err != nil {
			return nil, nil, fmt.Errorf("resolve config path: %w", err)
		}

		configFile = cfgPath
	}

	cfgManager := ksailconfigmanager.NewConfigManager(nil, configFile)

	cfg, err := cfgManager.Load(configmanager.LoadOptions{
		Silent: true, SkipValidation: true, SkipTalosMachineConfig: true,
	})
	if err != nil {
		return nil, nil, fmt.Errorf("load cluster config: %w", err)
	}

	if cmd != nil {
		cfgManager.WarnUnknownKeys(cmd)
	}

	if cfg == nil || !cfgManager.IsConfigFileFound() {
		return nil, nil, nil
	}

	return cfg, cfgManager.DistributionConfig, nil
}

// resolveFromConfig fills missing cluster info and provider options from the ksail.yaml config.
// When cmd is non-nil, the --config persistent flag is honored.
// Fields that already have values (from flags) are not overwritten.
func resolveFromConfig(
	cmd *cobra.Command,
	resolved *ResolvedClusterInfo,
) error {
	cfg, distCfg, err := loadConfig(cmd)
	if err != nil {
		return err
	}

	if cfg == nil {
		return nil
	}

	resolved.ConfigSource = true
	resolveClusterIdentityFromConfig(resolved, cfg, distCfg)

	resolved.OmniOpts = cfg.Spec.Provider.Omni
	resolved.KubernetesOpts = cfg.Spec.Provider.Kubernetes
	resolved.AWSOpts = cfg.Spec.Provider.AWS
	resolved.AWSRegion, resolved.AWSRegionFromConfig = resolveAWSRegion(
		cfg.Spec.Provider.AWS,
		distCfg,
	)

	return nil
}

func resolveClusterIdentityFromConfig(
	resolved *ResolvedClusterInfo,
	cfg *v1alpha1.Cluster,
	distCfg *clusterprovisioner.DistributionConfig,
) {
	resolved.ConfigClusterName = resolveConfigClusterName(cfg, distCfg)
	resolved.EKSConfigSource = hasLoadedEKSConfigSource(cfg, distCfg, resolved.ConfigClusterName)
	resolved.ClusterName = resolveClusterNameFromConfig(
		resolved.ClusterName,
		resolved.ConfigClusterName,
		resolved.EKSConfigSource,
		cfg,
		distCfg,
	)

	if resolved.Provider == "" && cfg.Spec.Cluster.Provider != "" {
		resolved.Provider = cfg.Spec.Cluster.Provider
	}

	if resolved.KubeconfigPath == "" && cfg.Spec.Cluster.Connection.Kubeconfig != "" {
		resolved.KubeconfigPath = cfg.Spec.Cluster.Connection.Kubeconfig
	}
}

func hasLoadedEKSConfigSource(
	cfg *v1alpha1.Cluster,
	distCfg *clusterprovisioner.DistributionConfig,
	configClusterName string,
) bool {
	return cfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS &&
		distCfg != nil && distCfg.EKS != nil &&
		distCfg.EKS.NameFromConfig &&
		strings.TrimSpace(distCfg.EKS.ConfigPath) != "" &&
		strings.TrimSpace(configClusterName) != ""
}

func resolveClusterNameFromConfig(
	currentName, configClusterName string,
	eksConfigSource bool,
	cfg *v1alpha1.Cluster,
	distCfg *clusterprovisioner.DistributionConfig,
) string {
	if currentName != "" {
		return currentName
	}

	// eksctl creates and deletes the name encoded in the actual eks.yaml source. ConfigManager may
	// synthesize "eks-default" when the file is absent, so only grant this priority when ConfigPath
	// proved the source exists.
	if eksConfigSource {
		return configClusterName
	}

	if cfg.Name != "" && v1alpha1.ValidateClusterName(cfg.Name) == nil {
		return cfg.Name
	}

	return ClusterNameFromDistributionConfig(distCfg)
}

// resolveConfigClusterName returns the distribution config's name when available because it is the
// source of any fallback AWS region. The top-level metadata name is the safe fallback.
func resolveConfigClusterName(
	cfg *v1alpha1.Cluster,
	distCfg *clusterprovisioner.DistributionConfig,
) string {
	if cfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS &&
		distCfg != nil && distCfg.EKS != nil {
		if strings.TrimSpace(distCfg.EKS.ConfigPath) == "" || !distCfg.EKS.NameFromConfig {
			return ""
		}

		return strings.TrimSpace(distCfg.EKS.Name)
	}

	if name := ClusterNameFromDistributionConfig(distCfg); name != "" {
		return name
	}

	if v1alpha1.ValidateClusterName(cfg.Name) == nil {
		return cfg.Name
	}

	return ""
}

// ValidateStandaloneAWSTarget rejects the ambiguous destructive case where the resolved target
// differs from the cluster described by the local EKS config while the only resolved region came
// from that config. Requiring the configured region environment variable makes the target pair
// deliberate and prevents delete/start/stop from mutating a same-named cluster in the wrong region.
func ValidateStandaloneAWSTarget(resolved *ResolvedClusterInfo) error {
	if resolved == nil || resolved.Provider != v1alpha1.ProviderAWS ||
		!resolved.AWSRegionFromConfig ||
		resolved.ConfigClusterName == "" || resolved.ConfigClusterName == resolved.ClusterName {
		return nil
	}

	regionEnvVar := resolved.AWSOpts.RegionEnvVar
	if regionEnvVar == "" {
		regionEnvVar = awsRegionEnvVarDefault
	}

	return fmt.Errorf(
		"resolved EKS target %q does not match EKS config cluster %q: "+
			"refusing to reuse region %q from that config; set %s to select the target explicitly: %w",
		resolved.ClusterName,
		resolved.ConfigClusterName,
		resolved.AWSRegion,
		regionEnvVar,
		ErrAWSTargetConfigMismatch,
	)
}

// commandContext returns cmd's context, falling back to context.Background()
// when cmd is nil (ResolveClusterInfo tolerates a nil command).
func commandContext(cmd *cobra.Command) context.Context {
	if cmd == nil {
		return context.Background()
	}

	return cmd.Context()
}

// resolveFromKubecontext fills missing cluster info from the current kubeconfig context.
func resolveFromKubecontext(
	ctx context.Context,
	resolved *ResolvedClusterInfo,
) {
	clusterInfo, err := clusterdetector.DetectInfo(ctx, resolved.KubeconfigPath, "")
	if err != nil || clusterInfo == nil {
		return
	}

	resolved.ClusterName = clusterInfo.ClusterName

	if resolved.Provider == "" {
		resolved.Provider = clusterInfo.Provider
	}

	if resolved.Provider == v1alpha1.ProviderAWS &&
		clusterInfo.Distribution == v1alpha1.DistributionEKS {
		_, resolved.AWSContextRegion, _ = clusterdetector.ParseEksctlContextTarget(
			clusterInfo.Context,
		)
		if resolved.AWSRegion == "" {
			resolved.AWSRegion = ResolveAWSRegion(resolved.AWSOpts, nil)
		}

		if resolved.AWSRegion == "" {
			// Keep the name and region from the same selected context. Other contexts
			// for this name are not alternative targets for an implicit selection.
			resolved.AWSRegion = resolved.AWSContextRegion
		}
	}
}

// runSimpleLifecycleAction resolves the target and serializes AWS transitions before guarding them.
func runSimpleLifecycleAction(
	cmd *cobra.Command,
	nameFlag string,
	providerFlag v1alpha1.Provider,
	config SimpleLifecycleConfig,
) error {
	// Wrap output with StageSeparatingWriter for automatic stage separation
	stageWriter := notify.NewStageSeparatingWriter(cmd.OutOrStdout())
	cmd.SetOut(stageWriter)

	// Resolve cluster info from flags, config, or kubeconfig. These commands mutate the cluster, so a
	// present-but-unreadable config must abort before any change.
	// Empty kubeconfig flag - simple lifecycle commands don't need kubeconfig cleanup
	resolved, err := ResolveClusterInfoStrict(cmd, nameFlag, providerFlag, "")
	if err != nil {
		return err
	}

	if config.Prepare != nil {
		config.Prepare(resolved)
	}

	err = ValidateStandaloneAWSTarget(resolved)
	if err != nil {
		return err
	}

	if resolved.Provider == v1alpha1.ProviderAWS {
		err := state.WithEKSLifecycleLock(cmd.Context(), resolved.ClusterName, func() error {
			return runResolvedSimpleLifecycleAction(cmd, config, resolved)
		})
		if err != nil {
			return fmt.Errorf("EKS lifecycle operation: %w", err)
		}

		return nil
	}

	return runResolvedSimpleLifecycleAction(cmd, config, resolved)
}

// runResolvedSimpleLifecycleAction guards a resolved target and performs the requested transition.
func runResolvedSimpleLifecycleAction(
	cmd *cobra.Command,
	config SimpleLifecycleConfig,
	resolved *ResolvedClusterInfo,
) error {
	if config.Guard != nil {
		err := config.Guard(cmd.Context(), resolved)
		if err != nil {
			return err
		}
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Content: config.TitleContent,
		Emoji:   config.TitleEmoji,
		Writer:  cmd.OutOrStdout(),
	})

	notify.WriteMessage(notify.Message{
		Type: notify.ActivityType,
		Content: fmt.Sprintf(
			"%s cluster '%s' on %s",
			config.Activity,
			resolved.ClusterName,
			resolved.Provider,
		),
		Writer: cmd.OutOrStdout(),
	})

	return provisionAndAct(cmd, config, resolved)
}

// provisionAndAct creates a minimal provisioner for the resolved cluster, runs the
// configured lifecycle action, and emits the success message on completion.
func provisionAndAct(
	cmd *cobra.Command,
	config SimpleLifecycleConfig,
	resolved *ResolvedClusterInfo,
) error {
	// Create cluster info for provisioner creation
	clusterInfo := &clusterdetector.Info{
		ClusterName:    resolved.ClusterName,
		Provider:       resolved.Provider,
		KubeconfigPath: resolved.KubeconfigPath,
	}

	provisioner, err := CreateMinimalProvisionerForProvider(
		cmd.Context(),
		clusterInfo,
		MinimalProvisionerOptions{
			OmniOpts:             resolved.OmniOpts,
			KubernetesOpts:       resolved.KubernetesOpts,
			AWSOpts:              resolved.AWSOpts,
			AWSRegion:            resolved.AWSRegion,
			AWSResolution:        resolved.AWSResolution,
			AWSOwnershipVerifier: resolved.AWSOwnershipVerifier,
		},
	)
	if err != nil {
		return fmt.Errorf("failed to create provisioner: %w", err)
	}

	err = VerifyAWSOwnershipBeforeMutation(cmd.Context(), resolved.AWSOwnershipVerifier)
	if err != nil {
		return err
	}

	err = config.Action(cmd.Context(), provisioner, resolved.ClusterName)
	if err != nil {
		return fmt.Errorf("failed to %s cluster: %w", config.Activity, err)
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: config.Success,
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

// CreateMinimalProvisioner creates a minimal provisioner for lifecycle operations.
// These provisioners only need enough configuration to identify containers.
// It uses the detected ClusterInfo to create the appropriate provisioner
// with the correct provider configuration.
func CreateMinimalProvisioner(
	info *clusterdetector.Info,
) (clusterprovisioner.Provisioner, error) {
	provisioner, err := clusterprovisioner.CreateMinimalProvisioner(
		info.Distribution,
		info.ClusterName,
		info.KubeconfigPath,
		info.Provider,
	)
	if err != nil {
		return nil, fmt.Errorf("creating minimal provisioner: %w", err)
	}

	return provisioner, nil
}

// MinimalProvisionerOptions contains the provider-specific context needed to
// construct a standalone lifecycle provisioner from only a resolved target.
type MinimalProvisionerOptions struct {
	OmniOpts             v1alpha1.OptionsOmni
	KubernetesOpts       v1alpha1.OptionsKubernetes
	AWSOpts              v1alpha1.OptionsAWS
	AWSRegion            string
	AWSResolution        *credentials.AWSResolution
	AWSOwnershipVerifier AWSOwnershipVerifier
	DeleteStorage        bool
	RecordNestedDelete   bool
}

// VerifyAWSOwnershipBeforeMutation invokes the EKS identity boundary when present. Non-EKS
// lifecycle operations carry a nil verifier and remain unchanged.
func VerifyAWSOwnershipBeforeMutation(
	ctx context.Context,
	verifier AWSOwnershipVerifier,
) error {
	err := eksidentity.VerifyBeforeMutation(ctx, verifier)
	if err != nil {
		return fmt.Errorf("verify AWS ownership before lifecycle mutation: %w", err)
	}

	return nil
}

// CreateMinimalProvisionerForProvider creates provisioners for all distributions
// that support the given provider, and returns the first one that can operate on the cluster.
// This is used when we only have --name and --provider flags without distribution info.
func CreateMinimalProvisionerForProvider(
	ctx context.Context,
	info *clusterdetector.Info,
	options MinimalProvisionerOptions,
) (clusterprovisioner.Provisioner, error) {
	switch info.Provider {
	case v1alpha1.ProviderDocker, "":
		// Docker provider supports all Docker-based distributions -
		// create a multi-provisioner that tries each distribution in order
		return clusterprovisioner.NewMultiProvisioner(info.ClusterName).
			WithKubeconfig(info.KubeconfigPath), nil

	case v1alpha1.ProviderKubernetes:
		// Kubernetes provider runs clusters as pods in a host cluster.
		// Delete by removing the ksail-<name> namespace (cascading delete).
		// Pass info.KubeconfigPath as the nested cluster's kubeconfig for context cleanup.
		return newKubernetesCleanupProvisioner(
			info.ClusterName,
			options.KubernetesOpts,
			info.KubeconfigPath,
			options.RecordNestedDelete,
		)

	case v1alpha1.ProviderHetzner, v1alpha1.ProviderOmni:
		// Hetzner and Omni only support Talos
		talosConfig := &talosconfigmanager.Configs{Name: info.ClusterName}

		// Use default kubeconfig path for cleanup operations
		kubeconfigPath := info.KubeconfigPath
		if kubeconfigPath == "" {
			kubeconfigPath = "~/.kube/config"
		}

		provisioner, err := talosprovisioner.CreateProvisioner(
			talosConfig,
			kubeconfigPath,
			"",
			info.Provider,
			v1alpha1.OptionsTalos{},
			v1alpha1.OptionsHetzner{},
			options.OmniOpts,
			false,
		)
		if err != nil {
			return nil, fmt.Errorf("failed to create talos provisioner: %w", err)
		}

		provisioner.WithDeleteStorage(options.DeleteStorage)

		return provisioner, nil

	case v1alpha1.ProviderAWS:
		return createMinimalEKSProvisioner(ctx, info, options)

	case v1alpha1.ProviderGCP, v1alpha1.ProviderAzure:
		// GCP and Azure only support their managed distributions (GKE/AKS),
		// which are not yet wired into this standalone lifecycle path.
		return nil, fmt.Errorf(
			"%w: %s provider is only supported via its managed distribution",
			clusterprovisioner.ErrUnsupportedProvider,
			info.Provider,
		)

	default:
		return nil, fmt.Errorf(
			"%w: %s",
			clusterprovisioner.ErrUnsupportedProvider,
			info.Provider,
		)
	}
}

// createMinimalEKSProvisioner builds the name-and-region-only EKS configuration
// needed by standalone delete/start/stop commands, while reusing the default
// factory's credential-isolated eksctl and AWS provider wiring. ConfigPath is
// deliberately empty: an explicit/resolved cluster name must never be replaced
// by a possibly unrelated local eks.yaml during a destructive delete.
func createMinimalEKSProvisioner(
	ctx context.Context,
	info *clusterdetector.Info,
	options MinimalProvisionerOptions,
) (clusterprovisioner.Provisioner, error) {
	clusterCfg := &v1alpha1.Cluster{}
	clusterCfg.Name = info.ClusterName
	clusterCfg.Spec.Cluster.Distribution = v1alpha1.DistributionEKS
	clusterCfg.Spec.Cluster.Provider = v1alpha1.ProviderAWS
	clusterCfg.Spec.Provider.AWS = options.AWSOpts

	factory := clusterprovisioner.DefaultFactory{
		AWSResolution:        options.AWSResolution,
		AWSOwnershipVerifier: options.AWSOwnershipVerifier,
		DistributionConfig: &clusterprovisioner.DistributionConfig{
			EKS: &clusterprovisioner.EKSConfig{
				Name:           info.ClusterName,
				Region:         options.AWSRegion,
				KubeconfigPath: info.KubeconfigPath,
			},
		},
	}

	provisioner, _, err := factory.Create(ctx, clusterCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create EKS provisioner: %w", err)
	}

	return provisioner, nil
}

// kubernetesCleanupProvisioner deletes nested clusters on a Kubernetes provider
// by removing the ksail-<name> namespace (cascading delete removes all resources).
type kubernetesCleanupProvisioner struct {
	clusterName          string
	clientset            kubernetes.Interface
	kubeconfigPath       string
	nestedKubeconfigPath string
	recordNestedDelete   bool
	nestedDeleteReceipt  *state.NestedDeleteReceipt
}

func newKubernetesCleanupProvisioner(
	clusterName string,
	opts v1alpha1.OptionsKubernetes,
	nestedKubeconfigPath string,
	recordNestedDelete bool,
) (*kubernetesCleanupProvisioner, error) {
	host := clusterprovisioner.HostOptions(opts)

	kubeconfig, err := host.KubeconfigPath()
	if err != nil {
		return nil, fmt.Errorf("resolve host kubeconfig: %w", err)
	}

	kubeconfig, err = fsutil.EvalCanonicalPath(kubeconfig)
	if err != nil {
		return nil, fmt.Errorf("canonicalize kubeconfig path: %w", err)
	}

	restConfig, err := k8s.BuildRESTConfig(kubeconfig, host.ConfiguredContext())
	if err != nil {
		return nil, fmt.Errorf("build host REST config: %w", err)
	}

	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create host clientset: %w", err)
	}

	return &kubernetesCleanupProvisioner{
		clusterName:          clusterName,
		clientset:            clientset,
		kubeconfigPath:       kubeconfig,
		nestedKubeconfigPath: nestedKubeconfigPath,
		recordNestedDelete:   recordNestedDelete,
	}, nil
}

// KubernetesClusterIsManaged verifies exact namespace ownership on the same host
// connection used by nested-cluster cleanup. Host/API failures do not grant ownership.
func KubernetesClusterIsManaged(
	ctx context.Context,
	clusterName string,
	opts v1alpha1.OptionsKubernetes,
) (bool, error) {
	provisioner, err := newKubernetesCleanupProvisioner(clusterName, opts, "", false)
	if err != nil {
		return false, err
	}

	var ownershipErr error

	for _, prefix := range []string{namespaceKsailPrefix, namespaceK3kPrefix, namespaceVClusterPrefix} {
		owned, _, err := provisioner.namespaceOwnership(ctx, prefix+clusterName)
		if err != nil {
			ownershipErr = errors.Join(ownershipErr, err)

			continue
		}

		if owned {
			return true, nil
		}
	}

	return false, ownershipErr
}

// RecoverKubernetesOrphanGrant uses the configured host and the exact namespace
// of the named cluster; it leaves the cluster's local state and kubeconfig intact.
func RecoverKubernetesOrphanGrant(
	ctx context.Context,
	clusterName, namespace string,
	opts v1alpha1.OptionsKubernetes,
) error {
	if clusterName == "" || clusterprovisioner.HostOptions(opts).ConfiguredContext() == "" {
		return errOrphanGrantTarget
	}

	switch namespace {
	case namespaceKsailPrefix + clusterName, namespaceK3kPrefix + clusterName,
		namespaceVClusterPrefix + clusterName:
	default:
		return fmt.Errorf("%s: %w", namespace, errOrphanGrantTarget)
	}

	provisioner, err := newKubernetesCleanupProvisioner(clusterName, opts, "", false)
	if err != nil {
		return err
	}

	provider, err := kubernetesprovider.NewProvider(
		provisioner.clientset,
		v1alpha1.OptionsKubernetes{},
	)
	if err != nil {
		return fmt.Errorf("create orphan grant recovery provider: %w", err)
	}

	err = provider.WithHetznerAPIFirewallFromEnvironment().
		RecoverOrphanedNestedAPIGrant(ctx, namespace)
	if err != nil {
		return fmt.Errorf("verify and revoke orphaned API grant: %w", err)
	}

	return nil
}

func (p *kubernetesCleanupProvisioner) Create(_ context.Context, _ string) error {
	return fmt.Errorf("create: %w", clustererr.ErrOperationNotSupported)
}

func (p *kubernetesCleanupProvisioner) Delete(ctx context.Context, _ string) error {
	provider, err := kubernetesprovider.NewProvider(p.clientset, v1alpha1.OptionsKubernetes{})
	if err != nil {
		return fmt.Errorf("create nested cleanup provider: %w", err)
	}

	provider.WithHetznerAPIFirewallFromEnvironment()

	targets, owned, err := p.cleanupTargets(ctx)
	if err != nil {
		return err
	}

	if p.recordNestedDelete && !owned {
		return clustererr.ErrClusterNotFound
	}

	deletedOwned, cleanupErr, guardErr := p.deleteNestedNamespaces(ctx, provider, targets)
	if cleanupErr != nil {
		return errors.Join(cleanupErr, guardErr)
	}

	if p.recordNestedDelete && !deletedOwned {
		return clustererr.ErrClusterNotFound
	}

	return p.cleanNestedDeleteFiles(ctx, guardErr)
}

func (p *kubernetesCleanupProvisioner) Start(_ context.Context, _ string) error {
	return fmt.Errorf("start: %w", clustererr.ErrOperationNotSupported)
}

func (p *kubernetesCleanupProvisioner) Stop(_ context.Context, _ string) error {
	return fmt.Errorf("stop: %w", clustererr.ErrOperationNotSupported)
}

func (p *kubernetesCleanupProvisioner) Exists(ctx context.Context, _ string) (bool, error) {
	// Check all known namespace prefixes used by nested cluster provisioners
	for _, prefix := range []string{namespaceKsailPrefix, namespaceK3kPrefix, namespaceVClusterPrefix} {
		namespaceName := prefix + p.clusterName

		_, err := p.clientset.CoreV1().Namespaces().Get(ctx, namespaceName, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			continue
		}

		if err != nil {
			return false, fmt.Errorf("check namespace %s: %w", namespaceName, err)
		}

		return true, nil
	}

	return false, nil
}

func (p *kubernetesCleanupProvisioner) List(ctx context.Context) ([]string, error) {
	nsList, err := p.clientset.CoreV1().Namespaces().List(ctx, metav1.ListOptions{
		LabelSelector: "ksail.io/managed-by=ksail",
	})
	if err != nil {
		return nil, fmt.Errorf("list ksail namespaces: %w", err)
	}

	var names []string

	for _, ns := range nsList.Items {
		name := ns.Name
		// Strip known namespace prefixes to get the cluster name
		for _, prefix := range []string{namespaceKsailPrefix, namespaceK3kPrefix, namespaceVClusterPrefix} {
			if after, ok := strings.CutPrefix(name, prefix); ok {
				name = after

				break
			}
		}

		names = append(names, name)
	}

	return names, nil
}

func (p *kubernetesCleanupProvisioner) deleteNestedNamespaces(
	ctx context.Context,
	provider *kubernetesprovider.Provider,
	targets []string,
) (bool, error, error) {
	var cleanupErr, guardErr error

	deletedOwned := false
	p.nestedDeleteReceipt = nil
	recordLocalCleanup := p.recordNestedDelete && len(targets) == 1

	for _, namespaceName := range targets {
		err := p.verifyAndDeleteNamespace(
			ctx,
			provider,
			namespaceName,
			recordLocalCleanup,
			func(ctx context.Context) {
				deletedOwned = true

				if namespaceName == namespaceK3kPrefix+p.clusterName {
					// The namespace delete does not reach the guard, which belongs to the whole host.
					guardErr = k3dprovisioner.DeletePrivilegedPodGuard(
						ctx,
						p.clientset,
						p.clusterName,
					)
				}
			},
		)
		cleanupErr = errors.Join(cleanupErr, err)

		if errors.Is(err, kubernetesprovider.ErrNestedAPIInterrupted) {
			break
		}
	}

	if guardErr != nil {
		guardErr = fmt.Errorf("clean up host cluster: %w", guardErr)
	}

	return deletedOwned, cleanupErr, guardErr
}

func (p *kubernetesCleanupProvisioner) cleanNestedDeleteFiles(
	ctx context.Context,
	guardErr error,
) error {
	if p.nestedDeleteReceipt != nil {
		if guardErr != nil {
			return errors.Join(guardErr, p.clearStateAfterGuardFailure(ctx, p.nestedDeleteReceipt))
		}

		return finishNestedDelete(ctx, p.clusterName, p.nestedDeleteReceipt)
	}

	cleanupPath := p.nestedKubeconfigPath
	if cleanupPath == "" {
		cleanupPath = p.kubeconfigPath
	}

	for _, prefix := range []string{"kind-", namespaceK3kPrefix, namespaceVClusterPrefix, "admin@", "kwok-"} {
		contextName := prefix + p.clusterName
		_ = k8s.CleanupKubeconfig(cleanupPath, contextName, contextName, contextName, io.Discard)
	}

	if p.recordNestedDelete && guardErr == nil {
		_, err := state.DeleteMissingClusterState(
			p.clusterName,
			func(spec *v1alpha1.ClusterSpec) bool {
				return spec.Provider == v1alpha1.ProviderKubernetes
			},
		)
		if err != nil {
			slog.Warn("failed to clean up nested cluster state")
		}
	}

	return guardErr
}

func (p *kubernetesCleanupProvisioner) namespaceOwnership(
	ctx context.Context,
	namespaceName string,
) (bool, *metav1.Preconditions, error) {
	namespace, err := p.clientset.CoreV1().Namespaces().Get(ctx, namespaceName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false, nil, nil
	}

	if err != nil {
		return false, nil, fmt.Errorf("verify namespace %s ownership: %w", namespaceName, err)
	}

	return namespaceOwnedByCluster(namespace, p.clusterName), &metav1.Preconditions{
		UID: &namespace.UID, ResourceVersion: &namespace.ResourceVersion,
	}, nil
}

func namespaceOwnedByCluster(namespace *corev1.Namespace, clusterName string) bool {
	managedBy := namespace.Labels[kubernetesprovider.LabelManagedBy]

	return managedBy == kubernetesprovider.LabelManagedByValue &&
		namespace.Labels[kubernetesprovider.LabelClusterName] == clusterName
}

// cleanupTargets selects the live owned namespaces first. When all owned
// namespaces are gone, missing names can still have grants from an earlier attempt.
func (p *kubernetesCleanupProvisioner) cleanupTargets(ctx context.Context) ([]string, bool, error) {
	var owned, absent []string

	var ownershipErr error

	for _, prefix := range []string{namespaceKsailPrefix, namespaceK3kPrefix, namespaceVClusterPrefix} {
		name := prefix + p.clusterName

		isOwned, identity, err := p.namespaceOwnership(ctx, name)
		if err != nil {
			ownershipErr = errors.Join(ownershipErr, err)

			continue
		}

		switch {
		case isOwned:
			owned = append(owned, name)
		case identity == nil:
			absent = append(absent, name)
		}
	}

	if len(owned) > 0 {
		return owned, true, nil
	}

	if ownershipErr != nil {
		return nil, false, ownershipErr
	}

	return absent, false, nil
}

// verifyAndDeleteNamespace acquires the lifecycle scope and rechecks ownership
// before revoking a grant or deleting a namespace. It calls onDeleted inside the same scope once a
// namespace of this cluster is gone or terminating.
func (p *kubernetesCleanupProvisioner) verifyAndDeleteNamespace(
	ctx context.Context,
	provider *kubernetesprovider.Provider,
	namespaceName string,
	recordLocalCleanup bool,
	onDeleted func(ctx context.Context),
) error {
	// A namespace can change while the provider determines whether to acquire
	// a lease. Recheck ownership inside the scope before revoking or deleting.
	err := provider.WithNestedAPILifecycle(ctx, namespaceName, func(ctx context.Context) error {
		deleted, err := p.deleteOwnedNamespace(ctx, provider, namespaceName, recordLocalCleanup)
		if deleted {
			onDeleted(ctx)
		}

		return err
	})
	if err != nil {
		return fmt.Errorf("clean up nested namespace: %w", err)
	}

	return nil
}

// listPods returns the pods in a namespace, or none when the host does not answer in time.
func (p *kubernetesCleanupProvisioner) listPods(
	ctx context.Context,
	namespaceName string,
) []corev1.Pod {
	listCtx, cancel := context.WithTimeout(ctx, podStopRequestTimeout)
	defer cancel()

	pods, err := p.clientset.CoreV1().Pods(namespaceName).List(listCtx, metav1.ListOptions{})
	if err != nil {
		return nil
	}

	return pods.Items
}

// stopPods gives the pods of a deleted cluster one second to stop instead of their own grace period,
// which is 30 seconds by default. This only saves time: when it fails, the namespace still removes
// the pods. The UID keeps a new pod with the same name safe.
func (p *kubernetesCleanupProvisioner) stopPods(ctx context.Context, pods []corev1.Pod) {
	stopCtx, cancel := context.WithTimeout(ctx, podStopRequestTimeout)
	defer cancel()

	gracePeriod := int64(1)

	for _, pod := range pods {
		_ = p.clientset.CoreV1().Pods(pod.Namespace).Delete(stopCtx, pod.Name, metav1.DeleteOptions{
			GracePeriodSeconds: &gracePeriod,
			Preconditions:      &metav1.Preconditions{UID: &pod.UID},
		})
	}
}

// deleteOwnedNamespace reports whether a namespace of this cluster was there and is now gone or
// terminating.
func (p *kubernetesCleanupProvisioner) deleteOwnedNamespace(
	ctx context.Context,
	provider *kubernetesprovider.Provider,
	namespaceName string,
	recordLocalCleanup bool,
) (bool, error) {
	owned, identity, err := p.namespaceOwnership(ctx, namespaceName)
	if err != nil {
		return false, err
	}

	err = p.revokeOwnedOrAbsentNamespaceGrant(ctx, provider, namespaceName, owned, identity)
	if err != nil || !owned {
		return false, err
	}

	if recordLocalCleanup && identity.UID != nil && *identity.UID != "" {
		// Revoke the grant first, then save the local proof before sending Delete. If we
		// lose the reply, the next command can check absence without repeating any writes.
		p.recordNestedDeleteReceipt(ctx, namespaceName, string(*identity.UID))
	}

	// List the pods while the namespace is known to be ours. Once it is gone, someone else may create
	// a namespace with the same name.
	pods := p.listPods(ctx, namespaceName)

	err = p.clientset.CoreV1().Namespaces().Delete(ctx, namespaceName, metav1.DeleteOptions{
		Preconditions: identity,
	})
	if apierrors.IsNotFound(err) {
		return true, nil
	}

	if err != nil {
		return false, fmt.Errorf("delete namespace %s: %w", namespaceName, err)
	}

	p.stopPods(ctx, pods)

	return true, nil
}

func (p *kubernetesCleanupProvisioner) revokeOwnedOrAbsentNamespaceGrant(
	ctx context.Context,
	provider *kubernetesprovider.Provider,
	namespaceName string,
	owned bool,
	identity *metav1.Preconditions,
) error {
	if !owned && identity != nil {
		return nil
	}

	clusterName := ""
	if owned {
		clusterName = p.clusterName
	}

	err := provider.RevokeNestedAPIGrantForNamespaceDeletion(ctx, namespaceName, clusterName)
	if err != nil {
		return fmt.Errorf("revoke nested API before deleting %s: %w", namespaceName, err)
	}

	return nil
}
