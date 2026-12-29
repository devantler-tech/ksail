package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
)

var errConfigTooNew = errors.New(
	"the configuration is for Talos 1.14 or later, which the cluster cannot read",
)

var errRunningTalosVersionUnknown = errors.New("cannot read the running Docker Talos version")

// useRunningConfigContract renders unpinned Docker updates for the oldest
// control plane, even when create would choose a newer shipped image.
func (p *Provisioner) useRunningConfigContract(
	ctx context.Context,
	name string,
	spec *v1alpha1.ClusterSpec,
) error {
	if !p.usesRunningConfigContract(spec) {
		return nil
	}

	image, err := p.runningDockerImage(ctx, p.resolveClusterName(name))
	if err != nil {
		return err
	}

	if image == "" {
		return fmt.Errorf(
			"%w: set spec.cluster.talos.version to the cluster's release",
			errRunningTalosVersionUnknown,
		)
	}

	contract, err := talosconfigmanager.ParseVersionContract(clusterupdate.ExtractTag(image))
	if err != nil {
		return fmt.Errorf("resolve the running Docker Talos contract: %w", err)
	}

	configs, err := p.talosConfigs.WithVersionContract(contract)
	if err != nil {
		return fmt.Errorf("render machine config for the running Talos version: %w", err)
	}

	p.talosConfigs = configs

	return nil
}

func (p *Provisioner) usesRunningConfigContract(spec *v1alpha1.ClusterSpec) bool {
	if p.dockerClient == nil || p.talosConfigs == nil || p.hetznerOpts != nil || p.omniOpts != nil {
		return false
	}

	if spec.Provider != "" && spec.Provider != v1alpha1.ProviderDocker {
		return false
	}

	return strings.TrimSpace(spec.Talos.Version) == "" &&
		(p.talosOpts == nil || strings.TrimSpace(p.talosOpts.Version) == "")
}

// useRunningImage makes new nodes run the Talos version of the cluster. The configured version can
// be another one, when update skipped the upgrade to it.
func (p *Provisioner) useRunningImage(ctx context.Context, clusterName string) error {
	image, err := p.runningDockerImage(ctx, clusterName)
	if err != nil {
		return err
	}

	if image != "" {
		p.options.TalosImage = image
	}

	return nil
}

// runningDockerImage returns the image of the control plane with the lowest Talos version, or ""
// when the cluster has none with a readable version. An interrupted upgrade can leave control
// planes on different versions, and a new node must not be newer than any of them.
func (p *Provisioner) runningDockerImage(ctx context.Context, clusterName string) (string, error) {
	controlPlanes, err := p.listDockerNodesByRole(ctx, clusterName, RoleControlPlane)
	if err != nil {
		return "", fmt.Errorf("find the Talos version of the cluster: %w", err)
	}

	lowest := ""

	for _, node := range controlPlanes {
		version := clusterupdate.ExtractTag(node.Image)

		// Docker reports an ID instead of the name when the image lost its tag.
		_, err := versionresolver.ParseVersion(version)
		if err != nil {
			_, _ = fmt.Fprintf(
				p.logWriter,
				"  ⚠ Cannot read the Talos version of %s from its image %q\n",
				containerName(node), node.Image,
			)

			continue
		}

		if lowest == "" || isOlderVersion(version, clusterupdate.ExtractTag(lowest)) {
			lowest = node.Image
		}
	}

	return lowest, nil
}

// prepareConfigForUpdate selects the running contract for unpinned Docker
// clusters and checks whether a pinned contract requires an OS upgrade.
func (p *Provisioner) prepareConfigForUpdate(
	ctx context.Context,
	name string,
	spec *v1alpha1.ClusterSpec,
) error {
	err := p.useRunningConfigContract(ctx, name, spec)
	if err != nil {
		return err
	}

	formatErr := p.checkConfigFormat(ctx, p.resolveClusterName(name))
	if formatErr == nil {
		return nil
	}

	upgradeErr := p.CheckDistributionUpgrade(ctx, p.PinnedDistributionVersion())
	if upgradeErr == nil {
		return nil
	}

	return formatErr
}

// checkConfigFormat stops an update that would send nodes a machine configuration they cannot
// read. Talos 1.14 moved the Kubernetes settings to documents that older versions reject. A
// Docker cluster stays on its version when update skips the upgrade to the pinned one.
func (p *Provisioner) checkConfigFormat(ctx context.Context, clusterName string) error {
	if p.hetznerOpts != nil || p.omniOpts != nil || p.dockerClient == nil ||
		!p.talosConfigs.UsesKubernetesDocuments() {
		return nil
	}

	image, err := p.runningDockerImage(ctx, clusterName)
	if err != nil || image == "" {
		return err
	}

	version := clusterupdate.ExtractTag(image)

	contract, err := talosconfigmanager.ParseVersionContract(version)
	if err != nil {
		return fmt.Errorf("read the Talos version of the cluster: %w", err)
	}

	if contract.MultidocKubernetesConfigSupported() {
		return nil
	}

	return fmt.Errorf(
		"%w: it runs %s. Set spec.cluster.talos.version to %s, then try again",
		errConfigTooNew, version, version,
	)
}
