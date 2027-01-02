package cluster

import (
	"context"
	"io"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/clusterflags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	talosprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/talos"
	"github.com/spf13/cobra"
)

// diffLongDesc describes the `ksail cluster diff` command.
const diffLongDesc = `Compare the desired cluster configuration (ksail.yaml) against the live
cluster state and report any drift.

This command detects installed components via the Kubernetes API and Helm
release history, then compares them against the configuration defined in
ksail.yaml. Changes are classified by impact (in-place, reboot-required,
rolling-recreate, recreate-required, wipe-required), using the categories from
'ksail cluster update'.

No changes are applied to the cluster; this is a read-only operation.

The cluster is resolved in the following priority order:
  1. From the --name flag override
  2. From metadata.name in the ksail.yaml config file
  3. From the current kubeconfig context

Use --output json for machine-readable output suitable for CI pipelines.
Use --exit-code to return exit code 2 when drift is detected or live state
cannot be read (useful for CI gates and monitoring scripts).

Use --include-version-drift to also report the distribution/Kubernetes version
reconciliation 'ksail cluster update' applies on every run (matching
'update --dry-run'). It is off by default: resolving the latest available
version performs OCI registry lookups, so enabling it makes diff
network-dependent and may report drift whenever upstream cuts a release.`

// NewDiffCmd creates the cluster diff command.
func NewDiffCmd() *cobra.Command {
	var (
		exitCodeFlag        bool
		includeVersionDrift bool
	)

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Show configuration drift between ksail.yaml and live cluster",
		Long:  diffLongDesc,
		Annotations: map[string]string{
			annotations.AnnotationDescription: "Compare desired cluster configuration against live state and report drift",
		},
		SilenceUsage: true,
	}

	cfgManager := newDiffConfigManager(cmd)

	cmd.Flags().String("output", "text",
		"Output format: text or json. Use json for machine-readable structured output.")

	cmd.Flags().BoolVar(&exitCodeFlag, "exit-code", false,
		"Return exit code 2 when drift is detected (for CI gates)")

	cmd.Flags().BoolVar(&includeVersionDrift, "include-version-drift", false,
		"Also report distribution/Kubernetes version drift the next 'cluster update' "+
			"would reconcile (performs OCI registry lookups; off by default)")

	clusterflags.RegisterNameFlag(cmd, cfgManager)

	cmd.RunE = func(cmd *cobra.Command, _ []string) error {
		// Validate output format before entering WrapHandler to avoid unnecessary
		// DI when the format is obviously invalid. Mirrors the diagnose pattern.
		err := validateOutputFormat(cmd)
		if err != nil {
			return err
		}

		format := getOutputFormat(cmd)
		routeConfigLoadingProgress(cmd, cfgManager)

		handler := lifecycle.WrapHandler(
			cfgManager,
			func(cmd *cobra.Command, cfgManager *ksailconfigmanager.ConfigManager, deps lifecycle.Deps) error {
				return handleDiffRunE(cmd, cfgManager, deps, diffOptions{
					exitCode:            exitCodeFlag,
					format:              format,
					includeVersionDrift: includeVersionDrift,
				})
			},
		)

		return handler(cmd, nil)
	}

	return cmd
}

func newDiffConfigManager(cmd *cobra.Command) *ksailconfigmanager.ConfigManager {
	cfgManager := ksailconfigmanager.NewCommandConfigManager(
		cmd,
		append(ksailconfigmanager.DefaultClusterFieldSelectors(),
			ksailconfigmanager.DefaultProviderFieldSelector(),
			ksailconfigmanager.ControlPlanesFieldSelector(),
			ksailconfigmanager.WorkersFieldSelector(),
		),
	)

	// Diff needs update's defaults while retaining its read-only flag surface.
	hideConfigOnlyFlags(cmd)

	for _, name := range []string{"provider", "control-planes", "workers"} {
		cmd.Flags().Lookup(name).Hidden = true
	}

	return cfgManager.ForExistingCluster()
}

// diffOptions bundles the per-invocation diff flags so handleDiffRunE keeps a
// short signature as options accrue.
type diffOptions struct {
	exitCode            bool
	format              string
	includeVersionDrift bool
}

// handleDiffRunE computes the diff between desired and live cluster state.
func handleDiffRunE(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
	deps lifecycle.Deps,
	opts diffOptions,
) error {
	ctx, _, err := loadAndValidateClusterConfig(cfgManager, deps, existingClusterTarget)
	if err != nil {
		return err
	}

	// Diff is read-only, so a context it cannot select stays a warning, recorded as an
	// unknown baseline so the result can never read as a clean "no drift".
	contextErr := resolveImplicitEKSKubeContext(cmd.Context(), ctx)
	if contextErr != nil {
		notify.Warningf(
			cmd.ErrOrStderr(),
			"Cannot select the eksctl kubeconfig context (drift detection may be incomplete): %v",
			contextErr,
		)
	}

	diff := computeSpecOnlyDiff(cmd, ctx)
	recordUnselectableKubeContext(diff, contextErr)
	nodeFieldEngine(ctx).MarkNodeFieldsUnknown(diff)

	// Opt-in: also report version-reconciliation drift (matches update --dry-run). It says on its
	// own why a version is skipped, unless it cannot read the running versions.
	skipWriter := cmd.ErrOrStderr()
	if opts.includeVersionDrift && mergeVersionDrift(cmd, ctx, diff) {
		skipWriter = io.Discard
	}

	// Also try provisioner-level diff for Updater-capable provisioners.
	// This adds distribution-specific changes (e.g., node counts, Talos config).
	mergeProvisionerDiff(cmd, ctx, diff, skipWriter)

	return reportDrift(cmd, diff, opts)
}

// reportDrift shows the drift, and returns an error for it when the user asked for an exit code.
func reportDrift(cmd *cobra.Command, diff *clusterupdate.UpdateResult, opts diffOptions) error {
	warnNotices(cmd, diff)

	switch {
	case diff.TotalChanges() > 0 || diff.HasUnknownBaseline():
		displayDiffResult(cmd, diff, opts.format)
	case opts.format == outputFormatJSON:
		emitDiffJSON(cmd, diff)
	case len(diff.Notices) == 0:
		notify.Infof(cmd.OutOrStdout(), "No configuration drift detected")
	}

	// An unknown baseline is treated as drift: the tool cannot confirm the cluster matches the
	// desired configuration. So is a difference that update cannot apply.
	drift := diff.TotalChanges() + len(diff.UnknownBaseline) + len(diff.Notices)
	if opts.exitCode && drift > 0 {
		return &DriftExitError{Changes: drift}
	}

	return nil
}

// holdWaitingPin compares the nodes with the version they run when the pinned Kubernetes version has
// to wait for the autoscaler nodes, because update leaves it alone as well.
func holdWaitingPin(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
	writer io.Writer,
) {
	pin := pinnedKubernetesVersion(ctx, upgrader)
	if _, limited := upgrader.(clusterupdate.KubernetesVersionLimiter); !limited || pin == "" {
		return
	}

	current, err := upgrader.GetCurrentVersions(cmd.Context(), resolveClusterNameFromContext(ctx))
	if err == nil && waitsForAutoscalerNodes(writer, upgrader, current, pin) {
		err = holdKubernetesVersion(upgrader, current.KubernetesVersion)
	}

	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot check whether the pinned Kubernetes version has to wait: %v", err)
	}
}

// displayDiffResult renders the diff output in the requested format.
func displayDiffResult(
	cmd *cobra.Command,
	diff *clusterupdate.UpdateResult,
	format string,
) {
	if format == outputFormatJSON {
		emitDiffJSON(cmd, diff)

		return
	}

	notify.Titlef(cmd.OutOrStdout(), "🔍", "Configuration drift")

	notify.Infof(
		cmd.OutOrStdout(),
		formatDiffTable(diff),
	)
}

// liveConfigDiffer provides checks for the read-only CLI that are omitted from
// the shared update and reconciliation plans.
type liveConfigDiffer interface {
	DiffLiveConfig(
		ctx context.Context,
		name string,
		oldSpec, newSpec *v1alpha1.ClusterSpec,
	) (*clusterupdate.UpdateResult, error)
}

// mergeProvisionerDiff attempts to compute and merge provisioner-specific diffs
// for distributions that support the Updater interface. Errors are logged as
// warnings and do not block the main spec-level diff.
func mergeProvisionerDiff(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	mainDiff *clusterupdate.UpdateResult,
	skipWriter io.Writer,
) {
	factory := newProvisionerFactory(ctx)

	provisioner, _, err := factory.Create(cmd.Context(), ctx.ClusterCfg)
	if err != nil {
		notify.Warningf(
			cmd.ErrOrStderr(),
			"Cannot create provisioner for provisioner-level diff (drift detection may be incomplete): %v",
			err,
		)

		return
	}

	if talos, ok := provisioner.(*talosprovisioner.Provisioner); ok {
		talos.WithLogWriter(cmd.ErrOrStderr())
	}

	upgrader, supportsUpgrade := provisioner.(clusterupdate.Upgrader)
	if supportsUpgrade {
		holdWaitingPin(cmd, ctx, upgrader, skipWriter)

		defer dropSkippedVersions(cmd.Context(), skipWriter, upgrader, mainDiff)
	}

	updater, ok := provisioner.(clusterprovisioner.Updater)
	if !ok {
		return
	}

	clusterName := resolveClusterNameFromContext(ctx)

	currentSpec, _, err := updater.GetCurrentConfig(cmd.Context(), clusterName)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot retrieve current config for provisioner-level diff: %v", err)

		return
	}

	desiredSpec := &ctx.ClusterCfg.Spec.Cluster
	nodeFieldEngine(ctx).CompareNodeFields(currentSpec, desiredSpec, mainDiff)
	mergeProvisionerConfigDiff(cmd, updater, clusterName, currentSpec, desiredSpec, mainDiff)
}

func mergeProvisionerConfigDiff(
	cmd *cobra.Command,
	updater clusterprovisioner.Updater,
	clusterName string,
	currentSpec, desiredSpec *v1alpha1.ClusterSpec,
	mainDiff *clusterupdate.UpdateResult,
) {
	diffConfig := updater.DiffConfig

	preview, hasLiveDiff := updater.(liveConfigDiffer)
	if hasLiveDiff {
		diffConfig = preview.DiffLiveConfig
	}

	provisionerDiff, err := diffConfig(cmd.Context(), clusterName, currentSpec, desiredSpec)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot compute provisioner-level diff: %v", err)

		if hasLiveDiff {
			mainDiff.UnknownBaseline = append(mainDiff.UnknownBaseline, clusterupdate.Change{
				Field:    "cluster.liveConfig",
				OldValue: clusterupdate.UnknownBaselineValue,
				Category: clusterupdate.ChangeCategoryUnknown,
				Reason:   "the provisioner could not read the live cluster configuration",
			})
		}

		return
	}

	specdiff.MergeProvisionerDiff(mainDiff, provisionerDiff)

	if provisionerDiff != nil {
		mainDiff.UnknownBaseline = append(
			mainDiff.UnknownBaseline,
			provisionerDiff.UnknownBaseline...)
	}
}

// nodeFieldEngine returns the engine that compares what only the provisioner can read from the
// running nodes: how many there are, and which versions they run.
func nodeFieldEngine(ctx *localregistry.Context) *specdiff.Engine {
	return specdiff.NewEngine(
		ctx.ClusterCfg.Spec.Cluster.Distribution,
		ctx.ClusterCfg.Spec.Cluster.Provider,
	)
}

// recordUnselectableKubeContext marks the live baseline unknown when the cluster's
// kubeconfig context could not be selected, so diff never reports a false clean.
func recordUnselectableKubeContext(diff *clusterupdate.UpdateResult, err error) {
	if err == nil || diff == nil {
		return
	}

	diff.UnknownBaseline = append(diff.UnknownBaseline, clusterupdate.Change{
		Field:    "cluster.connection.context",
		OldValue: clusterupdate.UnknownBaselineValue,
		NewValue: "selected kubeconfig context",
		Category: clusterupdate.ChangeCategoryUnknown,
		Reason:   "the cluster's kubeconfig context could not be selected; live state was not read",
	})
}
