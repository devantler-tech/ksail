package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/devantler-tech/ksail/v7/pkg/svc/versionresolver"
	"github.com/siderolabs/go-kubernetes/kubernetes/upgrade"
	talosmachineryversion "github.com/siderolabs/talos/pkg/machinery/version"
)

// CheckDistributionUpgrade says why KSail would skip an upgrade to a Talos version: Omni manages
// the versions of its clusters, and on Docker KSail recreates the cluster, which it can only do
// up to a certain Talos version and when the Docker host can run it.
func (p *Provisioner) CheckDistributionUpgrade(ctx context.Context, toVersion string) error {
	if p.omniOpts != nil {
		return fmt.Errorf(
			"talos upgrades are managed externally by Omni: %w", clustererr.ErrUpgradeSkipped,
		)
	}

	if p.hetznerOpts == nil && !canProvisionTalos(toVersion) {
		return fmt.Errorf(
			"this KSail build cannot provision Talos %s yet (the newest it supports is %s); "+
				"update KSail or pin spec.cluster.talos.version to a supported version: %w",
			toVersion, newestTalosVersion(), clustererr.ErrUpgradeSkipped,
		)
	}

	if p.hetznerOpts == nil && p.dockerClient != nil {
		err := CheckDockerHostKernel(ctx, p.dockerClient, NodeImage(toVersion), io.Discard)
		if err != nil {
			return fmt.Errorf("%w: %w", err, clustererr.ErrUpgradeSkipped)
		}
	}

	return nil
}

// CheckKubernetesUpgrade says why KSail would skip a Kubernetes upgrade: Omni manages the
// versions of its clusters.
func (p *Provisioner) CheckKubernetesUpgrade(context.Context, string) error {
	if p.omniOpts != nil {
		return fmt.Errorf(
			"kubernetes upgrades are managed externally by Omni: %w", clustererr.ErrUpgradeSkipped,
		)
	}

	return nil
}

// ErrKubernetesPathUnsupported is returned when Talos cannot upgrade Kubernetes straight to a version.
var ErrKubernetesPathUnsupported = errors.New("unsupported Kubernetes upgrade path")

// CheckKubernetesPath refuses a Kubernetes upgrade that Talos would refuse, such as one that skips
// a minor version.
func (p *Provisioner) CheckKubernetesPath(fromVersion, toVersion string) error {
	if p.omniOpts != nil {
		return nil
	}

	path, err := upgrade.NewPath(
		strings.TrimPrefix(fromVersion, "v"), strings.TrimPrefix(toVersion, "v"),
	)
	if err != nil {
		return fmt.Errorf("read Kubernetes upgrade path: %w", err)
	}

	if !path.IsSupported() {
		return fmt.Errorf(
			"%w: Talos cannot upgrade Kubernetes from %s to %s; upgrade one minor version at a time "+
				"with spec.cluster.kubernetesVersion",
			ErrKubernetesPathUnsupported,
			fromVersion,
			toVersion,
		)
	}

	return nil
}

// newestTalosVersion returns the newest Talos version this build can create a Docker cluster
// with: the version of the image it ships, or of the library that generates its machine
// configuration. A dependency update can move either of them first.
func newestTalosVersion() string {
	shipped := clusterupdate.ExtractTag(talosconfigmanager.DefaultTalosImage)
	if isOlderVersion(shipped, talosmachineryversion.Tag) {
		return talosmachineryversion.Tag
	}

	return shipped
}

// canProvisionTalos accepts a version it cannot parse: getting its image then fails
// with the reason, before the running cluster is deleted.
func canProvisionTalos(version string) bool {
	return !isOlderVersion(newestTalosVersion(), version)
}

func isOlderVersion(version, than string) bool {
	left, leftErr := versionresolver.ParseVersion(version)
	right, rightErr := versionresolver.ParseVersion(than)

	return leftErr == nil && rightErr == nil && left.Less(right)
}
