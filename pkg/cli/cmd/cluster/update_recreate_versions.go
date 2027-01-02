package cluster

import (
	"cmp"
	"fmt"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
)

// prepareRecreationVersion stages the target version without touching the old cluster.
// Talos renders both resolved versions together before any deletion.
func (o *updateOrchestrator) prepareRecreationVersion(
	upgrader clusterupdate.Upgrader,
	dimension, version string,
) error {
	if o.ctx.ClusterCfg.Spec.Cluster.Distribution == v1alpha1.DistributionTalos {
		if dimension == distributionLabel {
			o.distributionTarget = version
		} else {
			o.recreationKubernetesTarget = version
		}

		return nil
	}

	err := upgrader.PrepareConfigForVersion(dimension, version)
	if err != nil {
		return fmt.Errorf("prepare recreation for %s %s: %w", dimension, version, err)
	}

	o.recordDistributionTarget(dimension, version)

	return nil
}

func (o *updateOrchestrator) prepareTalosRecreationConfig(
	running *clusterupdate.VersionInfo,
) error {
	if o.ctx.ClusterCfg.Spec.Cluster.Distribution != v1alpha1.DistributionTalos {
		return nil
	}

	cfg := o.ctx.ClusterCfg.DeepCopy()
	spec := &cfg.Spec.Cluster
	spec.Talos.Version = cmp.Or(
		o.distributionTarget,
		running.DistributionVersion,
		spec.Talos.Version,
	)
	spec.KubernetesVersion = cmp.Or(
		o.recreationKubernetesTarget, running.KubernetesVersion, spec.KubernetesVersion,
	)

	configs := o.ctx.TalosConfig
	if configs != nil {
		contract, err := talosconfigmanager.ResolveClusterVersionContract(cfg)
		if err != nil {
			return fmt.Errorf("resolve Talos recreation contract: %w", err)
		}

		configs, err = configs.WithVersionContract(contract)
		if err != nil {
			return fmt.Errorf("render Talos recreation contract: %w", err)
		}

		configs, err = configs.WithKubernetesVersion(spec.KubernetesVersion)
		if err != nil {
			return fmt.Errorf("render Kubernetes version for Talos recreation: %w", err)
		}
	}

	o.ctx.ClusterCfg.Spec.Cluster.Talos.Version = spec.Talos.Version
	o.ctx.ClusterCfg.Spec.Cluster.KubernetesVersion = spec.KubernetesVersion
	o.ctx.TalosConfig = configs

	return nil
}
