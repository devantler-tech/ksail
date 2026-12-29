package env

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/fsutil"
	configmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/environment"
	"github.com/spf13/cobra"
)

// permissionWrite is the annotations.AnnotationPermission value that marks a
// command as state-modifying (and therefore requiring user confirmation).
const permissionWrite = "write"

// clustersDirSegment is the conventional sub-directory under the source directory
// that holds per-environment cluster overlays (sourceDir/clusters/<env>/), so a
// repository carrying several environments keeps each one in its own overlay.
const clustersDirSegment = "clusters"

// ErrSameEnvironment is returned when the destination environment name equals the
// source: there is nothing to clone and the clone would overwrite the source.
var ErrSameEnvironment = errors.New(
	"destination environment must differ from the source environment",
)

// ErrSourceConfigLoad is returned when the source environment's root config
// (ksail.<env>.yaml) cannot be loaded, e.g. it does not exist.
var ErrSourceConfigLoad = errors.New("failed to load source environment config")

// ErrSourceEKSContext prevents a clone retaining the source cluster's full context.
var ErrSourceEKSContext = errors.New("explicit EKS context selects the source cluster")

// addEnvironmentLongDesc documents the command, including the SOPS caveat the
// clone deliberately does not handle (re-encryption to the new environment's
// recipients) so the user knows to follow up.
const addEnvironmentLongDesc = `Clone an existing cluster environment into a new one.

Copies the source environment's overlay (<sourceDirectory>/clusters/<from>/) and
its root config (ksail.<from>.yaml, or the base ksail.yaml when <from> is the
environment it syncs, as "project init --multi-cluster" scaffolds) into a new
environment <name> with its own ksail.<name>.yaml, repointing the
structured identity along the way: the cluster-meta cluster_name, the
clusters/<env> path segment and content references, the root config's metadata
name, the connection context (distribution-aware), and — when --provider is given
— the provider. Unrelated configuration is preserved, including the kustomize
replacements block, base wiring, version pins and comments.

A full eksctl context selecting the source cluster is refused before writing.
Remove spec.cluster.connection.context from the source config before cloning so
the destination discovers its own context after cluster creation.

SOPS-encrypted files (*.enc.yaml) are copied verbatim with only their path
repointed; re-encrypt them to the new environment's recipients afterwards with
` + "`ksail workload cipher`" + ` if the environments use different keys.

Examples:
  # Clone the "prod" environment into a new "staging" environment
  ksail project env add staging --from prod

  # Clone "prod" into "dev" on a different provider, overwriting any existing files
  ksail project env add dev --from prod --provider Docker --force`

// NewAddCmd creates and returns the `project env add` command (formerly
// `project add-environment`; the deprecated aliases delegate here).
func NewAddCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "add <name>",
		Short:        "Clone an existing cluster environment into a new one",
		Long:         addEnvironmentLongDesc,
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		Annotations: map[string]string{
			annotations.AnnotationPermission: permissionWrite,
		},
	}

	cmd.Flags().StringP("from", "f", "", "Source environment to clone from (required)")
	_ = cmd.MarkFlagRequired("from")
	cmd.Flags().StringP(
		"provider", "p", "",
		"Provider for the new environment (defaults to the source provider)",
	)
	cmd.Flags().Bool("force", false, "Overwrite existing destination files")

	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		return HandleAddRunE(cmd, args[0])
	}

	return cmd
}

// addEnvironmentParams holds the resolved inputs for a clone.
type addEnvironmentParams struct {
	repoRoot       string
	srcName        string
	srcClusterName string
	srcConfigFile  string
	dstName        string
	srcProvider    string
	dstProvider    string
	distribution   v1alpha1.Distribution
	sourceDir      string
	force          bool
}

// HandleAddRunE handles the `project env add` command. It is exported for
// testing.
func HandleAddRunE(cmd *cobra.Command, dstName string) error {
	params, err := resolveAddEnvironmentParams(cmd, dstName)
	if err != nil {
		return err
	}

	return cloneEnvironment(cmd, params)
}

// validateEnvironmentNames rejects an invalid or path-like source or destination
// environment name before either is interpolated into a file path
// (ksail.<env>.yaml, clusters/<env>) — defence in depth ahead of the clone's
// downstream containment guard — and rejects cloning an environment onto itself.
func validateEnvironmentNames(srcName, dstName string) error {
	err := validateEnvironmentName(srcName)
	if err != nil {
		return fmt.Errorf("invalid source environment name: %w", err)
	}

	err = validateEnvironmentName(dstName)
	if err != nil {
		return fmt.Errorf("invalid environment name: %w", err)
	}

	if dstName == srcName {
		return fmt.Errorf("%w: %q", ErrSameEnvironment, dstName)
	}

	if dstName == environment.BaseEnvName {
		return fmt.Errorf(
			"%w: %q names the shared base overlay (clusters/%s/)",
			environment.ErrReservedEnvironmentName, dstName, environment.BaseEnvName,
		)
	}

	return nil
}

// resolveAddEnvironmentParams reads flags, loads the source config, and validates
// the destination before any file is written.
func resolveAddEnvironmentParams(
	cmd *cobra.Command,
	dstName string,
) (addEnvironmentParams, error) {
	srcName, _ := cmd.Flags().GetString("from")
	dstProvider, _ := cmd.Flags().GetString("provider")
	force, _ := cmd.Flags().GetBool("force")

	err := validateEnvironmentNames(srcName, dstName)
	if err != nil {
		return addEnvironmentParams{}, err
	}

	workDir, err := os.Getwd()
	if err != nil {
		return addEnvironmentParams{}, fmt.Errorf("failed to get current directory: %w", err)
	}

	// Canonicalise the working directory so the repository root matches the
	// symlink-resolved paths the clone's containment guard derives (on macOS
	// os.Getwd() returns the unresolved /var/... path while the guard resolves to
	// /private/var/...).
	canonWorkDir, err := fsutil.EvalCanonicalPath(workDir)
	if err != nil {
		return addEnvironmentParams{}, fmt.Errorf("failed to resolve current directory: %w", err)
	}

	// The explicit per-file loads below skip the config manager's
	// parent-directory traversal, so resolve the workspace root the same way it
	// would — the nearest ancestor holding ksail.yaml — letting the command run
	// from any subdirectory of the workspace and clone into the real tree.
	repoRoot := resolveWorkspaceRoot(canonWorkDir)

	srcConfigFile := declaredConfigFile(cmd, repoRoot, srcName)

	srcCfg, err := loadEnvironmentConfig(cmd, filepath.Join(repoRoot, srcConfigFile))
	if err != nil {
		return addEnvironmentParams{}, enrichSourceConfigError(cmd, repoRoot, err)
	}

	err = validateCloneSource(srcCfg, srcName, dstProvider)
	if err != nil {
		return addEnvironmentParams{}, err
	}

	distribution := srcCfg.Spec.Cluster.Distribution

	sourceDir, err := repoRelativeSourceDir(repoRoot, srcCfg.Spec.Workload.SourceDirectory)
	if err != nil {
		return addEnvironmentParams{}, err
	}

	return addEnvironmentParams{
		repoRoot:       repoRoot,
		srcName:        srcName,
		srcClusterName: srcCfg.Name,
		srcConfigFile:  srcConfigFile,
		dstName:        dstName,
		srcProvider:    string(srcCfg.Spec.Cluster.Provider),
		dstProvider:    dstProvider,
		distribution:   distribution,
		sourceDir:      sourceDir,
		force:          force,
	}, nil
}

// validateCloneSource validates identity and provider before any clone writes.
// The account and region of a destination EKS context cannot be guessed safely.
func validateCloneSource(cfg *v1alpha1.Cluster, sourceName, provider string) error {
	if cfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		name, _, known := clusterdetector.ParseEksctlContextTarget(
			cfg.Spec.Cluster.Connection.Context,
		)
		if known && (name == sourceName || name == cfg.Name) {
			return fmt.Errorf(
				"%w; remove spec.cluster.connection.context before cloning",
				ErrSourceEKSContext,
			)
		}
	}

	// Mirror init's early provider/distribution check rather than writing an unusable clone.
	if provider != "" {
		requestedProvider := v1alpha1.Provider(provider)

		err := requestedProvider.ValidateForDistribution(cfg.Spec.Cluster.Distribution)
		if err != nil {
			return fmt.Errorf("invalid --provider flag: %w", err)
		}
	}

	return nil
}

// repoRelativeSourceDir returns the source directory as a path relative to
// repoRoot. The config manager resolves spec.workload.sourceDirectory to an
// absolute path when it reads the config file; the clone needs it repo-relative so
// CloneOverlay can join it onto repoRoot without escaping. A value that is already
// relative is returned unchanged.
func repoRelativeSourceDir(repoRoot, sourceDir string) (string, error) {
	// The silent, validation-skipping load leaves a home-relative ("~/...")
	// sourceDirectory unexpanded (the config manager defers that to
	// ExpandHomePath), so expand it here — otherwise it would be joined onto
	// repoRoot as a literal "~" directory.
	if strings.HasPrefix(sourceDir, "~/") {
		expanded, err := fsutil.ExpandHomePath(sourceDir)
		if err != nil {
			return "", fmt.Errorf("expanding source directory: %w", err)
		}

		sourceDir = expanded
	}

	if !filepath.IsAbs(sourceDir) {
		return sourceDir, nil
	}

	canonSrc, err := fsutil.EvalCanonicalPath(sourceDir)
	if err != nil {
		return "", fmt.Errorf("resolving source directory: %w", err)
	}

	rel, err := filepath.Rel(repoRoot, canonSrc)
	if err != nil {
		return "", fmt.Errorf("resolving source directory relative to repository root: %w", err)
	}

	return rel, nil
}

// environmentConfigFile is the root config file an environment declares on its
// own: ksail.<name>.yaml, relative to the workspace root.
func environmentConfigFile(name string) string {
	return "ksail." + name + ".yaml"
}

// declaredConfigFile resolves which root config declares the named environment,
// relative to the workspace root: its own ksail.<name>.yaml when that file exists,
// otherwise the base ksail.yaml when discovery reports the name as the
// environment the base config syncs (the initial environment `project init
// --multi-cluster <name>` scaffolds, see environment.Environment.IsBaseSynced).
// Any other name resolves to ksail.<name>.yaml, so loading it reports the usual
// missing-config error. Precedence to the own file keeps its load error (e.g. a
// malformed ksail.<name>.yaml) visible instead of silently falling back to the
// base config.
func declaredConfigFile(cmd *cobra.Command, repoRoot, name string) string {
	own := environmentConfigFile(name)

	_, err := os.Lstat(filepath.Join(repoRoot, own))
	if err == nil {
		return own
	}

	envs, err := discoverWorkspaceEnvironments(cmd, repoRoot)
	if err != nil {
		return own
	}

	for _, env := range envs {
		if env.Name == name {
			return env.ConfigFile
		}
	}

	return own
}

// loadEnvironmentConfig loads a single root config (ksail.<name>.yaml or the base
// ksail.yaml) by path, to resolve an environment's provider, distribution and
// source directory. It is the shared loader behind `env add`'s --from, `env rm`
// and the environment.ConfigLoader that discoverWorkspaceEnvironments feeds to
// DeriveEnvironments, so every verb resolves a config the same silent,
// validation-skipping way: validation and distribution-specific config (e.g.
// Talos PKI) are skipped because the env verbs only need the structured
// identity, not a provisioning-ready config. The path is loaded as given — it
// does not traverse parent directories — so callers join it onto the resolved
// workspace root (see resolveWorkspaceRoot) rather than passing a bare file name.
func loadEnvironmentConfig(cmd *cobra.Command, configFile string) (*v1alpha1.Cluster, error) {
	// Apply the full loader's distribution and provider defaults: a config that
	// relies on them — like the base ksail.yaml `project init` scaffolds, which
	// writes neither — would otherwise report both as empty, and a --provider
	// override would be validated against an empty distribution.
	manager := ksailconfigmanager.NewConfigManager(
		cmd.OutOrStdout(),
		configFile,
		ksailconfigmanager.DefaultDistributionFieldSelector(),
		ksailconfigmanager.DefaultProviderFieldSelector(),
	)

	cfg, err := manager.Load(configmanager.LoadOptions{
		Silent:                 true,
		SkipValidation:         true,
		SkipDistributionConfig: true,
	})
	if err != nil {
		return nil, fmt.Errorf("%w (%s): %w", ErrSourceConfigLoad, configFile, err)
	}

	// This silent, validation-skipping load does not apply the path defaults, so
	// a config relying on the documented sourceDirectory default ("k8s") would
	// derive overlay paths from "" — clusters/<name> instead of
	// k8s/clusters/<name> — making a purge miss the real overlay and a clone
	// write to the wrong tree.
	if cfg.Spec.Workload.SourceDirectory == "" {
		cfg.Spec.Workload.SourceDirectory = v1alpha1.DefaultSourceDirectory
	}

	return cfg, nil
}

// enrichSourceConfigError augments a --from load failure with the environments
// actually declared in the workspace, so a mistyped source reports what is
// available instead of only that its config file was missing. It preserves the
// cause's error chain (ErrSourceConfigLoad) and returns it unchanged when discovery
// fails or finds no other environments.
func enrichSourceConfigError(cmd *cobra.Command, repoRoot string, cause error) error {
	envs, err := discoverWorkspaceEnvironments(cmd, repoRoot)
	if err != nil || len(envs) == 0 {
		return cause
	}

	names := make([]string, 0, len(envs))
	for _, env := range envs {
		names = append(names, env.Name)
	}

	return fmt.Errorf("%w (available environments: %s)", cause, strings.Join(names, ", "))
}

// discoverWorkspaceEnvironments loads declared environments relative to the resolved
// workspace root, preserving the same config-loading behavior for listing and errors.
func discoverWorkspaceEnvironments(
	cmd *cobra.Command,
	repoRoot string,
) ([]environment.Environment, error) {
	loader := func(configFile string) (*v1alpha1.Cluster, error) {
		return loadEnvironmentConfig(cmd, filepath.Join(repoRoot, configFile))
	}

	envs, err := environment.DeriveEnvironments(repoRoot, loader)
	if err != nil {
		return nil, fmt.Errorf("discovering environments: %w", err)
	}

	return envs, nil
}

// cloneEnvironment derives the structured rewrites and clones the source overlay
// and root config into the destination environment, reporting what was written.
func cloneEnvironment(cmd *cobra.Command, params addEnvironmentParams) error {
	out := cmd.OutOrStdout()

	notify.Activityf(out, "Cloning environment %q from %q...", params.dstName, params.srcName)

	configClone, err := prepareEnvironmentConfigClone(params)
	if err != nil {
		return fmt.Errorf("preparing environment config: %w", err)
	}

	overlayRewrites := environment.DeriveRewrites(
		params.srcName, params.dstName, params.dstProvider, params.srcProvider,
	)
	if params.srcClusterName != "" && params.srcClusterName != params.srcName {
		overlayRewrites = append(overlayRewrites, environment.Rewrite{
			Kind: environment.MetaFieldValue, Field: "cluster_name",
			Old: params.srcClusterName, New: params.dstName,
		})
	}

	srcOverlayDir := path.Join(params.sourceDir, clustersDirSegment, params.srcName)

	written, err := environment.CloneOverlay(
		params.repoRoot, srcOverlayDir, overlayRewrites, params.force,
	)
	if err != nil {
		return fmt.Errorf("cloning environment overlay: %w", err)
	}

	configPath, wroteConfig, err := configClone.Write(params.force)
	if err != nil {
		return fmt.Errorf("cloning environment config: %w", err)
	}

	reportClone(out, written, configPath, wroteConfig)

	return nil
}

// prepareEnvironmentConfigClone validates the target before overlay writes and
// captures the exact transformed source that will be committed afterwards.
func prepareEnvironmentConfigClone(params addEnvironmentParams) (environment.ConfigClone, error) {
	configRewrites := environment.DeriveConfigRewrites(
		params.srcName, params.dstName, params.dstProvider, params.srcProvider,
	)
	// An explicit derived context can use either the environment label or the
	// declared cluster name. Value-exact matching preserves genuinely custom ones.
	for _, sourceName := range []string{params.srcName, params.srcClusterName} {
		if ctxRewrite, ok := environment.DeriveContextRewrite(
			params.distribution, sourceName, params.dstName,
		); ok {
			configRewrites = append(configRewrites, ctxRewrite)
		}
	}

	// The destination is named explicitly: a base-synced source's root config is
	// ksail.yaml, whose name has no environment segment for the rewrites to repoint.
	// That config usually declares no cluster name or context either, so the clone
	// is given its own, or both environments would target the same default cluster.
	identity := environment.Identity{Name: params.dstName}
	if params.srcConfigFile == environment.BaseConfigFile {
		identity.Context = materializedContext(params.distribution, params.dstName)
	}

	clone, err := environment.PrepareEnvironmentConfigCloneForTarget(
		params.repoRoot,
		params.srcConfigFile,
		environmentConfigFile(params.dstName),
		configRewrites,
		environment.CloneTarget{Identity: identity, Provider: params.dstProvider},
	)
	if err != nil {
		return environment.ConfigClone{}, fmt.Errorf("preparing clone target: %w", err)
	}

	return clone, nil
}

// materializedContext returns the kubeconfig context to write into a clone of a
// base-synced config, or "" when the distribution's context name is only a partial
// guess: EKS and GKE contexts embed an account and location that are unknown until
// the cluster exists, so KSail derives those from the kubeconfig instead.
func materializedContext(distribution v1alpha1.Distribution, name string) string {
	if distribution == v1alpha1.DistributionEKS || distribution == v1alpha1.DistributionGKE {
		return ""
	}

	return distribution.ContextName(name)
}

// reportClone prints the files the clone wrote, or a skip note when --force was not
// set and the destination already existed.
func reportClone(out io.Writer, written []string, configPath string, wroteConfig bool) {
	for _, file := range written {
		notify.Activityf(out, "wrote %s", file)
	}

	if wroteConfig {
		notify.Activityf(out, "wrote %s", configPath)
	}

	if len(written) == 0 && !wroteConfig {
		notify.Infof(out, "nothing written: destination already exists (use --force to overwrite)")

		return
	}

	notify.Successf(out, "cloned environment to %d file(s)", len(written)+boolToInt(wroteConfig))
}

// boolToInt returns 1 for true and 0 for false, used to count the optional config
// file in the written total.
func boolToInt(value bool) int {
	if value {
		return 1
	}

	return 0
}
