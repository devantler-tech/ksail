package cluster

import (
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/cli/cmd/clusterflags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// forceFlagName is the name of the confirmation-skip --force flag used by the
// delete command (where --force has never meant anything but skip-prompt).
const forceFlagName = "force"

// yesFlagName is the name of the confirmation-skip --yes flag on update. It skips
// KSail's interactive prompts only; it carries the ai.toolgen.confirm-flag
// annotation so the chat assistant auto-injects it after permission approval.
const yesFlagName = "yes"

// forceDrainFlagName is the name of the update --force-drain flag. It enables the
// destructive node-drain behavior (pods deleted directly, bypassing
// PodDisruptionBudgets) and partition wipes that the old --force flag implied. It
// is deliberately NOT a confirm-flag, so the chat assistant never injects it.
const forceDrainFlagName = "force-drain"

const updateLongDescription = `Update a Kubernetes cluster to match the current configuration.

This command applies changes from your ksail.yaml configuration to a running cluster.

For Talos clusters, many configuration changes can be applied in-place without
cluster recreation (e.g., network settings and kubelet config). Changes to
machine.registries.mirrors on Talos with Docker require recreating the cluster.
Hetzner updates preserve those running mirrors, and Omni manages its own node
configuration.

For Kind/K3d clusters, in-place updates are more limited. Worker node scaling
is supported for K3d, but most other changes require cluster recreation.

Changes are classified into the following categories:
  - In-Place: Applied without disruption
  - Reboot-Required: These changes may reboot nodes. Type "yes" at the prompt
    or pass --yes to apply them. Runs without a terminal on stdin require --yes.
  - Wipe-Required: Requires wiping node partitions (e.g. disk encryption
    migration); requires --force-drain
  - Rolling-Recreate: Nodes are replaced one at a time (e.g. a Talos × Hetzner
    server-type change); requires confirmation (or --yes to skip the prompt)
  - Recreate-Required: Require full cluster recreation; requires confirmation
    (or --yes). Without a terminal, as in CI, it is refused unless --yes is passed

Three more updates ask first, and need --yes without a terminal:
  - Removing nodes, because a node count in ksail.yaml is lower than the cluster's.
  - Updating another cluster than ksail.yaml describes: --name, --context,
    --provider or --distribution differs from the file.
  - Naming a cluster with these options without a ksail.yaml, because everything
    else is then set to the defaults.

Confirmation vs. disruption are two separate flags:
  - --yes (-y) skips KSail's interactive confirmation prompts only.
  - --force-drain additionally lets node drains delete pods directly (bypassing
    PodDisruptionBudgets) and authorizes partition wipes — use it when a budget
    would otherwise block a rolling reboot/recreate (may cause workload
    disruption or data loss).

Use --dry-run to preview changes without applying them.
Use --output json to emit a machine-readable diff for CI/MCP consumption.`

// NewUpdateCmd creates the cluster update command.
// The update command applies configuration changes to a running cluster.
// It supports in-place updates where possible and falls back to recreation when necessary.
func NewUpdateCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:          "update",
		Short:        "Update a cluster configuration",
		Long:         updateLongDescription,
		SilenceUsage: true,
		Annotations: map[string]string{
			annotations.AnnotationPermission: permissionWrite,
		},
	}

	cfgManager := setupMutationCmdFlags(cmd)

	registerUpdateConsentFlags(cmd, cfgManager)

	cmd.Flags().Bool("dry-run", false,
		"Preview changes without applying them")
	_ = cfgManager.Viper.BindPFlag("dry-run", cmd.Flags().Lookup("dry-run"))

	cmd.Flags().String("output", outputFormatText,
		"Output format: text (default) or json (machine-readable, for CI/MCP)")

	cmd.RunE = newUpdateRunE(cfgManager)

	return cmd
}

// newUpdateRunE wraps the update handler so that under --output json the run's
// real stdout carries exactly one JSON document and everything else goes to
// stderr.
func newUpdateRunE(
	cfgManager *ksailconfigmanager.ConfigManager,
) func(*cobra.Command, []string) error {
	runUpdate := lifecycle.WrapHandler(cfgManager.ForExistingCluster(), handleUpdateRunE)

	return func(cmd *cobra.Command, args []string) error {
		routeConfigLoadingProgress(cmd, cfgManager)

		doc, restore := reserveStdoutForJSONDocument(cmd)
		defer restore()

		err := runUpdate(cmd, args)
		if err != nil {
			return err
		}

		// Every successful --output json run leaves exactly one document on
		// stdout. A run that found nothing to apply reported that as text, so
		// it still owes its (empty) change summary.
		if doc != nil && !doc.emitted {
			emitDiffJSON(cmd, &clusterupdate.UpdateResult{})
		}

		return nil
	}
}

// registerUpdateConsentFlags registers the split consent/disruption flags for
// update: --yes (skip prompts, confirm-flag annotated), --force-drain (the
// destructive PDB-bypassing drain + partition wipes), and the hidden deprecated
// --force alias that maps to --yes for one release.
func registerUpdateConsentFlags(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
) {
	cmd.Flags().BoolP(yesFlagName, "y", false,
		"Skip KSail's interactive confirmation prompts (does NOT bypass "+
			"PodDisruptionBudgets — use --force-drain for that)")
	// --yes only skips KSail's own prompt, so the chat assistant may auto-inject
	// it after SDK-native permission approval.
	_ = cmd.Flags().SetAnnotation(
		yesFlagName, annotations.AnnotationConfirmFlag,
		[]string{annotations.AnnotationValueTrue},
	)

	cmd.Flags().Bool(forceDrainFlagName, false,
		"Make node drains delete pods directly, bypassing PodDisruptionBudgets, so a "+
			"rolling reboot/recreate completes even when a budget would block graceful "+
			"eviction; also authorizes partition wipes (may cause workload disruption "+
			"or data loss). This is the destructive behavior the old --force implied.")

	// --force is a deprecated combined flag retained for one release: it keeps its
	// full pre-split behavior (skip prompts AND the PDB-bypassing drain + partition
	// wipe) so existing scripts are unaffected, but is superseded by the narrower
	// --yes (skip prompts) and --force-drain (destructive drain). MarkDeprecated
	// hides it from help and prints a migration warning when used.
	cmd.Flags().Bool(forceFlagName, false,
		"Deprecated: use --yes (skip prompts) and/or --force-drain (destructive drain)")
	_ = cmd.Flags().MarkDeprecated(forceFlagName,
		"use --yes to skip prompts and/or --force-drain for the PDB-bypassing drain "+
			"(--force still does both for now, but will be removed)")
	_ = cfgManager.Viper.BindPFlag(forceFlagName, cmd.Flags().Lookup(forceFlagName))
}

// handleUpdateRunE wires the resolved run state into an updateOrchestrator and
// delegates the full update lifecycle (version reconciliation, diff computation,
// apply, and recreation) to it.
func handleUpdateRunE(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
	deps lifecycle.Deps,
) error {
	err := validateOutputFormat(cmd)
	if err != nil {
		return err
	}

	deps.Timer.Start()

	outputTimer := flags.MaybeTimer(cmd, deps.Timer)

	// Load and validate configuration using shared helper
	ctx, clusterName, err := loadAndValidateClusterConfig(cfgManager, deps, existingClusterTarget)
	if err != nil {
		return err
	}

	err = validateEKSMutationConfigSource(ctx)
	if err != nil {
		return err
	}

	// Refuse to reconcile configuration to a cluster ksail did not provision. When the target is an
	// unmanaged cluster (a managed cloud cluster, a kubeadm cluster, a colleague's cluster) the guard
	// rejects here — before any change is computed or applied — so `cluster update` never mutates a
	// cluster ksail does not own. Read-only operations still work. (ksail#5885, epic #5654.)
	awsResolution, awsOwnershipVerifier, err := guardUpdateTargetManaged(
		cmd.Context(), ctx.ClusterCfg, clusterName, ctx.EKSConfig,
	)
	if err != nil {
		return err
	}

	ctx.AWSResolution = awsResolution
	ctx.AWSOwnershipVerifier = awsOwnershipVerifier

	// Provisioners that write progress straight to the process's stdout (Talos)
	// would otherwise interleave it with the --output json document.
	if getOutputFormat(cmd) == outputFormatJSON {
		ctx.ProvisionerLogWriter = cmd.ErrOrStderr()
	}

	clusterflags.ApplyClusterMutationFlags(cmd, ctx.ClusterCfg)

	err = validatePostMutationFlags(ctx)
	if err != nil {
		return err
	}

	// The deprecated --force retains its FULL pre-split behavior for one release: it
	// both skips prompts (like --yes) AND enables the PDB-bypassing drain + partition
	// wipe (like --force-drain). This keeps existing `update --force` scripts working
	// unchanged; --yes and --force-drain are the new, narrower replacements.
	forceDeprecated := cfgManager.Viper.GetBool(forceFlagName)

	consent := resolveConsent(
		forceDeprecated,
		cmd.Flags().Lookup(yesFlagName),
	)
	// --force-drain is not viper-bound, so read it straight off the flag set.
	forceDrainFlag, _ := cmd.Flags().GetBool(forceDrainFlagName)
	forceDrain := forceDrainFlag || forceDeprecated

	orchestrator := newUpdateOrchestrator(
		cmd, cfgManager, ctx, deps, clusterName, consent, forceDrain,
	)

	return orchestrator.runAndRecordIdentity(outputTimer)
}

// resolveConsent reports whether the user consented to skip KSail's interactive
// confirmation prompts. Consent is granted by --yes or by the deprecated --force
// alias (resolved through viper). It deliberately does NOT govern the destructive
// PDB-bypassing drain or partition wipes — that is the separate --force-drain
// flag (read in handleUpdateRunE).
func resolveConsent(viperForce bool, yesFlag *pflag.Flag) bool {
	return viperForce || (yesFlag != nil && yesFlag.Changed && yesFlag.Value.String() == "true")
}

// diffExitCode is the exit code returned by the diff command when --exit-code is
// set and configuration drift is detected. This is a KSail-specific convention:
// 0 = no drift, 1 = error, 2 = drift detected.
// (Note: diff(1) uses 1 for differences; KSail reserves 1 for command errors and
// uses 2 for drift so CI scripts can distinguish drift from failures.)
const diffExitCode = 2
