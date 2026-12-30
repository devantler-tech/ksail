package kindprovisioner

import (
	"context"

	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/registry"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/kind/pkg/apis/config/v1alpha4"
	"sigs.k8s.io/kind/pkg/log"
)

// NewKubernetesProvisionerForConnectorTest builds a minimal KubernetesProvisioner exercising only
// the operator Connector paths (publish + read): the host clientset, the nested cluster name
// (resolved through the embedded kindConfig), and the on-disk kubeconfig path. It skips the DinD
// infra the full NewKubernetesProvisioner wires, which a Connector unit test does not need.
func NewKubernetesProvisionerForConnectorTest(
	clientset kubernetes.Interface, clusterName, kubeconfigPath string,
) *KubernetesProvisioner {
	return &KubernetesProvisioner{
		Provisioner:    &Provisioner{kindConfig: &v1alpha4.Cluster{Name: clusterName}},
		hostClientset:  clientset,
		kubeconfigPath: kubeconfigPath,
	}
}

// PublishConnectorKubeconfigForTest exposes publishConnectorKubeconfig for unit testing.
func (k *KubernetesProvisioner) PublishConnectorKubeconfigForTest(
	ctx context.Context, target string,
) error {
	return k.publishConnectorKubeconfig(ctx, target)
}

// FinalizeKubeconfigForTest exposes the create-time exposure verification and publication path.
func (k *KubernetesProvisioner) FinalizeKubeconfigForTest(
	ctx context.Context, target, serverURL string,
) error {
	return k.finalizeKubeconfig(ctx, target, serverURL)
}

// KubeConfigForTest returns the kubeConfig field for testing purposes.
func (k *Provisioner) KubeConfigForTest() string {
	return k.kubeConfig
}

// WithWaitForReadyForTest injects a stub readiness waiter so Start can be
// exercised without a live cluster.
func (k *Provisioner) WithWaitForReadyForTest(
	f func(ctx context.Context, kubeconfigPath, contextName string) error,
) *Provisioner {
	k.waitForReady = f

	return k
}

// NewStreamLoggerForTest creates a streamLogger for testing.
func NewStreamLoggerForTest(w interface {
	Write(p []byte) (n int, err error)
},
) log.Logger {
	return &streamLogger{writer: w}
}

// SetNameForTest exposes setName for unit testing.
func SetNameForTest(name, kindConfigName string) string {
	return setName(name, kindConfigName)
}

// WithRetainOnFailureForTest selects the nested diagnostic create path.
func (k *Provisioner) WithRetainOnFailureForTest(retain bool) {
	k.retainOnFailure = retain
}

// ReconcileNestedKindNetworkForTest exposes reconcileNestedKindNetwork for unit testing.
func ReconcileNestedKindNetworkForTest(ctx context.Context, client nestedNetworkClient) error {
	return reconcileNestedKindNetwork(ctx, client)
}

// HostsToConfigureForTest returns the registry hosts that KSail configures on the running nodes.
func HostsToConfigureForTest(
	kindConfig *v1alpha4.Cluster,
	mirrorSpecs []registry.MirrorSpec,
) []string {
	entries := getEntriesToInject(kindConfig, mirrorSpecs, nil)

	hosts := make([]string, 0, len(entries))
	for _, entry := range entries {
		hosts = append(hosts, entry.Host)
	}

	return hosts
}

// ExistsInDinDForTest exposes existsInDinD of a provisioner that runs Kind through inner.
func ExistsInDinDForTest(
	ctx context.Context, inner *Provisioner, dockerPort int, target string,
) (bool, error) {
	outer := &KubernetesProvisioner{Provisioner: inner}

	return outer.existsInDinD(
		ctx, &kubernetesprovider.PortForwardSession{LocalPort: dockerPort}, target,
	)
}
