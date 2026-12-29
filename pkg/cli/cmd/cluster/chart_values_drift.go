package cluster

import (
	"context"
	"slices"

	v1alpha1 "github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup"
	"github.com/devantler-tech/ksail/v7/pkg/cli/setup/localregistry"
	"github.com/devantler-tech/ksail/v7/pkg/notify"
	specdiff "github.com/devantler-tech/ksail/v7/pkg/svc/diff"
	"github.com/devantler-tech/ksail/v7/pkg/svc/installer"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/spf13/cobra"
)

// chartValuesDriftChecker is implemented by installers that compare the values
// they render with the installed release's values (every helmutil.Base-backed
// installer). Asserting it on the factory's result keeps the check on the exact
// installer the reconciler would run, so detection and application render the
// same values.
type chartValuesDriftChecker interface {
	ValuesDrifted(ctx context.Context) (bool, error)
}

// stoppedWorkloadChecker is implemented by installers that can compare the installed release with
// the workloads that run.
type stoppedWorkloadChecker interface {
	StoppedWorkloads(ctx context.Context) ([]string, error)
}

type installerFactory = func(*v1alpha1.Cluster) (installer.Installer, error)

// chartValuesDriftProbe names one KSail-managed Helm component whose rendered
// chart values `cluster update` compares with the installed release.
type chartValuesDriftProbe struct {
	// component names the release in warnings and in the change reason.
	component string
	// field is the diff key. The component reconciler must route it to the
	// component's install handler and treat it as an in-place component change.
	field string
	// needed reports whether the desired configuration has KSail install the
	// component. Other clusters have no KSail release to compare.
	needed func(*v1alpha1.Cluster) bool
	// factory selects the component's installer factory.
	factory func(*setup.InstallerFactories) installerFactory
	// requireBaseline prevents an unverified prerequisite inventory from being
	// reported as clean when the probe cannot complete.
	requireBaseline bool
}

// autoscalerValuesProbe compares the Cluster Autoscaler's values (ksail#7366).
func autoscalerValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "cluster-autoscaler",
		field:     specdiff.AutoscalerValuesField,
		needed:    setup.NeedsClusterAutoscalerInstall,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.ClusterAutoscaler
		},
	}
}

// certManagerValuesProbe compares cert-manager's values (ksail#7444).
func certManagerValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "cert-manager",
		field:     specdiff.CertManagerValuesField,
		needed: func(clusterCfg *v1alpha1.Cluster) bool {
			return setup.GetComponentRequirements(clusterCfg).NeedsCertManager
		},
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.CertManager
		},
	}
}

// policyEngineValuesProbe compares the configured policy engine's values
// (ksail#7651). The factory builds the Kyverno or Gatekeeper installer the
// configuration selects, so a release of the other engine is never compared.
func policyEngineValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "policy-engine",
		field:     specdiff.PolicyEngineValuesField,
		needed:    ksailInstallsPolicyEngine,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.PolicyEngine
		},
	}
}

// ksailInstallsPolicyEngine reports whether the configuration has KSail
// install a policy engine. An unset engine selects none: the installer factory
// rejects it, so probing it would only warn about a component nobody asked for.
func ksailInstallsPolicyEngine(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.PolicyEngine != "" &&
		setup.GetComponentRequirements(clusterCfg).NeedsPolicyEngine
}

// metricsServerValuesProbe compares metrics-server's values (ksail#7703). It is
// needed only while KSail installs metrics-server: a distribution that ships
// its own never has a KSail release to compare.
func metricsServerValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "metrics-server",
		field:     specdiff.MetricsServerValuesField,
		needed:    setup.NeedsMetricsServerInstall,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.MetricsServer
		},
	}
}

// hetznerCSIValuesProbe compares the Hetzner CSI driver's values (ksail#7747).
// Only Talos on Hetzner installs the driver through Helm; every other cluster
// gets the local-path provisioner, which has no release to compare.
func hetznerCSIValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "hetzner-csi",
		field:     specdiff.CSIValuesField,
		needed:    ksailInstallsHetznerCSI,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.CSI
		},
	}
}

// ksailInstallsHetznerCSI reports whether the configuration has KSail install
// the Hetzner CSI driver.
func ksailInstallsHetznerCSI(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionTalos &&
		clusterCfg.Spec.Cluster.Provider == v1alpha1.ProviderHetzner &&
		setup.GetComponentRequirements(clusterCfg).NeedsCSI
}

// hcloudCCMValuesProbe compares the Hetzner cloud controller manager's values
// (ksail#7366). Talos on Hetzner always installs it to initialize nodes, so
// its values also carry the load-balancer setting, the private network and the
// replica count.
func hcloudCCMValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "hcloud-ccm",
		field:     specdiff.HcloudCCMValuesField,
		needed:    ksailInstallsHcloudCCM,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.HcloudCCM
		},
	}
}

// ksailInstallsHcloudCCM reports whether the configuration has KSail install
// the Hetzner cloud controller manager.
func ksailInstallsHcloudCCM(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionTalos &&
		clusterCfg.Spec.Cluster.Provider == v1alpha1.ProviderHetzner
}

// argoCDValuesProbe compares Argo CD's values (ksail#7772): its SOPS
// decryption sidecar and high-availability settings. The Flux operator chart
// is not probed because KSail renders no values for it; Flux's configuration
// lives on the FluxInstance, which has its own drift checks.
func argoCDValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "argocd",
		field:     specdiff.ArgoCDValuesField,
		needed:    ksailInstallsArgoCD,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.ArgoCD
		},
	}
}

// ksailInstallsArgoCD reports whether the configuration has KSail install
// Argo CD.
func ksailInstallsArgoCD(clusterCfg *v1alpha1.Cluster) bool {
	return setup.GetComponentRequirements(clusterCfg).NeedsArgoCD
}

// metalLBValuesProbe compares MetalLB's values (ksail#7771). Only Talos on
// Docker installs MetalLB, and only while load balancers are Enabled. KSail
// renders no chart values for it today (its address pool is applied as a
// resource after install), so the comparison reports nothing until it does.
func metalLBValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "metallb",
		field:     specdiff.MetalLBValuesField,
		needed:    ksailInstallsMetalLB,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.MetalLB
		},
	}
}

// ksailInstallsMetalLB reports whether the configuration has KSail install
// MetalLB.
func ksailInstallsMetalLB(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionTalos &&
		clusterCfg.Spec.Cluster.Provider == v1alpha1.ProviderDocker &&
		setup.NeedsLoadBalancerInstall(clusterCfg)
}

// awsLoadBalancerControllerValuesProbe compares the AWS Load Balancer
// Controller's values (ksail#7771). EKS installs it only on the experimental
// opt-in with load balancers Enabled. The probe builds the controller exactly
// as the install path does, so both render the same values.
func awsLoadBalancerControllerValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "aws-load-balancer-controller",
		field:     specdiff.AWSLoadBalancerControllerValuesField,
		needed:    ksailInstallsAWSLoadBalancerController,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			if factories.AWSLoadBalancerController == nil {
				return nil
			}

			return func(clusterCfg *v1alpha1.Cluster) (installer.Installer, error) {
				return factories.AWSLoadBalancerController(clusterCfg, false)
			}
		},
	}
}

// ksailInstallsAWSLoadBalancerController reports whether the configuration has
// KSail install the AWS Load Balancer Controller.
func ksailInstallsAWSLoadBalancerController(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionEKS &&
		setup.NeedsLoadBalancerInstall(clusterCfg)
}

// chartValuesDriftProbes lists the components whose rendered chart values are
// compared with their installed release. The remaining component families are
// tracked on ksail#7366.
func chartValuesDriftProbes() []chartValuesDriftProbe {
	return []chartValuesDriftProbe{
		autoscalerValuesProbe(),
		certManagerValuesProbe(),
		policyEngineValuesProbe(),
		metricsServerValuesProbe(),
		calicoPrerequisitesProbe(),
		ciliumValuesProbe(),
		hetznerCSIValuesProbe(),
		hcloudCCMValuesProbe(),
		argoCDValuesProbe(),
		metalLBValuesProbe(),
		awsLoadBalancerControllerValuesProbe(),
	}
}

// ciliumValuesProbe compares Cilium's values (ksail#7722). KWOK installs no
// CNI, so it never has a KSail release to compare.
func ciliumValuesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component: "cilium",
		field:     specdiff.CiliumValuesField,
		needed:    ksailInstallsCilium,
		factory: func(factories *setup.InstallerFactories) installerFactory {
			return factories.Cilium
		},
	}
}

// ksailInstallsCilium reports whether the configuration has KSail install
// Cilium as the cluster's CNI.
func ksailInstallsCilium(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.CNI == v1alpha1.CNICilium &&
		clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionKWOK
}

// isCNIProbeField reports whether a probe compares the installed CNI. A
// cluster.cni change installs the CNI itself, so its probes are not run beside it.
func isCNIProbeField(field string) bool {
	return field == specdiff.CalicoPrerequisitesField || field == specdiff.CiliumValuesField
}

func calicoPrerequisitesProbe() chartValuesDriftProbe {
	return chartValuesDriftProbe{
		component:       "calico",
		field:           specdiff.CalicoPrerequisitesField,
		requireBaseline: true,
		needed:          ksailInstallsCalico,
		factory:         func(factories *setup.InstallerFactories) installerFactory { return factories.Calico },
	}
}

// ksailInstallsCalico reports whether the configuration has KSail install
// Calico as the cluster's CNI. KWOK installs no CNI.
func ksailInstallsCalico(clusterCfg *v1alpha1.Cluster) bool {
	return clusterCfg.Spec.Cluster.CNI == v1alpha1.CNICalico &&
		clusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionKWOK
}

// isChartValuesDriftField reports whether a diff field is one a chart-values
// drift probe produces, so the set of changes applied without recreation is the
// probe list itself and cannot fall behind it.
func isChartValuesDriftField(field string) bool {
	return slices.ContainsFunc(chartValuesDriftProbes(), func(probe chartValuesDriftProbe) bool {
		return probe.field == field
	})
}

// checkChartValuesDrift runs every chart-values drift probe.
//
// This is the only signal a KSail upgrade that changes a component's rendered
// values produces: the structural diff compares cluster specs, so ksail#7145's
// autoscaler CPU limit reached new clusters only, and `cluster update` on an
// existing one reported success while the old values kept running (ksail#7366).
func checkChartValuesDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
) {
	cniChanges := slices.ContainsFunc(diff.InPlaceChanges, func(change clusterupdate.Change) bool {
		return change.Field == specdiff.CNIField
	})

	for _, probe := range chartValuesDriftProbes() {
		if cniChanges && isCNIProbeField(probe.field) {
			continue
		}

		checkComponentValuesDrift(cmd, ctx, diffEngine, diff, probe)
	}
}

// checkComponentValuesDrift compares one component's installed release values
// with the values this KSail version renders, and appends an in-place change
// when they differ. Required prerequisite baselines remain unknown on an
// incomplete probe, so diff and update cannot report a false clean result.
func checkComponentValuesDrift(
	cmd *cobra.Command,
	ctx *localregistry.Context,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
	probe chartValuesDriftProbe,
) {
	if !probe.needed(ctx.ClusterCfg) {
		return
	}

	baselineKnown := false

	defer func() {
		if probe.requireBaseline && !baselineKnown {
			diff.UnknownBaseline = append(diff.UnknownBaseline, clusterupdate.Change{
				Field:    probe.field,
				OldValue: clusterupdate.UnknownBaselineValue,
				NewValue: "verified prerequisites",
				Category: clusterupdate.ChangeCategoryUnknown,
				Reason:   "prerequisite identity and ownership could not be verified; baseline is unknown",
			})
		}
	}()

	factory := probe.factory(getInstallerFactories())
	if factory == nil {
		return
	}

	// Pin the probe to the context the other drift probes resolve. Without it
	// the Helm client falls back to the kubeconfig's current-context, and the
	// check would read (and schedule an upgrade from) whatever cluster that
	// points at.
	probeCfg := *ctx.ClusterCfg
	probeCfg.Spec.Cluster.Connection.Context = resolveKubeContext(ctx)

	inst, err := factory(&probeCfg)
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot build the %s installer for values drift detection: %v", probe.component, err)

		return
	}

	checker, ok := inst.(chartValuesDriftChecker)
	if !ok {
		return
	}

	drifted, err := checker.ValuesDrifted(cmd.Context())
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot compare %s values for drift detection: %v", probe.component, err)

		return
	}

	baselineKnown = true

	diffEngine.CheckChartValues(probe.field, probe.component, drifted, diff)

	// The upgrade for drifted values also brings the workloads back.
	if !drifted {
		checkStoppedWorkloads(cmd, diffEngine, diff, probe, inst)
	}
}

// checkStoppedWorkloads appends an in-place change when the component is installed, but its
// workloads were deleted or scaled to 0 (ksail#9462).
func checkStoppedWorkloads(
	cmd *cobra.Command,
	diffEngine *specdiff.Engine,
	diff *clusterupdate.UpdateResult,
	probe chartValuesDriftProbe,
	inst installer.Installer,
) {
	checker, ok := inst.(stoppedWorkloadChecker)
	if !ok {
		return
	}

	stopped, err := checker.StoppedWorkloads(cmd.Context())
	if err != nil {
		notify.Warningf(cmd.ErrOrStderr(),
			"Cannot check whether %s is running: %v", probe.component, err)

		return
	}

	diffEngine.CheckStoppedWorkloads(probe.field, probe.component, stopped, diff)
}
