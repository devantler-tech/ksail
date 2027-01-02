package cluster

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfighook"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	eksctlclient "github.com/devantler-tech/ksail/v7/pkg/client/eksctl"
	"github.com/devantler-tech/ksail/v7/pkg/client/k9s"
	ksailconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/ksail"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/clusterdiscovery"
	"github.com/devantler-tech/ksail/v7/pkg/svc/credentials"
	"github.com/devantler-tech/ksail/v7/pkg/svc/detector"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/eksidentity"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider"
	awsprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/aws"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	v1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
	"k8s.io/client-go/kubernetes"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	kindv1alpha4 "sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// ExportReconcileClusterVersions exercises the real version-update orchestration.
func ExportReconcileClusterVersions(
	cmd *cobra.Command,
	cfg *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner,
	dryRun bool,
) (bool, error) {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         &localregistry.Context{ClusterCfg: cfg},
		clusterName: "demo",
		dryRun:      dryRun,
	}

	return orchestrator.reconcileClusterVersions(provisioner)
}

// ExportReconcileClusterVersionsWithForceDrain does the same for an update with or without
// --force-drain.
func ExportReconcileClusterVersionsWithForceDrain(
	cmd *cobra.Command,
	provisioner clusterprovisioner.Provisioner,
	forceDrain bool,
) error {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         &localregistry.Context{ClusterCfg: &v1alpha1.Cluster{}},
		clusterName: "demo",
		forceDrain:  forceDrain,
	}

	_, err := orchestrator.reconcileClusterVersions(provisioner)

	return err
}

// contextFor uses an empty cluster configuration when the test does not give one.
func contextFor(cfg []*v1alpha1.Cluster) *localregistry.Context {
	if len(cfg) == 0 {
		return &localregistry.Context{ClusterCfg: &v1alpha1.Cluster{}}
	}

	return &localregistry.Context{ClusterCfg: cfg[0]}
}

// ExportReconcileVersions reconciles both versions with an injected registry.
func ExportReconcileVersions(
	cmd *cobra.Command,
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	dryRun bool,
	cfg ...*v1alpha1.Cluster,
) error {
	orchestrator := &updateOrchestrator{
		cmd: cmd, ctx: contextFor(cfg),
		clusterName: "demo", dryRun: dryRun,
	}

	_, err := orchestrator.reconcileVersions(upgrader, resolver)

	return err
}

// ExportHoldWaitingPin runs the check that diff does before it compares the nodes.
func ExportHoldWaitingPin(
	cmd *cobra.Command,
	upgrader clusterupdate.Upgrader,
	cfg *v1alpha1.Cluster,
) {
	holdWaitingPin(cmd, contextFor([]*v1alpha1.Cluster{cfg}), upgrader, cmd.ErrOrStderr())
}

// ExportVersionDrift returns the version changes that diff reports.
func ExportVersionDrift(
	cmd *cobra.Command,
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	current *clusterupdate.VersionInfo,
	cfg ...*v1alpha1.Cluster,
) *clusterupdate.UpdateResult {
	diff := &clusterupdate.UpdateResult{}
	ctx := contextFor(cfg)

	mergeDimensionsDrift(cmd, diff, resolver, upgrader, current,
		versionDimensions(ctx, upgrader, current))

	return diff
}

// ExportExecuteVersionUpgrade exercises discovery and rolling steps with an injected registry.
func ExportExecuteVersionUpgrade(
	cmd *cobra.Command,
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	upgradeType, currentVersion string,
	dryRun bool,
) (bool, error) {
	cfg := &v1alpha1.Cluster{}
	cfg.Spec.Cluster.Distribution = v1alpha1.DistributionTalos

	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         &localregistry.Context{ClusterCfg: cfg},
		clusterName: "demo",
		dryRun:      dryRun,
	}

	apply := upgrader.UpgradeKubernetes
	if upgradeType == distributionLabel {
		apply = upgrader.UpgradeDistribution
	}

	return orchestrator.executeVersionUpgrade(versionUpgradeParams{
		upgrader: upgrader, resolver: resolver, upgradeType: upgradeType,
		imageRef: "registry.invalid/ksail/node", currentVersion: currentVersion, applyFn: apply,
	})
}

// ExportExecuteDistributionUpgrade exercises a discovered distribution upgrade path
// for a cluster configuration with an injected registry. The second result reports
// whether the live configuration must be read again before the diff.
func ExportExecuteDistributionUpgrade(
	cmd *cobra.Command,
	cfg *v1alpha1.Cluster,
	upgrader clusterupdate.Upgrader,
	resolver versionresolver.Resolver,
	currentVersion string,
) (bool, bool, error) {
	orchestrator := &updateOrchestrator{
		cmd: cmd, ctx: &localregistry.Context{ClusterCfg: cfg}, clusterName: "demo",
	}

	recreated, err := orchestrator.executeVersionUpgrade(versionUpgradeParams{
		upgrader: upgrader, resolver: resolver, upgradeType: distributionLabel,
		imageRef: "registry.invalid/ksail/node", currentVersion: currentVersion,
		applyFn: upgrader.UpgradeDistribution,
	})

	return recreated, orchestrator.versionsReconciled, err
}

// ExportSetupMutationCmdFlags exposes the command's real configuration/flag bindings.
func ExportSetupMutationCmdFlags(cmd *cobra.Command) *ksailconfigmanager.ConfigManager {
	return setupMutationCmdFlags(cmd)
}

// ExportPlannedVersionDrift exercises explicit-pin drift without registry discovery.
func ExportPlannedVersionDrift(cmd *cobra.Command, cfg *v1alpha1.Cluster,
	upgrader clusterupdate.Upgrader, current *clusterupdate.VersionInfo,
) *clusterupdate.UpdateResult {
	result := &clusterupdate.UpdateResult{}
	for _, dimension := range versionDimensions(&localregistry.Context{ClusterCfg: cfg}, upgrader, current) {
		mergeDimensionDrift(cmd, result, nil, dimension)
	}

	return result
}

// ExportResolveDimensionTarget exercises discovery without constructing a provisioner.
func ExportResolveDimensionTarget(
	cmd *cobra.Command,
	resolver versionresolver.Resolver,
	label, currentVersion string,
	imagePlanner clusterupdate.DistributionImagePlanner,
) (string, string, bool) {
	return resolveDimensionTarget(cmd, resolver, versionDimension{
		label: label, currentVersion: currentVersion,
		imageRef: "registry.invalid/ksail/node", imagePlanner: imagePlanner,
	})
}

// ExportSetEKSIdentityClientFactory replaces SDK client construction for offline lifecycle tests.
func ExportSetEKSIdentityClientFactory(
	factory func(
		context.Context,
		string,
		credentials.AWSResolution,
	) (eksidentity.Client, error),
) func() {
	eksIdentityClientFactoryState.Lock()
	previous := eksIdentityClientFactoryState.factory
	eksIdentityClientFactoryState.factory = factory
	eksIdentityClientFactoryState.Unlock()

	return func() {
		eksIdentityClientFactoryState.Lock()
		eksIdentityClientFactoryState.factory = previous
		eksIdentityClientFactoryState.Unlock()
	}
}

// ExportShouldPushOCIArtifact exports ShouldPushOCIArtifact for testing.
func ExportShouldPushOCIArtifact(clusterCfg *v1alpha1.Cluster) bool {
	return setup.ShouldPushOCIArtifact(clusterCfg)
}

// ExportAWSProviderStatus exports awsProviderStatus for testing.
func ExportAWSProviderStatus(
	ctx context.Context,
	client *eksctlclient.Client,
	clusterName string,
	region string,
	opts ...awsprovider.Option,
) (*provider.ClusterStatus, error) {
	return awsProviderStatus(ctx, client, clusterName, region, opts...)
}

// ExportRestorePersistedAWSOptions exposes persisted AWS option restoration for focused tests.
func ExportRestorePersistedAWSOptions(resolved *lifecycle.ResolvedClusterInfo) error {
	return restorePersistedAWSOptions(resolved)
}

// ErrProviderNotConfigured exports errProviderNotConfigured for testing.
var ErrProviderNotConfigured = errProviderNotConfigured

// ExportSetupK3dCSI exports setupK3dCSI for testing.
func ExportSetupK3dCSI(clusterCfg *v1alpha1.Cluster, k3dConfig *v1alpha5.SimpleConfig) {
	setupK3dCSI(clusterCfg, k3dConfig)
}

// ExportSetupK3dCNI exports setupK3dCNI for testing.
func ExportSetupK3dCNI(clusterCfg *v1alpha1.Cluster, k3dConfig *v1alpha5.SimpleConfig) {
	setupK3dCNI(clusterCfg, k3dConfig)
}

// ExportResolveClusterNameFromContext exports resolveClusterNameFromContext for testing.
func ExportResolveClusterNameFromContext(ctx *localregistry.Context) string {
	return resolveClusterNameFromContext(ctx)
}

// ExportDefaultProvisionerFactory exports defaultProvisionerFactory for testing.
func ExportDefaultProvisionerFactory(
	ctx *localregistry.Context,
) clusterprovisioner.DefaultFactory {
	return defaultProvisionerFactory(ctx)
}

// ExportDockerOffOr exports dockerOffOr with the Docker that the environment names.
func ExportDockerOffOr(cmd *cobra.Command, clusterCfg *v1alpha1.Cluster, err error) error {
	return dockerOffOr(cmd, clusterCfg, localregistry.NewDependencies(), err)
}

// ExportCreateAndVerifyProvisioner exports createAndVerifyProvisioner for testing.
func ExportCreateAndVerifyProvisioner(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) (clusterprovisioner.Provisioner, error) {
	return createAndVerifyProvisioner(cmd, ctx, clusterName, false)
}

// ExportPersistRequiredEKSComponentState exports the fail-closed EKS component writer for testing.
func ExportPersistRequiredEKSComponentState(
	ctx *localregistry.Context,
	clusterName string,
) error {
	return persistRequiredEKSComponentState(
		ctx,
		clusterName,
		setup.NeedsLoadBalancerInstall(ctx.ClusterCfg),
		func() string {
			if setup.NeedsLoadBalancerInstall(ctx.ClusterCfg) {
				return "test-release-uid"
			}

			return ""
		}(),
	)
}

// ExportFinishCreateWithTTL exports the create finalization ordering for testing.
func ExportFinishCreateWithTTL(
	requiredStateErr error,
	cleanupFailedTTLCreate func() error,
	waitForTTL func() error,
) error {
	return finishCreateWithTTL(requiredStateErr, cleanupFailedTTLCreate, waitForTTL)
}

// ExportPromoteUnsupportedInPlaceChanges exposes fail-closed updater field routing.
func ExportPromoteUnsupportedInPlaceChanges(
	updater clusterprovisioner.Updater,
	diff *clusterupdate.UpdateResult,
) {
	promoteUnsupportedInPlaceChanges(updater, diff)
}

// ExportOverlayOwnedEKSControllerCleanupBaseline exposes the owned failed-release cleanup signal.
func ExportOverlayOwnedEKSControllerCleanupBaseline(
	currentSpec, desiredSpec *v1alpha1.ClusterSpec,
	clusterName, region string,
) error {
	return overlayOwnedEKSControllerCleanupBaseline(
		currentSpec,
		desiredSpec,
		clusterName,
		region,
	)
}

// ExportResolveClusterContext exports resolveClusterContext for testing.
func ExportResolveClusterContext(kubeconfigPath, clusterName string) (string, error) {
	return resolveClusterContext(kubeconfigPath, clusterName)
}

// ExportEnsureConfiguredContextResolvable exports ensureConfiguredContextResolvable for testing.
func ExportEnsureConfiguredContextResolvable(clusterCfg *v1alpha1.Cluster) error {
	return ensureConfiguredContextResolvable(clusterCfg)
}

// ExportResolveKubeContext exports resolveKubeContext for testing.
func ExportResolveKubeContext(ctx *localregistry.Context) string {
	return resolveKubeContext(ctx)
}

// ExportQueryLiveDrift exports queryLiveDrift for testing the warn-and-skip
// policy the update drift checks share.
func ExportQueryLiveDrift[T any](
	cmd *cobra.Command,
	ctx *localregistry.Context,
	check, queryAction string,
	query func(goCtx context.Context, kubeconfigPath, kubeContext string) (T, error),
) (T, bool) {
	return queryLiveDrift(cmd, ctx, check, queryAction, query)
}

// ExportEnsureClusterManaged exports ensureClusterManaged for testing, driving it from a fixed
// managed-set + completeness pair (instead of the live cross-provider discoverer) so the
// unmanaged-cluster guard can be exercised fully offline.
func ExportEnsureClusterManaged(
	ctx context.Context,
	resolved *lifecycle.ResolvedClusterInfo,
	managed map[string]struct{},
	complete bool,
) error {
	return ensureClusterManaged(
		ctx,
		resolved,
		func(context.Context) (map[string]struct{}, bool) { return managed, complete },
	)
}

// ExportUnmanagedClusterGuard exercises the production provider selection in tests.
func ExportUnmanagedClusterGuard(
	ctx context.Context,
	resolved *lifecycle.ResolvedClusterInfo,
) error {
	return unmanagedClusterGuard(ctx, resolved)
}

// ExportParseEksctlContextTarget exports parseEksctlContextTarget for testing.
func ExportParseEksctlContextTarget(contextName string) (string, string, bool) {
	return parseEksctlContextTarget(contextName)
}

// ExportResolveCreatedContextName exports resolveCreatedContextName for testing.
func ExportResolveCreatedContextName(
	distribution v1alpha1.Distribution,
	provider v1alpha1.Provider,
	clusterName string,
) string {
	return resolveCreatedContextName(distribution, provider, clusterName)
}

// ExportResolvePostCreateContext exports resolvePostCreateContext for testing.
func ExportResolvePostCreateContext(ctx *localregistry.Context) error {
	return resolvePostCreateContext(context.Background(), ctx)
}

// ExportPrepareEKSCreateConfig exports prepareEKSCreateConfig for testing.
func ExportPrepareEKSCreateConfig(ctx *localregistry.Context) error {
	return prepareEKSCreateConfig(ctx)
}

// ExportApplyClusterNameOverride applies a create-time name override, as `cluster create` does with
// metadata.name or --name: the distribution configs are renamed and the context retargeted.
func ExportApplyClusterNameOverride(ctx *localregistry.Context, name string) error {
	return applyResolvedNameOverride(ctx, clusterNameOverride{name: name}, newClusterTarget)
}

// ExportApplyResolvedNameOverride exports applyResolvedNameOverride for testing. fromFlag marks
// a --name override; existingCluster selects the diff/update target instead of create.
func ExportApplyResolvedNameOverride(
	ctx *localregistry.Context,
	name string,
	fromFlag, existingCluster bool,
) error {
	target := newClusterTarget
	if existingCluster {
		target = existingClusterTarget
	}

	return applyResolvedNameOverride(
		ctx,
		clusterNameOverride{name: name, fromFlag: fromFlag},
		target,
	)
}

// ExportResolveConsent exports resolveConsent for testing.
func ExportResolveConsent(viperForce bool, yesFlag *pflag.Flag) bool {
	return resolveConsent(viperForce, yesFlag)
}

// ExportDisplayChangesSummary exports displayChangesSummary for testing.
func ExportDisplayChangesSummary(cmd *cobra.Command, diff *clusterupdate.UpdateResult) {
	displayChangesSummary(cmd, diff)
}

// ExportDiffToJSON exports diffToJSON for testing.
func ExportDiffToJSON(diff *clusterupdate.UpdateResult) DiffJSONOutput {
	return diffToJSON(diff)
}

// ExportConfirmDisruptiveChanges exports confirmDisruptiveChanges for testing.
func ExportConfirmDisruptiveChanges(
	cmd *cobra.Command,
	diff *clusterupdate.UpdateResult,
	force bool,
) (bool, bool, error) {
	return confirmDisruptiveChanges(cmd, diff, force)
}

// ExportReportFailedChanges exports reportFailedChanges for testing.
func ExportReportFailedChanges(cmd *cobra.Command, result *clusterupdate.UpdateResult) {
	reportFailedChanges(cmd, result)
}

// ErrUpdateChangesFailed exports errUpdateChangesFailed for testing.
var ErrUpdateChangesFailed = errUpdateChangesFailed

// ExportApplyInPlaceChanges exposes applyInPlaceChanges for testing. It builds
// the component reconciler internally so the unexported type is not needed.
func ExportApplyInPlaceChanges(
	cmd *cobra.Command,
	updater clusterprovisioner.Updater,
	clusterName string,
	currentSpec *v1alpha1.ClusterSpec,
	ctx *localregistry.Context,
	diff *clusterupdate.UpdateResult,
	outputTimer timer.Timer,
	force bool,
	allowRolling bool,
) error {
	eksRegion := ""
	if ctx.EKSConfig != nil {
		eksRegion = ctx.EKSConfig.Region
	}

	reconciler := newComponentReconciler(cmd, ctx.ClusterCfg, clusterName, eksRegion)

	return applyInPlaceChanges(
		cmd, updater, reconciler, clusterName,
		currentSpec, ctx, diff, outputTimer, force, allowRolling,
	)
}

// ExportApplySpecOnlyDiff exercises the updater-free apply boundary.
func ExportApplySpecOnlyDiff(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	dryRun bool,
) error {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         ctx,
		clusterName: clusterName,
		consent:     true,
		dryRun:      dryRun,
	}

	return orchestrator.applySpecOnlyDiff(diff)
}

// ExportExecuteRecreateFlow exposes the post-consent recreate boundary for fail-closed tests.
func ExportExecuteRecreateFlow(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) error {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         ctx,
		clusterName: clusterName,
		consent:     true,
	}

	return orchestrator.executeRecreateFlow()
}

// ExportDeleteForRecreation exposes the delete half of a recreation.
func ExportDeleteForRecreation(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) error {
	orchestrator := &updateOrchestrator{cmd: cmd, ctx: ctx, clusterName: clusterName}

	return orchestrator.deleteForRecreation(nil)
}

// ExportExecuteRecreateFlowWithConsent exposes the recreate flow with an explicit consent
// value, so tests can prove what happens before --yes was given.
func ExportExecuteRecreateFlowWithConsent(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
	consent bool,
) error {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         ctx,
		clusterName: clusterName,
		consent:     consent,
	}

	return orchestrator.executeRecreateFlow()
}

// ExportFinishRecreateFlow exposes successful recreation finalization for safety tests.
func ExportFinishRecreateFlow(
	ctx *localregistry.Context,
	clusterName string,
	creationErr error,
	controllerReconciliationStarted bool,
) error {
	return finishRecreateFlow(
		context.Background(),
		ctx,
		clusterName,
		creationErr,
		controllerReconciliationStarted,
	)
}

// ExportClearDeletedEKSState exposes the post-delete state invalidation boundary.
func ExportClearDeletedEKSState(ctx *localregistry.Context, clusterName string) error {
	return clearDeletedEKSState(ctx, clusterName)
}

// ExportComputeUpdateDiff exposes updateOrchestrator.computeUpdateDiff for testing.
func ExportComputeUpdateDiff(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
	updater clusterprovisioner.Updater,
) (*v1alpha1.ClusterSpec, *clusterupdate.UpdateResult, error) {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         ctx,
		clusterName: clusterName,
	}

	return orchestrator.computeUpdateDiff(updater, nil)
}

// ExportAgreementCovers reports whether an answer to the changes in agreed also covers those in diff.
func ExportAgreementCovers(agreed, diff *clusterupdate.UpdateResult) bool {
	consent := &updateConsent{changes: changesNeedingConsent(agreed)}

	return consent.covers(diff)
}

// ExportApplyOrReportChanges exposes the no-change state-repair boundary for tests.
func ExportApplyOrReportChanges(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
	updater clusterprovisioner.Updater,
	currentSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) error {
	orchestrator := &updateOrchestrator{
		cmd:         cmd,
		ctx:         ctx,
		clusterName: clusterName,
	}

	return orchestrator.applyOrReportChanges(updater, currentSpec, diff, nil)
}

// ExportReportNoApplicableChanges exports reportNoApplicableChanges for testing.
func ExportReportNoApplicableChanges(cmd *cobra.Command, diff *clusterupdate.UpdateResult) {
	reportNoApplicableChanges(cmd, diff)
}

// ExportOutputFormatJSON exports outputFormatJSON for testing.
const ExportOutputFormatJSON = outputFormatJSON

// ExportOutputFormatText exports outputFormatText for testing.
const ExportOutputFormatText = outputFormatText

// ExportFormatDiffTable exports formatDiffTable for benchmarking.
// The trailing int is vestigial (formatDiffTable now derives counts from diff)
// and is retained so existing benchmark call sites compile unchanged.
func ExportFormatDiffTable(diff *clusterupdate.UpdateResult, _ int) string {
	return formatDiffTable(diff)
}

// ExportStripParenthetical exports stripParenthetical for testing.
func ExportStripParenthetical(s string) string {
	return stripParenthetical(s)
}

// ExportPinnedVersionSkipReason is a test-visible alias for pinnedVersionSkipReason.
type ExportPinnedVersionSkipReason = pinnedVersionSkipReason

// Test-visible aliases for the pinnedVersionSkipReason sentinels.
const (
	ExportPinnedVersionProceed     = pinnedVersionProceed
	ExportPinnedVersionAlreadyAtIt = pinnedVersionAlreadyAtIt
	ExportPinnedVersionNewer       = pinnedVersionNewer
)

// ExportNormalizePinnedVersion exposes normalizePinnedVersion for testing.
func ExportNormalizePinnedVersion(
	rawPinnedVersion, currentVersion string,
) (string, ExportPinnedVersionSkipReason, error) {
	return normalizePinnedVersion(rawPinnedVersion, currentVersion)
}

// ExportListResult is a test-visible alias for listResult.
type ExportListResult = listResult

// ExportDisplayListResults exports displayListResults for testing.
func ExportDisplayListResults(
	writer io.Writer,
	providers []v1alpha1.Provider,
	results []ExportListResult,
) {
	displayListResults(writer, providers, results)
}

// ExportNewListResult creates a listResult with TTL info for testing.
func ExportNewListResult(
	provider v1alpha1.Provider,
	distribution v1alpha1.Distribution,
	clusterName string,
	ttl *state.TTLInfo,
) ExportListResult {
	return listResult{
		Provider:     provider,
		Distribution: distribution,
		ClusterName:  clusterName,
		TTL:          ttl,
	}
}

// ExportNewListResultWithRunState creates a listResult carrying a run-state for testing the STATUS
// column / JSON status field.
func ExportNewListResultWithRunState(
	provider v1alpha1.Provider,
	distribution v1alpha1.Distribution,
	clusterName string,
	runState clusterdiscovery.RunState,
) ExportListResult {
	return listResult{
		Provider:     provider,
		Distribution: distribution,
		ClusterName:  clusterName,
		RunState:     runState,
	}
}

// ExportStatusLabel exports statusLabel for testing the run-state → STATUS vocabulary mapping.
func ExportStatusLabel(runState clusterdiscovery.RunState) string {
	return statusLabel(runState)
}

// ExportFormatRemainingDuration exports formatRemainingDuration for testing.
func ExportFormatRemainingDuration(d time.Duration) string {
	return formatRemainingDuration(d)
}

// ExportMaybeWaitForTTL exports maybeWaitForTTL for testing.
func ExportMaybeWaitForTTL(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
) error {
	return maybeWaitForTTL(cmd, clusterName, clusterCfg, nil, time.NewTimer)
}

// ExportWaitForTTLWithTimer lets a test expire the timer once the TTL has been recorded.
func ExportWaitForTTLWithTimer(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	newTimer func(time.Duration) *time.Timer,
) error {
	return maybeWaitForTTL(cmd, clusterName, clusterCfg, nil, newTimer)
}

// ExportAutoDeleteCluster exports autoDeleteCluster for offline TTL safety tests.
func ExportAutoDeleteCluster(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) error {
	return autoDeleteCluster(cmd, clusterName, clusterCfg, eksConfig, nil)
}

// ExportDropEarlierTTL exports dropEarlierTTL for testing.
func ExportDropEarlierTTL(
	cmd *cobra.Command,
	clusterName string,
	regCtx *localregistry.Context,
) func(created bool, eksConfig *clusterprovisioner.EKSConfig) {
	return dropEarlierTTL(cmd, clusterName, regCtx)
}

// ExportDeleteResolvedClusterState exposes exact-target state cleanup for safety tests.
func ExportDeleteResolvedClusterState(resolved *lifecycle.ResolvedClusterInfo) error {
	return deleteResolvedClusterState(resolved)
}

// ExportDeleteTTLClusterState exposes TTL state cleanup for safety tests.
func ExportDeleteTTLClusterState(
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
) error {
	return deleteTTLClusterState(clusterName, clusterCfg, eksConfig)
}

// ExportNormalizeVersionTag exposes normalizeVersionTag for testing.
func ExportNormalizeVersionTag(tag string) string {
	return normalizeVersionTag(tag)
}

// ExportVersionsEqual exposes versionsEqual for testing.
func ExportVersionsEqual(current, target string) bool {
	return versionsEqual(current, target)
}

// ExportIsDowngrade exposes isDowngrade for testing.
func ExportIsDowngrade(current, target string) bool {
	return isDowngrade(current, target)
}

// ErrMetricsServerDisableUnsupported exports the sentinel error for testing.
var ErrMetricsServerDisableUnsupported = errMetricsServerDisableUnsupported

// ExportComputeSpecOnlyDiff exposes computeSpecOnlyDiff for unit testing. This is the diff
// path behind `ksail cluster diff` and behind every provisioner with no Updater, so it is
// the path whose drift-check coverage has to be assertable independently of the update path.
func ExportComputeSpecOnlyDiff(
	cmd *cobra.Command,
	ctx *localregistry.Context,
) *clusterupdate.UpdateResult {
	return computeSpecOnlyDiff(cmd, ctx)
}

// ExportHandlerForField reports whether a registered handler exists for the given field name.
func ExportHandlerForField(cmd *cobra.Command, clusterCfg *v1alpha1.Cluster, field string) bool {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")
	_, ok := r.handlerForField(field)

	return ok
}

// ExportReconcileMetricsServer exposes reconcileMetricsServer for unit testing.
func ExportReconcileMetricsServer(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcileMetricsServer(context.Background(), change)
}

// ExportReconcileCSI exposes reconcileCSI for unit testing.
func ExportReconcileCSI(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcileCSI(context.Background(), change)
}

// ExportReconcileCertManager exposes reconcileCertManager for unit testing.
func ExportReconcileCertManager(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcileCertManager(context.Background(), change)
}

// ExportReconcilePolicyEngine exposes reconcilePolicyEngine for unit testing.
func ExportReconcilePolicyEngine(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcilePolicyEngine(context.Background(), change)
}

// ExportReconcileGitOpsEngine exposes reconcileGitOpsEngine for unit testing.
func ExportReconcileGitOpsEngine(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcileGitOpsEngine(context.Background(), change)
}

// ExportReconcileComponents exposes reconcileComponents for unit testing.
func ExportReconcileComponents(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	diff *clusterupdate.UpdateResult,
	result *clusterupdate.UpdateResult,
	eksRegion ...string,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster", eksRegion...)

	return r.reconcileComponents(context.Background(), diff, result)
}

// ExportReconcileWithRegistry runs reconcileComponents with the given factories and registry step.
func ExportReconcileWithRegistry(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	factories *setup.InstallerFactories,
	addLocalRegistry func() error,
	diff *clusterupdate.UpdateResult,
	result *clusterupdate.UpdateResult,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")
	r.factories = factories
	r.addLocalRegistry = addLocalRegistry

	return r.reconcileComponents(context.Background(), diff, result)
}

// ExportReconcileClusterAutoscaler exposes reconcileClusterAutoscaler for unit testing.
func ExportReconcileClusterAutoscaler(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	change clusterupdate.Change,
) error {
	r := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	return r.reconcileClusterAutoscaler(context.Background(), change)
}

// ExportMatchesKindPattern exposes matchesKindPattern for unit testing.
func ExportMatchesKindPattern(containerName, clusterName string) bool {
	return matchesKindPattern(containerName, clusterName)
}

// ExportIsNumericString exposes isNumericString for unit testing.
func ExportIsNumericString(s string) bool {
	return isNumericString(s)
}

// ExportIsCloudProviderKindContainer exposes isCloudProviderKindContainer for unit testing.
func ExportIsCloudProviderKindContainer(name string) bool {
	return isCloudProviderKindContainer(name)
}

// ExportIsK3dClusterFromNodes exposes isK3dClusterFromNodes for unit testing.
func ExportIsK3dClusterFromNodes(nodes []string, clusterName string) bool {
	return isK3dClusterFromNodes(nodes, clusterName)
}

// ExportIsKindClusterFromNodes exposes isKindClusterFromNodes for unit testing.
func ExportIsKindClusterFromNodes(nodes []string, clusterName string) bool {
	return isKindClusterFromNodes(nodes, clusterName)
}

// ExportApplyDistributionSpecOverrides exposes applyDistributionSpecOverrides for unit testing.
func ExportApplyDistributionSpecOverrides(spec *v1alpha1.ClusterSpec) {
	applyDistributionSpecOverrides(spec)
}

// ExportPickCluster exposes pickCluster for unit testing.
func ExportPickCluster(cmd *cobra.Command, deps SwitchDeps) (string, error) {
	target, err := pickCluster(cmd, deps)

	return target.name, err
}

// ExportListClusterNames exposes the switch command's shell-completion candidates.
func ExportListClusterNames(cmd *cobra.Command) []string {
	return listClusterNames(cmd)
}

// ExportPrintRestoreHeader exposes printRestoreHeader for testing.
// Parameters mirror restoreFlags fields so the unexported struct is not needed.
func ExportPrintRestoreHeader(writer io.Writer, inputPath, policy string, dryRun bool) {
	flags := &restoreFlags{
		inputPath:              inputPath,
		existingResourcePolicy: policy,
		dryRun:                 dryRun,
	}
	printRestoreHeader(writer, flags)
}

// ExportPrintRestoreMetadata exposes printRestoreMetadata for testing.
func ExportPrintRestoreMetadata(writer io.Writer, metadata *BackupMetadata) {
	printRestoreMetadata(writer, metadata)
}

// ExportEnsureLocalRegistriesReady exports ensureLocalRegistriesReady for testing.
func ExportEnsureLocalRegistriesReady(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	deps lifecycle.Deps,
	cfgManager *ksailconfigmanager.ConfigManager,
	localDeps localregistry.Dependencies,
) error {
	return ensureLocalRegistriesReady(cmd, ctx, deps, cfgManager, localDeps)
}

// ExportComponentLabel exports componentLabel for testing.
func ExportComponentLabel(value string) string {
	return componentLabel(value)
}

// ExportDisplayClusterIdentity exports displayClusterIdentity for testing.
func ExportDisplayClusterIdentity(writer io.Writer, info *clusterdetector.Info) {
	displayClusterIdentity(writer, info)
}

// ExportDisplayTTLInfo exports displayTTLInfo for a cluster on a provider other than AWS.
func ExportDisplayTTLInfo(writer io.Writer, clusterName string) {
	displayTTLInfo(writer, clusterName, v1alpha1.ProviderDocker, "")
}

// ExportDisplayRegionTTLInfo exports displayTTLInfo with an explicit provider and AWS region.
func ExportDisplayRegionTTLInfo(
	writer io.Writer,
	clusterName string,
	provider v1alpha1.Provider,
	awsRegion string,
) {
	displayTTLInfo(writer, clusterName, provider, awsRegion)
}

// ExportSaveClusterTTL exports saveClusterTTL for testing.
func ExportSaveClusterTTL(
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	eksConfig *clusterprovisioner.EKSConfig,
	ttl time.Duration,
) error {
	return saveClusterTTL(clusterName, clusterCfg, eksConfig, state.NewTTLInfo(ttl))
}

// ExportDisplayComponents exports displayComponents for testing.
func ExportDisplayComponents(writer io.Writer, clusterName string) {
	displayComponents(writer, clusterName)
}

// ExportStripDistributionPrefix exports stripDistributionPrefix for testing.
func ExportStripDistributionPrefix(contextName string) string {
	return stripDistributionPrefix(contextName)
}

// ExportDetectClusterDistribution exports detectClusterDistribution for testing.
// It builds a ResolvedClusterInfo for the Docker provider with the given cluster
// name and kubeconfig path, then probes the kubeconfig using the shared
// distribution context prefixes.
func ExportDetectClusterDistribution(
	clusterName, kubeconfigPath string,
) *clusterdetector.Info {
	return detectClusterDistribution(context.Background(), &lifecycle.ResolvedClusterInfo{
		ClusterName:    clusterName,
		Provider:       v1alpha1.ProviderDocker,
		KubeconfigPath: kubeconfigPath,
	})
}

// ExportResolveContextName builds a kubeconfig containing the given context names
// and resolves clusterName against it, exposing resolveContextName for testing.
func ExportResolveContextName(contextNames []string, clusterName string) (string, error) {
	config := clientcmdapi.NewConfig()
	for _, name := range contextNames {
		config.Contexts[name] = clientcmdapi.NewContext()
	}

	return resolveContextName(config, clusterName)
}

// ExportValidateOutputFormat exports validateOutputFormat for testing.
func ExportValidateOutputFormat(cmd *cobra.Command) error {
	return validateOutputFormat(cmd)
}

// ExportPrepareOutputPath exports prepareOutputPath for testing.
func ExportPrepareOutputPath(outputPath string) (string, error) {
	return prepareOutputPath(outputPath)
}

// ExportPrintBackupSummary exports printBackupSummary for testing.
func ExportPrintBackupSummary(writer io.Writer, outputPath string) {
	printBackupSummary(writer, outputPath)
}

// ExportResolveArchivePath exports resolveArchivePath for testing.
func ExportResolveArchivePath(
	args []string,
	deprecatedFlagValue string,
	deprecatedFlagDisplay string,
) (string, error) {
	return resolveArchivePath(args, deprecatedFlagValue, deprecatedFlagDisplay)
}

// ExportCategoryIcon exports categoryIcon for testing.
func ExportCategoryIcon(cat clusterupdate.ChangeCategory) string {
	return categoryIcon(cat)
}

// ExportAllDistributions exports allDistributions for testing.
func ExportAllDistributions() []v1alpha1.Distribution {
	return allDistributions()
}

// ExportAllProviders exports allProviders for testing.
func ExportAllProviders() []v1alpha1.Provider {
	return allProviders()
}

// ExportGetOutputFormat exports getOutputFormat for testing.
func ExportGetOutputFormat(cmd *cobra.Command) string {
	return getOutputFormat(cmd)
}

// ExportIsClusterContainer exports IsClusterContainer for testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var ExportIsClusterContainer = IsClusterContainer

// ExportRefreshAndVerifyKubeconfig exports refreshAndVerifyKubeconfig for testing.
func ExportRefreshAndVerifyKubeconfig(
	cmd *cobra.Command,
	refresher clusterprovisioner.KubeconfigRefresher,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
) error {
	return refreshAndVerifyKubeconfig(cmd, refresher, clusterCfg, clusterName)
}

// SetAPIProbeIntervalForTests keeps the real client and all retries in serial offline tests.
func SetAPIProbeIntervalForTests(interval time.Duration) func() {
	original := isAPIServerUnreachable
	isAPIServerUnreachable = func(ctx context.Context, path, kubeContext string) bool {
		return kubeconfighook.IsAPIServerUnreachableWithInterval(ctx, path, kubeContext, interval)
	}

	return func() { isAPIServerUnreachable = original }
}

// ExportSetIsKubeconfigStaleFunc overrides the isKubeconfigStaleFunc for testing.
// The returned function restores the original.
func ExportSetIsKubeconfigStaleFunc(fn func(string, string) bool) func() {
	orig := isKubeconfigStaleFunc
	isKubeconfigStaleFunc = fn

	return func() { isKubeconfigStaleFunc = orig }
}

// ExportSetDeleteUnmanagedGuard overrides the delete command's unmanaged-cluster guard for testing
// (so the refusal path is exercised without a live cross-provider discoverer). The returned function
// restores the original.
func ExportSetDeleteUnmanagedGuard(
	fn func(context.Context, *lifecycle.ResolvedClusterInfo) error,
) func() {
	orig := deleteUnmanagedGuardFunc
	deleteUnmanagedGuardFunc = fn

	return func() { deleteUnmanagedGuardFunc = orig }
}

// ExportDiscoverDockerClusters exposes discoverDockerClusters for testing.
func ExportDiscoverDockerClusters(ctx context.Context) (map[string]struct{}, bool) {
	return discoverDockerClusters(ctx)
}

// ExportSetListDockerClusters overrides how delete lists the clusters that exist in Docker. The
// returned function restores the original.
func ExportSetListDockerClusters(
	fn func(context.Context) (map[string]struct{}, bool),
) func() {
	orig := listDockerClustersFunc
	listDockerClustersFunc = fn

	return func() { listDockerClustersFunc = orig }
}

// ExportRunDiagnoseTextReport exposes runDiagnoseTextReport for testing.
func ExportRunDiagnoseTextReport(report k8s.DiagnoseReport, w io.Writer) error {
	return runDiagnoseTextReport(report, w)
}

// ExportRunDiagnoseJSONReport exposes runDiagnoseJSONReport for testing.
func ExportRunDiagnoseJSONReport(report k8s.DiagnoseReport, w io.Writer) error {
	return runDiagnoseJSONReport(report, w)
}

// ExportSetUpdateUnmanagedGuard overrides the update command's unmanaged-cluster guard for testing
// (so the refusal path is exercised without a live cross-provider discoverer). The returned function
// restores the original.
func ExportSetUpdateUnmanagedGuard(
	fn func(context.Context, *lifecycle.ResolvedClusterInfo) error,
) func() {
	orig := updateUnmanagedGuardFunc
	updateUnmanagedGuardFunc = fn

	return func() { updateUnmanagedGuardFunc = orig }
}

// ExportGuardUpdateTargetManaged exposes guardUpdateTargetManaged for testing — it resolves the
// kubeconfig from the ClusterCfg and applies the (overridable) unmanaged-cluster guard.
func ExportGuardUpdateTargetManaged(
	ctx context.Context,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	eksConfig *clusterprovisioner.EKSConfig,
) error {
	_, _, err := guardUpdateTargetManaged(ctx, clusterCfg, clusterName, eksConfig)

	return err
}

// ExportFluxReassertMemoized runs both Flux handlers on ONE reconciler, flipping
// the GitOps engine to Flux between the calls.
//
// The flip is what makes the result meaningful: the first call is a non-Flux
// no-op, and a second call that recomputed would take the Flux path and attempt
// the real upsert against a cancelled context. A nil second result therefore
// proves the reassertion was memoized rather than merely that it succeeded.
func ExportFluxReassertMemoized(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
) (error, error) {
	reconciler := newComponentReconciler(cmd, clusterCfg, "test-cluster")

	first := reconciler.reconcileFluxVersion(context.Background(), clusterupdate.Change{})

	clusterCfg.Spec.Cluster.GitOpsEngine = v1alpha1.GitOpsEngineFlux

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	second := reconciler.reconcileFluxVerify(ctx, clusterupdate.Change{})

	return first, second
}

// ExportRunVerifiedUpdate runs the update pipeline after identity and kubeconfig verification.
func ExportRunVerifiedUpdate(cmd *cobra.Command, cfg *v1alpha1.Cluster,
	provisioner clusterprovisioner.Provisioner, dryRun bool,
) error {
	orchestrator := &updateOrchestrator{
		cmd: cmd,
		ctx: &localregistry.Context{
			ClusterCfg: cfg, EKSAccountID: "123456789012",
			EKSConfig: &clusterprovisioner.EKSConfig{Name: "demo", Region: "us-east-1"},
		},
		clusterName: "demo",
		dryRun:      dryRun,
	}

	return orchestrator.runVerifiedProvisioner(provisioner, nil)
}

// ErrEKSUpgradeWithRecreation exposes the recreation-conflict sentinel for testing.
var ErrEKSUpgradeWithRecreation = errEKSUpgradeWithRecreation

// ExportReportEKSUpgraded exports reportEKSUpgraded for testing.
func ExportReportEKSUpgraded(cmd *cobra.Command, version string) {
	reportEKSUpgraded(cmd, version)
}

// ExportCheckAutoscalerValuesDrift runs only the Cluster Autoscaler's
// chart-values drift probe, for testing.
func ExportCheckAutoscalerValuesDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diff *clusterupdate.UpdateResult,
) {
	checkComponentValuesDrift(
		cmd,
		ctx,
		specdiff.NewEngine(
			ctx.ClusterCfg.Spec.Cluster.Distribution,
			ctx.ClusterCfg.Spec.Cluster.Provider,
		),
		diff,
		autoscalerValuesProbe(),
	)
}

// ExportCheckChartValuesDrift exports checkChartValuesDrift, which runs every
// component's chart-values drift probe, for testing.
func ExportCheckChartValuesDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diff *clusterupdate.UpdateResult,
) {
	checkChartValuesDrift(
		cmd,
		ctx,
		specdiff.NewEngine(
			ctx.ClusterCfg.Spec.Cluster.Distribution,
			ctx.ClusterCfg.Spec.Cluster.Provider,
		),
		diff,
	)
}

// ExportChartValuesDriftFields lists the diff field of every chart-values
// drift probe, so tests can pin that each one is reconciled in place.
func ExportChartValuesDriftFields() []string {
	probes := chartValuesDriftProbes()
	fields := make([]string, 0, len(probes))

	for _, probe := range probes {
		fields = append(fields, probe.field)
	}

	return fields
}

// ExportResolveImplicitEKSKubeContext exports resolveImplicitEKSKubeContext for testing.
func ExportResolveImplicitEKSKubeContext(ctx *localregistry.Context) error {
	return resolveImplicitEKSKubeContext(context.Background(), ctx)
}

// ExportRecordUnselectableKubeContext exports recordUnselectableKubeContext for testing.
func ExportRecordUnselectableKubeContext(diff *clusterupdate.UpdateResult, err error) {
	recordUnselectableKubeContext(diff, err)
}

// ExportWriteClusterIdentityMarker runs the best-effort marker write with an injected client
// factory, so tests can prove it records the provisioned identity and never fails the caller.
func ExportWriteClusterIdentityMarker(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	newClient func(kubeconfigPath, kubeContext string) (kubernetes.Interface, error),
) {
	reportIdentityMarker(cmd, clusterName, clusterCfg, newClient)
}

// ExportRecordIdentityAfterUpdate exposes the update path's marker refresh.
func ExportRecordIdentityAfterUpdate(
	cmd *cobra.Command,
	clusterName string,
	clusterCfg *v1alpha1.Cluster,
	update func() (bool, error),
) error {
	return recordIdentityAfterUpdate(cmd, clusterName, clusterCfg, update)
}

// ExportSetEKSCreationIDGenerator replaces the EKS create-attempt identifier source for tests.
func ExportSetEKSCreationIDGenerator(generate func() string) func() {
	previous := newEKSCreationID
	newEKSCreationID = generate

	return func() { newEKSCreationID = previous }
}

// ExportConfirmOtherCluster exports confirmOtherCluster for testing. It resolves the target the way the update
// command does, without the distribution configs that loading the whole configuration needs.
func ExportConfirmOtherCluster(
	cmd *cobra.Command,
	configFile string,
	consent bool,
) (bool, error) {
	target := &v1alpha1.Cluster{}

	config, content, err := loadConfigFile(configFile)
	if err != nil {
		return false, err
	}

	if configFile != "" {
		setting := func(key string) string {
			option := key[strings.LastIndex(key, ".")+1:]
			if key != "metadata.name" && cmd.Flags().Changed(option) {
				return optionValue(cmd, option)
			}

			return loadedSetting(config, key)
		}
		effective := identityFrom(setting)
		target.Name = effective.name
		target.Spec.Cluster.Distribution = effective.distribution
		// KSail loads a provider as it is written.
		target.Spec.Cluster.Provider = cmp.Or(
			v1alpha1.Provider(setting("spec.cluster.provider")), effective.provider,
		)
		// KSail expands variables only in the config file.
		target.Spec.Cluster.Connection.Context = cmp.Or(
			optionValue(cmd, "context"), effective.context,
		)

		name := optionValue(cmd, "name")
		override := clusterNameOverride{name: cmp.Or(name, target.Name), fromFlag: name != ""}

		ctx := &localregistry.Context{
			ClusterCfg:  target,
			KindConfig:  &kindv1alpha4.Cluster{Name: override.name},
			K3dConfig:   &v1alpha5.SimpleConfig{},
			TalosConfig: &talosconfigmanager.Configs{Name: override.name},
		}
		ctx.K3dConfig.Name = override.name

		// applyResolvedNameOverride would also generate new certificates for each Talos case.
		if override.name != "" && !keepsConfiguredContext(ctx, override, existingClusterTarget) {
			retargetConnectionContext(ctx, override.name)
		}
	}

	return confirmOtherCluster(cmd, loadedConfig{
		settings: config, content: content, contextOption: optionValue(cmd, "context"),
	}, "prod", target, consent)
}

// loadConfigFile loads a config file the way the update command does. Without a file, it returns nothing.
func loadConfigFile(configFile string) (*viper.Viper, []byte, error) {
	if configFile == "" {
		return nil, nil, nil
	}

	config, err := ksailconfigmanager.InitializeViper(configFile)
	if err != nil {
		return nil, nil, fmt.Errorf("find config file: %w", err)
	}

	content, err := os.ReadFile(configFile) //nolint:gosec // the test chooses the path
	if err != nil {
		return nil, nil, fmt.Errorf("read config file: %w", err)
	}

	err = config.ReadConfig(bytes.NewReader(content))
	if err != nil {
		return nil, nil, fmt.Errorf("parse config file: %w", err)
	}

	return config, content, nil
}

// ExportConfirmNodeRemoval exports confirmNodeRemoval for testing.
func ExportConfirmNodeRemoval(
	cmd *cobra.Command,
	diff *clusterupdate.UpdateResult,
	consent bool,
) (bool, error) {
	return confirmNodeRemoval(cmd, "prod", diff, consent)
}

// ExportResolveNamedContext exposes resolveNamedContext for the given context names.
func ExportResolveNamedContext(contextNames []string, clusterName string) (string, error) {
	config := clientcmdapi.NewConfig()
	for _, name := range contextNames {
		config.Contexts[name] = clientcmdapi.NewContext()
	}

	return resolveNamedContext(config, clusterName)
}

// ExportAnnounceHostCluster exposes announceHostCluster for testing.
func ExportAnnounceHostCluster(cmd *cobra.Command, clusterCfg *v1alpha1.Cluster) {
	announceHostCluster(cmd, clusterCfg)
}

// ExportLoadMutationConfig loads the configuration the way create and update do.
func ExportLoadMutationConfig(cmd *cobra.Command) (*v1alpha1.Cluster, error) {
	manager := setupMutationCmdFlags(cmd)

	ctx, err := loadClusterConfiguration(manager, timer.New())
	if err != nil {
		return nil, err
	}

	return ctx.ClusterCfg, nil
}

// ExportNewDiscoverer exports newDiscoverer for testing.
func ExportNewDiscoverer(deps ListDeps) *clusterdiscovery.Discoverer {
	return newDiscoverer(deps)
}

// ExportSetK9sExecutor makes `cluster connect` call execute in place of k9s and returns a restore
// function.
func ExportSetK9sExecutor(execute func()) func() {
	previous := newK9sClient
	newK9sClient = func() *k9s.Client { return k9s.NewClientWithExecutor(execute) }

	return func() { newK9sClient = previous }
}

// ExportDropSkippedVersions exports dropSkippedVersions for testing.
func ExportDropSkippedVersions(
	ctx context.Context,
	writer io.Writer,
	upgrader clusterupdate.Upgrader,
	diff *clusterupdate.UpdateResult,
) {
	dropSkippedVersions(ctx, writer, upgrader, diff)
}

// ExportCreateProvisionerKeepingFloatingIP exports createProvisionerKeepingFloatingIP.
func ExportCreateProvisionerKeepingFloatingIP(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	clusterName string,
) (clusterprovisioner.Provisioner, func(), error) {
	return createProvisionerKeepingFloatingIP(cmd, ctx, clusterName)
}

// ExportCheckClusterIsNew exposes checkClusterIsNew for testing.
func ExportCheckClusterIsNew(
	ctx context.Context,
	regCtx *localregistry.Context,
	clusterName string,
) error {
	return checkClusterIsNew(ctx, regCtx, clusterName)
}

// ExportBuildComponentDetector exports buildComponentDetector for testing.
func ExportBuildComponentDetector(
	cmd *cobra.Command,
	ctx *localregistry.Context,
) *detector.ComponentDetector {
	return buildComponentDetector(cmd, ctx)
}

// ExportReportStoppedCreate exports reportStoppedCreate for testing.
//
//nolint:gochecknoglobals // export_test.go pattern requires global variables to expose internal functions
var ExportReportStoppedCreate = reportStoppedCreate

// ExportReportDrift exports reportDrift for testing.
func ExportReportDrift(
	cmd *cobra.Command,
	diff *clusterupdate.UpdateResult,
	exitCode bool,
) error {
	return reportDrift(cmd, diff, diffOptions{exitCode: exitCode, format: getOutputFormat(cmd)})
}

// ExportReportDryRun exports reportDryRun for testing.
func ExportReportDryRun(cmd *cobra.Command, diff *clusterupdate.UpdateResult) error {
	return reportDryRun(cmd, diff)
}

// ExportPrepareDockerHost exports prepareDockerHost for testing.
func ExportPrepareDockerHost(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	localDeps localregistry.Dependencies,
) error {
	return prepareDockerHost(cmd, ctx, localDeps)
}
