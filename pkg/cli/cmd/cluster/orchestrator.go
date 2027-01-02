package cluster

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfighook"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	argocdclient "github.com/devantler-tech/ksail/v7/pkg/client/argocd"
	docker "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	fluxclient "github.com/devantler-tech/ksail/v7/pkg/client/flux"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	fluxinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/flux"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/spf13/cobra"
)

// updateOrchestrator carries the run state shared across every phase of a
// cluster update (version reconciliation, diff computation, apply, recreate).
// Holding cmd/cfgManager/ctx/deps/clusterName/consent/forceDrain/dryRun on the
// receiver replaces the long positional-argument signatures the phases used to
// thread. consent governs prompt-skipping and rolling-recreate authorization
// (--yes or the deprecated --force); forceDrain governs the destructive
// PDB-bypassing drain and partition wipes (--force-drain).
type updateOrchestrator struct {
	cmd         *cobra.Command
	cfgManager  *ksailconfigmanager.ConfigManager
	ctx         *localregistry.Context
	deps        lifecycle.Deps
	clusterName string
	consent     bool
	forceDrain  bool
	dryRun      bool
	// cancelled records that the user declined the update at a confirmation prompt.
	cancelled bool
	// cniReconciledBeforeUpgrade records that the CNI was already brought up to
	// date ahead of an in-place distribution upgrade in this run (ksail#8281).
	cniReconciledBeforeUpgrade bool
	// versionsReconciled records that version reconciliation may have changed the
	// cluster, so a baseline read before it is stale. It is set before each step
	// that can write, never after, so a failed or partial step also counts.
	versionsReconciled bool
	// baseline is the live configuration, read before version reconciliation.
	baseline *clusterBaseline
	// agreed is what the user agreed to before the first version upgrade, or nil before that.
	agreed *updateConsent
	// shown holds the changes that the user has seen.
	shown *clusterupdate.UpdateResult

	// distributionTarget is the distribution version this run upgraded to, or would upgrade
	// to in a dry run. It is empty when the distribution version stays as it is.
	distributionTarget string
	// recreationKubernetesTarget is the resolved Kubernetes version for an accepted recreation.
	recreationKubernetesTarget string

	// plannedUpgrades lists the upgrades that a dry run would do.
	plannedUpgrades clusterupdate.UpdateResult
}

// clusterBaseline is the live configuration read before version reconciliation.
type clusterBaseline struct {
	cluster  *v1alpha1.ClusterSpec
	provider *v1alpha1.ProviderSpec
}

// newUpdateOrchestrator builds the orchestrator from the resolved run state.
func newUpdateOrchestrator(
	cmd *cobra.Command,
	cfgManager *ksailconfigmanager.ConfigManager,
	ctx *localregistry.Context,
	deps lifecycle.Deps,
	clusterName string,
	consent bool,
	forceDrain bool,
) *updateOrchestrator {
	return &updateOrchestrator{
		cmd:         cmd,
		cfgManager:  cfgManager,
		ctx:         ctx,
		deps:        deps,
		clusterName: clusterName,
		consent:     consent,
		forceDrain:  forceDrain,
		dryRun:      cfgManager.Viper.GetBool("dry-run"),
	}
}

// run executes the cluster update logic. It computes a diff between current and
// desired configuration, then applies changes in-place where possible, falling
// back to cluster recreation when necessary.
func (o *updateOrchestrator) run(outputTimer timer.Timer) error {
	provisioner, cleanup, err := o.prepareProvisioner()
	if err != nil {
		return err
	}

	defer cleanup()

	// An implicit EKS context must be the one eksctl wrote, or every drift probe
	// reads nothing and update cannot inspect the cluster it would change.
	err = resolveImplicitEKSKubeContext(o.cmd.Context(), o.ctx)
	if err != nil {
		return err
	}

	// Fail fast when the user pinned a context the kubeconfig cannot resolve, so
	// update never reports "No changes detected" for a cluster it could not inspect.
	err = ensureConfiguredContextResolvable(o.ctx.ClusterCfg)
	if err != nil {
		return err
	}

	return o.runVerifiedProvisioner(provisioner, outputTimer)
}

// runAndRecordIdentity runs the update, then refreshes the cluster identity marker so it never
// describes an older KSail or a replaced kube-system (best effort; ksail#7191). A dry run or a
// declined update changes nothing, so it writes nothing either.
func (o *updateOrchestrator) runAndRecordIdentity(outputTimer timer.Timer) error {
	return recordIdentityAfterUpdate(o.cmd, o.clusterName, o.ctx.ClusterCfg, func() (bool, error) {
		proceed, err := o.confirmTarget()
		if err != nil || !proceed {
			return false, err
		}

		err = o.run(outputTimer)

		return !o.dryRun && !o.cancelled, err
	})
}

// recordIdentityAfterUpdate runs update and, when it succeeded and actually ran (not a dry run
// or a declined prompt), refreshes the cluster identity marker.
func recordIdentityAfterUpdate(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	update func() (applied bool, err error),
) error {
	applied, err := update()
	if err != nil {
		return err
	}

	if applied {
		writeClusterIdentityMarker(cmd, clusterName, clusterCfg)
	}

	return nil
}

func (o *updateOrchestrator) runVerifiedProvisioner(
	provisioner clusterprovisioner.Provisioner,
	outputTimer timer.Timer,
) error {
	if o.ctx.ClusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		return o.runEKSUpdate(provisioner, outputTimer)
	}

	updater, supportsUpdate := provisioner.(clusterprovisioner.Updater)
	if supportsUpdate {
		// Version reconciliation can mutate snapshots, autoscaler configuration and
		// nodes before the regular diff. Refuse an unknown baseline first.
		var err error

		o.baseline, err = o.readBaseline(updater)
		if err != nil {
			return err
		}
	}

	// Reconcile cluster versions declaratively on every update: each dimension
	// follows the latest supported version when unset, or the pinned value when set
	// (spec.cluster.kubernetesVersion / spec.cluster.talos.version, overridable via
	// --kubernetes-version / --distribution-version).
	recreated, err := o.reconcileClusterVersions(provisioner)
	if err != nil {
		return err
	}
	// If the cluster was recreated, skip the regular update flow — recreation
	// already started a fresh cluster at the target version.
	if recreated {
		return nil
	}

	if o.recreationAgreed() {
		o.showChanges(o.agreed.recreate)

		return o.executeRecreateFlow()
	}

	// Check if provisioner supports updates
	if !supportsUpdate {
		return o.runWithoutUpdater()
	}

	return o.runProvisionerDiff(updater, outputTimer)
}

func (o *updateOrchestrator) runProvisionerDiff(
	updater clusterprovisioner.Updater,
	outputTimer timer.Timer,
) error {
	// Reading the live configuration takes a minute or more on a large remote
	// cluster, so read it again only when reconciliation may have changed it.
	if o.versionsReconciled {
		o.baseline = nil
	}

	// Compute full diff; return error if current config cannot be retrieved
	// instead of falling back to recreation, which would be destructive.
	currentSpec, diff, diffErr := o.computeUpdateDiff(updater, o.baseline)
	if diffErr != nil {
		return diffErr
	}

	upgrader, ok := updater.(clusterupdate.Upgrader)
	if ok {
		// Version reconciliation has already said why.
		dropSkippedVersions(o.cmd.Context(), io.Discard, upgrader, diff)
	}

	o.mergePlannedUpgrades(diff)

	// Display changes summary
	o.showChanges(diff)

	return o.applyOrReportChanges(updater, currentSpec, diff, outputTimer)
}

// runWithoutUpdater handles distributions whose provisioner does not implement
// the Updater interface (e.g. VCluster): it computes a spec-level diff to avoid
// blind recreation when nothing changed and applies component chart-values
// changes, GitOps workload setup and a missing local registry without replacing the cluster. Other
// changes require recreation.
func (o *updateOrchestrator) runWithoutUpdater() error {
	specDiff := computeSpecOnlyDiff(o.cmd, o.ctx)
	o.mergePlannedUpgrades(specDiff)

	return o.applySpecOnlyDiff(specDiff)
}

func (o *updateOrchestrator) applySpecOnlyDiff(specDiff *clusterupdate.UpdateResult) error {
	if canApplySpecOnlyDiffInPlace(specDiff) {
		displayChangesSummary(o.cmd, specDiff)

		if o.dryRun {
			return nil
		}

		reconciler := newComponentReconciler(o.cmd, o.ctx.ClusterCfg, o.clusterName).
			withLocalRegistry(o.ctx, o.deps)
		result := clusterupdate.NewEmptyUpdateResult()
		err := reconciler.reconcileComponents(o.cmd.Context(), specDiff, result)
		reportFailedChanges(o.cmd, result)

		return finalizeInPlaceApply(o.cmd, o.ctx, reconciler, o.clusterName, result, err)
	}

	if specDiff.TotalChanges() == 0 {
		// Surface any unknown-baseline components so the user sees that the
		// current state could not be read, then exit without recreating.
		if specDiff.HasUnknownBaseline() {
			displayChangesSummary(o.cmd, specDiff)
		}

		reportNoApplicableChanges(o.cmd, specDiff)

		return nil
	}

	if o.dryRun {
		displayChangesSummary(o.cmd, specDiff)
		notify.Infof(
			o.cmd.OutOrStdout(),
			"Provisioner does not support in-place updates; "+
				"recreation would be required.\nDry run complete. No changes applied.",
		)

		return nil
	}

	// Show what the recreation is for, as the Updater path does before it
	// applies; under --output json this is the run's one document.
	displayChangesSummary(o.cmd, specDiff)

	return o.executeRecreateFlow()
}

// canApplySpecOnlyDiffInPlace allows chart-values reconciliation, workload setup
// for an installed GitOps engine, and creation of a missing local registry.
// Unknown baselines and other changes retain the existing recreation path.
func canApplySpecOnlyDiffInPlace(diff *clusterupdate.UpdateResult) bool {
	if diff.HasUnknownBaseline() || len(diff.InPlaceChanges) == 0 ||
		diff.TotalChanges() != len(diff.InPlaceChanges) {
		return false
	}

	repairingSync := slices.ContainsFunc(
		diff.InPlaceChanges,
		func(change clusterupdate.Change) bool {
			return change.Field == fieldGitOpsWorkloadSync
		},
	)

	return !slices.ContainsFunc(diff.InPlaceChanges, func(change clusterupdate.Change) bool {
		switch change.Field {
		case specdiff.LocalRegistryField, fieldGitOpsWorkloadSync:
			return false
		case fieldFluxDistributionVersion, specdiff.FluxVerifyField:
			// Workload setup already applies these Flux settings.
			return !repairingSync
		default:
			return !isChartValuesDriftField(change.Field)
		}
	})
}

// reconcileClusterVersions reconciles the cluster's distribution and Kubernetes
// versions toward their declared targets on every update. Each dimension follows
// the latest stable version available in the OCI registry when no version is
// declared (spec.cluster.talos.version / spec.cluster.kubernetesVersion, also
// settable via --distribution-version / --kubernetes-version), or reconciles
// toward the declared value when one is set. Distribution is reconciled first
// (the runtime must support the target Kubernetes version). Returns true when the
// cluster was recreated, in which case the caller skips the regular update flow.
//
// Distributions without an Upgrader (e.g. KWOK or EKS without its opt-in) have no version
// reconciliation; the regular update flow handles their changes.
//
// Reconciliation runs before the change summary is rendered, so its progress and outcome text is
// written through progressWriter: with --output json it goes to stderr, keeping the summary the
// only document on stdout.
func (o *updateOrchestrator) reconcileClusterVersions(
	provisioner clusterprovisioner.Provisioner,
) (bool, error) {
	upgrader, ok := provisioner.(clusterupdate.Upgrader)
	if !ok {
		return false, nil
	}

	return o.reconcileVersions(
		upgrader, versionresolver.NewPromotionAwareResolver(versionresolver.NewOCIResolver()),
	)
}

// reconcileVersions reconciles both versions against the ones the resolver finds.
func (o *updateOrchestrator) reconcileVersions(
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
) (bool, error) {
	currentVersions, err := upgrader.GetCurrentVersions(o.cmd.Context(), o.clusterName)
	if err != nil {
		return false, fmt.Errorf("failed to get current versions: %w", err)
	}

	err = o.checkPinnedKubernetes(upgrader, currentVersions)
	if err != nil {
		return false, err
	}

	// Distribution version first (the runtime must support the target K8s version).
	recreated, err := o.reconcileDistributionVersion(upgrader, resolver, currentVersions)
	if err != nil {
		return false, err
	}

	if recreated {
		return true, nil
	}

	return o.reconcileKubernetesAfterDistribution(upgrader, resolver, currentVersions)
}

func (o *updateOrchestrator) reconcileKubernetesAfterDistribution(
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	currentVersions *clusterupdate.VersionInfo,
) (bool, error) {
	// A distribution-driven recreation gets its Kubernetes version from create.
	// Configuration-driven recreation still resolves the Kubernetes target below.
	if !o.recreationAgreed() && o.distributionTarget != "" {
		version := recreatedKubernetesVersion(o.ctx, upgrader)
		if version != "" {
			notify.Infof(progressWriter(o.cmd),
				"The recreated cluster gets Kubernetes %s.", version)

			if o.dryRun {
				mergeRecreatedVersion(&o.plannedUpgrades, versionDimension{
					label:            kubernetesLabel,
					currentVersion:   currentVersions.KubernetesVersion,
					recreatedVersion: version,
					steps:            1,
				})
			}

			return false, nil
		}
	}

	planned := o.versionsAfterDistribution(upgrader, currentVersions)

	recreated, err := o.reconcileKubernetesVersion(upgrader, resolver, &planned)
	if err != nil || recreated || !o.recreationAgreed() {
		return recreated, err
	}

	return false, o.prepareTalosRecreationConfig(&planned)
}

func (o *updateOrchestrator) versionsAfterDistribution(
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
) clusterupdate.VersionInfo {
	planned := *current

	// An in-place distribution upgrade can raise the Kubernetes version the cluster supports.
	if o.distributionTarget != "" && upgradesDistributionInPlace(upgrader) {
		planned.DistributionVersion = o.distributionTarget
	}

	if o.recreationAgreed() {
		// Recreation deletes the current autoscaler workers along with the rest of the cluster.
		planned.AutoscalerDistributionVersion = ""
	}

	return planned
}

// pinnedKubernetesVersion returns the Kubernetes version to end on, or "" for the latest one.
func (o *updateOrchestrator) pinnedKubernetesVersion(upgrader clusterupdate.Upgrader) string {
	return pinnedKubernetesVersion(o.ctx, upgrader)
}

// pinnedKubernetesVersion returns spec.cluster.kubernetesVersion when it is set. Otherwise the
// upgrader may pin the Kubernetes version implicitly (VCluster bakes it into the embedded SDK image,
// so it cannot be reached by a discovery-driven recreation).
func pinnedKubernetesVersion(
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
) string {
	pin := strings.TrimSpace(ctx.ClusterCfg.Spec.Cluster.KubernetesVersion)
	if pin == "" {
		pin = strings.TrimSpace(upgrader.PinnedKubernetesVersion())
	}

	return pin
}

// checkPinnedKubernetes refuses a Kubernetes version that the cluster cannot be upgraded to before
// the distribution is upgraded in place. A recreated cluster starts at any version.
func (o *updateOrchestrator) checkPinnedKubernetes(
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
) error {
	pin := o.pinnedKubernetesVersion(upgrader)
	if pin == "" || !upgradesDistributionInPlace(upgrader) {
		return nil
	}

	target, reason, err := normalizePinnedVersion(pin, current.KubernetesVersion)
	if err != nil || reason != pinnedVersionProceed {
		return err
	}

	checker, ok := upgrader.(clusterupdate.KubernetesPathChecker)
	if !ok {
		return nil
	}

	err = checker.CheckKubernetesPath(current.KubernetesVersion, target)
	if err != nil {
		return fmt.Errorf("check pinned Kubernetes version: %w", err)
	}

	return nil
}

// ErrKubernetesNotSupported is returned when a Kubernetes version of the update does not fit the
// distribution version that the update ends on.
var ErrKubernetesNotSupported = errors.New("the versions do not fit together")

// checkKubernetesRunsOn refuses an upgrade path whose distribution versions cannot run the cluster's
// Kubernetes. Every version on the path has to run the version it has now, because the distribution is
// upgraded first, and the last one also has to run the pinned one. The refusal would otherwise come
// when all nodes are upgraded. A recreated cluster starts at any version.
func (o *updateOrchestrator) checkKubernetesRunsOn(
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
	path ...string,
) error {
	limiter, ok := upgrader.(clusterupdate.KubernetesVersionLimiter)
	if !ok || !upgradesDistributionInPlace(upgrader) || len(path) == 0 {
		return nil
	}

	for _, version := range path {
		err := o.checkRunningKubernetes(limiter, current, version)
		if err != nil {
			return err
		}
	}

	distributionVersion := path[len(path)-1]

	pin := o.pinnedKubernetesVersion(upgrader)
	if pin == "" {
		return nil
	}

	target, reason, err := normalizePinnedVersion(pin, current.KubernetesVersion)
	if err != nil || reason != pinnedVersionProceed {
		return err
	}

	if limiter.SupportsKubernetesVersion(distributionVersion, target) {
		return nil
	}

	return fmt.Errorf(
		"%w: %s %s cannot run Kubernetes %s; nothing was upgraded, so change one of the two versions",
		ErrKubernetesNotSupported,
		o.ctx.ClusterCfg.Spec.Cluster.Distribution,
		distributionVersion,
		target,
	)
}

// checkRunningKubernetes refuses a new distribution version that is too new for the Kubernetes version
// the cluster runs, or that this build cannot judge (#9294). A cluster that keeps its distribution
// version is left alone.
func (o *updateOrchestrator) checkRunningKubernetes(
	limiter clusterupdate.KubernetesVersionLimiter,
	current *clusterupdate.VersionInfo,
	distributionVersion string,
) error {
	if strings.TrimPrefix(distributionVersion, "v") ==
		strings.TrimPrefix(current.DistributionVersion, "v") {
		return nil
	}

	distribution := o.ctx.ClusterCfg.Spec.Cluster.Distribution

	if !canJudgeUpgrade(limiter, current, distributionVersion) {
		return fmt.Errorf(
			"%w: this KSail version does not know %s %s, so it cannot tell whether that version "+
				"runs the cluster's Kubernetes %s; nothing was upgraded, so update KSail or pin an older %s version",
			ErrKubernetesNotSupported,
			distribution,
			distributionVersion,
			current.KubernetesVersion,
			distribution,
		)
	}

	if limiter.SupportsKubernetesVersion(distributionVersion, current.KubernetesVersion) {
		return nil
	}

	needed := oldestSupportedKubernetes(limiter, distributionVersion, current.KubernetesVersion)
	if needed == "" {
		return fmt.Errorf(
			"%w: %s %s cannot run the cluster's Kubernetes %s; nothing was upgraded, so pin another %s version",
			ErrKubernetesNotSupported,
			distribution,
			distributionVersion,
			current.KubernetesVersion,
			distribution,
		)
	}

	advice := fmt.Sprintf(
		"pin %s %s, upgrade Kubernetes, and then upgrade %s",
		distribution, current.DistributionVersion, distribution,
	)
	if !limiter.SupportsKubernetesVersion(current.DistributionVersion, needed) {
		advice = fmt.Sprintf(
			"upgrade in steps: pin a %s version between %s and %s first",
			distribution, current.DistributionVersion, distributionVersion,
		)
	}

	return fmt.Errorf(
		"%w: %s %s needs Kubernetes %s or newer, and the cluster runs %s; nothing was upgraded, so %s",
		ErrKubernetesNotSupported,
		distribution,
		distributionVersion,
		needed,
		current.KubernetesVersion,
		advice,
	)
}

// oldestSupportedKubernetes returns the first minor version after the running one that the distribution
// version can run, or "" when there is none, as for a running version that is too new.
func oldestSupportedKubernetes(
	limiter clusterupdate.KubernetesVersionLimiter,
	distributionVersion, running string,
) string {
	// More minor versions than any distribution version is behind.
	const searched = 20

	version, err := versionresolver.ParseVersion(running)
	if err != nil {
		return ""
	}

	for minor := version.Minor + 1; minor <= version.Minor+searched; minor++ {
		candidate := fmt.Sprintf("v%d.%d.0", version.Major, minor)
		if limiter.SupportsKubernetesVersion(distributionVersion, candidate) {
			return candidate
		}
	}

	return ""
}

// reconcileDistributionVersion reconciles the distribution (OS) version: it caps
// at spec.cluster.talos.version when that pin is set (Talos), otherwise it follows
// the latest stable version discovered from the OCI registry.
func (o *updateOrchestrator) reconcileDistributionVersion(
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	currentVersions *clusterupdate.VersionInfo,
) (bool, error) {
	accepts := func(path ...string) error {
		return o.checkKubernetesRunsOn(upgrader, currentVersions, path...)
	}

	if pin := upgrader.PinnedDistributionVersion(); pin != "" {
		target, reason, err := normalizePinnedVersion(pin, currentVersions.DistributionVersion)
		if err != nil {
			return false, err
		}

		final := target
		if reason == pinnedVersionNewer {
			final = currentVersions.DistributionVersion
		}

		err = accepts(final)
		if err != nil {
			return false, err
		}

		if reason == pinnedVersionAlreadyAtIt {
			return o.reconcileDistributionImage(upgrader, target)
		}

		return o.executePinnedUpgrade(
			upgrader, distributionLabel, distributionLabel, upgrader.UpgradeDistribution, pin,
			currentVersions.DistributionVersion,
		)
	}

	return o.executeVersionUpgrade(versionUpgradeParams{
		upgrader:       upgrader,
		resolver:       resolver,
		upgradeType:    distributionLabel,
		imageRef:       upgrader.DistributionImageRef(),
		currentVersion: currentVersions.DistributionVersion,
		suffix:         upgrader.VersionSuffix(),
		applyFn:        upgrader.UpgradeDistribution,
		supported: knownDistributionVersions(
			progressWriter(o.cmd), upgrader, currentVersions,
		),
		accepts: accepts,
	})
}

// reconcileKubernetesVersion reconciles the Kubernetes version: it targets
// spec.cluster.kubernetesVersion when that pin is set, otherwise it follows the
// latest stable version discovered from the OCI registry.
func (o *updateOrchestrator) reconcileKubernetesVersion(
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	currentVersions *clusterupdate.VersionInfo,
) (bool, error) {
	pin := o.pinnedKubernetesVersion(upgrader)
	if pin != "" {
		if planner, ok := upgrader.(clusterupdate.KubernetesUpgradePlanner); ok {
			var err error

			pin, err = planner.ValidateKubernetesUpgrade(currentVersions.KubernetesVersion, pin)
			if err != nil {
				return false, fmt.Errorf("validate pinned Kubernetes upgrade: %w", err)
			}
		}

		if waitsForAutoscalerNodes(progressWriter(o.cmd), upgrader, currentVersions, pin) {
			return false, holdKubernetesVersion(upgrader, currentVersions.KubernetesVersion)
		}

		return o.executePinnedUpgrade(
			upgrader, kubernetesLabel, kubernetesLabel, upgrader.UpgradeKubernetes, pin,
			currentVersions.KubernetesVersion,
		)
	}

	return o.executeVersionUpgrade(versionUpgradeParams{
		upgrader:       upgrader,
		resolver:       resolver,
		upgradeType:    kubernetesLabel,
		imageRef:       upgrader.KubernetesImageRef(),
		currentVersion: currentVersions.KubernetesVersion,
		suffix:         upgrader.VersionSuffix(),
		applyFn:        upgrader.UpgradeKubernetes,
		supported: supportedKubernetesVersions(
			progressWriter(o.cmd), upgrader, currentVersions,
		),
	})
}

// upgradesDistributionInPlace reports whether a distribution upgrade keeps the cluster and
// its Kubernetes version.
func upgradesDistributionInPlace(upgrader clusterupdate.Upgrader) bool {
	inPlace, ok := upgrader.(clusterupdate.InPlaceDistributionUpgrader)

	return ok && inPlace.UpgradesDistributionInPlace()
}

// recordDistributionTarget remembers the distribution version the run ends on.
func (o *updateOrchestrator) recordDistributionTarget(dimension, version string) {
	if dimension == distributionLabel {
		o.distributionTarget = version
	}
}

// canJudgeUpgrade reports whether this build can tell which Kubernetes versions a new distribution
// version runs. A patch release runs the same ones as the running version.
func canJudgeUpgrade(
	limiter clusterupdate.KubernetesVersionLimiter,
	current *clusterupdate.VersionInfo,
	distributionVersion string,
) bool {
	if limiter.KnowsDistributionVersion(distributionVersion) {
		return true
	}

	target, targetErr := versionresolver.ParseVersion(distributionVersion)
	running, runningErr := versionresolver.ParseVersion(current.DistributionVersion)

	return targetErr == nil && runningErr == nil &&
		target.Major == running.Major && target.Minor == running.Minor
}

// knownDistributionVersions returns the filter that ends a distribution upgrade before a version that
// this build cannot judge, and says so once. It is empty when there is no such limit.
func knownDistributionVersions(
	out io.Writer,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
) []func(versionresolver.Version) bool {
	limiter, ok := upgrader.(clusterupdate.KubernetesVersionLimiter)
	if !ok || !upgradesDistributionInPlace(upgrader) {
		return nil
	}

	reported := false

	return []func(versionresolver.Version) bool{func(version versionresolver.Version) bool {
		if canJudgeUpgrade(limiter, current, version.Original) {
			return true
		}

		if !reported {
			notify.Warningf(
				out,
				"This KSail version does not know distribution version %s, so it does not upgrade to it. "+
					"Update KSail first.",
				version.Original,
			)

			reported = true
		}

		return false
	}}
}

// supportedVersions returns the filters for one version dimension.
func supportedVersions(
	out io.Writer,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
	dimension string,
) []func(versionresolver.Version) bool {
	if dimension == distributionLabel {
		return knownDistributionVersions(out, upgrader, current)
	}

	return supportedKubernetesVersions(out, upgrader, current)
}

// supportedKubernetesVersions returns the filter that leaves out Kubernetes versions that a node of
// the cluster cannot run. It is empty when there is no such limit. When only the autoscaler nodes
// hold a version back, it says so once.
func supportedKubernetesVersions(
	out io.Writer,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
) []func(versionresolver.Version) bool {
	limiter, ok := upgrader.(clusterupdate.KubernetesVersionLimiter)
	if !ok {
		return nil
	}

	reported := false

	return []func(versionresolver.Version) bool{func(version versionresolver.Version) bool {
		if !limiter.SupportsKubernetesVersion(current.DistributionVersion, version.Original) {
			return false
		}

		if autoscalerNodesSupport(limiter, current, version.Original) {
			return true
		}

		if !reported {
			reportAutoscalerLimit(out, current, version.Original)

			reported = true
		}

		return false
	}}
}

// autoscalerNodesSupport reports whether the autoscaler nodes can run a Kubernetes version.
func autoscalerNodesSupport(
	limiter clusterupdate.KubernetesVersionLimiter,
	current *clusterupdate.VersionInfo,
	kubernetesVersion string,
) bool {
	return current.AutoscalerDistributionVersion == "" ||
		limiter.SupportsKubernetesVersion(current.AutoscalerDistributionVersion, kubernetesVersion)
}

// waitsForAutoscalerNodes reports whether a pinned Kubernetes version has to wait until the
// autoscaler nodes are replaced, and says so. Refusing the update instead would never end: the same
// update is what replaces those nodes, after the version steps.
func waitsForAutoscalerNodes(
	out io.Writer,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
	pin string,
) bool {
	limiter, ok := upgrader.(clusterupdate.KubernetesVersionLimiter)
	if !ok || autoscalerNodesSupport(limiter, current, pin) {
		return false
	}

	target, reason, err := normalizePinnedVersion(pin, current.KubernetesVersion)
	if err != nil || reason != pinnedVersionProceed {
		return false
	}

	reportAutoscalerLimit(out, current, target)

	return true
}

// holdKubernetesVersion keeps a pin that has to wait out of the configuration that the rest of the
// update writes to the nodes. Otherwise that step would install the version without an upgrade.
func holdKubernetesVersion(upgrader clusterupdate.Upgrader, runningVersion string) error {
	holder, ok := upgrader.(clusterupdate.KubernetesVersionHolder)
	if !ok {
		return nil
	}

	err := holder.HoldKubernetesVersion(runningVersion)
	if err != nil {
		return fmt.Errorf("keep Kubernetes %s: %w", runningVersion, err)
	}

	return nil
}

func reportAutoscalerLimit(
	out io.Writer,
	current *clusterupdate.VersionInfo,
	kubernetesVersion string,
) {
	notify.Warningf(out,
		"Autoscaler nodes still run distribution version %s, which cannot run Kubernetes %s. "+
			"Run the update again when they are replaced.",
		current.AutoscalerDistributionVersion, kubernetesVersion)
}

// distributionLabel names the distribution (OS) version dimension in user output
// and as the PrepareConfigForVersion key.
const distributionLabel = "distribution"

// kubernetesLabel names the Kubernetes version dimension in the same places.
const kubernetesLabel = "Kubernetes"

// upgradeFunc is the signature for UpgradeKubernetes / UpgradeDistribution.
type upgradeFunc func(ctx context.Context, clusterName, fromVersion, toVersion string) error

// versionUpgradeParams bundles the per-dimension inputs to executeVersionUpgrade
// (which version dimension, its image reference, current version, and apply hook),
// keeping the method receiver free of the long positional argument list.
type versionUpgradeParams struct {
	upgrader       clusterupdate.Upgrader
	resolver       versionresolver.Resolver
	upgradeType    string
	imageRef       string
	currentVersion string
	suffix         string
	applyFn        upgradeFunc
	// supported leaves out versions the cluster cannot run.
	supported []func(versionresolver.Version) bool
	// accepts refuses the versions the upgrade goes through, before anything changes.
	accepts func(path ...string) error
}

// skipsUpgrade reports whether the upgrader would skip an upgrade to a version, and says why.
func (o *updateOrchestrator) skipsUpgrade(
	upgrader clusterupdate.Upgrader,
	label, version string,
) bool {
	return reportSkippedUpgrade(
		o.cmd.Context(), progressWriter(o.cmd), upgrader, label, version,
	)
}

// executeVersionUpgrade discovers available versions, computes an upgrade path,
// and applies each step. For distributions requiring recreation, it jumps to the
// latest version and triggers a single recreate.
func (o *updateOrchestrator) executeVersionUpgrade(params versionUpgradeParams) (bool, error) {
	if params.imageRef == "" ||
		o.skipsUpgrade(params.upgrader, params.upgradeType, params.currentVersion) {
		// This distribution has no separate image to discover versions from for
		// this dimension (e.g. it bundles its version with Kubernetes); nothing to
		// reconcile here. Nor is there for an upgrade that would be skipped.
		return false, nil
	}

	notify.WriteMessage(notify.Message{
		Type: notify.ActivityType,
		Content: fmt.Sprintf(
			"discovering available %s versions from %s", params.upgradeType, params.imageRef,
		),
		Writer: progressWriter(o.cmd),
	})

	path, err := o.acceptedUpgradePath(params)
	if err != nil {
		if params.upgradeType == distributionLabel &&
			errors.Is(err, versionresolver.ErrNoUpgradesAvailable) {
			return o.reconcileDistributionImage(params.upgrader, params.currentVersion)
		}

		return o.handleUpgradePathError(params.upgradeType, params.currentVersion, err)
	}

	o.reportRecreation(params.upgrader, params.upgradeType)

	targetVersion := path[len(path)-1].Version.Original

	// Display upgrade path
	notify.WriteMessage(notify.Message{
		Type: notify.InfoType,
		Content: fmt.Sprintf(
			"%s upgrade path: %s → %s (%d step(s))",
			params.upgradeType,
			params.currentVersion,
			targetVersion,
			len(path),
		),
		Writer: progressWriter(o.cmd),
	})

	if o.dryRun {
		o.recordDistributionTarget(params.upgradeType, targetVersion)
		o.planUpgrade(
			params.upgrader, params.upgradeType, params.currentVersion,
			targetVersion, latestVersionReason, len(path),
		)

		return o.reportVersionUpgradeDryRun(params.upgradeType, path)
	}

	proceed, err := o.prepareVersionUpgrade(params, targetVersion)
	if err != nil || !proceed {
		return !proceed && err == nil, err
	}

	return o.applyVersionUpgradePath(params, path)
}

// acceptedUpgradePath computes the upgrade path, and refuses it when a version on it, or the running
// one when there is nothing newer, is not accepted.
func (o *updateOrchestrator) acceptedUpgradePath(
	params versionUpgradeParams,
) ([]versionresolver.UpgradeStep, error) {
	path, err := versionresolver.ComputeUpgradePath(
		o.cmd.Context(), params.resolver, params.imageRef, params.currentVersion, params.suffix,
		params.supported...,
	)
	if err != nil && !errors.Is(err, versionresolver.ErrNoUpgradesAvailable) {
		return nil, fmt.Errorf("failed to compute %s upgrade path: %w", params.upgradeType, err)
	}

	if params.accepts != nil {
		versions := make([]string, 0, len(path))
		for _, step := range path {
			versions = append(versions, step.Version.Original)
		}

		if len(versions) == 0 {
			versions = []string{params.currentVersion}
		}

		acceptErr := params.accepts(versions...)
		if acceptErr != nil {
			return nil, acceptErr
		}
	}

	return path, err //nolint:wrapcheck // ErrNoUpgradesAvailable, which the caller handles.
}

// prepareVersionUpgrade settles the planned changes, and then the CNI that a distribution upgrade
// needs. It returns whether the upgrade should proceed.
func (o *updateOrchestrator) prepareVersionUpgrade(
	params versionUpgradeParams,
	target string,
) (bool, error) {
	proceed, err := o.settleBeforeUpgrade(
		params.upgrader, o.recreatesCluster(params.upgrader, params.upgradeType),
		o.restartingUpgrade(params.upgrader, params.upgradeType, params.currentVersion, target),
	)
	if err != nil || !proceed || o.recreationAgreed() || params.upgradeType != distributionLabel {
		return proceed, err
	}

	err = o.reconcileCNIBeforeDistributionUpgrade(params.upgrader)

	return err == nil, err
}

// handleUpgradePathError maps a ComputeUpgradePath failure to the right outcome:
// an "already latest" no-op is informational, anything else is surfaced.
func (o *updateOrchestrator) handleUpgradePathError(
	upgradeType, currentVersion string,
	err error,
) (bool, error) {
	if errors.Is(err, versionresolver.ErrNoUpgradesAvailable) {
		notify.Infof(progressWriter(o.cmd),
			"%s is already at the latest supported version (%s)", upgradeType, currentVersion)

		return false, nil
	}

	return false, err
}

// reportVersionUpgradeDryRun prints the computed upgrade path without applying it.
func (o *updateOrchestrator) reportVersionUpgradeDryRun(
	upgradeType string,
	path []versionresolver.UpgradeStep,
) (bool, error) {
	for i, step := range path {
		_, _ = fmt.Fprintf(progressWriter(o.cmd), "  %d. %s\n", i+1, step.Version.Original)
	}

	notify.Infof(progressWriter(o.cmd), "Dry run complete. No %s upgrades applied.", upgradeType)

	return false, nil
}

// applyVersionUpgradePath stages the final target for an agreed recreation. Otherwise it
// probes the first upgrade step to discover the upgrade
// mechanism: recreation-based distributions (Kind/K3d/VCluster) return
// ErrRecreationRequired without touching the cluster, so the path jumps to the
// latest version and recreates once; rolling-upgrade distributions (Talos) apply
// the first step in the probe and continue with the remaining steps.
func (o *updateOrchestrator) applyVersionUpgradePath(
	params versionUpgradeParams,
	path []versionresolver.UpgradeStep,
) (bool, error) {
	targetVersion := path[len(path)-1].Version.Original

	if o.recreationAgreed() {
		return false, o.prepareRecreationVersion(params.upgrader, params.upgradeType, targetVersion)
	}

	probeErr := params.applyFn(
		o.cmd.Context(), o.clusterName, params.currentVersion, path[0].Version.Original,
	)
	if probeErr != nil && errors.Is(probeErr, clustererr.ErrUpgradeSkipped) {
		notify.Infof(progressWriter(o.cmd), "%s upgrade skipped: %v", params.upgradeType, probeErr)

		return false, nil
	}

	if probeErr != nil && errors.Is(probeErr, clustererr.ErrRecreationRequired) {
		prepErr := params.upgrader.PrepareConfigForVersion(params.upgradeType, targetVersion)
		if prepErr != nil {
			return false, fmt.Errorf(
				"failed to prepare config for %s %s: %w",
				params.upgradeType, targetVersion, prepErr,
			)
		}

		return true, o.handleRecreationUpgrade(
			params.upgradeType, params.currentVersion, targetVersion,
		)
	}

	// Rolling upgrade (Talos): first step already applied by the probe, continue with the rest.
	if probeErr != nil {
		return o.reportFailedUpgradeStep(
			params, 1, len(path), params.currentVersion, path[0].Version.Original, probeErr,
		)
	}

	notify.WriteMessage(notify.Message{
		Type: notify.SuccessType,
		Content: fmt.Sprintf("%s upgraded: step 1/%d → %s",
			params.upgradeType, len(path), path[0].Version.Original),
		Writer: progressWriter(o.cmd),
	})

	return o.applyRemainingUpgradeSteps(params, path, targetVersion)
}

// applyRemainingUpgradeSteps applies the rolling-upgrade steps after the probe
// step, reporting per-step progress and the final completion message.
func (o *updateOrchestrator) applyRemainingUpgradeSteps(
	params versionUpgradeParams,
	path []versionresolver.UpgradeStep,
	targetVersion string,
) (bool, error) {
	for stepIdx := 1; stepIdx < len(path); stepIdx++ {
		step := path[stepIdx]
		prevVersion := path[stepIdx-1].Version.Original

		notify.WriteMessage(notify.Message{
			Type: notify.ActivityType,
			Content: fmt.Sprintf("upgrading %s: step %d/%d (%s → %s)",
				params.upgradeType, stepIdx+1, len(path), prevVersion, step.Version.Original),
			Writer: progressWriter(o.cmd),
		})

		applyErr := params.applyFn(
			o.cmd.Context(), o.clusterName, prevVersion, step.Version.Original,
		)
		if applyErr != nil {
			return o.reportFailedUpgradeStep(
				params, stepIdx+1, len(path), prevVersion, step.Version.Original, applyErr,
			)
		}

		notify.WriteMessage(notify.Message{
			Type: notify.SuccessType,
			Content: fmt.Sprintf("%s upgraded: step %d/%d → %s",
				params.upgradeType, stepIdx+1, len(path), step.Version.Original),
			Writer: progressWriter(o.cmd),
		})
	}

	o.recordDistributionTarget(params.upgradeType, targetVersion)

	notify.WriteMessage(notify.Message{
		Type: notify.SuccessType,
		Content: fmt.Sprintf(
			"%s upgrade complete: %s → %s",
			params.upgradeType, params.currentVersion, targetVersion,
		),
		Writer: progressWriter(o.cmd),
	})

	return false, nil
}

// handleRecreationUpgrade handles version upgrades for distributions that require
// cluster recreation (Kind, K3d, VCluster). It confirms with the user, then
// recreates the cluster which will pick up the latest configured version.
func (o *updateOrchestrator) handleRecreationUpgrade(
	upgradeType string,
	currentVersion, targetVersion string,
) error {
	notify.WriteMessage(notify.Message{
		Type: notify.InfoType,
		Content: fmt.Sprintf(
			"%s upgrade from %s to %s requires cluster recreation",
			upgradeType, currentVersion, targetVersion,
		),
		Writer: o.cmd.OutOrStdout(),
	})

	// Under --output json the recreation is the run's result: record it as the
	// one document, in the shape `cluster diff --include-version-drift` reports.
	if getOutputFormat(o.cmd) == outputFormatJSON && o.shown == nil {
		emitDiffJSON(o.cmd, &clusterupdate.UpdateResult{
			RecreateRequired: []clusterupdate.Change{{
				Field:    strings.ToLower(upgradeType) + ".version",
				OldValue: currentVersion,
				NewValue: targetVersion,
				Category: clusterupdate.ChangeCategoryRecreateRequired,
				Reason:   "version upgrade requires cluster recreation",
			}},
		})
	}

	return o.executeRecreateFlow()
}

// pinnedVersionSkipReason indicates why a pinned version upgrade was skipped.
type pinnedVersionSkipReason int

const (
	pinnedVersionProceed     pinnedVersionSkipReason = iota // No skip — proceed with upgrade.
	pinnedVersionAlreadyAtIt                                // Cluster is already at the pinned version.
	pinnedVersionNewer                                      // Cluster is newer than the pinned version.
)

// reportRecreation says so when upgrading a version deletes the cluster.
func (o *updateOrchestrator) reportRecreation(upgrader clusterupdate.Upgrader, label string) {
	if o.recreatesCluster(upgrader, label) {
		notify.Infof(progressWriter(o.cmd),
			"This %s upgrade deletes and recreates the cluster.", label)
	}
}

// reportPinnedUpgradePreamble normalizes a pinned version for the given dimension
// (label, e.g. "distribution" or "Kubernetes") and reports the no-op cases:
// already at the pin, newer than the pin (downgrade guard), or dry-run. It returns
// the normalized version and whether the caller should proceed with the upgrade.
func (o *updateOrchestrator) reportPinnedUpgradePreamble(
	upgrader clusterupdate.Upgrader,
	label, rawPinnedVersion, currentVersion string,
) (string, bool, error) {
	pinnedVersion, skipReason, err := normalizePinnedVersion(rawPinnedVersion, currentVersion)
	if err != nil {
		return "", false, err
	}

	switch skipReason {
	case pinnedVersionAlreadyAtIt:
		// Already at the pin is a no-op for this dimension; stay silent so the run
		// only reports diffs, applied changes, and skip/success/fail outcomes. The
		// overall "No changes detected" line already covers this case.
		return pinnedVersion, false, nil
	case pinnedVersionNewer:
		notify.Infof(progressWriter(o.cmd),
			"cluster is at %s which is newer than pinned version %s; skipping downgrade",
			currentVersion, pinnedVersion)

		return pinnedVersion, false, nil
	case pinnedVersionProceed:
	}

	if o.skipsUpgrade(upgrader, label, pinnedVersion) {
		return pinnedVersion, false, nil
	}

	o.reportRecreation(upgrader, label)

	notify.WriteMessage(notify.Message{
		Type: notify.InfoType,
		Content: fmt.Sprintf("%s upgrade capped at pinned version %s (current: %s)",
			label, pinnedVersion, currentVersion),
		Writer: progressWriter(o.cmd),
	})

	if o.dryRun {
		o.recordDistributionTarget(label, pinnedVersion)
		o.planUpgrade(
			upgrader, label, currentVersion, pinnedVersion, pinnedViaConfigurationReason, 1,
		)
		notify.Infof(progressWriter(o.cmd),
			"Dry run complete. Would upgrade %s to pinned version %s.", label, pinnedVersion)

		return pinnedVersion, false, nil
	}

	return pinnedVersion, true, nil
}

// executePinnedUpgrade reconciles one version dimension (distribution or
// Kubernetes) toward an explicit pin, guarding against downgrades and honoring
// dry-run via reportPinnedUpgradePreamble. label names the dimension in user
// output, dimension is the PrepareConfigForVersion key, and applyFn is the
// upgrader method for the dimension. The bool return reports whether the
// cluster was recreated (distributions that cannot upgrade in place — e.g.
// Docker-provider Talos OS upgrades or Kind/K3d/VCluster Kubernetes upgrades —
// reach the pinned version by recreation).
func (o *updateOrchestrator) executePinnedUpgrade(
	upgrader clusterupdate.Upgrader,
	label, dimension string,
	applyFn upgradeFunc,
	rawPinnedVersion string,
	currentVersion string,
) (bool, error) {
	pinnedVersion, proceed, err := o.reportPinnedUpgradePreamble(
		upgrader, label, rawPinnedVersion, currentVersion,
	)
	if err != nil || !proceed {
		return false, err
	}

	proceed, err = o.settleBeforeUpgrade(
		upgrader, o.recreatesCluster(upgrader, label),
		o.restartingUpgrade(upgrader, label, currentVersion, pinnedVersion),
	)
	if err != nil || !proceed {
		return !proceed && err == nil, err
	}

	if o.recreationAgreed() {
		return false, o.prepareRecreationVersion(upgrader, dimension, pinnedVersion)
	}

	if dimension == distributionLabel {
		err = o.reconcileCNIBeforeDistributionUpgrade(upgrader)
		if err != nil {
			return false, err
		}
	}

	upgradeErr := applyFn(o.cmd.Context(), o.clusterName, currentVersion, pinnedVersion)
	if upgradeErr != nil {
		return o.handlePinnedUpgradeError(
			upgrader, label, dimension, pinnedVersion, currentVersion, upgradeErr,
		)
	}

	o.recordDistributionTarget(dimension, pinnedVersion)

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: label + " upgraded to pinned version " + pinnedVersion,
		Writer:  progressWriter(o.cmd),
	})

	return false, nil
}

// handlePinnedUpgradeError maps an upgrade error for one version dimension to
// the right outcome: a skipped upgrade is informational, a recreation-required
// result prepares the config at the pinned version and recreates the cluster
// (recreation-based distributions reach the pinned version by recreating at
// it — e.g. Docker-provider Talos for the OS, Kind/K3d/VCluster for
// Kubernetes), and any other error is surfaced.
func (o *updateOrchestrator) handlePinnedUpgradeError(
	upgrader clusterupdate.Upgrader,
	label, dimension, pinnedVersion, currentVersion string,
	upgradeErr error,
) (bool, error) {
	if errors.Is(upgradeErr, clustererr.ErrUpgradeSkipped) {
		notify.Infof(progressWriter(o.cmd), "%s upgrade skipped: %v", label, upgradeErr)

		return false, nil
	}

	if errors.Is(upgradeErr, clustererr.ErrRecreationRequired) {
		prepErr := upgrader.PrepareConfigForVersion(dimension, pinnedVersion)
		if prepErr != nil {
			return false, fmt.Errorf(
				"failed to prepare config for %s %s: %w", dimension, pinnedVersion, prepErr,
			)
		}

		return true, o.handleRecreationUpgrade(dimension, currentVersion, pinnedVersion)
	}

	// Error strings start lowercase by convention, so the label is lowered
	// ("Kubernetes" → "kubernetes"); the pre-consolidation messages did the same.
	return false, fmt.Errorf("%s upgrade to pinned version %s failed: %w",
		strings.ToLower(label), pinnedVersion, upgradeErr)
}

// normalizePinnedVersion validates and normalizes a pinned Talos version.
// Returns the normalized version string and a skip reason. When the skip reason
// is pinnedVersionProceed, the caller should proceed with the upgrade.
// Returns an error if the version is empty or not a valid semver tag.
func normalizePinnedVersion(
	rawPinnedVersion, currentVersion string,
) (string, pinnedVersionSkipReason, error) {
	rawPinnedVersion = strings.TrimSpace(rawPinnedVersion)
	if rawPinnedVersion == "" {
		return "", pinnedVersionProceed, ErrEmptyPinnedVersion
	}

	pinnedVersion := rawPinnedVersion
	if !strings.HasPrefix(pinnedVersion, "v") {
		pinnedVersion = "v" + pinnedVersion
	}

	// Validate the pinned version is a parseable semver tag.
	pinned, pinErr := versionresolver.ParseVersion(pinnedVersion)
	if pinErr != nil {
		return "", pinnedVersionProceed, fmt.Errorf(
			"invalid pinned Talos version %q: %w", rawPinnedVersion, pinErr,
		)
	}

	// Already at the pin is a no-op. Compare parsed semver, not raw strings, so a
	// v-prefix mismatch does not hide the no-op — e.g. a distribution whose pin is
	// the unprefixed SDK version "0.34.1" against a current "0.34.1" (VCluster's
	// ChartVersion()) must still resolve to "already at it" rather than triggering a
	// phantom upgrade.
	current, curErr := versionresolver.ParseVersion(currentVersion)
	if currentVersion == pinnedVersion || (curErr == nil && pinned.Equal(current)) {
		return pinnedVersion, pinnedVersionAlreadyAtIt, nil
	}

	// Guard against downgrades: skip if the cluster is already newer than the pin.
	if curErr == nil && pinned.Less(current) {
		return pinnedVersion, pinnedVersionNewer, nil
	}

	return pinnedVersion, pinnedVersionProceed, nil
}

// requireCluster returns an error when the cluster does not exist or cannot be looked up.
func requireCluster(
	ctx context.Context,
	provisioner clusterprovisioner.Provisioner,
	clusterName string,
) error {
	exists, err := provisioner.Exists(ctx, clusterName)
	if err != nil {
		return fmt.Errorf("failed to check cluster existence: %w", err)
	}

	if !exists {
		return fmt.Errorf("%w: %q", clustererr.ErrClusterDoesNotExist, clusterName)
	}

	return nil
}

// createAndVerifyProvisioner creates a provisioner and verifies the cluster exists.
// It constructs a ComponentDetector from the cluster's kubeconfig and injects it
// into the provisioner so that GetCurrentConfig probes the live cluster.
//
// NOTE(limitation): If the user changes distribution in ksail.yaml (e.g., Kind → Talos), this
// creates a provisioner for the NEW distribution whose Exists() check won't find
// the old cluster, reporting "cluster does not exist" rather than detecting a
// distribution change. A proper fix would probe all provisioners for an existing
// cluster of any distribution. For now, users must run 'ksail cluster delete'
// before switching distributions.
func createAndVerifyProvisioner(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) (clusterprovisioner.Provisioner, error) {
	// Create provisioner without component detector first.
	// The detector requires a kubeconfig, which may not exist yet for
	// remote providers (Omni). We build the detector after refreshing
	// the kubeconfig below.
	factory := newProvisionerFactory(ctx)

	provisioner, _, err := factory.Create(cmd.Context(), ctx.ClusterCfg)
	if err != nil {
		return nil, fmt.Errorf("failed to create provisioner: %w", err)
	}

	err = requireCluster(cmd.Context(), provisioner, clusterName)
	if err != nil {
		return nil, dockerOffOr(cmd, ctx.ClusterCfg, getLocalRegistryDeps(), err)
	}

	// Refresh kubeconfig from the remote provider if supported.
	// This ensures the kubeconfig is available for component detection
	// and subsequent Helm operations (CNI, GitOps installation).
	refresher, ok := provisioner.(clusterprovisioner.KubeconfigRefresher)
	if ok {
		err = refreshAndVerifyKubeconfig(cmd, refresher, ctx.ClusterCfg, clusterName)
		if err != nil {
			return nil, err
		}
	}

	// EKS contexts are identity- and region-qualified. When the config leaves the
	// context implicit, bind the exact context written by eksctl before building
	// Helm or Kubernetes clients; an empty Helm context would otherwise use the
	// kubeconfig's unrelated ambient current-context.
	if ctx.ClusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS &&
		strings.TrimSpace(ctx.ClusterCfg.Spec.Cluster.Connection.Context) == "" {
		err = resolveEKSPostCreateContext(cmd.Context(), ctx)
		if err != nil {
			return nil, fmt.Errorf("resolve exact EKS kubeconfig context: %w", err)
		}
	}

	// Build a ComponentDetector scoped to the running cluster.
	// Now that kubeconfig is ensured, the detector can connect.
	componentDetector := buildComponentDetector(cmd, ctx)

	if aware, ok := provisioner.(clusterprovisioner.ComponentDetectorAware); ok {
		aware.SetComponentDetector(componentDetector)
	}

	return provisioner, nil
}

// ensureConfiguredContextResolvable fails the update when the user pinned a kube
// context in spec.cluster.connection.context that does not exist in the resolved
// kubeconfig. Without this guard an unresolvable pinned context lets the GitOps
// drift probes fail silently (they only warn) while the command still reports
// "No changes detected" — falsely reassuring, because KSail could not inspect the
// cluster it was told to manage. When no context is pinned, KSail derives one and
// this is a no-op.
//
// Call this only after the kubeconfig has been refreshed (createAndVerifyProvisioner),
// so remote providers (e.g. Omni) that materialise the context on demand are not
// rejected prematurely.
func ensureConfiguredContextResolvable(clusterCfg *v1alpha1.Cluster) error {
	contextName := strings.TrimSpace(clusterCfg.Spec.Cluster.Connection.Context)
	if contextName == "" {
		return nil
	}

	kubeconfigPath, err := kubeconfig.GetKubeconfigPathFromConfig(clusterCfg)
	if err != nil {
		return fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	err = k8s.ValidateContextExists(kubeconfigPath, contextName)
	if err != nil {
		return fmt.Errorf("configured spec.cluster.connection.context is not usable: %w", err)
	}

	return nil
}

//nolint:gochecknoglobals // dependency injection for tests
var isKubeconfigStaleFunc = kubeconfighook.IsKubeconfigStale

// refreshAndVerifyKubeconfig ensures a valid kubeconfig is available for
// downstream Helm/GitOps operations. The refresh is best-effort:
//
//   - If a valid kubeconfig already exists at the expected path (file present and
//     not rejected by the K8s API with an auth error), the refresh is skipped
//     entirely. This handles CI runners where a kubeconfig is pre-loaded from a
//     secret and the talosconfig is absent or empty. Note: the staleness check
//     considers the kubeconfig valid when the API server is unreachable (timeout,
//     connection refused) — this is intentional because the credentials may still
//     be valid and refreshing would also fail in that scenario.
//
//   - The exception is a Hetzner cluster with a floating IP that does not answer. The
//     refresh goes through a node and names that node as the server, so it still works
//     when only the floating IP is offline, for example after its Hetzner token was
//     revoked. The update can then repair the address (ksail#8890) or turn it off
//     (ksail#9236). Unless it turns it off, it puts the floating IP back as the server when it
//     ends.
//
//   - If the kubeconfig is missing or stale, the provisioner's KubeconfigRefresher
//     is called. A hard error is returned only when the refresh fails AND no file
//     exists as a fallback. If a file already existed (even if stale), a warning is
//     emitted and the command proceeds — the downstream operations may still succeed.
//
// The existence-and-validity check uses a lightweight K8s ServerVersion probe
// (3 s timeout) so it never blocks meaningful work.
func refreshAndVerifyKubeconfig(
	cmd *cobra.Command,
	refresher clusterprovisioner.KubeconfigRefresher,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
) error {
	kubeconfigPath, pathErr := kubeconfig.GetKubeconfigPathFromConfig(clusterCfg)
	if pathErr != nil {
		return fmt.Errorf("failed to resolve kubeconfig path: %w", pathErr)
	}

	// Check the credentials of the cluster KSail manages: without a configured context an
	// empty name would check the selected one, which can be another cluster. Only the Talos
	// and Kind provisioners refresh, and their context names follow from the cluster name.
	kubeconfigContext := kubeContextFor(clusterCfg, clusterName)

	_, statErr := os.Stat(kubeconfigPath)
	if statErr != nil && !os.IsNotExist(statErr) {
		return fmt.Errorf("failed to stat kubeconfig at %q: %w", kubeconfigPath, statErr)
	}

	fileExists := statErr == nil

	// If the kubeconfig file is present and not stale (i.e., loadable and
	// not rejected by the API server with an auth error), skip the refresh.
	// Note: IsKubeconfigStale returns false when the API is unreachable
	// (timeout, connection refused) — this is intentional because the
	// kubeconfig credentials may still be valid; refreshing would also fail
	// in that scenario.
	if fileExists && !isKubeconfigStaleFunc(kubeconfigPath, kubeconfigContext) {
		if !floatingIPOffline(
			cmd.Context(), refresher, clusterCfg, kubeconfigPath, clusterName,
		) {
			return nil
		}

		notify.Warningf(cmd.ErrOrStderr(),
			"The Kubernetes API does not answer at the address in the kubeconfig; "+
				"connecting through a control-plane node instead")
	}

	err := refresher.RefreshKubeconfig(cmd.Context(), clusterName)
	if err != nil {
		if fileExists {
			// The kubeconfig file was present before we tried (though possibly
			// stale). We cannot refresh it (e.g., talosconfig is missing on an
			// ephemeral CI runner), but the file may still work. Warn and let
			// the downstream operations decide.
			notify.Warningf(cmd.ErrOrStderr(), "failed to refresh kubeconfig: %v", err)

			return nil
		}

		return fmt.Errorf("failed to refresh kubeconfig: %w", err)
	}

	_, statErr = os.Stat(kubeconfigPath)
	if statErr != nil {
		return fmt.Errorf(
			"kubeconfig not available after refresh for %s provider at %q: %w",
			clusterCfg.Spec.Cluster.Provider, kubeconfigPath, statErr,
		)
	}

	return nil
}

// buildComponentDetector builds a ComponentDetector from the cluster's resolved
// kubeconfig and Docker client. Returns nil when clients cannot be created
// (the provisioner will fall back to static defaults).
func buildComponentDetector(
	cmd *cobra.Command,
	ctx *localregistry.Context,
) *detector.ComponentDetector {
	kubeContext := resolveKubeContext(ctx)

	// Both clients must read the managed cluster. An empty context would make the Helm client
	// read the selected one, which can be another cluster.
	targetCfg := ctx.ClusterCfg.DeepCopy()
	targetCfg.Spec.Cluster.Connection.Context = kubeContext

	helmClient, kubeconfig, err := setup.HelmClientForCluster(targetCfg)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot create Helm client for component detection, using defaults: %v", err)

		return nil
	}

	k8sClientset, err := k8s.NewClientset(kubeconfig, kubeContext)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot create K8s clientset for component detection, using defaults: %v", err)

		return nil
	}

	// Docker client is optional — only needed for cloud-provider-kind detection.
	dockerClient, _ := docker.GetDockerClient()

	return detector.NewComponentDetector(helmClient, k8sClientset, dockerClient)
}

// resolveKubeContext returns the kube context KSail should use to query the
// cluster it manages: the pinned spec.cluster.connection.context when set,
// otherwise the context name derived from the distribution and cluster name.
// The component detector and the GitOps drift probes share this resolution so
// they all target the configured cluster rather than the ambient
// current-context (which may point elsewhere).
func resolveKubeContext(ctx *localregistry.Context) string {
	// Trim to match ensureConfiguredContextResolvable: a whitespace-padded pinned
	// context must resolve to the same value the guard validated, otherwise it
	// would pass the guard yet break the REST clients the probes build.
	if strings.TrimSpace(ctx.ClusterCfg.Spec.Cluster.Connection.Context) != "" {
		return kubeContextFor(ctx.ClusterCfg, "")
	}

	return kubeContextFor(ctx.ClusterCfg, resolveClusterNameFromContext(ctx))
}

// resolveImplicitEKSKubeContext pins spec.cluster.connection.context for an
// existing EKS cluster whose configuration leaves it empty (the `project init`
// default). The distribution-derived fallback, "<name>.eksctl.io", never exists:
// eksctl writes "<identity>@<name>.<region>.eksctl.io". So diff and update select
// the context exactly as create does — the identity-qualified context whose
// cluster entry reaches the owned cluster's verified API endpoint — instead of
// probing a context that cannot resolve (ksail#7837). A pinned context and every
// other distribution are left untouched.
func resolveImplicitEKSKubeContext(ctx context.Context, clusterCtx *localregistry.Context) error {
	clusterCfg := clusterCtx.ClusterCfg
	if clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionEKS ||
		strings.TrimSpace(clusterCfg.Spec.Cluster.Connection.Context) != "" {
		return nil
	}

	// Honour the region environment variable over eks.yaml, as create does, so both the
	// endpoint read and the context match target the region the cluster runs in.
	if clusterCtx.EKSConfig != nil {
		clusterCtx.EKSConfig.Region = lifecycle.ResolveAWSRegion(
			clusterCfg.Spec.Provider.AWS,
			&clusterprovisioner.DistributionConfig{EKS: clusterCtx.EKSConfig},
		)
	}

	// The endpoint read needs a frozen credential snapshot. A caller that already
	// holds the verified endpoint needs no AWS call at all.
	if strings.TrimSpace(clusterCtx.EKSEndpoint) == "" {
		err := freezeEKSCreateCredentials(ctx, clusterCtx)
		if err != nil {
			return fmt.Errorf("resolve EKS kubeconfig context: %w", err)
		}
	}

	return resolveEKSPostCreateContext(ctx, clusterCtx)
}

// kubeContextFor resolves the kubeconfig context for a cluster from its pinned
// spec.cluster.connection.context, falling back to the distribution's derived
// context name for clusterName. Callers that hold a resolved cluster name but
// not the full localregistry.Context use this directly, so a cluster read and
// the write that follows it always target the same context — writing to the
// ambient current-context instead would land the change on another cluster.
func kubeContextFor(clusterCfg *v1alpha1.Cluster, clusterName string) string {
	k8sContext := strings.TrimSpace(clusterCfg.Spec.Cluster.Connection.Context)
	if k8sContext == "" {
		k8sContext = clusterCfg.Spec.Cluster.Distribution.ContextName(clusterName)
	}

	return k8sContext
}

// readBaseline retrieves the live configuration of the cluster.
func (o *updateOrchestrator) readBaseline(
	updater clusterprovisioner.Updater,
) (*clusterBaseline, error) {
	currentSpec, currentProvider, err := updater.GetCurrentConfig(o.cmd.Context(), o.clusterName)
	if err != nil {
		return nil, fmt.Errorf(
			"could not retrieve current cluster configuration: %w", err,
		)
	}

	return &clusterBaseline{cluster: currentSpec, provider: currentProvider}, nil
}

// computeUpdateDiff computes the full diff against baseline, or against the
// live configuration it reads itself when baseline is nil.
// Returns an error if current config or the provisioner diff could not be
// retrieved; the caller should surface the error rather than silently
// recreating the cluster or reporting no changes.
func (o *updateOrchestrator) computeUpdateDiff(
	updater clusterprovisioner.Updater,
	baseline *clusterBaseline,
) (*v1alpha1.ClusterSpec, *clusterupdate.UpdateResult, error) {
	if baseline == nil {
		var err error

		baseline, err = o.readBaseline(updater)
		if err != nil {
			return nil, nil, err
		}
	}

	currentSpec, currentProvider := baseline.cluster, baseline.provider

	err := overlayOwnedEKSControllerCleanupBaseline(
		currentSpec,
		&o.ctx.ClusterCfg.Spec.Cluster,
		o.clusterName,
		o.eksRegion(),
	)
	if err != nil {
		return nil, nil, err
	}

	diffEngine := specdiff.NewEngine(
		o.ctx.ClusterCfg.Spec.Cluster.Distribution,
		o.ctx.ClusterCfg.Spec.Cluster.Provider,
	)

	diff := diffEngine.ComputeDiff(
		currentSpec, &o.ctx.ClusterCfg.Spec.Cluster,
		currentProvider, &o.ctx.ClusterCfg.Spec.Provider,
	)

	provisionerDiff, diffErr := updater.DiffConfig(
		o.cmd.Context(), o.clusterName, currentSpec, &o.ctx.ClusterCfg.Spec.Cluster,
	)
	if diffErr != nil {
		return nil, nil, fmt.Errorf("could not compute provisioner configuration diff: %w", diffErr)
	}

	specdiff.MergeProvisionerDiff(diff, provisionerDiff)

	// Check for missing GitOps workload sync or a stale workload tag.
	checkWorkloadTagDrift(o.cmd, o.ctx, currentSpec.GitOpsEngine, diffEngine, diff)

	// Check for Flux distribution-version drift (spec.workload.flux.distributionVersion)
	checkFluxDistributionVersionDrift(o.cmd, o.ctx, diffEngine, diff)

	// Check for registry credential drift (a rotated token behind an unchanged spec)
	checkRegistryCredentialDrift(o.cmd, o.ctx, diffEngine, diff)

	// Check for artifact-verification drift (configured spec.workload.flux.verify
	// that never reached the live OCIRepository)
	checkFluxVerifyDrift(o.cmd, o.ctx, diffEngine, diff)

	// Check for component chart-values drift (values a KSail upgrade renders
	// differently behind an unchanged spec)
	checkChartValuesDrift(o.cmd, o.ctx, diffEngine, diff)

	// Check for a configured local registry that does not exist
	checkLocalRegistryDrift(o.cmd, o.ctx, diffEngine, diff)

	promoteUnsupportedInPlaceChanges(updater, diff)

	return currentSpec, diff, nil
}

func promoteUnsupportedInPlaceChanges(
	updater clusterprovisioner.Updater,
	diff *clusterupdate.UpdateResult,
) {
	fieldSupport, declaresSupport := updater.(clusterprovisioner.InPlaceFieldSupport)
	if !declaresSupport || diff == nil {
		return
	}

	supported := make([]clusterupdate.Change, 0, len(diff.InPlaceChanges))
	for _, change := range diff.InPlaceChanges {
		if isComponentReconcileChange(change) ||
			fieldSupport.SupportsInPlaceField(change.Field) {
			supported = append(supported, change)

			continue
		}

		change.Category = clusterupdate.ChangeCategoryRecreateRequired
		change.Reason = "the selected provisioner cannot apply this field in-place"
		diff.RecreateRequired = append(diff.RecreateRequired, change)
	}

	diff.InPlaceChanges = supported
}

func isComponentReconcileChange(change clusterupdate.Change) bool {
	if change.Field == fieldClusterCNI {
		// Distinct CNI choices use distinct Helm releases, and the component
		// reconciler cannot yet remove the old release safely. Recreate until a
		// transition can prove both installation and cleanup.
		return false
	}

	if change.Field == fieldClusterMetricsServer &&
		v1alpha1.MetricsServer(change.NewValue) == v1alpha1.MetricsServerDisabled {
		return false
	}

	return isComponentReconcileField(change.Field)
}

// computeSpecOnlyDiff computes a spec-level diff using default values as
// the baseline current state. This is used for provisioners that do not
// implement the Updater interface (e.g., VCluster) to avoid blind recreation
// when there are no actual configuration changes.
func computeSpecOnlyDiff(
	cmd *cobra.Command,
	ctx *localregistry.Context,
) *clusterupdate.UpdateResult {
	currentSpec := clusterupdate.DefaultCurrentSpec(
		ctx.ClusterCfg.Spec.Cluster.Distribution,
		ctx.ClusterCfg.Spec.Cluster.Provider,
	)

	// Use component detection when available to get more accurate baseline.
	applyDetectedBaseline(cmd, ctx, currentSpec)

	diffEngine := specdiff.NewEngine(
		ctx.ClusterCfg.Spec.Cluster.Distribution,
		ctx.ClusterCfg.Spec.Cluster.Provider,
	)

	// Build the target spec, applying any distribution-specific overrides so
	// the diff reflects what the distribution will actually install rather than
	// what the user requested.  Copying avoids mutating the shared context.
	targetSpec := ctx.ClusterCfg.Spec.Cluster
	applyDistributionSpecOverrides(&targetSpec)

	diff := diffEngine.ComputeDiff(
		currentSpec,
		&targetSpec,
		nil,
		&ctx.ClusterCfg.Spec.Provider,
	)

	// Check for missing GitOps workload sync or a stale workload tag.
	checkWorkloadTagDrift(cmd, ctx, currentSpec.GitOpsEngine, diffEngine, diff)

	// Check for Flux distribution-version drift (spec.workload.flux.distributionVersion)
	checkFluxDistributionVersionDrift(cmd, ctx, diffEngine, diff)

	// Check for artifact-verification drift (configured spec.workload.flux.verify that never
	// reached the live OCIRepository). This path backs `ksail cluster diff` and every
	// provisioner without an Updater, so omitting it made a preview disagree with the apply
	// it previews, and left verification drift undetectable on those provisioners entirely.
	checkFluxVerifyDrift(cmd, ctx, diffEngine, diff)

	// Check for registry credential drift. Registry passwords are redacted from the
	// structural diff, so a credential-only rotation produces no field change here, and
	// `ksail cluster diff` and every provisioner without an Updater need this check to see it.
	checkRegistryCredentialDrift(cmd, ctx, diffEngine, diff)

	// Check for component chart-values drift, so `ksail cluster diff` previews the
	// upgrades `cluster update` applies.
	checkChartValuesDrift(cmd, ctx, diffEngine, diff)

	// Check for a configured local registry that does not exist
	checkLocalRegistryDrift(cmd, ctx, diffEngine, diff)

	return diff
}

// applyDetectedBaseline fills currentSpec with the live cluster's detected
// component state when a detector can be built, otherwise marks the
// detector-derived fields Unknown so the diff does not fabricate a confident
// comparison against default values.
func applyDetectedBaseline(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	currentSpec *v1alpha1.ClusterSpec,
) {
	componentDetector := buildComponentDetector(cmd, ctx)
	if componentDetector == nil {
		// The detector's clients (Helm/K8s) could not be constructed, so live
		// cluster state cannot be read at all. Treat this like a detection
		// failure and mark the baseline Unknown rather than fabricating a
		// confident diff against defaults. buildComponentDetector already logged
		// the underlying reason.
		clusterupdate.MarkComponentsUnknown(currentSpec)

		return
	}

	detected, err := componentDetector.DetectComponents(
		cmd.Context(),
		ctx.ClusterCfg.Spec.Cluster.Distribution,
		ctx.ClusterCfg.Spec.Cluster.Provider,
	)
	if err != nil {
		notify.Warningf(
			cmd.ErrOrStderr(),
			"Cannot detect live cluster components; baseline shown as Unknown: %v",
			err,
		)
		// Mark detector-derived fields unknown so the diff surfaces them as
		// "Unknown" rather than a confident diff against default values.
		clusterupdate.MarkComponentsUnknown(currentSpec)

		return
	}

	clusterupdate.ApplyDetectedComponents(currentSpec, detected)
}

// applyDistributionSpecOverrides normalises a ClusterSpec by clearing fields
// that the given distribution will never install, so that update dry-runs do
// not report spurious "install X" changes for features that are silently skipped
// at cluster-creation time.
func applyDistributionSpecOverrides(spec *v1alpha1.ClusterSpec) {
	if spec.Distribution == v1alpha1.DistributionKWOK {
		// KWOK cannot run admission-webhook servers (simulated pods have no
		// real network), so policy engines are always skipped at creation time.
		// Treat PolicyEngine as None so the diff stays clean.
		spec.PolicyEngine = v1alpha1.PolicyEngineNone

		// The flux-operator pod is simulated and never installs Flux CRDs, so
		// Flux is always skipped at creation time (GetComponentRequirements sets
		// NeedsFlux=false for KWOK). Treat GitOpsEngine as None for Flux so that
		// update dry-runs do not report spurious "install Flux" changes.
		if spec.GitOpsEngine == v1alpha1.GitOpsEngineFlux {
			spec.GitOpsEngine = v1alpha1.GitOpsEngineNone
		}

		// NeedsLoadBalancerInstall always returns false for KWOK (no real network
		// dataplane). Normalise LoadBalancer to Disabled so that the update diff
		// sees Disabled on both sides and reports no change.
		spec.LoadBalancer = v1alpha1.LoadBalancerDisabled

		// KWOK runs simulated pods with no real network dataplane, so CNI plugins
		// (Calico, Cilium, etc.) are never installed at creation time. Normalise CNI
		// to Default so that update dry-runs do not report spurious CNI change diffs.
		spec.CNI = v1alpha1.CNIDefault

		// CSI node-plugin pods are simulated and never become Ready on KWOK.
		// Normalise CSI to Disabled so update dry-runs do not report a spurious
		// "install CSI" change for a feature that is silently skipped at creation.
		spec.CSI = v1alpha1.CSIDisabled

		// cert-manager admission webhook pods are simulated on KWOK and never run
		// real TLS logic. Normalise CertManager to Disabled for the same reason.
		spec.CertManager = v1alpha1.CertManagerDisabled
	}
}

type workloadSync struct {
	ref              string
	exists           bool
	fluxOCISource    string
	fluxOCISourceURL string
}

// checkWorkloadTagDrift compares the live sync ref with the configured tag.
// When an installed engine lacks its sync resource, it schedules workload
// setup again if a registry or tag is configured.
func checkWorkloadTagDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	installedEngine v1alpha1.GitOpsEngine,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	gitOpsEngine := ctx.ClusterCfg.Spec.Cluster.GitOpsEngine
	if gitOpsEngine != v1alpha1.GitOpsEngineFlux && gitOpsEngine != v1alpha1.GitOpsEngineArgoCD {
		return
	}

	sync, queried := queryLiveDrift(cmd, ctx,
		"workload tag", "query current GitOps sync ref",
		func(goCtx context.Context, kubeconfigPath, kubeContext string) (workloadSync, error) {
			return readWorkloadSync(goCtx, kubeconfigPath, kubeContext, gitOpsEngine)
		},
	)
	if !queried {
		return
	}

	recordWorkloadSyncDrift(
		&ctx.ClusterCfg.Spec.Cluster, ctx.ClusterCfg.Spec.Workload.Tag, installedEngine, sync, diff,
	)

	if sync.exists && sync.ref != "" {
		desiredTag := fluxinstaller.ResolveDesiredTag(ctx.ClusterCfg)
		diffEngine.CheckWorkloadTag(sync.ref, desiredTag, gitOpsEngine, diff)

		if installedEngine == v1alpha1.GitOpsEngineFlux && sync.ref == desiredTag {
			warnMissingFluxArtifact(cmd, ctx, sync)
		}
	}
}

func warnMissingFluxArtifact(cmd *cobra.Command, ctx *localregistry.Context, sync workloadSync) {
	if sync.fluxOCISourceURL == "" {
		return
	}

	missing, _ := queryLiveDrift(cmd, ctx,
		"Flux workload artifact", "read Flux workload artifact status",
		func(goCtx context.Context, kubeconfigPath, kubeContext string) (bool, error) {
			client, err := fluxclient.NewReconciler(kubeconfigPath, kubeContext)
			if err != nil {
				return false, fmt.Errorf("create Flux reconciler: %w", err)
			}

			return client.OCIArtifactMissing(
				goCtx,
				sync.fluxOCISource,
				sync.fluxOCISourceURL,
				sync.ref,
			)
		},
	)
	if missing {
		notify.Warningf(
			cmd.ErrOrStderr(),
			"Flux cannot find the configured workload artifact (tag %q). "+
				"Restore it through its publisher, then run 'ksail workload reconcile'.",
			sync.ref,
		)
	}
}

func recordWorkloadSyncDrift(
	spec *v1alpha1.ClusterSpec,
	workloadTag string,
	installedEngine v1alpha1.GitOpsEngine,
	sync workloadSync,
	diff *clusterupdate.UpdateResult,
) {
	if sync.exists || installedEngine != spec.GitOpsEngine ||
		(!spec.LocalRegistry.Enabled() && strings.TrimSpace(workloadTag) == "") {
		return
	}

	diff.InPlaceChanges = append(diff.InPlaceChanges, clusterupdate.Change{
		Field:    fieldGitOpsWorkloadSync,
		OldValue: "missing",
		NewValue: "configured",
		Category: clusterupdate.ChangeCategoryInPlace,
		Reason:   "GitOps workload setup can resume for the installed engine",
	})
}

// queryLiveDrift runs one drift check's cluster query under the policy every
// update drift check shares: warn and skip, never fail the update. When the
// kubeconfig path cannot be resolved, or the query itself fails, it prints a
// warning and returns false so the caller skips that check while the rest of
// the update carries on. check names the drift check in the kubeconfig warning;
// queryAction describes the query in the query-failure warning ("Cannot
// <queryAction> for drift detection"). The query receives the kubeconfig path and
// the kube context the update targets (resolveKubeContext).
func queryLiveDrift[T any](
	cmd *cobra.Command,
	ctx *localregistry.Context,
	check, queryAction string,
	query func(goCtx context.Context, kubeconfigPath, kubeContext string) (T, error),
) (T, bool) {
	var zero T

	kubeconfigPath, err := kubeconfig.GetKubeconfigPathFromConfig(ctx.ClusterCfg)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot resolve kubeconfig path for %s drift detection: %v", check, err)

		return zero, false
	}

	result, err := query(cmd.Context(), kubeconfigPath, resolveKubeContext(ctx))
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot %s for drift detection: %v", queryAction, err)

		return zero, false
	}

	return result, true
}

// checkFluxDistributionVersionDrift queries the running FluxInstance for its
// spec.distribution.version and compares it against the version KSail would seed
// (from spec.workload.flux.distributionVersion or a repo-declared FluxInstance).
// If they differ, an in-place change is appended so cluster update re-asserts the
// FluxInstance. Flux only. Errors during cluster queries are logged as warnings
// and skipped — they should not block the rest of the update.
func checkFluxDistributionVersionDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	gitOpsEngine := ctx.ClusterCfg.Spec.Cluster.GitOpsEngine
	if gitOpsEngine != v1alpha1.GitOpsEngineFlux {
		return
	}

	instance, queried := queryLiveDrift(cmd, ctx,
		"Flux distribution-version", "query current Flux distribution version",
		fluxinstaller.GetCurrentFluxInstance,
	)
	if !queried {
		return
	}

	// A missing FluxInstance (or an empty version) means there is nothing to
	// compare against yet — no drift.
	if instance == nil || instance.Spec.Distribution.Version == "" {
		return
	}

	desiredVersion := fluxinstaller.ResolveDesiredDistributionVersion(ctx.ClusterCfg)

	diffEngine.CheckFluxDistributionVersion(
		instance.Spec.Distribution.Version,
		desiredVersion,
		gitOpsEngine,
		diff,
	)
}

// checkRegistryCredentialDrift compares the credential held in the
// KSail-managed registry Secret against the credential the resolved
// configuration would write, and appends an in-place change when they differ.
//
// This is the only signal a credential-only rotation produces: registry
// passwords are redacted from the structural diff, so rotating the environment
// variable behind an otherwise identical configuration yields no field change
// and the cluster keeps authenticating with the revoked value (issue #6107).
// Flux only — the Secret is Flux's root pull Secret. Errors during cluster
// queries are logged as warnings and skipped; they should not block the rest of
// the update.
func checkRegistryCredentialDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	if ctx.ClusterCfg.Spec.Cluster.GitOpsEngine != v1alpha1.GitOpsEngineFlux {
		return
	}

	// No external registry, or no credentials configured — nothing to refresh.
	if !fluxinstaller.HasExternalRegistryCredentials(ctx.ClusterCfg) {
		return
	}

	drifted, queried := queryLiveDrift(cmd, ctx,
		"registry credential", "compare registry credentials",
		func(goCtx context.Context, kubeconfigPath, kubeContext string) (bool, error) {
			return fluxinstaller.RegistryCredentialDrifted(
				goCtx, kubeconfigPath, kubeContext, ctx.ClusterCfg,
			)
		},
	)
	if !queried {
		return
	}

	diffEngine.CheckRegistryCredential(drifted, diff)
}

// checkFluxVerifyDrift compares the live flux-system OCIRepository's spec.verify
// against the block spec.workload.flux.verify configures, and appends an
// in-place change when the cluster is missing it.
//
// This is the only signal a verify-only change produces: the structural diff
// compares cluster specs, so configuring verification registers once and never
// again, while the block reaches the cluster only via SetupInstance — which
// cluster update calls solely from handlers that some *other* field's change
// triggers. Enabling verification on a live cluster therefore deployed green and
// left the root source unverified (platform#2922). Flux only. Errors during
// cluster queries are logged as warnings and skipped — they should not block the
// rest of the update.
func checkFluxVerifyDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	gitOpsEngine := ctx.ClusterCfg.Spec.Cluster.GitOpsEngine
	if gitOpsEngine != v1alpha1.GitOpsEngineFlux {
		return
	}

	// Not configured — nothing to assert, and no cluster query worth spending.
	if !ctx.ClusterCfg.Spec.Workload.Flux.Verify.Enabled() {
		return
	}

	drifted, queried := queryLiveDrift(cmd, ctx,
		"Flux verify", "compare Flux artifact verification",
		func(goCtx context.Context, kubeconfigPath, kubeContext string) (bool, error) {
			return fluxinstaller.VerifyDrifted(goCtx, kubeconfigPath, kubeContext, ctx.ClusterCfg)
		},
	)
	if !queried {
		return
	}

	diffEngine.CheckFluxVerify(drifted, gitOpsEngine, diff)
}

// readWorkloadSync distinguishes an absent sync resource from one whose ref is
// empty, such as an Argo CD Application relying on the default revision.
func readWorkloadSync(
	goCtx context.Context,
	kubeconfigPath, kubeContext string,
	engine v1alpha1.GitOpsEngine,
) (workloadSync, error) {
	if engine == v1alpha1.GitOpsEngineFlux {
		instance, err := fluxinstaller.GetCurrentFluxInstance(goCtx, kubeconfigPath, kubeContext)
		if err != nil {
			return workloadSync{}, fmt.Errorf("read FluxInstance: %w", err)
		}

		if instance == nil || instance.Spec.Sync == nil {
			return workloadSync{}, nil
		}

		configured := instance.Spec.Sync
		sync := workloadSync{ref: configured.Ref, exists: true}

		if configured.Kind == "OCIRepository" {
			sync.fluxOCISource = configured.Name
			sync.fluxOCISourceURL = configured.URL
		}

		return sync, nil
	}

	mgr, err := argocdclient.NewManagerFromKubeconfig(kubeconfigPath, kubeContext)
	if err != nil {
		return workloadSync{}, fmt.Errorf("create argocd manager: %w", err)
	}

	rev, exists, err := mgr.GetApplicationRevision(goCtx, "")
	if err != nil {
		return workloadSync{}, fmt.Errorf("get argocd target revision: %w", err)
	}

	return workloadSync{ref: rev, exists: exists}, nil
}

// applyOrReportChanges handles dry-run, recreate-required, no-changes, and
// in-place change application.
func (o *updateOrchestrator) applyOrReportChanges(
	updater clusterprovisioner.Updater,
	currentSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
	outputTimer timer.Timer,
) error {
	if o.dryRun {
		return reportDryRun(o.cmd, diff)
	}

	if diff.HasRecreateRequired() {
		return o.handleRecreateRequired(diff)
	}

	if diff.TotalChanges() == 0 {
		err := o.auditUnchangedUpdate(updater)
		if err != nil {
			return err
		}

		err = o.repairEKSComponentState()
		if err != nil {
			return err
		}

		reportNoApplicableChanges(o.cmd, diff)

		return nil
	}

	allowRolling, proceed, err := o.confirmChanges(diff)
	if err != nil {
		return err
	}

	if !proceed {
		o.cancelled = true

		notify.Infof(o.cmd.OutOrStdout(), "Update cancelled")

		return nil
	}

	reconciler := newComponentReconciler(
		o.cmd, o.ctx.ClusterCfg, o.clusterName, o.eksRegion(),
	).withLocalRegistry(o.ctx, o.deps)

	return applyInPlaceChanges(
		o.cmd, updater, reconciler, o.clusterName,
		currentSpec, o.ctx, diff, outputTimer, o.forceDrain, allowRolling,
	)
}

func (o *updateOrchestrator) eksRegion() string {
	if o.ctx.EKSConfig == nil {
		return ""
	}

	return o.ctx.EKSConfig.Region
}

// auditUnchangedUpdate checks unresolved provider resources without entering the
// update mutation path or persisting a new configuration baseline.
func (o *updateOrchestrator) auditUnchangedUpdate(updater clusterprovisioner.Updater) error {
	auditor, ok := updater.(clusterprovisioner.UpdateAuditor)
	if !ok {
		return nil
	}

	result := clusterupdate.NewEmptyUpdateResult()

	err := auditor.AuditUpdate(o.cmd.Context(), o.clusterName, result)
	if err != nil {
		return fmt.Errorf("audit unchanged cluster update: %w", err)
	}

	reportFailedChanges(o.cmd, result)

	if result.HasFailedChanges() {
		return errUpdateChangesFailed
	}

	return nil
}

// repairEKSComponentState restores verified controller ownership when an
// earlier state write failed after Helm had already converged. Non-EKS updates
// have no component state to repair.
func (o *updateOrchestrator) repairEKSComponentState() error {
	if o.ctx == nil || o.ctx.ClusterCfg == nil ||
		o.ctx.ClusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionEKS {
		return nil
	}

	err := persistCreatedEKSComponentState(
		o.cmd.Context(),
		o.ctx,
		o.clusterName,
	)
	if err != nil {
		return fmt.Errorf("repair EKS component state after no-change update: %w", err)
	}

	return nil
}

// handleRecreateRequired warns about recreate-required changes and proceeds
// with recreation, prompting for confirmation unless --force is set.
func (o *updateOrchestrator) handleRecreateRequired(diff *clusterupdate.UpdateResult) error {
	if !o.recreationAgreed() {
		reportRecreateRequired(o.cmd, diff)
	}

	return o.executeRecreateFlow()
}

// reportRecreateRequired says which changes need a new cluster.
func reportRecreateRequired(cmd *cobra.Command, diff *clusterupdate.UpdateResult) {
	var block strings.Builder

	fmt.Fprintf(&block, "%d changes require cluster recreation:\n", len(diff.RecreateRequired))

	for _, change := range diff.RecreateRequired {
		fmt.Fprintf(
			&block, "  ✗ %s: cannot change from %s to %s in-place. %s\n",
			change.Field, change.OldValue, change.NewValue, change.Reason,
		)
	}

	notify.Warningf(cmd.OutOrStderr(), "%s", strings.TrimRight(block.String(), "\n"))
}

// errUpdateChangesFailed signals that one or more changes failed to apply during
// an in-place cluster update. reportFailedChanges has already printed the
// per-change details; this sentinel exists so cobra surfaces a non-zero exit
// (issue #4935) instead of reporting success on a partial or fully-failed apply.
var errUpdateChangesFailed = errors.New("one or more changes failed to apply")

// applyInPlaceChanges applies provisioner-level and component-level changes in-place.
// forceDrain reflects an explicit --force-drain (and governs partition wipes and
// PDB-bypassing drains), while allowRolling carries consent for rolling node
// replacement (via --yes/--force or an interactive confirmation); the provisioner
// gates each separately in PrepareUpdate.
func applyInPlaceChanges(
	cmd *cobra.Command,
	updater clusterprovisioner.Updater,
	reconciler *componentReconciler,
	clusterName string,
	currentSpec *v1alpha1.ClusterSpec,
	ctx *localregistry.Context,
	diff *clusterupdate.UpdateResult,
	outputTimer timer.Timer,
	forceDrain bool,
	allowRolling bool,
) error {
	err := lifecycle.VerifyAWSOwnershipBeforeMutation(
		cmd.Context(),
		ctx.AWSOwnershipVerifier,
	)
	if err != nil {
		return fmt.Errorf("reverify EKS ownership before update apply: %w", err)
	}

	updateOpts := clusterupdate.UpdateOptions{
		DryRun:               false,
		RollingReboot:        true,
		Force:                forceDrain,
		AllowRollingRecreate: allowRolling,
		Planned:              diff,
	}

	notify.Titlef(cmd.OutOrStdout(), "🔄", "Applying changes...")

	// Apply provisioner-level changes (node scaling, Talos config, etc.)
	result, err := updater.Update(
		cmd.Context(),
		clusterName,
		currentSpec,
		&ctx.ClusterCfg.Spec.Cluster,
		updateOpts,
	)
	if err != nil {
		return fmt.Errorf("failed to apply updates: %w", err)
	}

	err = lifecycle.VerifyAWSOwnershipBeforeMutation(
		cmd.Context(),
		ctx.AWSOwnershipVerifier,
	)
	if err != nil {
		return fmt.Errorf("reverify EKS ownership before component reconciliation: %w", err)
	}

	// Apply component-level changes (CNI, CSI, cert-manager, etc.)
	componentErr := reconciler.reconcileComponents(cmd.Context(), diff, result)

	// Display results
	if len(result.AppliedChanges) > 0 {
		notify.SuccessWithTimerf(
			cmd.OutOrStdout(), outputTimer,
			"applied %d changes successfully", len(result.AppliedChanges),
		)
	}

	reportFailedChanges(cmd, result)

	return finalizeInPlaceApply(cmd, ctx, reconciler, clusterName, result, componentErr)
}

// finalizeInPlaceApply reports the apply outcome: a non-empty FailedChanges set
// means the apply was partial or fully failed, so it returns a non-nil error so
// cobra exits non-zero (issue #4935) and skips the desired ClusterSpec save. An
// EKS controller mutation that already succeeded still persists its narrower
// ownership state. Otherwise it persists the updated spec as the next baseline.
func finalizeInPlaceApply(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	reconciler *componentReconciler,
	clusterName string,
	result *clusterupdate.UpdateResult,
	componentErr error,
) error {
	var (
		componentStateErr       error
		componentStatePersisted bool
	)

	// Component reconciliation can continue after an unrelated failure. Persist
	// a controller mutation that already succeeded before reporting the partial
	// apply, otherwise a later disable loses the only safe ownership evidence.
	if reconciler.hasEKSLoadBalancerOwnershipUpdate() {
		componentStateErr = persistReconciledEKSComponentState(ctx, clusterName, reconciler)
		componentStatePersisted = componentStateErr == nil
	}

	// A non-empty FailedChanges set means the apply was partial or fully failed.
	// Provisioner-level failures (e.g. a rejected Talos config) are recorded in
	// result.FailedChanges with a nil Update error, and reconcileComponents
	// appends component-level failures there too. Return a non-nil error so cobra
	// exits non-zero — otherwise automation gating on the exit code treats a
	// failed update as success (issue #4935). Skip the desired ClusterSpec save: a
	// partial apply no longer matches the desired spec, so it must not become the
	// saved baseline.
	if result.HasFailedChanges() {
		return errors.Join(errUpdateChangesFailed, componentErr, componentStateErr)
	}

	if componentStateErr != nil {
		return componentStateErr
	}

	// Persist the updated ClusterSpec for future update baselines now that every
	// change applied successfully.
	if !componentStatePersisted {
		err := persistReconciledEKSComponentState(ctx, clusterName, reconciler)
		if err != nil {
			return err
		}
	}

	saveErr := state.SaveClusterSpec(clusterName, &ctx.ClusterCfg.Spec.Cluster)
	if saveErr != nil {
		notify.Warningf(cmd.OutOrStderr(), "failed to save cluster state: %v", saveErr)
	}

	return nil
}

// executeRecreateFlow performs the delete + create flow with confirmation.
func (o *updateOrchestrator) executeRecreateFlow() error {
	outputTimer := flags.MaybeTimer(o.cmd, o.deps.Timer)

	proceed, err := o.agreeToRecreate()
	if err != nil || !proceed {
		return err
	}

	err = lifecycle.VerifyAWSOwnershipBeforeMutation(
		o.cmd.Context(),
		o.ctx.AWSOwnershipVerifier,
	)
	if err != nil {
		return fmt.Errorf("reverify EKS ownership before cluster recreation: %w", err)
	}

	// Resolve the recreated cluster's context before anything is deleted, so a failure here
	// cannot leave the cluster deleted and not recreated.
	createdContext, err := recreatedClusterContext(o.cfgManager, o.ctx)
	if err != nil {
		return err
	}

	err = o.deleteForRecreation(outputTimer)
	if err != nil {
		return err
	}

	return o.createRecreatedCluster(createdContext)
}

// deleteForRecreation deletes the existing cluster as the first half of a recreation.
func (o *updateOrchestrator) deleteForRecreation(outputTimer timer.Timer) error {
	// Create provisioner for delete
	factory := newProvisionerFactory(o.ctx)

	provisioner, _, err := factory.Create(o.cmd.Context(), o.ctx.ClusterCfg)
	if err != nil {
		return fmt.Errorf("failed to create provisioner: %w", err)
	}

	if checker, ok := provisioner.(clusterprovisioner.CreateChecker); ok {
		err := checker.CheckCreate(o.cmd.Context())
		if err != nil {
			return fmt.Errorf(
				"check cluster creation before deleting the existing cluster: %w",
				err,
			)
		}
	}

	o.showRecreatedImage()

	err = o.disconnectRegistriesBeforeRecreate()
	if err != nil {
		return err
	}

	// Execute delete
	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "deleting existing cluster",
		Writer:  o.cmd.OutOrStdout(),
	})

	err = provisioner.Delete(o.cmd.Context(), o.clusterName)
	if err != nil {
		return fmt.Errorf("failed to delete existing cluster: %w", err)
	}

	err = clearDeletedEKSState(o.ctx, o.clusterName)
	if err != nil {
		return err
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "cluster deleted",
		Timer:   outputTimer,
		Writer:  o.cmd.OutOrStdout(),
	})

	return nil
}

// createRecreatedCluster runs the create half of a recreation under createdContext. Recreation is
// creation: the new cluster is written to the context derived from its name, so a custom context
// kept to inspect the old cluster gives way to it, exactly as on create.
func (o *updateOrchestrator) createRecreatedCluster(createdContext string) error {
	o.ctx.ClusterCfg.Spec.Cluster.Connection.Context = createdContext

	// Execute create using shared workflow.
	controllerReconciliationStarted, creationErr := runClusterCreationWorkflow(
		o.cmd,
		o.cfgManager,
		o.ctx,
		o.deps,
	)

	return finishRecreateFlow(
		o.cmd.Context(),
		o.ctx,
		o.clusterName,
		creationErr,
		controllerReconciliationStarted,
	)
}

// disconnectRegistriesBeforeRecreate releases Docker network attachments that
// would otherwise prevent the provisioner from deleting the network. The
// registries remain available for reuse by the create half of the workflow.
// The create half refuses a connected local registry that holds other images. So a failure to
// disconnect it stops the recreation while the cluster still exists.
func (o *updateOrchestrator) disconnectRegistriesBeforeRecreate() error {
	if o.ctx.ClusterCfg.Spec.Cluster.Provider != v1alpha1.ProviderDocker {
		return nil
	}

	err := mirrorregistry.DisconnectLocalRegistry(
		o.cmd,
		mirrorregistry.GetNetworkNameForDistribution(
			o.ctx.ClusterCfg.Spec.Cluster.Distribution, o.clusterName,
		),
		o.clusterName,
		getCleanupDeps(),
	)
	if err != nil {
		return fmt.Errorf("prepare the registries before the cluster is deleted: %w", err)
	}

	clusterInfo := &clusterdetector.Info{
		Distribution: o.ctx.ClusterCfg.Spec.Cluster.Distribution,
		ClusterName:  o.clusterName,
	}
	// Discover first: the disconnect is scoped to THIS cluster's registries, because a
	// network name does not identify a single cluster (see DisconnectRegistriesByInfo).
	disconnectRegistriesBeforeDelete(
		o.cmd,
		clusterInfo,
		discoverRegistriesBeforeDelete(o.cmd, clusterInfo),
	)

	return nil
}

// finishRecreateFlow keeps successful recreation finalization separate from the
// destructive delete/create orchestration so its required state is testable.
func finishRecreateFlow(
	goCtx context.Context,
	ctx *localregistry.Context,
	clusterName string,
	creationErr error,
	controllerReconciliationStarted bool,
) error {
	err := persistCreatedEKSComponentStateAfterWorkflow(
		goCtx,
		ctx,
		clusterName,
		creationErr,
		controllerReconciliationStarted,
	)
	if err != nil {
		return err
	}

	err = state.SaveClusterSpec(clusterName, &ctx.ClusterCfg.Spec.Cluster)
	if err != nil {
		return fmt.Errorf("persist recreated cluster state: %w", err)
	}

	return nil
}
