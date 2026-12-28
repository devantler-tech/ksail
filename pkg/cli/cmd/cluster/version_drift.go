package cluster

import (
	"errors"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/spf13/cobra"
)

// pinnedViaConfigurationReason explains a version change whose target the
// configuration names explicitly, rather than the latest stable release.
const pinnedViaConfigurationReason = "pinned via configuration"

// latestVersionReason explains a version change that follows the newest supported release.
const latestVersionReason = "latest supported version"

// versionDimension describes one read-only version-reconciliation dimension
// (distribution or Kubernetes) for drift computation.
type versionDimension struct {
	// label names the dimension in change output (e.g. "distribution", "Kubernetes").
	label string
	// imageRef is the OCI repository used to discover the latest stable version.
	// Empty means this dimension has no separately-discoverable version.
	imageRef string
	// currentVersion is the running version of the dimension.
	currentVersion string
	// suffix is the distribution tag suffix (e.g. "k3s") used during discovery.
	suffix string
	// pinnedVersion is the explicitly pinned target, or "" to follow latest.
	pinnedVersion string
	// category says what reaching the target does to the cluster.
	category clusterupdate.ChangeCategory
	// steps is how many upgrades it takes to reach the target. Zero when it is not known.
	steps int
	// planner validates pinned Kubernetes targets.
	planner clusterupdate.KubernetesUpgradePlanner
	// imagePlanner checks boot-image drift when the OS version already matches.
	imagePlanner clusterupdate.DistributionImagePlanner
	clusterName  string
	// upgrader says which upgrades it would skip.
	upgrader clusterupdate.Upgrader
	// recreatedVersion is the Kubernetes version the cluster gets when a new distribution version
	// recreates it. Empty when that does not decide the version.
	recreatedVersion string
	// supported leaves out versions the cluster cannot run.
	supported []func(versionresolver.Version) bool
}

// mergeVersionDrift computes read-only version-reconciliation drift — the same
// distribution/Kubernetes version dimension `cluster update` reconciles on every
// run — and merges it into the diff result. For each dimension it resolves the
// target version (the pinned value when set, otherwise the latest stable version
// discovered from the OCI registry) and compares it against the running version,
// never touching the cluster.
//
// This is opt-in (the diff command gates it behind --include-version-drift)
// because resolving "latest" performs OCI registry lookups, which would otherwise
// make `cluster diff` network-dependent and fire its --exit-code CI gate whenever
// upstream cuts a release.
//
// It returns false when it could not read the running versions.
func mergeVersionDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	mainDiff *clusterupdate.UpdateResult,
) bool {
	upgrader, current, ok := loadVersionUpgrader(cmd, ctx)
	if !ok {
		return false
	}

	resolver := versionresolver.NewPromotionAwareResolver(versionresolver.NewOCIResolver())

	mergeDimensionsDrift(cmd, mainDiff, resolver, upgrader, current,
		versionDimensions(ctx, upgrader, current))

	return true
}

// mergeDimensionsDrift merges the drift of each dimension. Like update, it checks which
// Kubernetes versions are supported against the distribution version update would end on.
func mergeDimensionsDrift(
	cmd *cobra.Command,
	mainDiff *clusterupdate.UpdateResult,
	resolver versionresolver.Resolver,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
	dimensions []versionDimension,
) {
	recreated := false

	for _, dimension := range dimensions {
		if recreated && dimension.recreatedVersion != "" {
			mergeRecreatedVersion(mainDiff, dimension)

			continue
		}

		if dimension.label == kubernetesLabel {
			if dimension.pinnedVersion != "" &&
				waitsForAutoscalerNodes(
					cmd.ErrOrStderr(),
					upgrader,
					current,
					dimension.pinnedVersion,
				) {
				continue
			}

			dimension.supported = supportedKubernetesVersions(
				cmd.ErrOrStderr(), upgrader, current,
			)
		}

		target := mergeDimensionDrift(cmd, mainDiff, resolver, dimension)
		if target == "" || dimension.label != distributionLabel {
			continue
		}

		recreated = dimension.category == clusterupdate.ChangeCategoryRecreateRequired

		if upgradesDistributionInPlace(upgrader) {
			planned := *current
			planned.DistributionVersion = target
			current = &planned
		}
	}
}

// mergeRecreatedVersion reports the version that recreating the cluster gives it, which can also be
// an older one.
func mergeRecreatedVersion(mainDiff *clusterupdate.UpdateResult, dimension versionDimension) {
	if versionsEqual(dimension.currentVersion, dimension.recreatedVersion) {
		return
	}

	dimension.category = clusterupdate.ChangeCategoryRecreateRequired
	appendVersionChange(
		mainDiff, dimension, dimension.recreatedVersion, "version the recreated cluster gets",
	)
}

// loadVersionUpgrader creates a provisioner for the configured cluster and, when
// it supports version upgrades, returns it together with the cluster's current
// versions. Any failure is surfaced as a non-fatal warning (returning ok=false)
// so version drift never blocks the spec-level diff.
func loadVersionUpgrader(
	cmd *cobra.Command,
	ctx *localregistry.Context,
) (clusterupdate.Upgrader, *clusterupdate.VersionInfo, bool) {
	factory := newProvisionerFactory(ctx)

	provisioner, _, err := factory.Create(cmd.Context(), ctx.ClusterCfg)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot create provisioner for version-drift detection: %v", err)

		return nil, nil, false
	}

	upgrader, ok := provisioner.(clusterupdate.Upgrader)
	if !ok {
		// Distributions without an Upgrader (e.g. KWOK or EKS without its opt-in) have no version
		// reconciliation; nothing to report.
		return nil, nil, false
	}

	clusterName := resolveClusterNameFromContext(ctx)

	current, err := upgrader.GetCurrentVersions(cmd.Context(), clusterName)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot retrieve current versions for version-drift detection: %v", err)

		return nil, nil, false
	}

	return upgrader, current, true
}

// versionDimensions returns the distribution and Kubernetes dimensions to check.
func versionDimensions(
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
	current *clusterupdate.VersionInfo,
) []versionDimension {
	kubePin := strings.TrimSpace(ctx.ClusterCfg.Spec.Cluster.KubernetesVersion)
	if kubePin == "" {
		kubePin = strings.TrimSpace(upgrader.PinnedKubernetesVersion())
	}

	planner, _ := upgrader.(clusterupdate.KubernetesUpgradePlanner)
	imagePlanner, _ := upgrader.(clusterupdate.DistributionImagePlanner)

	return []versionDimension{
		{
			label:          distributionLabel,
			imageRef:       upgrader.DistributionImageRef(),
			currentVersion: current.DistributionVersion,
			suffix:         upgrader.VersionSuffix(),
			pinnedVersion:  upgrader.PinnedDistributionVersion(),
			category:       versionUpgradeCategory(ctx, upgrader, distributionLabel),
			imagePlanner:   imagePlanner,
			upgrader:       upgrader,
			clusterName:    resolveClusterNameFromContext(ctx),
		},
		{
			label:            kubernetesLabel,
			imageRef:         upgrader.KubernetesImageRef(),
			currentVersion:   current.KubernetesVersion,
			suffix:           upgrader.VersionSuffix(),
			pinnedVersion:    kubePin,
			category:         versionUpgradeCategory(ctx, upgrader, kubernetesLabel),
			planner:          planner,
			recreatedVersion: recreatedKubernetesVersion(ctx, upgrader),
			upgrader:         upgrader,
		},
	}
}

// mergeDimensionDrift resolves one dimension's target version and, when the
// cluster is behind it, appends a drift change to the diff result and returns the target.
func mergeDimensionDrift(
	cmd *cobra.Command,
	mainDiff *clusterupdate.UpdateResult,
	resolver versionresolver.Resolver,
	dimension versionDimension,
) string {
	target, reason, ok := resolveDimensionTarget(cmd, resolver, dimension)
	if !ok {
		return ""
	}

	if isDowngrade(dimension.currentVersion, target) {
		return ""
	}

	if versionsEqual(dimension.currentVersion, target) {
		mergeDistributionImageDrift(cmd, mainDiff, dimension)

		return ""
	}

	if reportSkippedUpgrade(
		cmd.Context(),
		cmd.ErrOrStderr(),
		dimension.upgrader,
		dimension.label,
		target,
	) {
		return ""
	}

	appendVersionChange(mainDiff, dimension, target, reason)

	return target
}

func mergeDistributionImageDrift(
	cmd *cobra.Command, mainDiff *clusterupdate.UpdateResult, dimension versionDimension,
) {
	if dimension.imagePlanner == nil {
		return
	}

	changed, err := dimension.imagePlanner.DistributionImageChanged(
		cmd.Context(),
		dimension.clusterName,
	)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(), "Cannot compute distribution image drift: %v", err)

		mainDiff.UnknownBaseline = append(mainDiff.UnknownBaseline, clusterupdate.Change{
			Field:    "distribution.image",
			OldValue: clusterupdate.UnknownBaselineValue,
			NewValue: "configured boot image",
			Category: clusterupdate.ChangeCategoryUnknown,
			Reason:   "running boot image could not be read",
		})

		return
	}

	if changed {
		mainDiff.RebootRequired = append(mainDiff.RebootRequired, distributionImageChange())
	}
}

// distributionImageChange describes a new boot image at an unchanged distribution version.
func distributionImageChange() clusterupdate.Change {
	return clusterupdate.Change{
		Field:    "distribution.image",
		OldValue: "running boot image",
		NewValue: "configured boot image",
		Category: clusterupdate.ChangeCategoryRebootRequired,
		Reason: "boot image differs at the same distribution version, or an earlier rollout of " +
			"it is not finished",
	}
}

// versionUpgradeCategory says what an upgrade of the distribution or Kubernetes version does
// to the cluster. Only Talos upgrades running nodes. EKS plans its own Kubernetes upgrades.
func versionUpgradeCategory(
	ctx *localregistry.Context,
	upgrader clusterupdate.Upgrader,
	label string,
) clusterupdate.ChangeCategory {
	planner, ok := upgrader.(clusterupdate.KubernetesUpgradePlanner)

	switch {
	case ok && label != distributionLabel:
		return planner.KubernetesUpgradeCategory()
	case ctx.ClusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionTalos:
		return clusterupdate.ChangeCategoryRecreateRequired
	case label != distributionLabel:
		// Talos upgrades Kubernetes on the running nodes.
		return clusterupdate.ChangeCategoryInPlace
	case ctx.ClusterCfg.Spec.Cluster.Provider == v1alpha1.ProviderDocker:
		return clusterupdate.ChangeCategoryRecreateRequired
	default:
		return clusterupdate.ChangeCategoryRebootRequired
	}
}

// resolveDimensionTarget returns the target version for a dimension: the pinned
// value when set (no network access), otherwise the latest stable version
// discovered from the OCI registry. ok is false when there is no target to
// reconcile toward (no pin and no discoverable image, or already latest).
func resolveDimensionTarget(
	cmd *cobra.Command,
	resolver versionresolver.Resolver,
	dimension versionDimension,
) (string, string, bool) {
	if dimension.pinnedVersion != "" {
		if dimension.planner != nil {
			target, err := dimension.planner.ValidateKubernetesUpgrade(
				dimension.currentVersion, dimension.pinnedVersion,
			)
			if err != nil {
				notify.Warningf(
					cmd.ErrOrStderr(),
					"Cannot compute Kubernetes version drift: %v",
					err,
				)

				return "", "", false
			}

			return target, pinnedViaConfigurationReason, true
		}

		return normalizeVersionTag(dimension.pinnedVersion), pinnedViaConfigurationReason, true
	}

	return latestDimensionTarget(cmd, resolver, dimension)
}

// latestDimensionTarget returns the newest version from the OCI registry that the cluster can
// be upgraded to.
func latestDimensionTarget(
	cmd *cobra.Command,
	resolver versionresolver.Resolver,
	dimension versionDimension,
) (string, string, bool) {
	if dimension.imageRef == "" {
		return "", "", false
	}

	if reportSkippedUpgrade(
		cmd.Context(),
		cmd.ErrOrStderr(),
		dimension.upgrader,
		dimension.label,
		dimension.currentVersion,
	) {
		return "", "", false
	}

	path, err := versionresolver.ComputeUpgradePath(
		cmd.Context(), resolver, dimension.imageRef, dimension.currentVersion, dimension.suffix,
		dimension.supported...,
	)
	if err != nil {
		if errors.Is(err, versionresolver.ErrNoUpgradesAvailable) &&
			dimension.label == distributionLabel && dimension.imagePlanner != nil {
			return dimension.currentVersion, "current stable version", true
		}

		if !errors.Is(err, versionresolver.ErrNoUpgradesAvailable) {
			notify.Warningf(cmd.ErrOrStderr(),
				"Cannot compute %s version drift: %v", dimension.label, err)
		}

		return "", "", false
	}

	return path[len(path)-1].Version.Original, latestVersionReason, true
}

// appendVersionChange records a version drift as a Change in the appropriate
// impact bucket (reboot-required for rolling OS upgrades, recreate-required
// otherwise) so it renders alongside the spec diff and counts toward --exit-code.
func appendVersionChange(
	mainDiff *clusterupdate.UpdateResult,
	dimension versionDimension,
	target, reason string,
) {
	change := clusterupdate.Change{
		Field:    strings.ToLower(dimension.label) + ".version",
		OldValue: dimension.currentVersion,
		NewValue: target,
		Category: dimension.category,
		Reason:   "version reconciliation (" + reason + ")",
		Steps:    dimension.steps,
	}

	switch change.Category {
	case clusterupdate.ChangeCategoryInPlace:
		mainDiff.InPlaceChanges = append(mainDiff.InPlaceChanges, change)
	case clusterupdate.ChangeCategoryRebootRequired:
		mainDiff.RebootRequired = append(mainDiff.RebootRequired, change)
	case clusterupdate.ChangeCategoryRecreateRequired, clusterupdate.ChangeCategoryWipeRequired,
		clusterupdate.ChangeCategoryUnknown, clusterupdate.ChangeCategoryRollingRecreate:
		mainDiff.RecreateRequired = append(mainDiff.RecreateRequired, change)
	}
}

// normalizeVersionTag ensures the tag carries a leading "v" so comparisons match
// the running-version format, mirroring normalizePinnedVersion's prefixing.
func normalizeVersionTag(tag string) string {
	tag = strings.TrimSpace(tag)
	if tag != "" && !strings.HasPrefix(tag, "v") {
		return "v" + tag
	}

	return tag
}

// versionsEqual compares two version tags by parsed semver, falling back to a raw
// string match so a v-prefix mismatch never hides an actual no-op.
func versionsEqual(current, target string) bool {
	if current == target {
		return true
	}

	cur, curErr := versionresolver.ParseVersion(current)
	tgt, tgtErr := versionresolver.ParseVersion(target)

	return curErr == nil && tgtErr == nil && cur.Equal(tgt)
}

// isDowngrade reports whether target is strictly older than current. A pinned
// downgrade is not drift the reconciler would apply (update guards against it).
func isDowngrade(current, target string) bool {
	cur, curErr := versionresolver.ParseVersion(current)
	tgt, tgtErr := versionresolver.ParseVersion(target)

	return curErr == nil && tgtErr == nil && tgt.Less(cur)
}
