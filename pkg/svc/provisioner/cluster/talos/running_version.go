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
	"github.com/docker/docker/api/types/container"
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

	running, err := p.runningDockerVersion(ctx, p.resolveClusterName(name))
	if err != nil {
		return err
	}

	if running.tag == "" {
		return fmt.Errorf(
			"%w: set spec.cluster.talos.version to the cluster's release",
			errRunningTalosVersionUnknown,
		)
	}

	contract, err := talosconfigmanager.ParseVersionContract(running.tag)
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
	running, err := p.runningDockerVersion(ctx, clusterName)
	if err != nil {
		return err
	}

	switch {
	case running.image != "":
		p.options.TalosImage = running.image
	case running.tag != "":
		configuredImage := p.options.TalosImage
		p.options.TalosImage = NodeImage(running.tag)

		err := p.ensureTalosImage(ctx)
		if err != nil {
			p.options.TalosImage = configuredImage

			return err
		}
	default:
		p.logf("  ⚠ Using the configured Talos image %q for new nodes\n", p.options.TalosImage)
	}

	return nil
}

type dockerTalosVersion struct {
	tag   string
	image string
}

// runningDockerVersion selects the lowest readable control-plane version. It reads the Talos API
// when none of the images have a version tag. An interrupted upgrade can leave control planes on
// different versions, and a new node must be compatible with the oldest one.
func (p *Provisioner) runningDockerVersion(
	ctx context.Context,
	clusterName string,
) (dockerTalosVersion, error) {
	controlPlanes, err := p.listDockerNodesByRole(ctx, clusterName, RoleControlPlane)
	if err != nil {
		return dockerTalosVersion{}, fmt.Errorf("find the Talos version of the cluster: %w", err)
	}

	var lowest dockerTalosVersion

	for _, node := range controlPlanes {
		version := clusterupdate.ExtractTag(node.Image)

		// Docker reports an ID instead of the name when the image lost its tag.
		_, err := versionresolver.ParseVersion(version)
		if err != nil {
			p.logf(
				"  ⚠ Cannot read the Talos version of %s from its image %q\n",
				containerName(node), node.Image,
			)

			continue
		}

		if lowest.tag == "" || isOlderVersion(version, lowest.tag) {
			lowest = dockerTalosVersion{tag: version, image: node.Image}
		}
	}

	if lowest.tag != "" || len(controlPlanes) == 0 {
		return lowest, nil
	}

	version, err := p.runningDockerAPIVersion(ctx, controlPlanes)
	if err == nil {
		p.logf("  Read the running Talos version %s from the Talos API\n", version)

		return dockerTalosVersion{tag: version}, nil
	}

	if ctx.Err() != nil {
		return dockerTalosVersion{}, fmt.Errorf(
			"read the running version from the Talos API: %w",
			err,
		)
	}

	p.logf("  ⚠ Cannot read the running version from the Talos API: %v\n", err)

	return dockerTalosVersion{}, nil
}

func (p *Provisioner) runningDockerAPIVersion(
	ctx context.Context,
	controlPlanes []container.Summary,
) (string, error) {
	nodes := make([]nodeWithRole, 0, len(controlPlanes))
	for _, node := range controlPlanes {
		address := dockerInventoryAddress(node)
		if address == "" {
			return "", fmt.Errorf(
				"%w: start %s, then try again",
				errDockerInventoryMissingAddress,
				containerName(node),
			)
		}

		nodes = append(nodes, nodeWithRole{IP: address, Role: RoleControlPlane})
	}

	return p.getLowestRunningTalosVersion(ctx, nodes)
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

	running, err := p.runningDockerVersion(ctx, clusterName)
	if err != nil || running.tag == "" {
		return err
	}

	contract, err := talosconfigmanager.ParseVersionContract(running.tag)
	if err != nil {
		return fmt.Errorf("read the Talos version of the cluster: %w", err)
	}

	if contract.MultidocKubernetesConfigSupported() {
		return nil
	}

	return fmt.Errorf(
		"%w: it runs %s. Set spec.cluster.talos.version to %s, then try again",
		errConfigTooNew, running.tag, running.tag,
	)
}
