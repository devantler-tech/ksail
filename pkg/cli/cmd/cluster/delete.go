package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/annotations"
	"github.com/devantler-tech/ksail/v7/pkg/cli/flags"
	"github.com/devantler-tech/ksail/v7/pkg/cli/lifecycle"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/mirrorregistry"
	"github.com/devantler-tech/ksail/v7/pkg/cli/ui/confirm"
	dockerclient "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	clusterdetector "github.com/devantler-tech/ksail/v7/pkg/svc/detector/cluster"
	clusterprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/devantler-tech/ksail/v7/pkg/timer"
	"github.com/docker/docker/api/types/container"
	"github.com/spf13/cobra"
)

// deleteFlags holds all the flags for the delete command. The shared
// cluster-targeting flags (--name/--provider/--kubeconfig) are embedded via
// lifecycle.ClusterTargetFlags so delete registers them identically to the rest
// of the cluster group.
type deleteFlags struct {
	lifecycle.ClusterTargetFlags

	storage         bool
	force           bool
	orphanNamespace string
}

var errOrphanGrantFlags = errors.New(
	"grant recovery requires --name and --provider Kubernetes and cannot be combined with --delete-storage",
)

// NewDeleteCmd creates and returns the delete command.
// Delete uses --name and --provider flags to determine the cluster to delete.
func NewDeleteCmd() *cobra.Command {
	flags := &deleteFlags{}

	cmd := &cobra.Command{
		Use:           "delete",
		Short:         "Destroy a cluster",
		Long:          lifecycle.WithClusterTargetingHelp("Destroy a cluster."),
		SilenceUsage:  true,
		SilenceErrors: true,
		Annotations: map[string]string{
			annotations.AnnotationPermission: permissionWrite,
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runDeleteAction(cmd, flags)
		},
	}

	registerDeleteFlags(cmd, flags)

	return cmd
}

// registerDeleteFlags registers all flags for the delete command.
func registerDeleteFlags(cmd *cobra.Command, flags *deleteFlags) {
	lifecycle.RegisterClusterTargetFlags(
		cmd, &flags.ClusterTargetFlags,
		"Name of the cluster to delete",
		"Path to kubeconfig file for context cleanup",
	)
	cmd.Flags().BoolVar(&flags.storage, "delete-storage", false,
		"Delete storage volumes when cleaning up (registry volumes for Docker, block storage for Hetzner)")
	cmd.Flags().BoolVarP(&flags.force, "force", "f", false,
		"Skip confirmation prompt and delete immediately")
	cmd.Flags().StringVar(&flags.orphanNamespace, "recover-api-grant", "",
		"Revoke the Hetzner API grant for this exact missing nested namespace")
	_ = cmd.Flags().SetAnnotation(
		forceFlagName, annotations.AnnotationConfirmFlag,
		[]string{annotations.AnnotationValueTrue},
	)
}

// deleteUnmanagedGuardFunc is the unmanaged-cluster guard the delete command applies before it
// touches the target. It defaults to the real cross-provider guard; tests override it (via
// ExportSetDeleteUnmanagedGuard) so the refusal path can be exercised without a live provider.
//
//nolint:gochecknoglobals // dependency injection for tests
var deleteUnmanagedGuardFunc = unmanagedClusterGuard

// listDockerClustersFunc lists the clusters that exist in Docker, and says whether it could look at
// all of them.
//
//nolint:gochecknoglobals // Injectable for tests, which have no Docker.
var listDockerClustersFunc = discoverDockerClusters

// runDeleteAction executes the cluster deletion with registry cleanup.
func runDeleteAction(
	cmd *cobra.Command,
	flags *deleteFlags,
) error {
	// Wrap output with StageSeparatingWriter for automatic stage separation
	stageWriter := notify.NewStageSeparatingWriter(cmd.OutOrStdout())
	cmd.SetOut(stageWriter)

	tmr := timer.New()
	tmr.Start()

	// Strict: delete is destructive, so an unreadable config aborts before anything is removed.
	resolved, err := lifecycle.ResolveClusterInfoStrict(
		cmd, flags.Name, flags.Provider, flags.Kubeconfig,
	)
	if err != nil {
		return fmt.Errorf("failed to resolve cluster info: %w", err)
	}

	if cmd.Flags().Changed("recover-api-grant") {
		return recoverOrphanGrant(cmd, flags, resolved)
	}

	err = lifecycle.ValidateStandaloneAWSTarget(resolved)
	if err != nil {
		return fmt.Errorf("validate standalone AWS target: %w", err)
	}

	if resolved.Provider == v1alpha1.ProviderAWS {
		return runEKSDeleteAction(cmd, flags, tmr, resolved)
	}

	if resolved.Provider == v1alpha1.ProviderKubernetes {
		recovered, err := recoverNestedDelete(cmd, flags, resolved)
		if err != nil || recovered {
			return err
		}
	}

	return runResolvedDeleteAction(cmd, flags, tmr, resolved)
}

func runEKSDeleteAction(
	cmd *cobra.Command,
	flags *deleteFlags,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
) error {
	// The preview only needs the target name. Confirm before locking, then verify ownership
	// and delete while holding the lock.
	if !confirm.ShouldSkipPrompt(flags.force) {
		err := promptForDeletion(cmd, resolved, nil, false)
		if err != nil {
			return err
		}
	}

	err := state.WithEKSLifecycleLock(cmd.Context(), resolved.ClusterName, func() error {
		return runResolvedDeleteAction(cmd, flags, tmr, resolved)
	})
	if err != nil {
		return fmt.Errorf("EKS delete operation: %w", err)
	}

	return nil
}

func recoverOrphanGrant(
	cmd *cobra.Command,
	flags *deleteFlags,
	resolved *lifecycle.ResolvedClusterInfo,
) error {
	if resolved.Provider != v1alpha1.ProviderKubernetes || !cmd.Flags().Changed("provider") ||
		flags.Name == "" || flags.storage {
		return errOrphanGrantFlags
	}

	if !confirm.ShouldSkipPrompt(flags.force) {
		_, _ = fmt.Fprintf(
			cmd.OutOrStdout(),
			"Revoke the API grant for missing namespace %q?\n",
			flags.orphanNamespace,
		)
		if !confirm.PromptForConfirmation(cmd.OutOrStdout()) {
			return confirm.ErrDeletionCancelled
		}
	}

	opts := resolved.KubernetesOpts
	if !resolved.ConfigSource {
		opts.ContextEnvVar = "KSAIL_HOST_CONTEXT"
		opts.KubeconfigEnvVar = "KSAIL_HOST_KUBECONFIG"
	}

	err := lifecycle.RecoverKubernetesOrphanGrant(
		cmd.Context(),
		resolved.ClusterName,
		flags.orphanNamespace,
		opts,
	)
	if err != nil {
		return fmt.Errorf("recover nested API grant: %w", err)
	}

	_, _ = fmt.Fprintf(
		cmd.OutOrStdout(),
		"Verified API grant absent for namespace %q.\n",
		flags.orphanNamespace,
	)

	return nil
}

// runResolvedDeleteAction guards and deletes a resolved target, with AWS callers holding its lock.
func runResolvedDeleteAction(
	cmd *cobra.Command,
	flags *deleteFlags,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
) error {
	// Refuse to destroy a cluster ksail did not provision. When the resolved context is an unmanaged
	// cluster (a managed cloud cluster, a kubeadm cluster, a colleague's cluster) the guard rejects
	// here — before any provisioner is created or the cluster is touched — so ksail never accidentally
	// deletes a cluster it does not own. Read-only operations still work. (ksail#5885, epic #5654.)
	err := deleteUnmanagedGuardFunc(cmd.Context(), resolved)
	if err != nil {
		return deleteWithoutNodes(cmd, flags, tmr, resolved, err)
	}

	// Detect the cluster distribution while kubeconfig is still available.
	detectedInfo, isKindCluster, clusterInfo := detectDeleteClusterInfo(cmd, resolved)

	provisioner, err := createDeleteProvisioner(
		cmd.Context(), clusterInfo, minimalProvisionerOptions(resolved, flags.storage),
	)
	if err != nil {
		return fmt.Errorf("failed to create provisioner: %w", err)
	}

	// Pre-discover registries before deletion for Docker provider, so the prompt can list them
	preDiscovered := discoverDockerRegistries(cmd, resolved, clusterInfo)

	err = confirmAndReverifyDeleteTarget(cmd, flags, resolved, preDiscovered, isKindCluster)
	if err != nil {
		return err
	}

	// Detach them only once the delete is confirmed: a declined delete must leave the cluster
	// untouched, or the next delete cannot find its registries on the network (#8353).
	beforeDelete := func() { disconnectRegistriesBeforeDelete(cmd, clusterInfo, preDiscovered) }
	if resolved.Provider != v1alpha1.ProviderDocker ||
		clusterInfo.Distribution != v1alpha1.DistributionKWOK {
		beforeDelete()
		beforeDelete = nil
	}

	// KWOK may report no cluster in the current user's state even when its Docker containers
	// still exist. Leave the registries attached until the provisioner confirms it can see the cluster.
	err = executeDelete(cmd, tmr, provisioner, resolved, beforeDelete)
	if err != nil {
		if !errors.Is(err, clustererr.ErrClusterNotFound) ||
			resolved.Provider == v1alpha1.ProviderKubernetes {
			return err
		}

		removeLeftoverState(cmd, resolved)

		return removeLeftoverRegistries(cmd, tmr, resolved, flags.storage, preDiscovered)
	}

	performPostDeletionCleanup(
		cmd,
		tmr,
		resolved,
		flags,
		preDiscovered,
		isKindCluster,
		detectedInfo,
		clusterInfo.Distribution,
	)

	return nil
}

func recoverNestedDelete(
	cmd *cobra.Command,
	flags *deleteFlags,
	resolved *lifecycle.ResolvedClusterInfo,
) (bool, error) {
	var confirmation func() error
	if !confirm.ShouldSkipPrompt(flags.force) {
		confirmation = func() error {
			_, _ = fmt.Fprintf(
				cmd.OutOrStdout(),
				"Remove local kubeconfig entries and saved state for deleted cluster %q?\n",
				resolved.ClusterName,
			)
			if !confirm.PromptForConfirmation(cmd.OutOrStdout()) {
				return confirm.ErrDeletionCancelled
			}

			return nil
		}
	}

	recovered, err := lifecycle.RecoverKubernetesDelete(cmd.Context(), resolved, confirmation)
	if err != nil {
		return false, fmt.Errorf("recover local files after nested cluster deletion: %w", err)
	}

	if recovered {
		notify.Infof(
			cmd.OutOrStdout(),
			"removed local files for deleted cluster '%s'",
			resolved.ClusterName,
		)
	}

	return recovered, nil
}

// removeLeftoverRegistries removes the registries of a cluster that does not exist. A create that
// failed after its registry stage leaves them behind, and without this the user could only remove
// them with Docker (#8360). It returns ErrClusterNotFound when it removes nothing.
//
// It takes only containers KSail labelled for this exact cluster, and nothing at all when a cluster
// with that name turns up or Docker cannot tell: then the registries may still be in use.
func removeLeftoverRegistries(
	cmd *cobra.Command,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
	deleteStorage bool,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
) error {
	leftovers := registriesLabelledFor(resolved, preDiscovered)
	if len(leftovers) == 0 {
		return clustererr.ErrClusterNotFound
	}

	if keepIfClusterMayExist(cmd, resolved.ClusterName, leftovers) {
		return clustererr.ErrClusterNotFound
	}

	notify.Infof(
		cmd.OutOrStdout(),
		"cluster '%s' does not exist, but its registries do",
		resolved.ClusterName,
	)

	err := mirrorregistry.CleanupPreDiscoveredRegistries(
		cmd, tmr, leftovers, deleteStorage, getCleanupDeps(),
	)
	if err != nil {
		return fmt.Errorf("remove the registries of '%s': %w", resolved.ClusterName, err)
	}

	return nil
}

// keepIfClusterMayExist reports whether the registries must stay, and tells the user so. They must
// when a cluster with that name exists, or when KSail cannot list every kind of cluster in Docker.
func keepIfClusterMayExist(
	cmd *cobra.Command,
	clusterName string,
	registries []dockerclient.RegistryInfo,
) bool {
	existing, complete := listDockerClustersFunc(cmd.Context())
	if _, exists := existing[clusterName]; !exists && complete {
		return false
	}

	notify.Warningf(
		cmd.OutOrStdout(),
		"kept registries that a cluster named '%s' may still use: %s",
		clusterName,
		strings.Join(mirrorregistry.Names(registries), ", "),
	)

	return true
}

// withoutRegistriesInUse drops the registries that were found only by their label when a cluster with
// the same name is left after the delete: a Kind and a K3s cluster can share a name.
func withoutRegistriesInUse(
	cmd *cobra.Command,
	clusterName string,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
) *mirrorregistry.DiscoveredRegistries {
	if preDiscovered == nil {
		return nil
	}

	var onNetwork, byLabel []dockerclient.RegistryInfo

	for _, reg := range preDiscovered.Registries {
		if reg.FoundByLabel {
			byLabel = append(byLabel, reg)
		} else {
			onNetwork = append(onNetwork, reg)
		}
	}

	if len(byLabel) == 0 || !keepIfClusterMayExist(cmd, clusterName, byLabel) {
		return preDiscovered
	}

	return &mirrorregistry.DiscoveredRegistries{Registries: onNetwork}
}

// registriesLabelledFor returns the discovered registries that KSail labelled for the cluster.
func registriesLabelledFor(
	resolved *lifecycle.ResolvedClusterInfo,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
) []dockerclient.RegistryInfo {
	if resolved.Provider != v1alpha1.ProviderDocker || preDiscovered == nil {
		return nil
	}

	labelled := make([]dockerclient.RegistryInfo, 0, len(preDiscovered.Registries))

	for _, reg := range preDiscovered.Registries {
		if reg.IsKSailOwned && reg.ClusterName == resolved.ClusterName {
			labelled = append(labelled, reg)
		}
	}

	return labelled
}

// confirmAndReverifyDeleteTarget confirms non-AWS targets and rechecks the captured AWS identity.
// AWS confirmation has already completed before the caller acquired the lifecycle lock.
func confirmAndReverifyDeleteTarget(
	cmd *cobra.Command,
	flags *deleteFlags,
	resolved *lifecycle.ResolvedClusterInfo,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	isKindCluster bool,
) error {
	// Show confirmation prompt unless force flag is set or non-TTY.
	if resolved.Provider != v1alpha1.ProviderAWS && !confirm.ShouldSkipPrompt(flags.force) {
		err := promptForDeletion(cmd, resolved, preDiscovered, isKindCluster)
		if err != nil {
			return err
		}
	}

	err := lifecycle.VerifyAWSOwnershipBeforeMutation(
		cmd.Context(),
		resolved.AWSOwnershipVerifier,
	)
	if err != nil {
		return fmt.Errorf("reverify EKS ownership after delete confirmation: %w", err)
	}

	return nil
}

func minimalProvisionerOptions(
	resolved *lifecycle.ResolvedClusterInfo,
	deleteStorage bool,
) lifecycle.MinimalProvisionerOptions {
	return lifecycle.MinimalProvisionerOptions{
		OmniOpts:             resolved.OmniOpts,
		KubernetesOpts:       resolved.KubernetesOpts,
		AWSOpts:              resolved.AWSOpts,
		AWSRegion:            resolved.AWSRegion,
		AWSResolution:        resolved.AWSResolution,
		AWSOwnershipVerifier: resolved.AWSOwnershipVerifier,
		DeleteStorage:        deleteStorage,
		RecordNestedDelete:   resolved.Provider == v1alpha1.ProviderKubernetes,
	}
}

// detectClusterDistribution detects the distribution and other cluster info.
// This detection must happen before the cluster is deleted to ensure the kubeconfig
// entry is still available for reading cluster information.
// Returns nil if detection fails or the provider is not Docker.
func detectClusterDistribution(
	ctx context.Context,
	resolved *lifecycle.ResolvedClusterInfo,
) *clusterdetector.Info {
	if resolved.Provider != v1alpha1.ProviderDocker {
		return nil
	}

	name := strings.TrimSpace(resolved.ClusterName)

	// Each distribution uses a different kubeconfig context naming convention.
	// ContextPrefixes is the single source of these conventions and also covers
	// Talos ("admin@") and the nested-on-Kubernetes K3s ("k3k-") alias, so
	// delete now detects clusters those prefixes name (release-note tagged).
	for _, prefix := range clusterdetector.ContextPrefixes() {
		contextName := ""

		if name != "" {
			contextName = prefix + name
		}

		info, err := clusterdetector.DetectInfo(ctx, resolved.KubeconfigPath, contextName)
		if err == nil && info != nil {
			return info
		}
	}

	return nil
}

// detectDeleteClusterInfo detects the distribution, Kind-cluster status, and builds
// the clusterdetector.Info needed for provisioner creation during cluster deletion.
func detectDeleteClusterInfo(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
) (*clusterdetector.Info, bool, *clusterdetector.Info) {
	detectedInfo := detectClusterDistribution(cmd.Context(), resolved)
	isKindCluster := detectedInfo != nil &&
		detectedInfo.Distribution == v1alpha1.DistributionVanilla

	var nodes []string

	// Fallback: detect Kind cluster from container naming patterns if kubeconfig detection failed
	if !isKindCluster && resolved.Provider == v1alpha1.ProviderDocker {
		nodes = discoverDockerNodes(cmd, resolved.ClusterName)
		isKindCluster = isKindClusterFromNodes(nodes, resolved.ClusterName)
	}

	clusterInfo := &clusterdetector.Info{
		ClusterName:    resolved.ClusterName,
		Provider:       resolved.Provider,
		KubeconfigPath: resolved.KubeconfigPath,
	}
	if detectedInfo != nil {
		clusterInfo.Distribution = detectedInfo.Distribution
	}

	// Carry the container-name fallback into the distribution. Without this the fallback is
	// computed and then thrown away, so a Kind cluster whose kubeconfig detection failed resolves
	// its registry network as Talos — the cluster name — instead of "kind". Discovery then finds
	// nothing, the resulting ErrNoRegistriesFound is swallowed as "nothing to do", and the
	// registries are left running while delete reports success (#6286).
	//
	// K3s needs the same: its network is "k3d-" plus the cluster name, and both the registries and
	// the network KSail made for it are looked up by that name (#9136).
	if clusterInfo.Distribution == "" {
		switch {
		case isKindCluster:
			clusterInfo.Distribution = v1alpha1.DistributionVanilla
		case isK3dClusterFromNodes(nodes, resolved.ClusterName):
			clusterInfo.Distribution = v1alpha1.DistributionK3s
		}
	}

	return detectedInfo, isKindCluster, clusterInfo
}

// discoverDockerRegistries finds the cluster's registries before deletion on the Docker provider.
// It only reads: the confirmation prompt lists what it finds, and nothing changes until the
// delete is confirmed.
func discoverDockerRegistries(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
	clusterInfo *clusterdetector.Info,
) *mirrorregistry.DiscoveredRegistries {
	if resolved.Provider != v1alpha1.ProviderDocker {
		return nil
	}

	return discoverRegistriesBeforeDelete(cmd, clusterInfo)
}

// performPostDeletionCleanup handles all post-deletion cleanup tasks.
func performPostDeletionCleanup(
	cmd *cobra.Command,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
	flags *deleteFlags,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	isKindCluster bool,
	detectedInfo *clusterdetector.Info,
	distribution v1alpha1.Distribution,
) {
	// Cleanup registries after cluster deletion (only for Docker provider)
	if resolved.Provider == v1alpha1.ProviderDocker {
		cleanupRegistriesAfterDelete(cmd, tmr, resolved, flags.storage, preDiscovered, distribution)
		cleanupNetworkAfterDelete(cmd, resolved, distribution)
	}

	// Cleanup OIDC kubeconfig entries (user + context) if they exist.
	// Derive the display name using the same ExtractClusterNameFromContext logic
	// as the create path (configureOIDCKubeconfig) to ensure consistent naming.
	oidcDisplayName := resolved.ClusterName

	if detectedInfo != nil && detectedInfo.Context != "" {
		if name := lifecycle.ExtractClusterNameFromContext(
			detectedInfo.Context,
			detectedInfo.Distribution,
		); name != "" {
			oidcDisplayName = name
		}
	}

	// This is a best-effort cleanup — errors are logged as warnings.
	cleanupErr := k8s.CleanupOIDCKubeconfigEntries(
		resolved.KubeconfigPath,
		oidcDisplayName,
		cmd.OutOrStdout(),
	)
	if cleanupErr != nil {
		notify.WriteMessage(notify.Message{
			Type:    notify.WarningType,
			Content: "failed to clean up OIDC kubeconfig entries: %v",
			Args:    []any{cleanupErr},
			Writer:  cmd.OutOrStderr(),
		})
	}

	// Cleanup cloud-provider-kind if this was the last kind cluster
	// Only run for Vanilla (Kind) distribution on Docker provider
	if isKindCluster {
		cleanupCloudProviderKindIfLastCluster(cmd, tmr)
	}
}

// promptForDeletion shows the deletion preview and prompts for confirmation.
func promptForDeletion(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	isKindCluster bool,
) error {
	preview := buildDeletionPreview(cmd, resolved, preDiscovered, isKindCluster)
	confirm.ShowDeletionPreview(cmd.OutOrStdout(), preview)

	if !confirm.PromptForConfirmation(cmd.OutOrStdout()) {
		return confirm.ErrDeletionCancelled
	}

	return nil
}

// createDeleteProvisioner creates the appropriate provisioner for cluster deletion.
// It first checks for test overrides, then falls back to creating a minimal provisioner.
func createDeleteProvisioner(
	ctx context.Context,
	clusterInfo *clusterdetector.Info,
	options lifecycle.MinimalProvisionerOptions,
) (clusterprovisioner.Provisioner, error) {
	// Check for test factory override
	clusterProvisionerFactoryMu.RLock()

	factoryOverride := clusterProvisionerFactoryOverride

	clusterProvisionerFactoryMu.RUnlock()

	if factoryOverride != nil {
		provisioner, _, err := factoryOverride.Create(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("factory override failed: %w", err)
		}

		return provisioner, nil
	}

	provisioner, err := lifecycle.CreateMinimalProvisionerForProvider(
		ctx, clusterInfo, options,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create provisioner for provider: %w", err)
	}

	return provisioner, nil
}

// discoverRegistriesBeforeDelete discovers registries connected to the cluster network.
// This must be called BEFORE cluster deletion for Docker-based clusters.
func discoverRegistriesBeforeDelete(
	cmd *cobra.Command,
	clusterInfo *clusterdetector.Info,
) *mirrorregistry.DiscoveredRegistries {
	cleanupDeps := getCleanupDeps()

	// Use the detected distribution for correct network name resolution
	// Kind uses fixed "kind" network, Talos uses cluster name as network name
	distribution := clusterInfo.Distribution
	if distribution == "" {
		// Fallback to Talos if distribution is unknown (uses cluster name as network)
		distribution = v1alpha1.DistributionTalos
	}

	return mirrorregistry.DiscoverRegistriesByNetwork(
		cmd,
		distribution,
		clusterInfo.ClusterName,
		otherClusterNames(cmd.Context(), clusterInfo.ClusterName),
		cleanupDeps,
	)
}

// otherClusterNames lists the clusters that currently exist besides this one.
//
// Registry names cannot say which cluster owns them — "foo-bar-ghcr.io" fits both "foo" and
// "foo-bar" — and on a shared network the wrong answer deletes a live cluster's mirrors. Asking
// the discoverer which clusters actually exist replaces that guess with a fact.
//
// Deliberately NOT inferred from registry names: a cluster "foo" with a mirror host called
// "bar-local-registry" produces a container named "foo-bar-local-registry", which no naming rule
// can distinguish from a cluster "foo-bar". Mirror hosts are user-configurable, so only node
// containers are trustworthy evidence that a cluster is real.
//
// Best-effort by design. An incomplete discovery yields a shorter list, which can only widen the
// prefix match back toward the pre-existing behaviour — never past it.
func otherClusterNames(ctx context.Context, clusterName string) []string {
	managed, _ := discoverManagedClusters(ctx)

	others := make([]string, 0, len(managed))

	for name := range managed {
		if name != clusterName {
			others = append(others, name)
		}
	}

	return others
}

// disconnectRegistriesBeforeDelete disconnects registries from the cluster network.
// This is required for distributions like Talos and VCluster because they destroy
// the network during deletion, and the deletion will fail if containers are still
// connected to the network.
func disconnectRegistriesBeforeDelete(
	cmd *cobra.Command,
	clusterInfo *clusterdetector.Info,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
) {
	if preDiscovered == nil || len(preDiscovered.Registries) == 0 {
		return
	}

	cleanupDeps := getCleanupDeps()

	// Resolve the distribution-specific network name
	distribution := clusterInfo.Distribution
	if distribution == "" {
		distribution = v1alpha1.DistributionTalos
	}

	networkName := mirrorregistry.GetNetworkNameForDistribution(
		distribution,
		clusterInfo.ClusterName,
	)

	// Detach only THIS cluster's registries — the set already discovered and narrowed for it.
	//
	// Detaching everything on the network is unsafe because a network name does not identify one
	// cluster. Kind's "kind" is shared by every Kind cluster outright, and the generated names
	// collide across distributions too: cluster names may contain hyphens, so a K3d cluster "foo"
	// and a Talos cluster "k3d-foo" both resolve to "k3d-foo" (likewise "kwok-" prefixed names).
	// Detaching a bystander's registries would break a live cluster.
	//
	// This runs only after the delete is confirmed. It used to run before the prompt, so a
	// declined delete already detached the registries, and the next delete, which finds them by
	// network, missed them and left them running (#8353).
	//
	// Errors are ignored: a registry may already be gone or never have been connected.
	_ = mirrorregistry.DisconnectRegistriesByInfo(
		cmd,
		networkName,
		preDiscovered.Registries,
		cleanupDeps,
	)
}

// buildDeletionPreview builds a preview of resources that will be deleted.
func buildDeletionPreview(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	isKindCluster bool,
) *confirm.DeletionPreview {
	preview := &confirm.DeletionPreview{
		ClusterName: resolved.ClusterName,
		Provider:    resolved.Provider,
	}

	switch resolved.Provider {
	case v1alpha1.ProviderDocker:
		buildDockerDeletionPreview(cmd, resolved, preview, preDiscovered, isKindCluster)
	case v1alpha1.ProviderHetzner:
		// For Hetzner, resources follow predictable naming patterns
		// Note: We can't list actual servers without API access, but we know infrastructure resources
		preview.PlacementGroup = resolved.ClusterName + "-placement"
		preview.Firewall = resolved.ClusterName + "-firewall"
		preview.Network = resolved.ClusterName + "-network"
		// Servers are labeled but we don't have API access here to list them
		// Add a placeholder to indicate servers will be deleted
		serverPlaceholder := "(all servers labeled with cluster: " + resolved.ClusterName + ")"
		preview.Servers = []string{serverPlaceholder}
	case v1alpha1.ProviderOmni:
		// For Omni, the cluster resource will be destroyed which deallocates all machines
		machinePlaceholder := "(all machines allocated to cluster: " + resolved.ClusterName + ")"
		preview.Servers = []string{machinePlaceholder}
	case v1alpha1.ProviderAWS:
		// For AWS/EKS, deletion is delegated to eksctl which tears down the
		// CloudFormation stacks owning the control plane and managed nodegroups.
		eksPlaceholder := "(EKS cluster and managed nodegroups for: " + resolved.ClusterName + ")"
		preview.Servers = []string{eksPlaceholder}
	case v1alpha1.ProviderGCP:
		// For GCP/GKE, deletion goes through the GKE API which tears down the
		// managed control plane and its node pools.
		gkePlaceholder := "(GKE cluster and node pools for: " + resolved.ClusterName + ")"
		preview.Servers = []string{gkePlaceholder}
	case v1alpha1.ProviderAzure:
		// For Azure/AKS, deletion goes through the AKS API which tears down the
		// managed control plane and its agent pools.
		aksPlaceholder := "(AKS cluster and agent pools for: " + resolved.ClusterName + ")"
		preview.Servers = []string{aksPlaceholder}
	case v1alpha1.ProviderKubernetes:
		// For Kubernetes provider, nested cluster resources (DinD pod, Gateway,
		// namespace) will be removed from the host cluster.
		k8sPlaceholder := "(nested cluster namespace and resources for: " + resolved.ClusterName + ")"
		preview.Servers = []string{k8sPlaceholder}
	}

	return preview
}

// buildDockerDeletionPreview fills the preview with the Docker-provider resources: discovered
// registries, cluster node containers, and — when the last Kind cluster is being deleted — the
// shared cloud-provider-kind containers that go with it.
func buildDockerDeletionPreview(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
	preview *confirm.DeletionPreview,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	isKindCluster bool,
) {
	if preDiscovered != nil {
		for _, reg := range preDiscovered.Registries {
			preview.Registries = append(preview.Registries, reg.Name)
		}
	}

	preview.Nodes = discoverDockerNodes(cmd, resolved.ClusterName)

	if isKindCluster && countKindClusters(cmd) == 1 {
		preview.SharedContainers = listCloudProviderKindContainerNames(cmd)
	}
}

// executeDelete performs the cluster deletion operation.
func executeDelete(
	cmd *cobra.Command,
	tmr timer.Timer,
	provisioner clusterprovisioner.Provisioner,
	resolved *lifecycle.ResolvedClusterInfo,
	beforeDelete func(),
) error {
	if tmr != nil {
		tmr.NewStage()
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Content: "Delete cluster...",
		Emoji:   "🗑️",
		Writer:  cmd.OutOrStdout(),
	})

	notify.WriteMessage(notify.Message{
		Type: notify.ActivityType,
		Content: fmt.Sprintf(
			"deleting cluster '%s' on %s",
			resolved.ClusterName,
			resolved.Provider,
		),
		Writer: cmd.OutOrStdout(),
	})

	// Check if cluster exists
	exists, err := provisioner.Exists(cmd.Context(), resolved.ClusterName)
	if err != nil {
		return fmt.Errorf("check cluster existence: %w", err)
	}

	if !exists {
		return clustererr.ErrClusterNotFound
	}

	if beforeDelete != nil {
		beforeDelete()
	}

	// Delete the cluster
	err = provisioner.Delete(cmd.Context(), resolved.ClusterName)
	if err != nil {
		return fmt.Errorf("cluster deletion failed: %w", err)
	}

	// Clean up persisted state (spec + TTL) for the deleted cluster.
	// Best-effort: log a warning on failure rather than blocking success.
	// The Kubernetes provisioner completes its receipt before deleting its local state.
	if resolved.Provider != v1alpha1.ProviderKubernetes {
		stateErr := deleteResolvedClusterState(resolved)
		if stateErr != nil {
			notify.Warningf(cmd.OutOrStdout(), "failed to clean up cluster state: %v", stateErr)
		}
	}

	outputTimer := flags.MaybeTimer(cmd, tmr)

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "cluster deleted",
		Timer:   outputTimer,
		Writer:  cmd.OutOrStdout(),
	})

	return nil
}

func deleteResolvedClusterState(resolved *lifecycle.ResolvedClusterInfo) error {
	if resolved.Provider == v1alpha1.ProviderAWS {
		if strings.TrimSpace(resolved.AWSRegion) == "" {
			return fmt.Errorf("delete exact-region EKS state: %w", state.ErrInvalidRegion)
		}

		err := state.DeleteEKSRegionState(resolved.ClusterName, resolved.AWSRegion)
		if err != nil {
			return fmt.Errorf("delete exact-region EKS state: %w", err)
		}

		return nil
	}

	err := state.DeleteClusterState(resolved.ClusterName)
	if err != nil {
		return fmt.Errorf("delete cluster state: %w", err)
	}

	return nil
}

// cleanupRegistriesAfterDelete cleans up registries after cluster deletion.
func cleanupRegistriesAfterDelete(
	cmd *cobra.Command,
	tmr timer.Timer,
	resolved *lifecycle.ResolvedClusterInfo,
	deleteStorage bool,
	preDiscovered *mirrorregistry.DiscoveredRegistries,
	distribution v1alpha1.Distribution,
) {
	cleanupDeps := getCleanupDeps()
	preDiscovered = withoutRegistriesInUse(cmd, resolved.ClusterName, preDiscovered)

	var err error
	if preDiscovered != nil && len(preDiscovered.Registries) > 0 {
		// Use pre-discovered registries
		err = mirrorregistry.CleanupPreDiscoveredRegistries(
			cmd,
			tmr,
			preDiscovered.Registries,
			deleteStorage,
			cleanupDeps,
		)
	} else {
		// Discover and clean up by network, using the DETECTED distribution. Hardcoding Talos
		// resolved the network as the cluster name for every distribution, so a Kind cluster's
		// registries — which live on "kind" — were never found (#6286). Talos remains the fallback
		// only when the distribution is genuinely unknown.
		if distribution == "" {
			distribution = v1alpha1.DistributionTalos
		}

		err = mirrorregistry.CleanupRegistriesByNetwork(
			cmd,
			tmr,
			distribution,
			resolved.ClusterName,
			deleteStorage,
			otherClusterNames(cmd.Context(), resolved.ClusterName),
			cleanupDeps,
		)
	}

	if err != nil && !errors.Is(err, mirrorregistry.ErrNoRegistriesFound) {
		notify.WriteMessage(notify.Message{
			Type:    notify.ErrorType,
			Content: fmt.Sprintf("failed to cleanup registries: %v", err),
			Writer:  cmd.OutOrStdout(),
		})
	}
}

// cleanupNetworkAfterDelete removes the Docker network KSail created for a K3s cluster. The cluster
// itself is gone by now, so a failure here is shown and does not fail the delete.
func cleanupNetworkAfterDelete(
	cmd *cobra.Command,
	resolved *lifecycle.ResolvedClusterInfo,
	distribution v1alpha1.Distribution,
) {
	if distribution != v1alpha1.DistributionK3s {
		return
	}

	err := mirrorregistry.CleanupK3dNetwork(cmd, resolved.ClusterName, getCleanupDeps())
	if err != nil {
		notify.WriteMessage(notify.Message{
			Type:    notify.ErrorType,
			Content: fmt.Sprintf("failed to clean up the cluster network: %v", err),
			Writer:  cmd.OutOrStdout(),
		})
	}
}

// discoverDockerNodes discovers cluster node containers for Docker provider.
// Kind uses: {cluster}-control-plane, {cluster}-worker, etc.
// K3d uses: k3d-{cluster}-server-0, k3d-{cluster}-agent-0, etc.
// Talos uses: {cluster}-control-plane-*, {cluster}-controlplane-*, {cluster}-worker-*.
func discoverDockerNodes(cmd *cobra.Command, clusterName string) []string {
	var nodes []string

	_ = forEachContainerName(cmd, func(containerName string) bool {
		if IsClusterContainer(containerName, clusterName) {
			nodes = append(nodes, containerName)
		}

		return false // continue processing all containers
	})

	return nodes
}

// IsClusterContainer checks if a container name belongs to the given cluster.
// Exported for testing.
func IsClusterContainer(containerName, clusterName string) bool {
	// Kind pattern: {cluster}-control-plane, {cluster}-worker, {cluster}-worker{N}
	// Check for exact prefixes with valid suffixes to avoid partial cluster name matches
	if matchesKindPattern(containerName, clusterName) {
		return true
	}

	// K3d pattern: k3d-{cluster}-server-*, k3d-{cluster}-agent-*
	if strings.HasPrefix(containerName, "k3d-"+clusterName+"-server-") ||
		strings.HasPrefix(containerName, "k3d-"+clusterName+"-agent-") {
		return true
	}

	// Talos pattern: {cluster}-control-plane-* from create, {cluster}-controlplane-* from scaling,
	// {cluster}-worker-*
	if strings.HasPrefix(containerName, clusterName+"-control-plane-") ||
		strings.HasPrefix(containerName, clusterName+"-controlplane-") ||
		strings.HasPrefix(containerName, clusterName+"-worker-") {
		return true
	}

	// VCluster pattern: vcluster.cp.{cluster}
	if containerName == "vcluster.cp."+clusterName {
		return true
	}

	return false
}

// isKindClusterFromNodes determines if a cluster is a Kind cluster by checking
// if any of its nodes match Kind's container naming convention.
// This is used as a fallback when kubeconfig-based detection fails.
func isKindClusterFromNodes(nodes []string, clusterName string) bool {
	for _, node := range nodes {
		if matchesKindPattern(node, clusterName) {
			return true
		}
	}

	return false
}

// isK3dClusterFromNodes determines if a cluster is a K3d cluster by checking if any of its nodes
// is named k3d-{cluster}-server-{N} or k3d-{cluster}-agent-{N}. The suffix must be a number, so
// that a node of the cluster "dev-server-1" is not taken for one of "dev".
func isK3dClusterFromNodes(nodes []string, clusterName string) bool {
	for _, node := range nodes {
		for _, role := range []string{"server", "agent"} {
			index, found := strings.CutPrefix(node, "k3d-"+clusterName+"-"+role+"-")
			if found && isNumericString(index) {
				return true
			}
		}
	}

	return false
}

// matchesKindPattern checks if container matches Kind's naming convention.
// Kind uses: {cluster}-control-plane, {cluster}-worker, {cluster}-worker{N}.
func matchesKindPattern(containerName, clusterName string) bool {
	// Check control-plane (exact suffix)
	if containerName == clusterName+"-control-plane" {
		return true
	}

	// Check worker nodes: {cluster}-worker or {cluster}-worker{N}
	workerPrefix := clusterName + "-worker"
	if containerName == workerPrefix {
		return true
	}

	// Check for numbered workers: {cluster}-worker2, {cluster}-worker3, etc.
	if strings.HasPrefix(containerName, workerPrefix) {
		suffix := containerName[len(workerPrefix):]
		// Suffix must be a number for valid worker nodes
		if suffix != "" && isNumericString(suffix) {
			return true
		}
	}

	return false
}

// isNumericString checks if a non-empty string contains only digits.
func isNumericString(s string) bool {
	if len(s) == 0 {
		return false
	}

	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}

	return true
}

// isCloudProviderKindContainer checks if a container name belongs to cloud-provider-kind.
func isCloudProviderKindContainer(name string) bool {
	return name == "ksail-cloud-provider-kind" || strings.HasPrefix(name, "cpk-")
}

// hasRemainingKindClusters checks if there are any Kind clusters remaining in Docker.
func hasRemainingKindClusters(cmd *cobra.Command) bool {
	return countKindClusters(cmd) > 0
}

// hasCloudProviderKindContainers checks if there are any cloud-provider-kind containers.
// This includes both the main ksail-cloud-provider-kind controller and cpk-* service containers.
func hasCloudProviderKindContainers(cmd *cobra.Command) bool {
	return len(listCloudProviderKindContainerNames(cmd)) > 0
}

// listCloudProviderKindContainerNames returns the names of all cloud-provider-kind containers.
// This includes both the main ksail-cloud-provider-kind controller and cpk-* service containers.
func listCloudProviderKindContainerNames(cmd *cobra.Command) []string {
	var names []string

	_ = forEachContainerName(cmd, func(containerName string) bool {
		if isCloudProviderKindContainer(containerName) {
			names = append(names, containerName)
		}

		return false // continue processing all containers
	})

	return names
}

// countKindClusters counts the number of Kind clusters currently running.
// This is determined by counting containers with the -control-plane suffix.
func countKindClusters(cmd *cobra.Command) int {
	var count int

	_ = forEachContainerName(cmd, func(containerName string) bool {
		if strings.HasSuffix(containerName, "-control-plane") {
			count++
		}

		return false // continue processing all containers
	})

	return count
}

// cleanupCloudProviderKindIfLastCluster uninstalls cloud-provider-kind if no kind clusters remain.
// Cloud-provider-kind creates containers that can be shared across multiple kind clusters,
// so we only uninstall when the last kind cluster is deleted.
func cleanupCloudProviderKindIfLastCluster(
	cmd *cobra.Command,
	tmr timer.Timer,
) {
	// Check if there are any remaining Kind clusters by looking for Kind containers
	if hasRemainingKindClusters(cmd) {
		return
	}

	// Check if there are any cloud-provider-kind containers to clean up
	if !hasCloudProviderKindContainers(cmd) {
		return
	}

	// No kind clusters remain - proceed with cloud-provider-kind cleanup
	if tmr != nil {
		tmr.NewStage()
	}

	notify.WriteMessage(notify.Message{
		Type:    notify.TitleType,
		Content: "Cleanup cloud-provider-kind...",
		Emoji:   "🧹",
		Writer:  cmd.OutOrStdout(),
	})

	notify.WriteMessage(notify.Message{
		Type:    notify.ActivityType,
		Content: "uninstalling cloud-provider-kind (no kind clusters remain)",
		Writer:  cmd.OutOrStdout(),
	})

	// We need to uninstall from one of the recently deleted clusters
	// Since all clusters are gone, we can't actually uninstall via Helm
	// Instead, we need to clean up any remaining cloud-provider-kind containers
	cleanupErr := cleanupCloudProviderKindContainers(cmd)
	if cleanupErr != nil {
		notify.WriteMessage(notify.Message{
			Type: notify.WarningType,
			Content: fmt.Sprintf(
				"failed to cleanup cloud-provider-kind containers: %v",
				cleanupErr,
			),
			Writer: cmd.OutOrStdout(),
		})

		return
	}

	outputTimer := flags.MaybeTimer(cmd, tmr)

	notify.WriteMessage(notify.Message{
		Type:    notify.SuccessType,
		Content: "cloud-provider-kind cleaned up",
		Timer:   outputTimer,
		Writer:  cmd.OutOrStdout(),
	})
}

// cleanupCloudProviderKindContainers removes any cloud-provider-kind related containers.
// This includes:
// - The main ksail-cloud-provider-kind controller container
// - Any cpk-* containers created by cloud-provider-kind for LoadBalancer services.
func cleanupCloudProviderKindContainers(cmd *cobra.Command) error {
	return forEachContainer(
		cmd,
		func(dockerClient dockerclient.Client, ctr container.Summary, name string) error {
			if !isCloudProviderKindContainer(name) {
				return nil
			}

			err := dockerClient.ContainerRemove(
				cmd.Context(),
				ctr.ID,
				container.RemoveOptions{Force: true},
			)
			if err != nil {
				return fmt.Errorf("failed to remove container %s: %w", name, err)
			}

			return nil
		},
	)
}

// getLocalRegistryDeps returns the local registry dependencies, respecting any test overrides.
func getLocalRegistryDeps() localregistry.Dependencies {
	dockerClientInvokerMu.RLock()

	invoker := dockerClientInvoker

	dockerClientInvokerMu.RUnlock()

	opts := []localregistry.Option{
		localregistry.WithDockerInvoker(invoker),
	}

	localRegistryServiceFactoryMu.RLock()

	factory := localRegistryServiceFactory

	localRegistryServiceFactoryMu.RUnlock()

	if factory != nil {
		opts = append(opts, localregistry.WithServiceFactory(factory))
	}

	return localregistry.NewDependencies(opts...)
}

// getCleanupDeps returns the cleanup dependencies for mirror registry operations.
func getCleanupDeps() mirrorregistry.CleanupDependencies {
	dockerClientInvokerMu.RLock()

	invoker := dockerClientInvoker

	dockerClientInvokerMu.RUnlock()

	return mirrorregistry.CleanupDependencies{
		DockerInvoker:     invoker,
		LocalRegistryDeps: getLocalRegistryDeps(),
	}
}

// errNoClusterInfo is a sentinel error returned when no information is available
// from any source (provider API or Kubernetes API).
var errNoClusterInfo = errors.New("no cluster info available")

// errUnsupportedProvider is a sentinel error for unrecognized provider values.
var errUnsupportedProvider = errors.New("unsupported provider")

// errProviderNotConfigured is returned when provider credentials are missing.
var errProviderNotConfigured = errors.New("provider not configured")

// errContextNotFound is returned when a kubeconfig context cannot be found.
var errContextNotFound = errors.New("context not found in kubeconfig")
