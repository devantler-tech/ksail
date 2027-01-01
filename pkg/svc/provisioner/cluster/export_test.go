package clusterprovisioner

import (
	"io"

	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	kindprovisioner "github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/kind"
	k3dv1alpha5 "github.com/k3d-io/k3d/v5/pkg/config/v1alpha5"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
)

// KindProvisionerFactory is the signature of the injectable Kind provisioner
// factory used by the minimal multi-provisioner path.
type KindProvisionerFactory = func(*v1alpha4.Cluster, string) (*kindprovisioner.Provisioner, error)

// SetKindProvisionerFactory swaps the Kind provisioner factory for a test double
// and returns a restore func. It lets external tests assert the kindConfig and
// kubeconfig arguments passed to the factory without reflecting over the
// provisioner's unexported fields.
func SetKindProvisionerFactory(factory KindProvisionerFactory) func() {
	previous := kindProvisionerFactory
	kindProvisionerFactory = factory

	return func() { kindProvisionerFactory = previous }
}

// ExportWrapK3kServerArgs exposes wrapK3kServerArgs for testing.
func ExportWrapK3kServerArgs(args []string) []string {
	return wrapK3kServerArgs(args)
}

// ExportK3kClusterName exposes k3kClusterName for testing.
func ExportK3kClusterName(cluster *v1alpha1.Cluster) string {
	return k3kClusterName(cluster)
}

// ExportApplyK3dNodeCounts exposes applyK3dNodeCounts for testing.
func ExportApplyK3dNodeCounts(config *k3dv1alpha5.SimpleConfig, controlPlanes, workers int32) {
	applyK3dNodeCounts(config, controlPlanes, workers)
}

// ExportApplyKindNodeCounts exposes applyKindNodeCounts for testing.
func ExportApplyKindNodeCounts(
	config *v1alpha4.Cluster,
	controlPlanes, workers int32,
	keepImage bool,
) {
	applyKindNodeCounts(config, controlPlanes, workers, keepImage)
}

// ExportRemoveScaffoldedMirrorMounts exposes removeScaffoldedMirrorMounts for testing.
func ExportRemoveScaffoldedMirrorMounts(
	config *v1alpha4.Cluster,
	mirrorsDir string,
	writer io.Writer,
) {
	removeScaffoldedMirrorMounts(config, mirrorsDir, writer)
}

// ExportWriteK3dConfigToTempFile exposes writeK3dConfigToTempFile for testing.
func ExportWriteK3dConfigToTempFile(config *k3dv1alpha5.SimpleConfig) (string, error) {
	return writeK3dConfigToTempFile(config)
}

// ExportKubeadmInstallVersion exposes kubeadmInstallVersion for testing.
func ExportKubeadmInstallVersion() string {
	return kubeadmInstallVersion()
}

// ExportHostClusterServer returns the API server the host cluster clients are built for.
func ExportHostClusterServer(opts v1alpha1.OptionsKubernetes) (string, error) {
	_, restConfig, _, err := buildHostClusterClients(opts)
	if err != nil {
		return "", err
	}

	return restConfig.Host, nil
}
