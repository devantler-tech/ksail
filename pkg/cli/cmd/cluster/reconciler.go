package cluster

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/kubeconfig"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer"
	fluxinstaller "github.com/devantler-tech/ksail/v7/pkg/svc/installer/flux"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/state"
	"github.com/spf13/cobra"
)

// defaultReconcileTimeout is the default timeout for component reconciliation operations.
const defaultReconcileTimeout = 5 * time.Minute

// Diff field names both the component reconciler and the update orchestrator dispatch on.
const (
	fieldClusterCNI           = "cluster.cni"
	fieldClusterMetricsServer = "cluster.metricsServer"
	fieldGitOpsWorkloadSync   = "cluster.workload.sync"
)

var errCalicoInstallerFactoryUnavailable = errors.New("calico installer factory is unavailable")

var errCiliumInstallerFactoryUnavailable = errors.New("cilium installer factory is unavailable")

// errMetricsServerDisableUnsupported is returned when attempting to disable metrics-server in-place.
var errMetricsServerDisableUnsupported = errors.New(
	"disabling metrics-server in-place is not yet supported; use 'ksail cluster delete && ksail cluster create'",
)

// errEKSLoadBalancerControllerOwnershipRequired reports that desired removal
// cannot converge while a live release lacks exact-region KSail ownership.
var errEKSLoadBalancerControllerOwnershipRequired = errors.New(
	"AWS load balancer controller ownership is unresolved; preserve the live release",
)

var errEKSLoadBalancerControllerMutationSkipped = errors.New(
	"AWS load balancer controller update was skipped; desired state remains unresolved",
)

// componentReconciler applies component-level changes detected by the DiffEngine.
// It maps field names from the diff to installer Install/Uninstall operations.
type componentReconciler struct {
	cmd         *cobra.Command
	clusterCfg  *v1alpha1.Cluster
	clusterName string
	eksRegion   string
	factories   *setup.InstallerFactories
	// autoscalerReconciled tracks whether the cluster autoscaler has already been
	// reconciled during this update pass. Multiple diff fields share the
	// "cluster.autoscaler.node." prefix and map to a single Helm operation;
	// this flag deduplicates the install/upgrade/uninstall call.
	// autoscalerErr preserves the error from the first attempt so that
	// subsequent calls surface the same failure instead of silently succeeding.
	autoscalerReconciled bool
	autoscalerErr        error
	// certManagerInstalled coalesces a cluster.certManager change and
	// cert-manager chart-values drift into one Helm install/upgrade per pass;
	// certManagerErr replays the first attempt's failure for the other field.
	certManagerInstalled bool
	certManagerErr       error
	// policyEngineInstalled coalesces a cluster.policyEngine change and
	// policy-engine chart-values drift into one Helm install/upgrade per pass;
	// policyEngineErr replays the first attempt's failure for the other field.
	policyEngineInstalled bool
	policyEngineErr       error
	// metricsServerInstalled coalesces a cluster.metricsServer change and
	// metrics-server chart-values drift into one Helm install/upgrade per pass;
	// metricsServerErr replays the first attempt's failure for the other field.
	metricsServerInstalled bool
	metricsServerErr       error
	// csiInstalled coalesces a cluster.csi change and Hetzner CSI chart-values
	// drift into one Helm install/upgrade per pass; csiErr replays the first
	// attempt's failure for the other field.
	csiInstalled bool
	csiErr       error
	// hcloudCCMInstalled coalesces a cluster.loadBalancer change on Talos ×
	// Hetzner and Hetzner cloud controller chart-values drift into one Helm
	// install/upgrade per pass; hcloudCCMErr replays the first attempt's
	// failure for the other field.
	hcloudCCMInstalled bool
	hcloudCCMErr       error
	// argoCDInstalled coalesces a cluster.gitOpsEngine change to ArgoCD and
	// Argo CD chart-values drift into one Helm install/upgrade per pass;
	// argoCDErr replays the first attempt's failure for the other field.
	argoCDInstalled bool
	argoCDErr       error
	// addLocalRegistry creates the local registry beside the running cluster.
	addLocalRegistry func() error
	// localRegistryFailed keeps the GitOps engine from being set up without its registry.
	localRegistryFailed bool
	// loadBalancerReconciled coalesces the generic load-balancer field and the
	// EKS-specific controller opt-in when both change in one update pass.
	loadBalancerReconciled bool
	loadBalancerErr        error
	// fluxReasserted coalesces every Flux field that shares reassertFluxInstance
	// as its repair — currently distributionVersion and verify — when more than
	// one of them drifts in a single update pass. They map to one FluxInstance
	// upsert, so without this a two-field drift resolves the registry host and
	// runs SetupInstance twice for one cluster state.
	// fluxReassertErr preserves the error from the first attempt so that
	// subsequent calls surface the same failure instead of silently succeeding.
	fluxReasserted  bool
	fluxReassertErr error
	// eksLoadBalancerOwnershipUpdated is set only after this update pass actually
	// installs/upgrades or uninstalls the EKS controller. If untouched, final state
	// persistence preserves the prior exact-region ownership marker.
	eksLoadBalancerOwnershipUpdated bool
	eksLoadBalancerManaged          bool
	eksLoadBalancerReleaseIdentity  string
}

// newComponentReconciler creates a reconciler for applying component changes.
func newComponentReconciler(
	cmd *cobra.Command,
	clusterCfg *v1alpha1.Cluster,
	clusterName string,
	eksRegion ...string,
) *componentReconciler {
	region := ""
	if len(eksRegion) > 0 {
		region = strings.TrimSpace(eksRegion[0])
	}

	// Component writes must use the same resolved target as cluster inspection.
	// Keep the caller's declarative configuration unchanged.
	targetCfg := clusterCfg.DeepCopy()
	targetCfg.Spec.Cluster.Connection.Context = kubeContextFor(clusterCfg, clusterName)

	return &componentReconciler{
		cmd:         cmd,
		clusterCfg:  targetCfg,
		clusterName: clusterName,
		eksRegion:   region,
		factories:   getInstallerFactories(),
	}
}

// reconcileComponents applies in-place component changes from the diff.
// It processes each component change and records results in the provided UpdateResult.
// Returns the number of successfully applied changes and any error from the last failure.
func (r *componentReconciler) reconcileComponents(
	ctx context.Context,
	diff *clusterupdate.UpdateResult,
	result *clusterupdate.UpdateResult,
) error {
	var lastErr error

	for _, change := range diff.InPlaceChanges {
		handler, ok := r.handlerForField(change.Field)
		if !ok {
			continue // Not a component field — handled by provisioner
		}

		err := handler(ctx, change)
		if err != nil {
			result.FailedChanges = append(result.FailedChanges, clusterupdate.Change{
				Field:    change.Field,
				OldValue: change.OldValue,
				NewValue: change.NewValue,
				Category: clusterupdate.ChangeCategoryInPlace,
				Reason:   fmt.Sprintf("failed to reconcile: %v", err),
			})

			lastErr = err

			continue
		}

		result.AppliedChanges = append(result.AppliedChanges, clusterupdate.Change{
			Field:    change.Field,
			OldValue: change.OldValue,
			NewValue: change.NewValue,
			Category: clusterupdate.ChangeCategoryInPlace,
			Reason:   "component reconciled successfully",
		})
	}

	return lastErr
}

// handlerForField returns the reconciliation handler for a given diff field name.
// Returns false if the field is not a component field (e.g., node counts, registry settings).
func (r *componentReconciler) handlerForField(
	field string,
) (func(context.Context, clusterupdate.Change) error, bool) {
	handlers := map[string]func(context.Context, clusterupdate.Change) error{
		fieldClusterCNI:                             r.reconcileCNI,
		"cluster.csi":                               r.reconcileCSI,
		fieldClusterMetricsServer:                   r.reconcileMetricsServer,
		"cluster.loadBalancer":                      r.reconcileLoadBalancer,
		"cluster.certManager":                       r.reconcileCertManager,
		"cluster.policyEngine":                      r.reconcilePolicyEngine,
		"cluster.gitOpsEngine":                      r.reconcileGitOpsEngine,
		fieldGitOpsWorkloadSync:                     r.reconcileWorkloadSync,
		"cluster.workload.tag":                      r.reconcileWorkloadTag,
		"cluster.workload.flux.distributionVersion": r.reconcileFluxVersion,
	}
	handlers[specdiff.EKSLoadBalancerControllerField] = r.reconcileLoadBalancer
	handlers[specdiff.RegistryCredentialField] = r.reconcileRegistryCredentials
	handlers[specdiff.LocalRegistryField] = r.reconcileLocalRegistry
	handlers[specdiff.FluxVerifyField] = r.reconcileFluxVerify
	handlers[specdiff.CertManagerValuesField] = r.reconcileCertManagerValues
	handlers[specdiff.CalicoPrerequisitesField] = r.reconcileCalicoPrerequisites
	handlers[specdiff.PolicyEngineValuesField] = r.reconcilePolicyEngineValues
	handlers[specdiff.MetricsServerValuesField] = r.reconcileMetricsServerValues
	handlers[specdiff.CiliumValuesField] = r.reconcileCiliumValues
	handlers[specdiff.CSIValuesField] = r.reconcileCSIValues
	handlers[specdiff.HcloudCCMValuesField] = r.reconcileHcloudCCMValues
	handlers[specdiff.ArgoCDValuesField] = r.reconcileArgoCDValues
	handlers[specdiff.MetalLBValuesField] = r.reconcileLoadBalancerValues
	handlers[specdiff.AWSLoadBalancerControllerValuesField] = r.reconcileLoadBalancerValues

	if handler, ok := handlers[field]; ok {
		return handler, true
	}

	// Prefix-based matching for fields with dynamic suffixes.
	// All cluster.autoscaler.node.* fields (enabled, maxNodesTotal, expander,
	// scaleDownUnneededTime, capacityBuffers, pools[...]) map to a single Helm
	// install/upgrade.
	if strings.HasPrefix(field, "cluster.autoscaler.node.") {
		return r.reconcileClusterAutoscaler, true
	}

	return nil, false
}

func isComponentReconcileField(field string) bool {
	switch field {
	case fieldClusterCNI,
		"cluster.csi",
		fieldClusterMetricsServer,
		"cluster.loadBalancer",
		"cluster.certManager",
		"cluster.policyEngine",
		"cluster.gitOpsEngine",
		fieldGitOpsWorkloadSync,
		"cluster.workload.tag",
		"cluster.workload.flux.distributionVersion",
		specdiff.EKSLoadBalancerControllerField,
		specdiff.RegistryCredentialField,
		specdiff.LocalRegistryField,
		specdiff.FluxVerifyField,
		specdiff.CertManagerValuesField,
		specdiff.CalicoPrerequisitesField,
		specdiff.PolicyEngineValuesField,
		specdiff.MetricsServerValuesField,
		specdiff.CiliumValuesField,
		specdiff.CSIValuesField,
		specdiff.HcloudCCMValuesField,
		specdiff.ArgoCDValuesField,
		specdiff.MetalLBValuesField,
		specdiff.AWSLoadBalancerControllerValuesField:
		return true
	default:
		return strings.HasPrefix(field, "cluster.autoscaler.node.")
	}
}

// reconcileCNI switches the CNI by installing the new CNI.
// The old CNI is not uninstalled — the new CNI replaces it via Helm upgrade.
func (r *componentReconciler) reconcileCNI(_ context.Context, _ clusterupdate.Change) error {
	_, err := setup.InstallCNI(r.cmd, r.clusterCfg, nil)
	if err != nil {
		return fmt.Errorf("failed to install CNI: %w", err)
	}

	return nil
}

// reconcileCalicoPrerequisites runs the same scoped installer used to detect
// prerequisite drift, preserving its ownership checks and migration inventory.
func (r *componentReconciler) reconcileCalicoPrerequisites(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if r.clusterCfg.Spec.Cluster.CNI != v1alpha1.CNICalico ||
		r.clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionKWOK {
		return nil
	}

	if r.factories.Calico == nil {
		return errCalicoInstallerFactoryUnavailable
	}

	inst, err := r.factories.Calico(r.clusterCfg)
	if err != nil {
		return fmt.Errorf("create Calico prerequisite installer: %w", err)
	}

	err = inst.Install(ctx)
	if err != nil {
		return fmt.Errorf("migrate Calico prerequisites: %w", err)
	}

	return nil
}

// reconcileCiliumValues upgrades Cilium to the chart values this KSail version
// renders when the installed release carries other values (ksail#7722). It runs
// the installer the drift probe compared with, so it applies exactly the values
// that were reported and keeps that installer's ownership check.
func (r *componentReconciler) reconcileCiliumValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !ksailInstallsCilium(r.clusterCfg) {
		return nil
	}

	if r.factories.Cilium == nil {
		return errCiliumInstallerFactoryUnavailable
	}

	inst, err := r.factories.Cilium(r.clusterCfg)
	if err != nil {
		return fmt.Errorf("create Cilium installer: %w", err)
	}

	err = inst.Install(ctx)
	if err != nil {
		return fmt.Errorf("upgrade Cilium: %w", err)
	}

	return nil
}

// reconcileCSI installs or uninstalls the CSI driver.
func (r *componentReconciler) reconcileCSI(ctx context.Context, change clusterupdate.Change) error {
	if r.factories.CSI == nil {
		return setup.ErrCSIInstallerFactoryNil
	}

	newValue := v1alpha1.CSI(change.NewValue)
	oldValue := v1alpha1.CSI(change.OldValue)

	// If new value disables CSI, uninstall the old one (only if it was installed)
	if newValue == v1alpha1.CSIDisabled {
		if oldValue == v1alpha1.CSIDisabled || oldValue == "" {
			return nil
		}

		return r.uninstallWithFactory(ctx, r.factories.CSI)
	}

	return r.installCSIOnce(ctx)
}

// reconcileCSIValues upgrades the Hetzner CSI driver to the chart values this
// KSail version renders when the installed release carries other values
// (ksail#7747). It re-checks that KSail installs the driver, so a stale drift
// change never installs a storage driver the configuration does not want.
func (r *componentReconciler) reconcileCSIValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !ksailInstallsHetznerCSI(r.clusterCfg) {
		return nil
	}

	if r.factories.CSI == nil {
		return setup.ErrCSIInstallerFactoryNil
	}

	return r.installCSIOnce(ctx)
}

// installCSIOnce runs the CSI Helm install/upgrade at most once per update
// pass, replaying the first outcome for every later field that maps to it.
func (r *componentReconciler) installCSIOnce(ctx context.Context) error {
	if r.csiInstalled {
		return r.csiErr
	}

	r.csiInstalled = true

	err := setup.InstallCSISilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.csiErr = fmt.Errorf("failed to install CSI: %w", err)
	}

	return r.csiErr
}

// reconcileMetricsServer installs or uninstalls the metrics server.
func (r *componentReconciler) reconcileMetricsServer(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	newValue := v1alpha1.MetricsServer(change.NewValue)

	if newValue == v1alpha1.MetricsServerDisabled {
		return errMetricsServerDisableUnsupported
	}

	return r.installMetricsServerOnce(ctx)
}

// reconcileMetricsServerValues upgrades metrics-server to the chart values this
// KSail version renders when the installed release carries other values
// (ksail#7703).
func (r *componentReconciler) reconcileMetricsServerValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	return r.installMetricsServerOnce(ctx)
}

// installMetricsServerOnce runs the metrics-server Helm install/upgrade at most
// once per update pass, replaying the first outcome for every later field that
// maps to it. It re-checks that KSail installs metrics-server, so neither field
// installs a component the configuration does not want.
func (r *componentReconciler) installMetricsServerOnce(ctx context.Context) error {
	if !setup.NeedsMetricsServerInstall(r.clusterCfg) {
		return nil
	}

	if r.metricsServerInstalled {
		return r.metricsServerErr
	}

	r.metricsServerInstalled = true

	err := setup.InstallMetricsServerSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.metricsServerErr = fmt.Errorf("failed to install metrics-server: %w", err)
	}

	return r.metricsServerErr
}

// reconcileLoadBalancer installs or uninstalls the load balancer.
func (r *componentReconciler) reconcileLoadBalancer(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	// A generic EKS load-balancer change with the controller opt-in disabled is
	// intentionally a no-op. Do not consume the coalescing slot here: when the
	// opt-in also changed, its later dedicated diff must still reach uninstall.
	if r.clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS &&
		change.Field != specdiff.EKSLoadBalancerControllerField &&
		!r.clusterCfg.Spec.Cluster.EKS.ExperimentalAWSLoadBalancerController {
		return nil
	}

	if r.loadBalancerReconciled {
		return r.loadBalancerErr
	}

	r.loadBalancerReconciled = true
	r.loadBalancerErr = r.doReconcileLoadBalancer(ctx)

	return r.loadBalancerErr
}

func (r *componentReconciler) doReconcileLoadBalancer(
	ctx context.Context,
) error {
	if setup.NeedsLoadBalancerInstall(r.clusterCfg) {
		return r.reconcileLoadBalancerInstall(ctx)
	}

	// Talos on Hetzner keeps its cloud controller, which also initialises nodes,
	// when load balancers are switched off: it is upgraded with its service
	// controller off rather than removed (ksail#7678).
	if ksailInstallsHcloudCCM(r.clusterCfg) {
		err := r.installHcloudCCMOnce(ctx)
		if err == nil {
			r.reportRetainedHetznerLoadBalancers()
		}

		return err
	}

	if r.clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionEKS {
		return nil
	}

	return r.reconcileLoadBalancerUninstall(ctx)
}

// reportRetainedHetznerLoadBalancers tells the user, once the cloud controller
// runs without its service controller, that nothing manages Hetzner load
// balancers any more: existing ones keep running and billing, their targets no
// longer follow node changes, and a LoadBalancer Service that still carries the
// controller's cleanup finalizer cannot finish deleting.
func (r *componentReconciler) reportRetainedHetznerLoadBalancers() {
	notify.WriteMessage(notify.Message{
		Type: notify.WarningType,
		Content: "load balancers are disabled: existing Hetzner load balancers are left in place " +
			"and no longer managed; delete them in the Hetzner Console, and remove the " +
			"service.kubernetes.io/load-balancer-cleanup finalizer from any LoadBalancer Service " +
			"you delete or change afterwards",
		Writer: r.cmd.ErrOrStderr(),
	})
}

func (r *componentReconciler) reconcileLoadBalancerInstall(ctx context.Context) error {
	controllerManaged, releaseIdentity, err := r.installLoadBalancer(ctx)
	if r.clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS && controllerManaged {
		r.eksLoadBalancerOwnershipUpdated = true
		r.eksLoadBalancerManaged = true
		r.eksLoadBalancerReleaseIdentity = releaseIdentity
	}

	if err != nil {
		return fmt.Errorf("failed to install load balancer: %w", err)
	}

	if r.clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionEKS {
		return nil
	}

	if !controllerManaged {
		return errEKSLoadBalancerControllerMutationSkipped
	}

	return nil
}

func (r *componentReconciler) reconcileLoadBalancerUninstall(ctx context.Context) error {
	managed, releaseIdentity, err := r.eksLoadBalancerControllerOwnership()
	if err != nil {
		return err
	}

	if !managed {
		// A live Helm release without exact-region KSail ownership state may be
		// manually managed. Preserve it, but report unresolved convergence so the
		// requested removal is not recorded in the applied baseline as success.
		return errEKSLoadBalancerControllerOwnershipRequired
	}

	err = setup.UninstallEKSLoadBalancerControllerSilent(
		ctx,
		r.clusterCfg,
		r.factories,
		releaseIdentity,
	)
	if err != nil && (errors.Is(err, helm.ErrReleaseNotFound) ||
		errors.Is(err, helm.ErrNoReleaseStorage)) {
		r.eksLoadBalancerOwnershipUpdated = true
		r.eksLoadBalancerManaged = false
		r.eksLoadBalancerReleaseIdentity = ""

		return nil
	}

	if err != nil {
		return fmt.Errorf("failed to uninstall load balancer: %w", err)
	}

	r.eksLoadBalancerOwnershipUpdated = true
	r.eksLoadBalancerManaged = false
	r.eksLoadBalancerReleaseIdentity = ""

	return nil
}

func (r *componentReconciler) installLoadBalancer(ctx context.Context) (bool, string, error) {
	if r.clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS {
		managed, releaseIdentity, err := setup.InstallEKSLoadBalancerControllerWithResult(
			ctx,
			r.clusterCfg,
			r.factories,
		)
		if err != nil {
			return managed, releaseIdentity, fmt.Errorf(
				"install EKS load balancer controller: %w",
				err,
			)
		}

		return managed, releaseIdentity, nil
	}

	if ksailInstallsHcloudCCM(r.clusterCfg) {
		return false, "", r.installHcloudCCMOnce(ctx)
	}

	err := setup.InstallLoadBalancerSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		return false, "", fmt.Errorf("install load balancer: %w", err)
	}

	return false, "", nil
}

// reconcileHcloudCCMValues upgrades the Hetzner cloud controller manager to
// the chart values this KSail version renders when the installed release
// carries other values (ksail#7366). It re-checks that KSail installs the
// controller, so a stale drift change never installs one on another cluster.
func (r *componentReconciler) reconcileHcloudCCMValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !ksailInstallsHcloudCCM(r.clusterCfg) {
		return nil
	}

	return r.installHcloudCCMOnce(ctx)
}

// reconcileLoadBalancerValues upgrades MetalLB or the AWS Load Balancer
// Controller to the chart values this KSail version renders when the installed
// release carries other values (ksail#7771). It shares the load-balancer
// reconcile, so a cluster.loadBalancer change in the same pass runs one Helm
// upgrade and EKS ownership is recorded the same way. It re-checks that KSail
// installs the release, so a stale drift change never installs one.
func (r *componentReconciler) reconcileLoadBalancerValues(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	if !ksailInstallsMetalLB(r.clusterCfg) &&
		!ksailInstallsAWSLoadBalancerController(r.clusterCfg) {
		return nil
	}

	return r.reconcileLoadBalancer(ctx, change)
}

// installHcloudCCMOnce runs the Hetzner cloud controller Helm install/upgrade
// at most once per update pass, replaying the first outcome for every later
// field that maps to it.
func (r *componentReconciler) installHcloudCCMOnce(ctx context.Context) error {
	if r.hcloudCCMInstalled {
		return r.hcloudCCMErr
	}

	r.hcloudCCMInstalled = true

	err := setup.InstallLoadBalancerSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.hcloudCCMErr = fmt.Errorf("install load balancer: %w", err)
	}

	return r.hcloudCCMErr
}

func (r *componentReconciler) eksLoadBalancerControllerOwnershipAfterReconcile() (
	bool,
	string,
	error,
) {
	if r.eksLoadBalancerOwnershipUpdated {
		return r.eksLoadBalancerManaged, r.eksLoadBalancerReleaseIdentity, nil
	}

	return r.eksLoadBalancerControllerOwnership()
}

func (r *componentReconciler) eksLoadBalancerControllerOwnership() (bool, string, error) {
	if r.eksRegion == "" {
		return false, "", nil
	}

	snapshot, err := state.LoadEKSComponentState(r.clusterName, r.eksRegion)
	if err != nil {
		if errors.Is(err, state.ErrEKSComponentStateNotFound) {
			return false, "", nil
		}

		return false, "", fmt.Errorf("verify AWS load balancer controller ownership: %w", err)
	}

	return snapshot.AWSLoadBalancerControllerManaged,
		snapshot.AWSLoadBalancerControllerReleaseIdentity,
		nil
}

func (r *componentReconciler) hasEKSLoadBalancerOwnershipUpdate() bool {
	return r != nil && r.eksLoadBalancerOwnershipUpdated
}

// reconcileClusterAutoscaler installs or uninstalls the Cluster Autoscaler.
// Multiple autoscaler diff fields (enabled, maxNodesTotal, pools, …) map to this
// single handler. The autoscalerReconciled guard ensures the Helm operation runs
// at most once per update pass; if it fails, subsequent calls replay the same error
// so the failure is not masked by silent success.
func (r *componentReconciler) reconcileClusterAutoscaler(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if r.autoscalerReconciled {
		return r.autoscalerErr
	}

	r.autoscalerReconciled = true

	r.autoscalerErr = r.doReconcileClusterAutoscaler(ctx)

	return r.autoscalerErr
}

// doReconcileClusterAutoscaler performs the actual install/uninstall logic.
func (r *componentReconciler) doReconcileClusterAutoscaler(ctx context.Context) error {
	if setup.NeedsClusterAutoscalerInstall(r.clusterCfg) {
		err := setup.InstallClusterAutoscalerSilent(ctx, r.clusterCfg, r.factories)
		if err != nil {
			return fmt.Errorf("failed to install cluster-autoscaler: %w", err)
		}

		return nil
	}

	// Autoscaler no longer needed — uninstall only on Talos × Hetzner clusters
	// where it could have been previously installed. Treat "release not found"
	// as a successful no-op so the update is idempotent when the autoscaler was
	// never installed (e.g. cluster created before autoscaler support).
	if r.clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionTalos ||
		r.clusterCfg.Spec.Cluster.Provider != v1alpha1.ProviderHetzner {
		return nil
	}

	if r.factories.ClusterAutoscaler == nil {
		return setup.ErrClusterAutoscalerInstallerFactoryNil
	}

	err := r.uninstallWithFactory(ctx, r.factories.ClusterAutoscaler)
	if err != nil && errors.Is(err, helm.ErrReleaseNotFound) {
		return nil
	}

	return err
}

// reconcileCertManager installs or uninstalls cert-manager.
func (r *componentReconciler) reconcileCertManager(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	if r.factories.CertManager == nil {
		return setup.ErrCertManagerInstallerFactoryNil
	}

	newValue := v1alpha1.CertManager(change.NewValue)
	oldValue := v1alpha1.CertManager(change.OldValue)

	if newValue == v1alpha1.CertManagerDisabled {
		// If already disabled, nothing to uninstall
		if oldValue == v1alpha1.CertManagerDisabled || oldValue == "" {
			return nil
		}

		return r.uninstallWithFactory(ctx, r.factories.CertManager)
	}

	return r.installCertManagerOnce(ctx)
}

// reconcileCertManagerValues upgrades cert-manager to the chart values this
// KSail version renders when the installed release carries other values
// (ksail#7444). Drift is only reported while KSail installs cert-manager, so
// this re-checks that rather than installing a component the configuration
// does not want.
func (r *componentReconciler) reconcileCertManagerValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !setup.GetComponentRequirements(r.clusterCfg).NeedsCertManager {
		return nil
	}

	return r.installCertManagerOnce(ctx)
}

// installCertManagerOnce runs the cert-manager Helm install/upgrade at most
// once per update pass, replaying the first outcome for every later field that
// maps to it.
func (r *componentReconciler) installCertManagerOnce(ctx context.Context) error {
	if r.certManagerInstalled {
		return r.certManagerErr
	}

	r.certManagerInstalled = true

	err := setup.InstallCertManagerSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.certManagerErr = fmt.Errorf("failed to install cert-manager: %w", err)
	}

	return r.certManagerErr
}

// reconcilePolicyEngine installs or uninstalls the policy engine.
func (r *componentReconciler) reconcilePolicyEngine(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	newValue := v1alpha1.PolicyEngine(change.NewValue)
	oldValue := v1alpha1.PolicyEngine(change.OldValue)

	if newValue == v1alpha1.PolicyEngineNone || newValue == "" {
		// If already none/disabled, nothing to uninstall
		if oldValue == v1alpha1.PolicyEngineNone || oldValue == "" {
			return nil
		}

		if r.factories.PolicyEngine == nil {
			return setup.ErrPolicyEngineInstallerFactoryNil
		}

		return r.uninstallWithFactory(ctx, r.factories.PolicyEngine)
	}

	return r.installPolicyEngineOnce(ctx)
}

// reconcilePolicyEngineValues upgrades the configured policy engine to the
// chart values this KSail version renders when the installed release carries
// other values (ksail#7651). Drift is only reported while KSail installs a
// policy engine, so this re-checks that rather than installing a component the
// configuration does not want.
func (r *componentReconciler) reconcilePolicyEngineValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !ksailInstallsPolicyEngine(r.clusterCfg) {
		return nil
	}

	return r.installPolicyEngineOnce(ctx)
}

// installPolicyEngineOnce runs the policy-engine Helm install/upgrade at most
// once per update pass, replaying the first outcome for every later field that
// maps to it.
func (r *componentReconciler) installPolicyEngineOnce(ctx context.Context) error {
	if r.policyEngineInstalled {
		return r.policyEngineErr
	}

	r.policyEngineInstalled = true

	if r.factories.PolicyEngine == nil {
		r.policyEngineErr = setup.ErrPolicyEngineInstallerFactoryNil

		return r.policyEngineErr
	}

	err := setup.InstallPolicyEngineSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.policyEngineErr = fmt.Errorf("failed to install policy engine: %w", err)
	}

	return r.policyEngineErr
}

// reconcileGitOpsEngine installs or uninstalls the GitOps engine.
//
//nolint:exhaustive // Only Flux and ArgoCD are installable; None is handled above
func (r *componentReconciler) reconcileGitOpsEngine(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	newValue := v1alpha1.GitOpsEngine(change.NewValue)
	oldValue := v1alpha1.GitOpsEngine(change.OldValue)

	if newValue.IsNone() {
		// If already none/disabled, nothing to uninstall
		if oldValue.IsNone() {
			return nil
		}

		return r.uninstallGitOpsEngine(ctx, change)
	}

	if r.localRegistryFailed {
		return errLocalRegistryUnavailable
	}

	// Install the new GitOps engine
	switch newValue {
	case v1alpha1.GitOpsEngineFlux:
		err := setup.InstallFluxSilent(ctx, r.clusterCfg, r.factories)
		if err != nil {
			return fmt.Errorf("failed to install Flux: %w", err)
		}
	case v1alpha1.GitOpsEngineArgoCD:
		err := r.installArgoCDOnce(ctx)
		if err != nil {
			return err
		}
	default:
		return nil
	}

	return r.configureGitOpsEngine(ctx)
}

// reconcileWorkloadSync retries workload setup for an already-installed GitOps engine.
func (r *componentReconciler) reconcileWorkloadSync(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	var err error
	if r.localRegistryFailed {
		err = errLocalRegistryUnavailable
	} else {
		err = r.configureGitOpsEngine(ctx)
	}

	// Any later Flux repairs must keep the outcome of this setup. Reasserting
	// the instance after a failed push would create a sync with no artifact.
	if r.clusterCfg.Spec.Cluster.GitOpsEngine == v1alpha1.GitOpsEngineFlux {
		r.fluxReasserted = true
		r.fluxReassertErr = err
	}

	return err
}

// configureGitOpsEngine points an installed engine at the workloads, as cluster creation does.
func (r *componentReconciler) configureGitOpsEngine(ctx context.Context) error {
	kubeconfigPath, err := kubeconfig.GetKubeconfigPathFromConfig(r.clusterCfg)
	if err != nil {
		return fmt.Errorf("failed to get kubeconfig path: %w", err)
	}

	err = setup.ConfigureGitOpsEngine(
		ctx, r.cmd, r.clusterCfg, r.factories, r.clusterName, kubeconfigPath,
	)
	if err != nil {
		return fmt.Errorf("failed to configure the GitOps engine: %w", err)
	}

	return nil
}

// reconcileArgoCDValues upgrades Argo CD to the chart values this KSail
// version renders when the installed release carries other values
// (ksail#7772). It re-checks that KSail installs Argo CD, so a stale drift
// change never installs it on another cluster.
func (r *componentReconciler) reconcileArgoCDValues(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	if !ksailInstallsArgoCD(r.clusterCfg) {
		return nil
	}

	return r.installArgoCDOnce(ctx)
}

// installArgoCDOnce runs the Argo CD Helm install/upgrade at most once per
// update pass, replaying the first outcome for every later field that maps to
// it.
func (r *componentReconciler) installArgoCDOnce(ctx context.Context) error {
	if r.argoCDInstalled {
		return r.argoCDErr
	}

	r.argoCDInstalled = true

	err := setup.InstallArgoCDSilent(ctx, r.clusterCfg, r.factories)
	if err != nil {
		r.argoCDErr = fmt.Errorf("failed to install ArgoCD: %w", err)
	}

	return r.argoCDErr
}

// uninstallGitOpsEngine uninstalls the old GitOps engine.
//
//nolint:exhaustive // Only Flux and ArgoCD can be uninstalled; other values are no-op
func (r *componentReconciler) uninstallGitOpsEngine(
	ctx context.Context,
	change clusterupdate.Change,
) error {
	oldValue := v1alpha1.GitOpsEngine(change.OldValue)

	switch oldValue {
	case v1alpha1.GitOpsEngineFlux:
		helmClient, _, err := r.factories.HelmClientFactory(r.clusterCfg)
		if err != nil {
			return fmt.Errorf("failed to create helm client for Flux uninstall: %w", err)
		}

		fluxInst := r.factories.Flux(
			helmClient,
			defaultReconcileTimeout,
			r.clusterCfg.Spec.Workload.Flux.OperatorVersion,
		)

		err = fluxInst.Uninstall(ctx)
		if err != nil {
			return fmt.Errorf("failed to uninstall Flux: %w", err)
		}

		return nil

	case v1alpha1.GitOpsEngineArgoCD:
		if r.factories.ArgoCD == nil {
			return setup.ErrArgoCDInstallerFactoryNil
		}

		return r.uninstallWithFactory(ctx, r.factories.ArgoCD)

	default:
		return nil
	}
}

// fluxKubeconfigPath resolves the kubeconfig path for the Flux-only reconcile
// handlers. isFlux is false when the cluster runs a different GitOps engine, in
// which case those handlers have nothing to do and the path is empty.
func (r *componentReconciler) fluxKubeconfigPath() (string, bool, error) {
	if r.clusterCfg.Spec.Cluster.GitOpsEngine != v1alpha1.GitOpsEngineFlux {
		return "", false, nil
	}

	kubeconfigPath, err := kubeconfig.GetKubeconfigPathFromConfig(r.clusterCfg)
	if err != nil {
		return "", false, fmt.Errorf("failed to get kubeconfig path: %w", err)
	}

	return kubeconfigPath, true, nil
}

// reassertFluxInstance re-runs SetupInstance, which upserts the FluxInstance and
// re-applies the OCIRepository settings KSail owns. It is the single in-place
// repair for every Flux field whose desired state is expressed in configuration
// but applied to the cluster only by setup, so each such field's handler is a
// thin wrapper naming what it repairs. A no-op on non-Flux clusters.
//
// Runs at most once per update pass. Those wrappers are separate diff fields, so
// a single update that reports both of them drifting would otherwise resolve the
// registry host and upsert the FluxInstance twice for one cluster state. The
// outcome is memoized rather than merely skipped, so a second field sharing this
// repair reports the first attempt's failure instead of silently succeeding.
func (r *componentReconciler) reassertFluxInstance(ctx context.Context) error {
	if r.fluxReasserted {
		return r.fluxReassertErr
	}

	r.fluxReasserted = true
	r.fluxReassertErr = r.applyFluxInstance(ctx)

	return r.fluxReassertErr
}

func (r *componentReconciler) applyFluxInstance(ctx context.Context) error {
	kubeconfigPath, isFlux, err := r.fluxKubeconfigPath()
	if err != nil || !isFlux {
		return err
	}

	registryHost, err := setup.ResolveRegistryHostForCluster(ctx, r.clusterCfg, r.clusterName)
	if err != nil {
		return fmt.Errorf("resolve registry host for flux: %w", err)
	}

	err = fluxinstaller.SetupInstance(
		ctx,
		kubeconfigPath,
		r.clusterCfg,
		r.clusterName,
		registryHost,
	)
	if err != nil {
		return fmt.Errorf("setup flux instance: %w", err)
	}

	return nil
}

// reconcileFluxVersion re-asserts the FluxInstance so a changed
// spec.workload.flux.distributionVersion (or a newly repo-declared FluxInstance)
// takes effect in-place on cluster update. Flux only — ArgoCD has no equivalent
// distribution version.
func (r *componentReconciler) reconcileFluxVersion(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	return r.reassertFluxInstance(ctx)
}

// reconcileFluxVerify re-asserts the OCIRepository's spec.verify block so a
// configured spec.workload.flux.verify reaches a cluster that is already
// bootstrapped. Without this the block is applied only at create time, or
// incidentally when another field's change re-asserts the FluxInstance, so
// enabling verification on a live cluster silently did nothing (platform#2922).
// Flux only — ArgoCD has no equivalent artifact-signature gate.
func (r *componentReconciler) reconcileFluxVerify(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	return r.reassertFluxInstance(ctx)
}

// reconcileRegistryCredentials re-writes the KSail-managed registry Secret so a
// rotated pull credential reaches the cluster. The upsert is idempotent and
// carries no other FluxInstance state, so it is safe to run whenever credential
// drift is detected.
func (r *componentReconciler) reconcileRegistryCredentials(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	kubeconfigPath, isFlux, err := r.fluxKubeconfigPath()
	if err != nil || !isFlux {
		return err
	}

	err = fluxinstaller.EnsureRegistryCredentials(
		ctx, kubeconfigPath, kubeContextFor(r.clusterCfg, r.clusterName), r.clusterCfg,
	)
	if err != nil {
		return fmt.Errorf("refresh registry credentials: %w", err)
	}

	return nil
}

// reconcileWorkloadTag updates the GitOps sync resource (FluxInstance or ArgoCD
// Application) to match the desired workload tag from configuration.
//
//nolint:exhaustive // Only Flux and ArgoCD have sync resources to update
func (r *componentReconciler) reconcileWorkloadTag(
	ctx context.Context,
	_ clusterupdate.Change,
) error {
	gitOpsEngine := r.clusterCfg.Spec.Cluster.GitOpsEngine

	kubeconfigPath, err := kubeconfig.GetKubeconfigPathFromConfig(r.clusterCfg)
	if err != nil {
		return fmt.Errorf("failed to get kubeconfig path: %w", err)
	}

	switch gitOpsEngine {
	case v1alpha1.GitOpsEngineFlux:
		// Resolve registry host for VCluster (others return empty string)
		registryHost, resolveErr := setup.ResolveRegistryHostForCluster(
			ctx, r.clusterCfg, r.clusterName,
		)
		if resolveErr != nil {
			return fmt.Errorf("resolve registry host for flux: %w", resolveErr)
		}

		err = fluxinstaller.SetupInstance(
			ctx, kubeconfigPath, r.clusterCfg, r.clusterName, registryHost,
		)
		if err != nil {
			return fmt.Errorf("setup flux instance: %w", err)
		}

		return nil

	case v1alpha1.GitOpsEngineArgoCD:
		err = setup.EnsureArgoCDResources(
			ctx, kubeconfigPath, r.clusterCfg, r.clusterName,
		)
		if err != nil {
			return fmt.Errorf("ensure argocd resources: %w", err)
		}

		return nil

	default:
		return nil
	}
}

// uninstallWithFactory creates an installer from the factory and calls Uninstall.
func (r *componentReconciler) uninstallWithFactory(
	ctx context.Context,
	factory func(*v1alpha1.Cluster) (installer.Installer, error),
) error {
	inst, err := factory(r.clusterCfg)
	if err != nil {
		return fmt.Errorf("failed to create installer for uninstall: %w", err)
	}

	err = inst.Uninstall(ctx)
	if err != nil {
		return fmt.Errorf("failed to uninstall component: %w", err)
	}

	return nil
}
