package workload

import (
	"cmp"
	"errors"
	"fmt"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	"github.com/devantler-tech/ksail/v7/pkg/client/oci"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	registryhelpers "github.com/devantler-tech/ksail/v7/pkg/svc/registryresolver"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// httpsPort and httpPort are the ports of a registry address that has none. Only a local registry
// may use plain HTTP.
const (
	httpsPort = 443
	httpPort  = 80
)

// ErrRegistryPortRequired is returned when a registry has a name without a dot and no port.
var ErrRegistryPortRequired = errors.New("a registry name without a dot needs a port")

// NewPushCmd creates the workload push command.
func NewPushCmd() *cobra.Command {
	var (
		validate bool
		pathFlag string
	)

	// Create viper instance for registry flag/env binding (local to closure)
	viperInstance := viper.New()
	viperInstance.SetEnvPrefix(configmanager.EnvPrefix)
	viperInstance.AutomaticEnv()

	cmd := &cobra.Command{
		Use:          "push [oci://<host>:<port>/<repository>[/<variant>]:<ref>]",
		Short:        "Package and push an OCI artifact to a registry",
		Long:         pushCommandLongDescription(),
		Args:         cobra.MaximumNArgs(1),
		SilenceUsage: true,
		Annotations: map[string]string{
			annotations.AnnotationPermission: permissionWrite,
		},
	}

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return runPushCommand(cmd, args, pathFlag, validate, viperInstance)
	}

	configurePushFlags(cmd, &validate, &pathFlag, viperInstance)

	return cmd
}

// pushCommandLongDescription returns the long description for the push command.
func pushCommandLongDescription() string {
	return `Build and push local workloads as an OCI artifact to a registry.

The OCI reference format is: oci://<host>:<port>/<repository>[/<variant>]:<ref>

Examples:
  # Push to auto-detected local registry with defaults
  ksail workload push

  # Push specific directory to auto-detected registry
  ksail workload push --path=./manifests

  # Push to explicit registry endpoint
  ksail workload push oci://localhost:5050/k8s:dev

  # Push to external registry with credentials
  ksail workload push --registry='$USER:$TOKEN@ghcr.io/org/repo'

  # Push using KSAIL_REGISTRY environment variable
  KSAIL_REGISTRY='ghcr.io/org/repo' ksail workload push

  # Push with variant (subdirectory in repository)
  ksail workload push oci://localhost:5050/my-app/base:v1.0.0 --path=./k8s

All parts of the OCI reference are optional and will be inferred:
  - host:port: The project's registry. For another host, the default port
  - repository: Derived from source directory name
  - ref: Defaults to "dev"`
}

// configurePushFlags configures flags for the push command.
func configurePushFlags(
	cmd *cobra.Command,
	validate *bool,
	pathFlag *string,
	viperInstance *viper.Viper,
) {
	cmd.Flags().BoolVar(validate, "validate", false, "Validate manifests before pushing")
	cmd.Flags().StringVar(pathFlag, "path", "", "Source directory containing manifests to push")
	cmd.Flags().String(
		"registry",
		"",
		"Registry to push to (format: [user:pass@]host[:port][/path]), can also be set via KSAIL_REGISTRY env var",
	)

	// Bind registry flag to viper for env var support (KSAIL_REGISTRY)
	_ = viperInstance.BindPFlag(registryhelpers.ViperRegistryKey, cmd.Flags().Lookup("registry"))
}

// runPushCommand executes the push logic with the provided parameters.
func runPushCommand(
	cmd *cobra.Command,
	args []string,
	pathFlag string,
	validate bool,
	viperInstance *viper.Viper,
) error {
	cmdCtx, err := initCommandContext(cmd)
	if err != nil {
		return err
	}

	clusterCfg := cmdCtx.ClusterCfg
	outputTimer := cmdCtx.OutputTimer
	tmr := cmdCtx.Timer

	// Parse OCI reference if provided
	var ociRef *oci.Reference
	if len(args) > 0 {
		ociRef, err = oci.ParseReference(args[0])
		if err != nil {
			return fmt.Errorf("parse OCI reference: %w", err)
		}
	}

	// Resolve all parameters: host, port, repository, ref, source directory
	params, err := resolvePushParams(
		cmd, cmdCtx, ociRef, pathFlag, viperInstance,
	)
	if err != nil {
		return err
	}

	cmd.Println()
	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Emoji:   "📦",
		Content: "Build and Push OCI Artifact...",
		Writer:  cmd.OutOrStdout(),
	})

	tmr.NewStage()

	// Validate if flag is set or config option is enabled
	if validate || clusterCfg.Spec.Workload.ValidateOnPush {
		validateErr := validateManifests(cmd, params.SourceDir, outputTimer)
		if validateErr != nil {
			return validateErr
		}
	}

	return retryOnTransientError(
		cmd.Context(), cmd,
		pushMaxRetryAttempts, pushRetryBaseWait, pushRetryMaxWait,
		func() error {
			return buildAndPushArtifact(cmd, params, outputTimer)
		},
	)
}

// validateManifests runs manifest validation and reports progress.
func validateManifests(cmd *cobra.Command, sourceDir string, outputTimer timer.Timer) error {
	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "validating manifests",
		Writer:  cmd.OutOrStdout(),
	})

	err := runValidateCmd(
		cmd.Context(),
		cmd,
		[]string{sourceDir},
		validateFlags{
			skipSecrets:          true,
			strict:               true,
			ignoreMissingSchemas: true,
			// Push-time validation keeps the existing CR-level check (no Helm
			// render) so a push stays fast and offline; `ksail workload validate`
			// is where rendered-manifest validation applies.
			skipHelmRender: true,
			skipKinds:      nil, // extra skip-kinds are read from ksail.yaml (configuredSkipKinds)
		},
	)
	if err != nil {
		return fmt.Errorf("validate manifests: %w", err)
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "manifests validated",
		Timer:   outputTimer,
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

// buildAndPushArtifact builds an OCI artifact from the source directory and pushes it.
func buildAndPushArtifact(
	cmd *cobra.Command,
	params *pushParams,
	outputTimer timer.Timer,
) error {
	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "building oci artifact",
		Writer:  cmd.OutOrStdout(),
	})

	registryDisplay, registryEndpoint := formatRegistryEndpoints(params)

	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "pushing to %s",
		Args:    []any{registryDisplay},
		Writer:  cmd.OutOrStdout(),
	})

	builder := oci.NewWorkloadArtifactBuilder()

	_, err := builder.Build(cmd.Context(), oci.BuildOptions{
		Name:             params.Repository,
		SourcePath:       params.SourceDir,
		RegistryEndpoint: registryEndpoint,
		Repository:       params.Repository,
		Version:          params.Ref,
		Username:         params.Username,
		Password:         params.Password,
	})
	if err != nil {
		return fmt.Errorf("build and push oci artifact: %w", err)
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "oci artifact pushed",
		Timer:   outputTimer,
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

// formatRegistryEndpoints returns display and endpoint strings for a registry.
func formatRegistryEndpoints(params *pushParams) (string, string) {
	if params.Port > 0 {
		return fmt.Sprintf(
				"%s:%d/%s:%s", params.Host, params.Port, params.Repository, params.Ref,
			),
			fmt.Sprintf("%s:%d", params.Host, params.Port)
	}

	// External registry - no port (HTTPS implicit)
	return fmt.Sprintf("%s/%s:%s", params.Host, params.Repository, params.Ref),
		params.Host
}

// pushParams holds all resolved parameters for the push operation.
type pushParams struct {
	Host         string
	Port         int32
	Repository   string
	Ref          string
	SourceDir    string
	GitOpsEngine v1alpha1.GitOpsEngine
	Username     string

	Password   string
	IsExternal bool // True if this is an external registry (no auto-detection needed)
}

// resolvePushParams resolves all push parameters using priority-based detection.
//
// Priority order for registry resolution:
// 1. CLI flag or env var via Viper (--registry / KSAIL_REGISTRY)
// 2. Config file (ksail.yaml localRegistry)
// 3. Cluster GitOps resources (FluxInstance or ArgoCD Application)
// 4. Docker containers (matching cluster name)
// 5. Error (no registry found).
func resolvePushParams(
	cmd *cobra.Command,
	cmdCtx *commandContext,
	ociRef *oci.Reference,
	pathFlag string,
	viperInstance *viper.Viper,
) (*pushParams, error) {
	cfg := cmdCtx.ClusterCfg

	// A reference with a host and a port says where to push, so nothing is asked of the cluster.
	if ociRef != nil && ociRef.Host != "" && ociRef.Port > 0 {
		return newPushParamsFromOCIRef(cfg, ociRef, pathFlag, viperInstance)
	}

	registryInfo, err := detectRegistry(cmd, cmdCtx, ociRef, viperInstance)
	if err != nil {
		return nil, err
	}

	// Build params from detected registry info
	sourceDir := resolveSourceDir(cfg, pathFlag)

	// Canonicalize source directory (resolve symlinks + absolute) so that
	// the OCI builder targets the real directory and symlink-escape attacks
	// are prevented in CI pipelines processing external manifests.
	canonDir, canonErr := fsutil.EvalCanonicalPath(sourceDir)
	if canonErr != nil {
		return nil, fmt.Errorf("resolve source directory %q: %w", sourceDir, canonErr)
	}

	params := &pushParams{
		Host: registryInfo.Host,
		Port: registryInfo.Port,
		// The repository name reflects the user-supplied relative path, not the absolute
		// filesystem path.
		Repository: cmp.Or(registryInfo.Repository, registry.SanitizeRepoName(sourceDir)),
		Username:   registryInfo.Username,
		Password:   registryInfo.Password,
		IsExternal: registryInfo.IsExternal,
		SourceDir:  canonDir,
		Ref:        resolveRef(ociRef, cfg.Spec.Workload.Tag, registryInfo.Tag),
	}

	// Override with OCI reference values if provided
	err = applyOCIRefOverrides(params, ociRef)
	if err != nil {
		return nil, err
	}

	// Resolve GitOps engine
	params.GitOpsEngine = resolveGitOpsEngine(cfg)

	// Show success message with source using proper host:port formatting
	displayURL := registryhelpers.FormatRegistryURL(params.Host, params.Port, params.Repository)

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "%s (from %s)",
		Args:    []any{displayURL, registryInfo.Source},
		Timer:   cmdCtx.OutputTimer,
		Writer:  cmd.OutOrStdout(),
	})

	return params, nil
}

// detectRegistry shows the detection UI and resolves registry information.
func detectRegistry(
	cmd *cobra.Command,
	cmdCtx *commandContext,
	ociRef *oci.Reference,
	viperInstance *viper.Viper,
) (*registryhelpers.Info, error) {
	cmd.Println()
	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Emoji:   "🔎",
		Content: "Get registry details...",
		Writer:  cmd.OutOrStdout(),
	})

	cmdCtx.Timer.NewStage()

	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "resolving registry configuration",
		Writer:  cmd.OutOrStdout(),
	})

	var targetHost string
	if ociRef != nil {
		targetHost = ociRef.Host
	}

	registryInfo, err := registryhelpers.ResolveRegistry(
		cmd.Context(),
		registryhelpers.ResolveRegistryOptions{
			Viper:         viperInstance,
			ClusterConfig: cmdCtx.ClusterCfg,
			Project:       cmdCtx.Project,
			ClusterName:   cmdCtx.ClusterCfg.Spec.Cluster.Connection.Context,

			ConfirmSelectedCluster: selectedClusterPrompt(cmd),
			TargetHost:             targetHost,
		},
	)
	if err != nil {
		return nil, fmt.Errorf("resolve registry: %w", err)
	}

	return registryInfo, nil
}

// selectedClusterPrompt asks before a push to the selected cluster when nothing shows that it is the
// project's. It returns nil without a terminal, because then nobody can answer.
func selectedClusterPrompt(cmd *cobra.Command) func(contextName, address string) bool {
	if !confirm.IsTTY() {
		return nil
	}

	return func(contextName, address string) bool {
		notify.Warningf(
			cmd.OutOrStderr(),
			"Your kubeconfig has no cluster with this project's name. The push goes to %s, and the "+
				"selected cluster %q deploys it.",
			address,
			contextName,
		)

		_, _ = fmt.Fprint(cmd.OutOrStdout(), "Type \"yes\" to proceed: ")

		return confirm.PromptForConfirmation(cmd.OutOrStdout())
	}
}

// applyOCIRefOverrides applies OCI reference values to params if provided.
func applyOCIRefOverrides(params *pushParams, ociRef *oci.Reference) error {
	if ociRef == nil {
		return nil
	}

	if ociRef.FullRepository() != "" {
		params.Repository = ociRef.FullRepository()
	}

	if ociRef.Ref != "" {
		params.Ref = ociRef.Ref
	}

	return applyRegistryAddress(params, ociRef)
}

// applyRegistryAddress applies the host and port of the OCI reference. The port and login of the
// detected registry belong to that registry, so they are not used for another one.
func applyRegistryAddress(params *pushParams, ociRef *oci.Reference) error {
	otherName := ociRef.Host != "" && !strings.EqualFold(ociRef.Host, params.Host)

	if otherName && ociRef.Port == 0 && isRepositoryName(ociRef.Host) {
		return fmt.Errorf(
			"%w: use oci://%[2]s:<port>/%[3]s:%[4]s, or oci://docker.io/%[2]s/%[3]s:%[4]s for Docker Hub",
			ErrRegistryPortRequired,
			ociRef.Host,
			params.Repository,
			params.Ref,
		)
	}

	if !isSameRegistry(params, ociRef) {
		params.Port, params.Username, params.Password = 0, "", ""
	}

	if otherName {
		params.Host = ociRef.Host
	}

	if ociRef.Port > 0 {
		params.Port = ociRef.Port
	}

	return nil
}

// isSameRegistry reports whether the OCI reference stays on the detected registry.
func isSameRegistry(params *pushParams, ociRef *oci.Reference) bool {
	if ociRef.Host != "" && !strings.EqualFold(ociRef.Host, params.Host) &&
		registryName(ociRef.Host, ociRef.Port) != registryName(params.Host, params.Port) {
		return false
	}

	return ociRef.Port == 0 || isRegistryPort(params, ociRef.Port)
}

// registryName returns one name for all the ways to write Docker Hub, and otherwise the host.
func registryName(host string, port int32) string {
	host = strings.ToLower(host)
	if host == "index.docker.io" || (port == 0 && isRepositoryName(host)) {
		return "docker.io"
	}

	return host
}

// isRepositoryName reports whether a host without a port would be read as the first part of a
// repository on Docker Hub.
func isRepositoryName(host string) bool {
	return host != "localhost" && !strings.ContainsAny(host, ".:")
}

// isRegistryPort reports whether a push to the detected registry can use the given port. Without a
// port, a push tries HTTPS first, and a local registry may fall back to plain HTTP.
func isRegistryPort(params *pushParams, port int32) bool {
	if params.Port > 0 {
		return port == params.Port
	}

	if isRepositoryName(params.Host) {
		return false
	}

	return port == httpsPort || (port == httpPort && oci.IsLocalEndpoint(params.Host))
}

// newPushParamsFromOCIRef creates push params when the OCI reference names a host and a port. The login and
// the tag of the project's registry are used when the reference names that registry.
func newPushParamsFromOCIRef(
	cfg *v1alpha1.Cluster,
	ociRef *oci.Reference,
	pathFlag string,
	viperInstance *viper.Viper,
) (*pushParams, error) {
	sourceDir := resolveSourceDir(cfg, pathFlag)

	// Canonicalize source directory (resolve symlinks + absolute) so that
	// the OCI builder targets the real directory and symlink-escape attacks
	// are prevented in CI pipelines processing external manifests.
	canonDir, err := fsutil.EvalCanonicalPath(sourceDir)
	if err != nil {
		return nil, fmt.Errorf("resolve source directory %q: %w", sourceDir, err)
	}

	params := &pushParams{
		Host:         ociRef.Host,
		Port:         ociRef.Port,
		Repository:   ociRef.FullRepository(),
		SourceDir:    canonDir,
		GitOpsEngine: resolveGitOpsEngine(cfg),
		IsExternal:   false,
	}

	var registryTag string

	project, err := registryhelpers.ConfiguredRegistry(viperInstance, cfg)
	if err == nil && isSameRegistry(&pushParams{Host: project.Host, Port: project.Port}, ociRef) {
		params.Username, params.Password = project.Username, project.Password
		registryTag = project.Tag
	}

	params.Ref = resolveRef(ociRef, cfg.Spec.Workload.Tag, registryTag)

	return params, nil
}

// resolveRef determines the artifact ref/tag from the OCI ref, workload tag, registry-embedded tag, or default.
// Priority: OCI ref > workload tag > registry-embedded tag > default.
func resolveRef(ociRef *oci.Reference, workloadTag string, registryTag string) string {
	if ociRef != nil && ociRef.Ref != "" {
		return ociRef.Ref
	}

	if workloadTag != "" {
		return workloadTag
	}

	if registryTag != "" {
		return registryTag
	}

	return registry.DefaultLocalArtifactTag
}
