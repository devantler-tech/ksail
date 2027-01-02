package talosprovisioner

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"time"

	"github.com/cosi-project/runtime/pkg/state"
	"github.com/devantler-tech/ksail/v7/pkg/apis/cluster/v1alpha1"
	dockerpkg "github.com/devantler-tech/ksail/v7/pkg/client/docker"
	talosconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/talos"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provider/hetzner"
	omniprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/omni"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clusterupdate"
	"github.com/docker/docker/api/types/container"
	"github.com/hetznercloud/hcloud-go/v2/hcloud"
	check "github.com/siderolabs/talos/pkg/cluster/check"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/config"
	"github.com/siderolabs/talos/pkg/machinery/config/bundle"
	"github.com/siderolabs/talos/pkg/provision"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
)

var errUpdateApplyStepNotFoundForTest = errors.New("update apply step not found")

// SchematicFromStateForTest exposes the running-image resource decoder.
func SchematicFromStateForTest(ctx context.Context, resourceState state.State) (string, error) {
	return schematicFromState(ctx, resourceState)
}

// SchematicsChangedForTest exposes the all-node image preflight.
func SchematicsChangedForTest(
	ctx context.Context, nodes []NodeWithRoleForTest, desired string,
	read func(context.Context, string) (string, error),
) (bool, error) {
	return schematicsChanged(ctx, nodes, desired, read)
}

// DistributionImageChangedForTest exposes interrupted-roll detection.
func DistributionImageChangedForTest(
	ctx context.Context, nodes []NodeWithRoleForTest, desired string,
	read func(context.Context, string) (string, error),
	newClient func() (kubernetes.Interface, error),
	autoscalerEnabled ...bool,
) (bool, error) {
	enabled := len(autoscalerEnabled) == 0 || autoscalerEnabled[0]

	return distributionImageChanged(ctx, nodes, desired, read, newClient, enabled)
}

// SelectAutoscalerImageServersForTest exposes the pre-drain live-image census.
func SelectAutoscalerImageServersForTest(
	ctx context.Context, servers []*hcloud.Server,
	imageMatches func(context.Context, string) (bool, error),
) ([]*hcloud.Server, error) {
	return selectAutoscalerImageServers(ctx, servers, imageMatches)
}

// RunningImageMatchesTargetForTest exposes the shared pre/post-upgrade image check.
func RunningImageMatchesTargetForTest(
	ctx context.Context, st state.State, running, desired, schematic string,
) (bool, error) {
	return runningImageMatchesTarget(ctx, st, running, desired, schematic)
}

// EtcdMembershipClientForTest exposes the membership transport boundary.
type EtcdMembershipClientForTest = etcdMembershipClient

// DockerEtcdClientForTest exposes observation and removal for Docker recovery tests.
type DockerEtcdClientForTest = dockerEtcdClient

// WithDockerEtcdClientFactoryForTest injects the authenticated Docker etcd transport.
func (p *Provisioner) WithDockerEtcdClientFactoryForTest(
	factory func(context.Context, string) (DockerEtcdClientForTest, error),
) *Provisioner {
	p.dockerEtcdClientFactory = factory

	return p
}

// WithEtcdClientFactoryForTest injects an offline membership RPC client.
func (p *Provisioner) WithEtcdClientFactoryForTest(
	factory func(context.Context, string) (EtcdMembershipClientForTest, error),
) *Provisioner {
	p.etcdClientFactory = factory

	return p
}

// RemoveHetznerNodesForTest exposes the scale-down orchestration.
func (p *Provisioner) RemoveHetznerNodesForTest(
	ctx context.Context, clusterName, role string, count int, result *clusterupdate.UpdateResult,
) error {
	return p.removeHetznerNodes(ctx, clusterName, role, count, result)
}

// OutgoingWorkersForTest exposes the choice of workers a scale-down removes.
func OutgoingWorkersForTest(
	existing []*hcloud.Server, desiredType string, ready map[string]bool, count int,
) []*hcloud.Server {
	return outgoingWorkers(existing, desiredType, ready, count)
}

// RollingReplaceSingleNodeForTest exposes the destructive replacement boundary.
func (p *Provisioner) RollingReplaceSingleNodeForTest(
	ctx context.Context, clientset kubernetes.Interface, storage dynamic.Interface,
	hzProvider *hetzner.Provider,
	clusterName, role string, oldServer *hcloud.Server,
) error {
	return p.rollingReplaceSingleNode(
		ctx,
		rollingReplacementClients{
			nodes:        clientset,
			storage:      storage,
			retiredDisks: map[string]bool{},
		},
		hzProvider,
		clusterName,
		role,
		oldServer,
		HetznerInfra{},
	)
}

// ErrManagedNodeAnnotationKeysExpectedJSONArrayForTest exposes the stable error
// identity expected when the persisted ownership marker is JSON null.
var ErrManagedNodeAnnotationKeysExpectedJSONArrayForTest = errManagedNodeAnnotationKeysExpectedJSONArray

// NodeWithRoleForTest is the exported alias of nodeWithRole for testing.
type NodeWithRoleForTest = nodeWithRole

// DockerNodesByRoleForTest exposes Docker node inventory for testing.
func (p *Provisioner) DockerNodesByRoleForTest(
	ctx context.Context,
	clusterName string,
) ([]NodeWithRoleForTest, error) {
	return p.getDockerNodesByRole(ctx, clusterName)
}

// RestartDockerNodeForTest exposes the Docker rolling reboot operation for testing.
func (p *Provisioner) RestartDockerNodeForTest(
	ctx context.Context,
	node NodeWithRoleForTest,
) error {
	return p.restartDockerNode(ctx, node)
}

// CountNodeRolesForTest exposes countNodeRoles for unit testing.
func CountNodeRolesForTest(nodes []NodeWithRoleForTest) (int32, int32) {
	return countNodeRoles(nodes)
}

// LowestTalosVersionForTest exposes lowestTalosVersion for unit testing.
func LowestTalosVersionForTest(tags []string) (string, error) {
	return lowestTalosVersion(tags)
}

// RunningVersionMatchesTargetForTest exposes runningVersionMatchesTarget for unit testing.
func RunningVersionMatchesTargetForTest(running, target string) bool {
	return runningVersionMatchesTarget(running, target)
}

// NewNodeWithRoleForTest creates a nodeWithRole for unit testing.
func NewNodeWithRoleForTest(ip, role string) NodeWithRoleForTest {
	return nodeWithRole{IP: ip, Role: role}
}

// AvailableNodeIndicesForTest exposes availableNodeIndices for unit testing.
func AvailableNodeIndicesForTest(names []string, prefix string, count int) []int {
	return availableNodeIndices(names, prefix, count)
}

// AddDockerNodesForTest exercises the scale-up preflight and creation for one role.
func (p *Provisioner) AddDockerNodesForTest(
	ctx context.Context,
	clusterName, role string,
	count int,
	result *clusterupdate.UpdateResult,
) error {
	err := p.prepareDockerScaleUp(ctx, clusterName)
	if err != nil {
		return err
	}

	return p.addDockerNodes(ctx, clusterName, role, count, result)
}

// RemoveDockerNodesForTest exposes removeDockerNodes for unit testing.
func (p *Provisioner) RemoveDockerNodesForTest(
	ctx context.Context,
	clusterName, role string,
	count int,
	result *clusterupdate.UpdateResult,
) error {
	return p.removeDockerNodes(ctx, clusterName, role, count, result)
}

// WithNodeReachabilityCheckForTest overrides the per-node Talos API reachability
// check. Full scale-up flow tests use it to avoid real TCP dials against the
// (unroutable) static container IPs assigned to mock-created containers.
func (p *Provisioner) WithNodeReachabilityCheckForTest(
	fn func(ctx context.Context, ip string) error,
) *Provisioner {
	p.nodeReachabilityCheck = fn

	return p
}

// WithAPIEndpointReachabilityCheckForTest overrides the Kubernetes API
// endpoint reachability probe so unit tests can pin the verified-endpoint
// fallback (ksail#6070) without real network I/O.
func (p *Provisioner) WithAPIEndpointReachabilityCheckForTest(
	fn func(ctx context.Context, ip string, timeout time.Duration) error,
) *Provisioner {
	p.apiEndpointReachabilityCheck = fn

	return p
}

// WithAPIServerServingCheckForTest overrides the kube-apiserver settle wait so
// unit tests can pin the post-endpoint-change restart gate (#6032) without real
// network I/O.
func (p *Provisioner) WithAPIServerServingCheckForTest(
	fn func(ctx context.Context, ip, serverName string, caPEM []byte) error,
) *Provisioner {
	p.apiServerServingCheck = fn

	return p
}

// WaitForServingCertificateForTest exposes waitForServingCertificate for unit
// testing against a local TLS server.
func WaitForServingCertificateForTest(
	ctx context.Context,
	address, serverName string,
	caPEM []byte,
	timeout, stableWindow, interval time.Duration,
) error {
	return waitForServingCertificate(
		ctx,
		address,
		serverName,
		caPEM,
		timeout,
		stableWindow,
		interval,
	)
}

// VerifiedEndpointIPForTest exposes verifiedEndpointIP for unit testing.
func (p *Provisioner) VerifiedEndpointIPForTest(
	ctx context.Context,
	candidateIP, fallbackIP string,
	timeout time.Duration,
) string {
	return p.verifiedEndpointIP(ctx, candidateIP, fallbackIP, timeout)
}

// WaitForNewDockerNodesReachableForTest exposes waitForNewDockerNodesReachable
// for unit testing. Each IP in nodeIPs is turned into a node spec (the IP doubles
// as the node name in log/error output).
func (p *Provisioner) WaitForNewDockerNodesReachableForTest(
	ctx context.Context,
	nodeIPs []string,
) error {
	specs := make([]nodeSpec, len(nodeIPs))
	for i, ip := range nodeIPs {
		specs[i] = nodeSpec{name: ip, ip: netip.MustParseAddr(ip)}
	}

	return p.waitForNewDockerNodesReachable(ctx, specs)
}

// WaitForNewHetznerNodesReachableForTest exposes waitForNewHetznerNodesReachable
// for unit testing.
func (p *Provisioner) WaitForNewHetznerNodesReachableForTest(
	ctx context.Context,
	servers []*hcloud.Server,
	role string,
) error {
	return p.waitForNewHetznerNodesReachable(ctx, servers, role)
}

// CreateOmniProviderForTest exposes createOmniProvider for unit testing.
func CreateOmniProviderForTest(opts v1alpha1.OptionsOmni) error {
	_, err := createOmniProvider(opts)

	return err
}

// ResolveOmniVersionsForTest exposes resolveOmniVersions for unit testing.
func (p *Provisioner) ResolveOmniVersionsForTest(
	ctx context.Context,
	omniProv *omniprovider.Provider,
) (string, string, error) {
	return p.resolveOmniVersions(ctx, omniProv)
}

// BuildOmniPatchInfosForTest exposes buildOmniPatchInfos for unit testing.
func (p *Provisioner) BuildOmniPatchInfosForTest() []omniprovider.PatchInfo {
	return p.buildOmniPatchInfos()
}

// SyncAndWaitOmniClusterForTest exposes syncAndWaitOmniCluster for unit testing.
func (p *Provisioner) SyncAndWaitOmniClusterForTest(
	ctx context.Context,
	omniProv *omniprovider.Provider,
	params omniprovider.TemplateParams,
) error {
	return p.syncAndWaitOmniCluster(ctx, omniProv, params)
}

// SaveOmniKubeconfigForTest exposes saveOmniKubeconfig for unit testing.
func (p *Provisioner) SaveOmniKubeconfigForTest(
	ctx context.Context,
	omniProv *omniprovider.Provider,
	clusterName string,
) error {
	return p.saveOmniKubeconfig(ctx, omniProv, clusterName, k8s.MergeRefreshedKubeconfig)
}

// SaveOmniTalosconfigForTest exposes saveOmniTalosconfig for unit testing.
func (p *Provisioner) SaveOmniTalosconfigForTest(
	ctx context.Context,
	omniProv *omniprovider.Provider,
	clusterName string,
) error {
	return p.saveOmniTalosconfig(ctx, omniProv, clusterName)
}

// GetOmniNodesByRoleForTest exposes getOmniNodesByRole for unit testing.
func (p *Provisioner) GetOmniNodesByRoleForTest(
	ctx context.Context,
	clusterName string,
) ([]NodeWithRoleForTest, error) {
	return p.getOmniNodesByRole(ctx, clusterName)
}

// ResolveOmniMachinesForTest exposes resolveOmniMachines for unit testing.
func (p *Provisioner) ResolveOmniMachinesForTest(
	ctx context.Context,
	omniProv *omniprovider.Provider,
) ([]string, error) {
	return p.resolveOmniMachines(ctx, omniProv)
}

// ApplyNodeScalingChangesForTest exposes applyNodeScalingChanges for unit testing.
func (p *Provisioner) ApplyNodeScalingChangesForTest(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) error {
	return p.applyNodeScalingChanges(ctx, clusterName, oldSpec, newSpec, result)
}

// SyncSecretsFromClusterForTest exposes syncSecretsFromCluster for unit testing.
func (p *Provisioner) SyncSecretsFromClusterForTest(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) error {
	return p.syncSecretsFromCluster(ctx, clusterName, oldSpec, newSpec, diff)
}

// NeedsSecretSyncForTest exposes needsSecretSync for unit testing.
func (p *Provisioner) NeedsSecretSyncForTest(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff *clusterupdate.UpdateResult,
) bool {
	return p.needsSecretSync(oldSpec, newSpec, diff)
}

// DockerNodeNameForTest exposes dockerNodeName for unit testing.
func DockerNodeNameForTest(clusterName, role string, index int) string {
	return dockerNodeName(clusterName, role, index)
}

// TalosTypeFromRoleForTest exposes talosTypeFromRole for unit testing.
func TalosTypeFromRoleForTest(role string) string {
	return talosTypeFromRole(role)
}

// CalculateNodeIPForTest exposes calculateNodeIP for unit testing.
func CalculateNodeIPForTest(
	cidr netip.Prefix,
	role string,
	nodeIndex, cpCount int,
) (netip.Addr, error) {
	return calculateNodeIP(cidr, role, nodeIndex, cpCount)
}

// PreCalculateNodeSpecsForTest exposes preCalculateNodeSpecs for unit testing.
// It builds a contiguous index range from nextIndex for backwards-compatible test
// inputs. Returns node names and IPs as parallel slices (nodeSpec is unexported).
func PreCalculateNodeSpecsForTest(
	cidr netip.Prefix,
	clusterName, role string,
	nextIndex, count, cpCount int,
) ([]string, []netip.Addr, error) {
	indices := make([]int, count)
	for i := range count {
		indices[i] = nextIndex + i
	}

	specs, err := preCalculateNodeSpecs(cidr, clusterName, role, indices, cpCount)
	if err != nil {
		return nil, nil, err
	}

	names := make([]string, len(specs))

	ips := make([]netip.Addr, len(specs))
	for i, s := range specs {
		names[i] = s.name
		ips[i] = s.ip
	}

	return names, ips, nil
}

// RewriteKubeconfigEndpointForTest exposes rewriteKubeconfigEndpoint for unit testing.
func RewriteKubeconfigEndpointForTest(kubeconfigBytes []byte, endpoint string) ([]byte, error) {
	return rewriteKubeconfigEndpoint(kubeconfigBytes, endpoint)
}

// ApplyTalosDefaultsForTest exposes applyTalosDefaults for unit testing.
func ApplyTalosDefaultsForTest(opts v1alpha1.OptionsTalos) v1alpha1.OptionsTalos {
	return applyTalosDefaults(opts)
}

// ApplyHetznerDefaultsForTest exposes applyHetznerDefaults for unit testing.
func ApplyHetznerDefaultsForTest(opts v1alpha1.OptionsHetzner) v1alpha1.OptionsHetzner {
	return applyHetznerDefaults(opts)
}

// KubeconfigEndpointURLForTest exposes kubeconfigEndpointURL for unit testing.
func (p *Provisioner) KubeconfigEndpointURLForTest(nodeIP string) string {
	return p.kubeconfigEndpointURL(nodeIP)
}

// NewHetznerClusterWithEndpointForTest exposes newHetznerClusterWithEndpoint
// for unit testing.
func (p *Provisioner) NewHetznerClusterWithEndpointForTest(
	clusterName string,
	controlPlaneServers []*hcloud.Server,
	workerServers []*hcloud.Server,
) (*HetznerClusterResult, error) {
	return p.newHetznerClusterWithEndpoint(clusterName, controlPlaneServers, workerServers)
}

// UpdateConfigsWithEndpointForTest exposes updateConfigsWithEndpoint for unit testing.
func (p *Provisioner) UpdateConfigsWithEndpointForTest(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	controlPlaneServers []*hcloud.Server,
) error {
	return p.updateConfigsWithEndpoint(ctx, hzProvider, clusterName, controlPlaneServers)
}

// MergeFloatingIPChangesForTest exposes mergeFloatingIPChanges for unit testing.
func (p *Provisioner) MergeFloatingIPChangesForTest(
	ctx context.Context,
	name string,
	diff *clusterupdate.UpdateResult,
) error {
	return p.mergeFloatingIPChanges(ctx, name, diff)
}

// ReconcileFloatingIPEndpointForTest exposes reconcileFloatingIPEndpoint for
// unit testing.
func (p *Provisioner) ReconcileFloatingIPEndpointForTest(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
) error {
	return p.reconcileFloatingIPEndpoint(ctx, clusterName, diff)
}

// PrepareFloatingIPConfigForNewControlPlaneForTest exposes the read-only
// pre-first-boot config refresh for control-plane scaling/replacement tests.
func (p *Provisioner) PrepareFloatingIPConfigForNewControlPlaneForTest(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName, role string,
) error {
	return p.prepareFloatingIPConfigForNewControlPlane(ctx, hzProvider, clusterName, role)
}

// RefreshFloatingIPEndpointAfterNodeChangesForTest exposes the post-topology
// refresh so tests can prove it runs without a floating-IP drift signal.
func (p *Provisioner) RefreshFloatingIPEndpointAfterNodeChangesForTest(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) error {
	return p.refreshFloatingIPEndpointAfterNodeChanges(
		ctx, clusterName, oldSpec, newSpec, result,
	)
}

// ValidateUpdatePlanForTest exposes the pre-mutation update-plan guard.
func (p *Provisioner) ValidateUpdatePlanForTest(result *clusterupdate.UpdateResult) error {
	return p.validateUpdatePlan(result)
}

// ReattachFloatingIPAfterControlPlaneReplacementForTest exposes
// reattachFloatingIPAfterControlPlaneReplacement for unit testing.
func (p *Provisioner) ReattachFloatingIPAfterControlPlaneReplacementForTest(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
	oldServer, newServer *hcloud.Server,
	expectedID int64,
) error {
	return p.reattachFloatingIPAfterControlPlaneReplacement(
		ctx, hzProvider, clusterName, oldServer, newServer, expectedID,
	)
}

// FinishControlPlaneReplacementForTest exposes finishControlPlaneReplacement
// for unit testing.
func FinishControlPlaneReplacementForTest(reattach, waitReady func() error) error {
	return finishControlPlaneReplacement(reattach, waitReady)
}

// AllControlPlanesHaveHetznerFloatingIPConfigForTest exposes
// allControlPlanesHaveHetznerFloatingIPConfig for unit testing.
func AllControlPlanesHaveHetznerFloatingIPConfigForTest(
	configs []talosconfig.Provider,
	expectedIP string,
) bool {
	return allControlPlanesHaveHetznerFloatingIPConfig(configs, expectedIP)
}

// RecordAppliedChangeForTest exposes recordAppliedChange for unit testing.
func RecordAppliedChangeForTest(result *clusterupdate.UpdateResult, role, nodeName, action string) {
	recordAppliedChange(result, role, nodeName, action)
}

// RecordFailedChangeForTest exposes recordFailedChange for unit testing.
func RecordFailedChangeForTest(
	result *clusterupdate.UpdateResult,
	role, nodeName string,
	err error,
) {
	recordFailedChange(result, role, nodeName, err)
}

// ContainerNameForTest exposes containerName for unit testing.
func ContainerNameForTest(ctr container.Summary) string {
	return containerName(ctr)
}

// KubeconfigFetcherForTest is the exported alias of kubeconfigFetcher for testing.
type KubeconfigFetcherForTest = kubeconfigFetcher

// WithTalosClientFactoryForTest sets the talosClientFactory for testing,
// allowing injection of a mock that returns known kubeconfig bytes.
func (p *Provisioner) WithTalosClientFactoryForTest(
	f func(ctx context.Context, ip string) (KubeconfigFetcherForTest, error),
) *Provisioner {
	p.talosClientFactory = f

	return p
}

// FetchAndWriteKubeconfigForCPForTest exposes fetchAndWriteKubeconfigForCP for testing.
func (p *Provisioner) FetchAndWriteKubeconfigForCPForTest(
	ctx context.Context,
	talosEndpoint, k8sEndpoint string,
) error {
	return p.fetchAndWriteKubeconfigForCP(ctx, talosEndpoint, k8sEndpoint)
}

// GetMappedK8sAPIEndpointForTest exposes getMappedK8sAPIEndpoint for testing.
func (p *Provisioner) GetMappedK8sAPIEndpointForTest(
	ctx context.Context,
	clusterName string,
) (string, error) {
	return p.getMappedK8sAPIEndpoint(ctx, clusterName)
}

// NthIPInNetworkForTest exposes nthIPInNetwork for unit testing.
func NthIPInNetworkForTest(prefix netip.Prefix, offset int) (netip.Addr, error) {
	return nthIPInNetwork(prefix, offset)
}

// ExtractTagFromImageForTest exposes extractTagFromImage for unit testing.
func ExtractTagFromImageForTest(image string) string {
	return extractTagFromImage(image)
}

// InstallerImageFromTagForTest exposes installerImageFromTag for unit testing.
func InstallerImageFromTagForTest(tag string) string {
	return installerImageFromTag(tag)
}

// SupportsLifecycleUpgradeAPIForTest exposes supportsLifecycleUpgradeAPI for unit testing.
func SupportsLifecycleUpgradeAPIForTest(versionTag string) bool {
	return supportsLifecycleUpgradeAPI(versionTag)
}

// ResolveInstallerImageForTest exposes resolveInstallerImage for unit testing.
func (p *Provisioner) ResolveInstallerImageForTest(toVersion string) string {
	return p.resolveInstallerImage(toVersion)
}

// ResolveSchematicIDForTest exposes resolveSchematicID for unit testing.
func (p *Provisioner) ResolveSchematicIDForTest() string {
	return p.resolveSchematicID()
}

// HasSchematicConfiguredForTest exposes hasSchematicConfigured for unit testing.
func (p *Provisioner) HasSchematicConfiguredForTest() bool {
	return p.hasSchematicConfigured()
}

// RenameKubeconfigContextForTest exposes k8s.RenameKubeconfigContext for unit testing.
func RenameKubeconfigContextForTest(kubeconfigData []byte, desiredContext string) ([]byte, error) {
	result, err := k8s.RenameKubeconfigContext(kubeconfigData, desiredContext)
	if err != nil {
		return nil, fmt.Errorf("rename kubeconfig context: %w", err)
	}

	return result, nil
}

// RefreshOmniConfigsIfNeededForTest exposes refreshOmniConfigsIfNeeded for unit testing.
func (p *Provisioner) RefreshOmniConfigsIfNeededForTest(
	ctx context.Context,
	clusterName string,
) error {
	return p.refreshOmniConfigsIfNeeded(ctx, clusterName)
}

// IsDockerProviderForTest exposes isDockerProvider for unit testing.
func (p *Provisioner) IsDockerProviderForTest() bool {
	return p.isDockerProvider()
}

// ClusterReadinessChecksCountForTest returns the number of checks from clusterReadinessChecks for unit testing.
func (p *Provisioner) ClusterReadinessChecksCountForTest() int {
	return len(p.clusterReadinessChecks())
}

// PreBootChecksCountForTest returns just the pre-boot check count for unit testing,
// isolating the pre-boot sequence selection from the k8s component checks.
// Only valid when skipNodeReadiness is true (CNI disabled or SkipCNIChecks set);
// when skipNodeReadiness is false, production code uses DefaultClusterChecks()
// which does not separate pre-boot from k8s component checks.
func (p *Provisioner) PreBootChecksCountForTest() int {
	skipNodeReadiness := (p.talosConfigs != nil && p.talosConfigs.IsCNIDisabled()) ||
		p.options.SkipCNIChecks

	if !skipNodeReadiness {
		panic("PreBootChecksCountForTest is only valid when skipNodeReadiness is true")
	}

	switch {
	case p.isDockerProvider():
		return len(dockerPreBootSequenceChecks())
	case p.talosConfigs != nil && p.talosConfigs.IsKubeletCertRotationEnabled():
		return len(preBootSequenceChecksSkipDiagnostics())
	default:
		return len(check.PreBootSequenceChecks())
	}
}

// EnsureAutoscalerSecretIfNeededForTest exposes ensureAutoscalerSecretIfNeeded for unit testing.
// diff and result default to a nil diff and a fresh result when callers exercise the
// guard/no-op paths; pass explicit values to cover the recycle-vs-in-place branch.
func (p *Provisioner) EnsureAutoscalerSecretIfNeededForTest(
	ctx context.Context,
	clusterName string,
) error {
	return p.ensureAutoscalerSecretIfNeeded(
		ctx, clusterName, nil, clusterupdate.NewEmptyUpdateResult(),
	)
}

// EnsureAutoscalerSecretWithResultForTest retains recorded per-node failures in
// the real unclassified image-convergence path.
func (p *Provisioner) EnsureAutoscalerSecretWithResultForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.ensureAutoscalerSecretIfNeeded(ctx, clusterName, nil, result)
}

// EnsureAutoscalerSecretWithDiffForTest runs the classified pass of an update, so a change
// that needs new servers can be tested up to the server deletions.
func (p *Provisioner) EnsureAutoscalerSecretWithDiffForTest(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
) error {
	return p.ensureAutoscalerSecretIfNeeded(
		ctx, clusterName, diff, clusterupdate.NewEmptyUpdateResult(),
	)
}

// StartAutoscalerRecycleForTest marks every server for an update that saved the given template.
func (p *Provisioner) StartAutoscalerRecycleForTest(
	ctx context.Context, template map[string][]byte,
) error {
	return p.startAutoscalerRecycle(ctx, &autoscalerRecycle{template: template})
}

// UpdateDiffForTest returns the comparison that Update passes on to its steps.
func (p *Provisioner) UpdateDiffForTest(
	ctx context.Context,
	name string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	opts clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	plan, err := p.planUpdate(ctx, name, oldSpec, newSpec, opts)

	return plan.diff, err
}

// AutoscalerRecycleRequiredForTest exposes autoscalerRecycleRequired for unit testing.
func AutoscalerRecycleRequiredForTest(diff *clusterupdate.UpdateResult, imageChanged bool) bool {
	return autoscalerRecycleRequired(diff, imageChanged)
}

// AutoscalerRebootRequiredForTest exposes autoscalerRebootRequired for unit testing.
func AutoscalerRebootRequiredForTest(diff *clusterupdate.UpdateResult) bool {
	return autoscalerRebootRequired(diff)
}

// ApplyUpdateChangesForTest runs the production apply sequence with a supplied plan.
func (p *Provisioner) ApplyUpdateChangesForTest(
	ctx context.Context,
	clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
	opts clusterupdate.UpdateOptions,
) (*clusterupdate.UpdateResult, error) {
	return p.applyUpdateChanges(ctx, clusterName, oldSpec, newSpec, diff, result, opts)
}

// UpdateApplyStepNamesForTest returns the ordered names of the post-PrepareUpdate
// apply steps, so tests can assert the step ordering (notably that the autoscaler
// baseline refresh runs before static-node scaling — #5219) without driving a
// live cluster. The names do not depend on the spec/diff arguments.
func (p *Provisioner) UpdateApplyStepNamesForTest() []string {
	steps := p.updateApplySteps(
		"test-cluster",
		&v1alpha1.ClusterSpec{},
		&v1alpha1.ClusterSpec{},
		clusterupdate.NewEmptyUpdateResult(),
		clusterupdate.NewEmptyUpdateResult(),
		clusterupdate.UpdateOptions{},
	)

	names := make([]string, len(steps))
	for index, step := range steps {
		names[index] = step.name
	}

	return names
}

// RunUpdateApplyStepForTest runs one named post-PrepareUpdate apply step with
// caller-supplied update state, so tests can exercise ordering-sensitive steps
// without driving the full cluster update sequence.
func (p *Provisioner) RunUpdateApplyStepForTest(
	ctx context.Context,
	name, clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
) error {
	return p.RunUpdateApplyStepWithOptionsForTest(
		ctx, name, clusterName, oldSpec, newSpec, diff, result, clusterupdate.UpdateOptions{},
	)
}

// RunUpdateApplyStepWithOptionsForTest runs one named apply step with explicit update options.
func (p *Provisioner) RunUpdateApplyStepWithOptionsForTest(
	ctx context.Context,
	name, clusterName string,
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	diff, result *clusterupdate.UpdateResult,
	opts clusterupdate.UpdateOptions,
) error {
	steps := p.updateApplySteps(
		clusterName,
		oldSpec,
		newSpec,
		diff,
		result,
		opts,
	)

	for _, step := range steps {
		if step.name == name {
			return step.run(ctx)
		}
	}

	return fmt.Errorf("%w: %s", errUpdateApplyStepNotFoundForTest, name)
}

// SnapshotImageIDFromSecretForTest exposes snapshotImageIDFromSecret for unit testing.
func SnapshotImageIDFromSecretForTest(secret *corev1.Secret) (string, error) {
	return snapshotImageIDFromSecret(secret)
}

// CurrentAutoscalerSnapshotImageIDForTest exposes currentAutoscalerSnapshotImageID
// for unit testing.
func (p *Provisioner) CurrentAutoscalerSnapshotImageIDForTest(ctx context.Context) (string, error) {
	return p.currentAutoscalerSnapshotImageID(ctx)
}

// AutoscalerTemplateDriftForTest exposes autoscalerTemplateDrift for unit testing.
func AutoscalerTemplateDriftForTest(
	existing *corev1.Secret,
	pools []AutoscalerPoolConfig,
) ([]clusterupdate.Change, error) {
	return autoscalerTemplateDrift(existing, pools)
}

// StoredAutoscalerTemplateDriftForTest compares pools with a stored Secret the way
// detectAutoscalerTemplateDrift does, without a kube client.
func (p *Provisioner) StoredAutoscalerTemplateDriftForTest(
	existing *corev1.Secret,
	pools []AutoscalerPoolConfig,
) ([]clusterupdate.Change, error) {
	return p.storedAutoscalerTemplateDrift(existing, pools)
}

// StoreAutoscalerTemplatesForTest exposes storeAutoscalerTemplates for unit testing.
func (p *Provisioner) StoreAutoscalerTemplatesForTest(
	ctx context.Context,
	kubeclient kubernetes.Interface,
	snapshotImageID string,
	pools []AutoscalerPoolConfig,
) (bool, error) {
	return p.storeAutoscalerTemplates(ctx, kubeclient, snapshotImageID, pools, newServersNeed{})
}

// DetectAutoscalerTemplateDriftForTest exposes detectAutoscalerTemplateDrift for
// unit testing.
func (p *Provisioner) DetectAutoscalerTemplateDriftForTest(
	ctx context.Context,
) ([]clusterupdate.Change, error) {
	return p.detectAutoscalerTemplateDrift(ctx)
}

// ApplyInPlaceToAutoscalerNodesForTest exposes applyInPlaceToAutoscalerNodes for unit testing.
func (p *Provisioner) ApplyInPlaceToAutoscalerNodesForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.applyInPlaceToAutoscalerNodes(ctx, clusterName, result)
}

// RollingRebootAutoscalerNodesForTest exposes rollingRebootAutoscalerNodes for unit testing.
func (p *Provisioner) RollingRebootAutoscalerNodesForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.rollingRebootAutoscalerNodes(ctx, clusterName, result)
}

// RestartAutoscalerAfterConfigChangeForTest exposes restartAutoscalerAfterConfigChange
// for unit testing.
func (p *Provisioner) RestartAutoscalerAfterConfigChangeForTest(
	ctx context.Context,
	kubeclient kubernetes.Interface,
) error {
	return p.restartAutoscalerAfterConfigChange(ctx, kubeclient)
}

// SortServersByNameForTest exposes sortServersByName for unit testing.
func SortServersByNameForTest(servers []*hcloud.Server) []*hcloud.Server {
	return sortServersByName(servers)
}

// RecycleAutoscalerNodesForTest exposes recycleAutoscalerNodes for unit testing.
func (p *Provisioner) RecycleAutoscalerNodesForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.recycleAutoscalerNodes(ctx, clusterName, nil, result)
}

// RecycleAutoscalerServersForTest exposes recycleAutoscalerServers for unit testing.
func (p *Provisioner) RecycleAutoscalerServersForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	storage dynamic.Interface,
	hzProvider *hetzner.Provider,
	servers []*hcloud.Server,
) error {
	return p.recycleAutoscalerServers(ctx, clientset, storage, hzProvider, nil, servers)
}

// ListAutoscalerServersForTest exposes listAutoscalerServers for unit testing.
func (p *Provisioner) ListAutoscalerServersForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) ([]*hcloud.Server, error) {
	return p.listAutoscalerServers(ctx, clusterName, result)
}

// WaitForAutoscalerRolloutForTest exposes waitForAutoscalerRollout for unit testing.
func (p *Provisioner) WaitForAutoscalerRolloutForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
) error {
	return p.waitForAutoscalerRollout(ctx, clientset)
}

// DrainResolvedNodeForTest exposes drainResolvedNode for unit testing.
func (p *Provisioner) DrainResolvedNodeForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
) (string, error) {
	return p.drainResolvedNode(ctx, clientset, nodeIP)
}

// CordonAndDrainForTest exposes cordonAndDrain for unit testing.
func (p *Provisioner) CordonAndDrainForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	return p.cordonAndDrain(ctx, clientset, nodeName)
}

// UncordonAfterUpgradeForTest exposes uncordonAfterUpgrade for unit testing.
func (p *Provisioner) UncordonAfterUpgradeForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	return p.uncordonAfterUpgrade(ctx, clientset, imageUpgradeReservation{nodeName: nodeName})
}

// K8sClientOrWarnForUpgradeForTest exposes k8sClientOrWarnForUpgrade for unit testing.
func (p *Provisioner) K8sClientOrWarnForUpgradeForTest(clusterName string) kubernetes.Interface {
	return p.k8sClientOrWarnForUpgrade(clusterName)
}

// DrainTimeoutForTest exposes drainTimeout for unit testing.
func (p *Provisioner) DrainTimeoutForTest() time.Duration {
	return p.drainTimeout()
}

// SetDrainForceForTest sets the request-scoped drainForce flag for unit testing.
func (p *Provisioner) SetDrainForceForTest(force bool) {
	p.drainForce = force
}

// WithTalosOptsForTest sets talosOpts on the provisioner for unit testing.
func (p *Provisioner) WithTalosOptsForTest(
	opts *v1alpha1.OptionsTalos,
) *Provisioner {
	p.talosOpts = opts

	return p
}

// TalosConfigsForTest returns the provisioner's current talosConfigs for unit
// testing (e.g. asserting the endpoint/cert-SANs rendered by
// updateConfigsWithEndpoint).
func (p *Provisioner) TalosConfigsForTest() *talosconfigmanager.Configs {
	return p.talosConfigs
}

// WithTalosConfigsForTest sets talosConfigs on the provisioner for unit testing.
func (p *Provisioner) WithTalosConfigsForTest(
	configs *talosconfigmanager.Configs,
) *Provisioner {
	p.talosConfigs = configs

	return p
}

// MergeTalosconfigBytesForTest exposes mergeTalosconfigBytes for unit testing.
func MergeTalosconfigBytesForTest(talosconfigPath string, newData []byte) error {
	return mergeTalosconfigBytes(talosconfigPath, newData)
}

// RepresentativeServerTypeForTest exports representativeServerType for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var RepresentativeServerTypeForTest = representativeServerType

// CountServerNodesByRoleForTest exports countServerNodesByRole for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var CountServerNodesByRoleForTest = countServerNodesByRole

// MachineClusterConfigForTest is the exported alias of machineClusterConfig for testing.
type MachineClusterConfigForTest = machineClusterConfig

// DetectVolumeEncryptionChangesForTest exposes detectVolumeEncryptionChanges for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var DetectVolumeEncryptionChangesForTest = detectVolumeEncryptionChanges

// EncryptionProviderNameForTest exposes encryptionProviderName for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var EncryptionProviderNameForTest = encryptionProviderName

// ClassifyMachineConfigChangesForTest exposes classifyMachineConfigChanges for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var ClassifyMachineConfigChangesForTest = classifyMachineConfigChanges

// DetectCNIChangesForTest exposes detectCNIChanges for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var DetectCNIChangesForTest = detectCNIChanges

// DetectDiskQuotaChangesForTest exposes detectDiskQuotaChanges for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var DetectDiskQuotaChangesForTest = detectDiskQuotaChanges

// CNINameForTest exposes cniName for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var CNINameForTest = cniName

// DiskQuotaEnabledForTest exposes diskQuotaEnabled for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var DiskQuotaEnabledForTest = diskQuotaEnabled

// MachineConfigDiffForTest exposes machineConfigDiff for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var MachineConfigDiffForTest = machineConfigDiff

// ConfigFingerprintForTest exposes configFingerprint for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var ConfigFingerprintForTest = configFingerprint

// GraftNodeManagedSectionsForTest exposes graftNodeManagedSections for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var GraftNodeManagedSectionsForTest = graftNodeManagedSections

// BuildDesiredNodeConfigForTest exposes buildDesiredNodeConfig for unit testing.
func (p *Provisioner) BuildDesiredNodeConfigForTest(
	running talosconfig.Provider,
	secretsSource talosconfig.Provider,
	role string,
) (talosconfig.Provider, error) {
	return p.buildDesiredNodeConfig(running, secretsSource, role)
}

// HasDesiredHetznerFloatingIPEndpointForTest exposes the authoritative desired
// endpoint predicate so endpoint-preservation tests prove they exercise its
// true branch rather than passing through unrelated config grafting.
func (p *Provisioner) HasDesiredHetznerFloatingIPEndpointForTest() bool {
	return p.hasDesiredHetznerFloatingIPEndpoint()
}

// DetectRoleMachineConfigDriftForTest exposes detectRoleMachineConfigDrift for
// unit testing per-role (control-plane vs worker) patch drift detection.
func (p *Provisioner) DetectRoleMachineConfigDriftForTest(
	running talosconfig.Provider,
	secretsSource talosconfig.Provider,
	role string,
) ([]clusterupdate.Change, error) {
	return p.detectRoleMachineConfigDrift(running, secretsSource, role)
}

// WithNodeConfigFetcherForTest overrides the running-config fetcher so unit tests
// can drive the per-node desired-config rebuild (fetchAndBuildDesiredNodeConfig)
// without real Talos API connectivity.
func (p *Provisioner) WithNodeConfigFetcherForTest(
	fn func(ctx context.Context, nodeIP string) (talosconfig.Provider, error),
) *Provisioner {
	p.nodeConfigFetcher = fn

	return p
}

// FetchAndBuildDesiredNodeConfigForTest exposes fetchAndBuildDesiredNodeConfig — the
// per-node desired-config rebuild shared by the rolling-reboot staging path and the
// pre-upgrade reconcile — for unit testing.
func (p *Provisioner) FetchAndBuildDesiredNodeConfigForTest(
	ctx context.Context,
	node NodeWithRoleForTest,
	secretsSource talosconfig.Provider,
) (talosconfig.Provider, error) {
	return p.fetchAndBuildDesiredNodeConfig(ctx, node, secretsSource)
}

// ReconcileNodeConfigBeforeUpgradeForTest exposes reconcileNodeConfigBeforeUpgrade —
// the NO_REBOOT config reconcile applied to a node ahead of its Talos OS upgrade
// (issue #5294) — for unit testing.
func (p *Provisioner) ReconcileNodeConfigBeforeUpgradeForTest(
	ctx context.Context,
	node NodeWithRoleForTest,
	secretsSource talosconfig.Provider,
) error {
	return p.reconcileNodeConfigBeforeUpgrade(ctx, node, secretsSource)
}

// MachineConfigFieldForTest exposes the machine.config change field for unit testing.
const MachineConfigFieldForTest = MachineConfigField

// ValidateCurrentContextCAForTest exposes validateCurrentContextCA for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var ValidateCurrentContextCAForTest = validateCurrentContextCA

// SortNodesWorkersFirstForTest exposes sortNodesWorkersFirst for unit testing.
func SortNodesWorkersFirstForTest(nodes []NodeWithRoleForTest) []NodeWithRoleForTest {
	return sortNodesWorkersFirst(nodes)
}

// ApplyWipeRequiredChangesForTest exposes applyWipeRequiredChanges for unit testing.
func (p *Provisioner) ApplyWipeRequiredChangesForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.applyWipeRequiredChanges(ctx, clusterName, result)
}

// PartitionWipeDecisionForTest exposes partitionWipeDecision for unit testing.
func PartitionWipeDecisionForTest(changes []clusterupdate.Change) (bool, bool) {
	return partitionWipeDecision(changes)
}

// MergePersistedStateForTest exposes mergePersistedState for unit testing.
func (p *Provisioner) MergePersistedStateForTest(
	spec *v1alpha1.ClusterSpec,
	clusterName string,
) error {
	return p.mergePersistedState(spec, clusterName)
}

// WithKernelModuleLoaderForTest overrides the kernel module loader so unit tests
// can exercise the Docker provisioning path without invoking modprobe.
func (p *Provisioner) WithKernelModuleLoaderForTest(
	f func(ctx context.Context, logWriter io.Writer) error,
) *Provisioner {
	p.kernelModuleLoader = f

	return p
}

// RolesFromRollingChangesForTest exposes rolesFromRollingChanges for unit testing.
func RolesFromRollingChangesForTest(changes []clusterupdate.Change) (bool, bool) {
	return rolesFromRollingChanges(changes)
}

// ApplyRollingRecreateChangesForTest exposes applyRollingRecreateChanges for unit testing.
func (p *Provisioner) ApplyRollingRecreateChangesForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.applyRollingRecreateChanges(ctx, clusterName, result)
}

// ServersNeedingReplacementForTest exposes serversNeedingReplacement for unit testing.
func ServersNeedingReplacementForTest(
	servers []*hcloud.Server,
	desiredType string,
) []*hcloud.Server {
	return serversNeedingReplacement(servers, desiredType)
}

// AppendServerTypeChangeForTest exposes appendServerTypeChange for unit testing.
func AppendServerTypeChangeForTest(
	diff *clusterupdate.UpdateResult,
	role, current, desired string,
	category clusterupdate.ChangeCategory,
) {
	appendServerTypeChange(diff, role, current, desired, category)
}

// NodeMatchesServerForTest exposes nodeMatchesServer for unit testing.
func NodeMatchesServerForTest(node *corev1.Node, serverName, serverIP string) bool {
	return nodeMatchesServer(node, serverName, serverIP)
}

// NodeIsReadyForTest exposes nodeIsReady for unit testing.
func NodeIsReadyForTest(node *corev1.Node) bool {
	return nodeIsReady(node)
}

// PropagateAutoscalerBaselineForTest exposes propagateAutoscalerBaseline for unit
// testing — the #5219 dispatcher routing existing autoscaler nodes to the recycle,
// in-place reboot, or NO_REBOOT in-place path based on how disruptive the diff is.
func (p *Provisioner) PropagateAutoscalerBaselineForTest(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	imageChanged bool,
	result *clusterupdate.UpdateResult,
) error {
	return p.propagateAutoscalerBaseline(ctx, clusterName, diff, imageChanged, result)
}

// --- between-node storage-health gate (#5467) test seam ---

// StorageHealthProberForTest is the test view of the unexported storageHealthProber
// seam: a func returning the namespaced names of currently-unhealthy volumes.
type StorageHealthProberForTest func(ctx context.Context) ([]string, error)

// degradedVolumes makes StorageHealthProberForTest satisfy the storageHealthProber
// seam so tests can stub volume health without a live cluster.
func (f StorageHealthProberForTest) degradedVolumes(ctx context.Context) ([]string, error) {
	return f(ctx)
}

// WaitForStorageHealthyForTest exercises the between-node storage-health gate with a
// stubbed prober. A nil prober exercises the "no backend detected / gate disabled"
// no-op path.
func (p *Provisioner) WaitForStorageHealthyForTest(
	ctx context.Context,
	prober StorageHealthProberForTest,
	timeout time.Duration,
) error {
	if prober == nil {
		return p.waitForStorageHealthy(ctx, nil, timeout)
	}

	return p.waitForStorageHealthy(ctx, prober, timeout)
}

// LonghornDetectedForTest exposes longhornDetected for unit testing the storage
// backend detection, returning the detection result alongside any non-NotFound
// lookup error.
func (p *Provisioner) LonghornDetectedForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
) (bool, error) {
	return p.longhornDetected(ctx, clientset)
}

// LonghornDegradedVolumesForTest exposes the Longhorn volume robustness
// classification against a (fake) dynamic client.
func LonghornDegradedVolumesForTest(
	ctx context.Context,
	client dynamic.Interface,
) ([]string, error) {
	prober := &longhornVolumeProber{client: client}

	return prober.degradedVolumes(ctx)
}

// LonghornVolumeGVRForTest exposes the Longhorn Volume GroupVersionResource so tests
// can register matching objects with the dynamic fake.
func LonghornVolumeGVRForTest() schema.GroupVersionResource {
	return longhornVolumeGVR()
}

// GenericDegradedVolumesForTest exposes the backend-agnostic prober's PV / PVC /
// VolumeAttachment classification against a (fake) clientset.
func GenericDegradedVolumesForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
) ([]string, error) {
	prober := &genericStorageProber{clientset: clientset}

	return prober.degradedVolumes(ctx)
}

// MultiDegradedVolumesForTest exposes the composed prober's union semantics over
// stubbed probers.
func MultiDegradedVolumesForTest(
	ctx context.Context,
	probers ...StorageHealthProberForTest,
) ([]string, error) {
	inner := make([]storageHealthProber, 0, len(probers))
	for _, prober := range probers {
		inner = append(inner, prober)
	}

	return (&multiStorageProber{probers: inner}).degradedVolumes(ctx)
}

// StorageHealthTimeoutForTest exposes the resolved gate timeout (0 = disabled).
func (p *Provisioner) StorageHealthTimeoutForTest() time.Duration {
	return p.storageHealthTimeout()
}

// BuildStorageHealthProberForTest exercises buildStorageHealthProber, returning
// whether a (non-nil) prober was built alongside any error — so the composition
// (generic prober always; backend prober when detected) is testable without a live
// cluster.
func (p *Provisioner) BuildStorageHealthProberForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName string,
) (bool, error) {
	prober, err := p.buildStorageHealthProber(ctx, clientset, clusterName)

	return prober != nil, err
}

// BuildStorageHealthProberOrWarnForTest exercises the graceful-degrade wrapper shared
// by the primary and autoscaler rolls, returning whether a (non-nil) prober was built.
func (p *Provisioner) BuildStorageHealthProberOrWarnForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	clusterName string,
) bool {
	return p.buildStorageHealthProberOrWarn(ctx, clientset, clusterName) != nil
}

// PublishConnectorKubeconfigForTest exercises the create-time Connector Secret publish with
// caller-supplied kubeconfig bytes (the seam replaces the live Talos clusterAccess fetch).
func (p *KubernetesProvisioner) PublishConnectorKubeconfigForTest(
	ctx context.Context,
	clusterName string,
	raw []byte,
) error {
	return p.publishConnectorKubeconfig(ctx, clusterName, raw)
}

// AddReplacementCertSANForTest exposes the prepared-config completion step.
func (p *Provisioner) AddReplacementCertSANForTest(server *hcloud.Server, role string) error {
	return p.addReplacementCertSAN(server, role)
}

// ErrUnknownAutoscalerPoolForTest exposes errUnknownAutoscalerPool for unit testing.
var ErrUnknownAutoscalerPoolForTest = errUnknownAutoscalerPool

// AutoscalerNodeForTest exposes autoscalerNode, the node an autoscaler server is reconciled as.
func (p *Provisioner) AutoscalerNodeForTest(
	server *hcloud.Server,
	talosAddress string,
) (NodeWithRoleForTest, error) {
	return p.autoscalerNode(server, talosAddress)
}

// RecoverUpgradedNodeForTest exposes recoverUpgradedNode for unit testing, with the
// storage-health gate disabled.
func (p *Provisioner) RecoverUpgradedNodeForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
) error {
	return p.recoverUpgradedNode(ctx, clientset, nodeWithRole{IP: nodeIP, Role: RoleWorker}, nil)
}

// RecoverUpgradedNodeWithStorageGateForTest exercises recovery while the
// between-node storage gate is active.
func (p *Provisioner) RecoverUpgradedNodeWithStorageGateForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
	prober StorageHealthProberForTest,
) error {
	return p.recoverUpgradedNode(ctx, clientset, nodeWithRole{IP: nodeIP, Role: RoleWorker}, prober)
}

// MarkImageUpgradeCordonForTest exercises the cordon ownership boundary before
// an image upgrade drains the node.
func (p *Provisioner) MarkImageUpgradeCordonForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
) error {
	_, err := p.markImageUpgradeCordon(ctx, clientset, nodeName)

	return err
}

func NewProvisionerFromOptionsForTest(opts v1alpha1.OptionsTalos) (*Provisioner, error) {
	return newProvisionerFromOptions(nil, "", "", opts, false)
}

func (p *Provisioner) PrepareNodeForImageUpgradeForTest(
	ctx context.Context, clientset kubernetes.Interface, nodeIP string,
) (string, error) {
	reservation, err := p.prepareNodeForImageUpgrade(ctx, clientset, nodeIP)

	return reservation.nodeName, err
}

func (p *Provisioner) UpgradeSingleNodeForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeIP string,
	probe func(context.Context) ([]string, error),
) error {
	return p.upgradeSingleNode(ctx, upgradeNodeRequest{
		clientset: clientset,
		node:      nodeWithRole{IP: nodeIP},
		prober:    StorageHealthProberForTest(probe),
	})
}

func (p *Provisioner) WithImageRebootStorageGateForTest(
	ctx context.Context, probe StorageHealthProberForTest, reboot func() error,
) error {
	return p.withImageRebootStorageGate(ctx, probe, reboot)
}

// BuildAutoscalerPoolConfigsForTest exposes buildAutoscalerPoolConfigs, the step that turns the
// configured pools and the cluster's worker config into the configs the autoscaler Secret stores.
func (p *Provisioner) BuildAutoscalerPoolConfigsForTest(
	configBundle *bundle.Bundle,
) ([]AutoscalerPoolConfig, error) {
	return p.buildAutoscalerPoolConfigs(configBundle)
}

// WithSchematicRegistrarForTest overrides the Image Factory schematic registrar so unit tests
// can observe registration without real network I/O.
func (p *Provisioner) WithSchematicRegistrarForTest(
	fn func(ctx context.Context, sc talosconfigmanager.Schematic) (string, error),
) *Provisioner {
	p.schematicRegistrar = fn

	return p
}

// EnsureSchematicRegisteredForTest exposes ensureSchematicRegistered for unit testing.
func (p *Provisioner) EnsureSchematicRegisteredForTest(
	ctx context.Context,
	schematicID string,
) error {
	return p.ensureSchematicRegistered(ctx, schematicID)
}

// RegisterSchematicForTest exposes registerSchematic so unit tests can point registration at a
// local Image Factory stand-in with a short timeout.
func RegisterSchematicForTest(
	ctx context.Context,
	baseURL string,
	timeout time.Duration,
	computed talosconfigmanager.Schematic,
) (string, error) {
	return registerSchematic(ctx, baseURL, timeout, computed)
}

// WithKubernetesVersionDetectorForTest overrides the running Kubernetes version
// detector so unit tests can drive version planning without real Talos and
// Kubernetes API connectivity.
func (p *Provisioner) WithKubernetesVersionDetectorForTest(
	fn func(ctx context.Context, cpNodeIP string) (string, error),
) *Provisioner {
	p.kubernetesVersionDetector = fn

	return p
}

// GetLowestRunningKubernetesVersionForTest exposes getLowestRunningKubernetesVersion
// for unit testing.
func (p *Provisioner) GetLowestRunningKubernetesVersionForTest(
	ctx context.Context,
	nodes []NodeWithRoleForTest,
) (string, error) {
	return p.getLowestRunningKubernetesVersion(ctx, nodes)
}

// ProgressWriterForTest exposes the writer KubernetesProvisioner.Create reports
// its progress to.
func (p *KubernetesProvisioner) ProgressWriterForTest() io.Writer {
	return p.progressWriter()
}

// DiscoverMappedPortsForTest exercises the production bootstrap port selection.
func (p *KubernetesProvisioner) DiscoverMappedPortsForTest(
	ctx context.Context,
	clusterName string,
) (int, int, error) {
	return p.discoverMappedPorts(ctx, clusterName)
}

// ProvisionNestedClusterForTest exercises the SDK request without bootstrap tunnels.
func (p *KubernetesProvisioner) ProvisionNestedClusterForTest(
	ctx context.Context,
	clusterName string,
) (provision.Cluster, error) {
	podIP, err := p.nestedAPIHost(ctx, clusterName)
	if err != nil {
		return nil, err
	}

	return p.provisionNestedCluster(ctx, clusterName, p.inner.talosConfigs.Bundle(), podIP)
}

// DiscoverServicePortForTest exercises the exact PodIP binding used by the Service.
func (p *KubernetesProvisioner) DiscoverServicePortForTest(
	ctx context.Context,
	clusterName, podIP string,
) (int, error) {
	return p.discoverServicePort(ctx, clusterName, podIP)
}

// ReconcileAutoscalerNodesForTest exposes reconcileAutoscalerNodes for unit testing —
// the step that follows the autoscaler Secret refresh: propagation when the Secret
// changed, the removed-pool audit alone when it did not.
func (p *Provisioner) ReconcileAutoscalerNodesForTest(
	ctx context.Context,
	clusterName string,
	diff *clusterupdate.UpdateResult,
	secretChanged bool,
	imageChanged bool,
	result *clusterupdate.UpdateResult,
) error {
	return p.reconcileAutoscalerNodes(ctx, clusterName, diff, secretChanged, imageChanged, result)
}

// EnsureAutoscalerSecretIfNeededWithResultForTest exposes
// ensureAutoscalerSecretIfNeeded with a caller-owned result, so the failed changes
// the step records can be asserted.
func (p *Provisioner) EnsureAutoscalerSecretIfNeededWithResultForTest(
	ctx context.Context,
	clusterName string,
	result *clusterupdate.UpdateResult,
) error {
	return p.ensureAutoscalerSecretIfNeeded(ctx, clusterName, nil, result)
}

// AutoscalerConvergenceFailuresForTest exposes autoscalerConvergenceFailures for unit
// testing — the failed changes that hold a boot-image rollout pending.
func AutoscalerConvergenceFailuresForTest(result *clusterupdate.UpdateResult) int {
	return autoscalerConvergenceFailures(result)
}

// AvailabilityCheckResultForTest exposes availabilityCheckResult for testing.
func AvailabilityCheckResultForTest(logWriter io.Writer, subject string, err error) error {
	return availabilityCheckResult(logWriter, subject, err, warnWhenUnavailable)
}

// ReplacementAvailabilityCheckResultForTest exposes availabilityCheckResult under
// the stop policy rolling replacement uses.
func ReplacementAvailabilityCheckResultForTest(
	logWriter io.Writer,
	subject string,
	err error,
) error {
	return availabilityCheckResult(logWriter, subject, err, stopWhenUnavailable)
}

// ClusterEndpointHostnameForTest exposes clusterEndpointHostname for unit testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var ClusterEndpointHostnameForTest = clusterEndpointHostname

// HasControlPlanePKIForTest exposes the control-plane PKI check.
func HasControlPlanePKIForTest(provider talosconfig.Provider) bool {
	return hasControlPlanePKI(provider)
}

// HetznerCreateNodeConfigsForTest drives the config steps cluster create takes
// on Hetzner: regenerateHetznerEndpointConfigs (as updateConfigsWithEndpoint
// calls it once the endpoint is known) and then the per-node marshalling
// applyConfigToNode sends to the first node of each role.
func (p *Provisioner) HetznerCreateNodeConfigsForTest(
	clusterName, endpointIP string,
	certSANs []string,
) ([]byte, []byte, error) {
	err := p.regenerateHetznerEndpointConfigs(endpointIP, certSANs)
	if err != nil {
		return nil, nil, err
	}

	configBundle := p.talosConfigs.Bundle()

	cpName, err := hetznerNodeName(clusterName, RoleControlPlane, 1)
	if err != nil {
		return nil, nil, err
	}

	workerName, err := hetznerNodeName(clusterName, RoleWorker, 1)
	if err != nil {
		return nil, nil, err
	}

	controlPlane, err := marshalConfigWithHostname(configBundle.ControlPlane(), cpName)
	if err != nil {
		return nil, nil, err
	}

	worker, err := marshalConfigWithHostname(configBundle.Worker(), workerName)
	if err != nil {
		return nil, nil, err
	}

	return controlPlane, worker, nil
}

// CopyNodeLogForTest exposes copyNodeLog for unit testing.
func CopyNodeLogForTest(writer io.Writer, reader io.Reader) error {
	return copyNodeLog(writer, reader)
}

// DumpNodeServicesForTest exposes dumpNodeServices for unit testing.
func DumpNodeServicesForTest(ctx context.Context, writer io.Writer, services nodeServices) {
	dumpNodeServices(ctx, writer, services)
}

// DumpContainerLogsForTest exposes dumpContainerLogs for unit testing.
func DumpContainerLogsForTest(
	ctx context.Context,
	dindClient dockerpkg.Client,
	writer io.Writer,
	cnt container.Summary,
) error {
	return dumpContainerLogs(ctx, dindClient, writer, cnt)
}

// ErrNestedRuntimeStuckForTest exposes errNestedRuntimeStuck for unit testing.
var ErrNestedRuntimeStuckForTest = errNestedRuntimeStuck

// NestedRuntimeStuckAfterForTest exposes nestedRuntimeStuckAfter for unit testing.
const NestedRuntimeStuckAfterForTest = nestedRuntimeStuckAfter

// BootstrapUnlessRuntimeStuckForTest exposes bootstrapUnlessRuntimeStuck for unit testing.
func BootstrapUnlessRuntimeStuckForTest(
	ctx context.Context,
	runtimeState func(context.Context) (string, error),
	bootstrap func(context.Context) error,
) error {
	return bootstrapUnlessRuntimeStuck(ctx, runtimeState, bootstrap)
}

// RestartStuckRuntimeOnceForTest exposes restartStuckRuntimeOnce for unit testing.
func RestartStuckRuntimeOnceForTest(
	bootstrap func(watchRuntime bool) error, restart func(error) error,
) error {
	return restartStuckRuntimeOnce(bootstrap, restart)
}

// NestedRuntimeStateForTest exposes nestedRuntimeState for unit testing.
func NestedRuntimeStateForTest(ctx context.Context, services nodeServices) (string, error) {
	return nestedRuntimeState(ctx, services)
}

// NestedBootstrapNodeForTest exposes nestedBootstrapNode for unit testing.
func NestedBootstrapNodeForTest(cluster provision.Cluster) (provision.NodeInfo, error) {
	return nestedBootstrapNode(cluster)
}

// RestartNestedNodeForTest exposes restartNestedNode for unit testing.
func RestartNestedNodeForTest(
	ctx context.Context,
	client dockerpkg.Client,
	containerID string,
) error {
	return restartNestedNode(ctx, client, containerID)
}

// AddedNodeMountTargetsForTest returns the mount targets of a node added to a cluster.
func AddedNodeMountTargetsForTest(image string) []string {
	mounts := buildTalosHostConfig(image).Mounts
	targets := make([]string, 0, len(mounts))

	for _, mount := range mounts {
		targets = append(targets, mount.Target)
	}

	return targets
}

// CreatedNodeMountTargetsForTest returns the mount targets that KSail asks the Talos SDK to
// add to each node of a new cluster.
func CreatedNodeMountTargetsForTest(provisioner *Provisioner) ([][]string, error) {
	nodes, err := provisioner.buildNodeRequests(
		"test", netip.MustParsePrefix("10.5.0.0/24"), provisioner.talosConfigs.Bundle(),
	)
	if err != nil {
		return nil, err
	}

	targets := make([][]string, len(nodes))

	for index, node := range nodes {
		for _, mount := range node.Mounts {
			targets[index] = append(targets[index], mount.Target)
		}
	}

	return targets, nil
}

// ConfigForRoleForTest exposes configForRole for unit testing.
func (p *Provisioner) ConfigForRoleForTest(role string) talosconfig.Provider {
	return p.configForRole(role)
}

// UpdateAutoscalerConfigSecretForTest exposes updateAutoscalerConfigSecret for unit testing.
func UpdateAutoscalerConfigSecretForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	change func(*corev1.Secret) error,
) error {
	return updateAutoscalerConfigSecret(ctx, clientset, change)
}

// AcknowledgeAutoscalerImageForTest exposes acknowledgeAutoscalerImage for unit testing.
func AcknowledgeAutoscalerImageForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	imageID string,
) error {
	return acknowledgeAutoscalerImage(
		ctx, clientset.CoreV1().Secrets(autoscalerConfigSecretNamespace), imageID,
	)
}

// UpdateHcloudSecretForTest exposes updateHcloudSecret for unit testing.
func UpdateHcloudSecretForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	desiredData map[string][]byte,
) error {
	return (&Provisioner{}).updateHcloudSecret(
		ctx, clientset.CoreV1().Secrets(hcloudSecretNamespace), desiredData,
	)
}

// UpdateLatestNodeForTest exposes updateLatestNode for unit testing.
func UpdateLatestNodeForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	nodeName string,
	mutate func(node *corev1.Node) bool,
) error {
	return updateLatestNode(ctx, clientset, nodeName, mutate)
}

// ReadAutoscalerConfigSecretForTest exposes readAutoscalerConfigSecret for unit testing.
func (p *Provisioner) ReadAutoscalerConfigSecretForTest(
	ctx context.Context,
) (*corev1.Secret, error) {
	return p.readAutoscalerConfigSecret(ctx)
}

// LowestJoinedTalosVersionForTest exposes lowestJoinedTalosVersion for unit testing.
func LowestJoinedTalosVersionForTest(
	ctx context.Context,
	clientset kubernetes.Interface,
	servers []*hcloud.Server,
) (string, error) {
	return lowestJoinedTalosVersion(ctx, clientset, servers)
}

// KubernetesVersionForTest returns the Kubernetes version that new nodes start with.
func (p *Provisioner) KubernetesVersionForTest() string {
	return p.talosConfigs.KubernetesVersion()
}

// ErrHetznerDefaultISOTooOldForTest exposes the refusal of an outdated default ISO.
var ErrHetznerDefaultISOTooOldForTest = errHetznerDefaultISOTooOld

// CheckHetznerUpdateISOForTest exposes checkHetznerUpdateISO for unit testing.
func (p *Provisioner) CheckHetznerUpdateISOForTest(ctx context.Context, clusterName string) error {
	return p.checkHetznerUpdateISO(ctx, clusterName)
}

// UpdateAddsTalosNodesForTest exposes updateAddsTalosNodes for unit testing.
func UpdateAddsTalosNodesForTest(
	oldSpec, newSpec *v1alpha1.ClusterSpec,
	result *clusterupdate.UpdateResult,
) bool {
	return updateAddsTalosNodes(oldSpec, newSpec, result)
}

// SelectHetznerNetworkForTest exposes selectHetznerNetwork for testing.
func (p *Provisioner) SelectHetznerNetworkForTest(
	ctx context.Context,
	hzProvider *hetzner.Provider,
	clusterName string,
) (*hcloud.Network, error) {
	return p.selectHetznerNetwork(ctx, hzProvider, clusterName)
}
