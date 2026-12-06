package vclusterprovisioner

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"time"

	vclusterconfigmanager "github.com/devantler-tech/ksail/v7/pkg/fsutil/configmanager/vcluster"
	"github.com/devantler-tech/ksail/v7/pkg/k8s"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/clustererr"
	"github.com/devantler-tech/ksail/v7/pkg/svc/provisioner/cluster/internal/nested"
	loftlog "github.com/loft-sh/log"
	"github.com/loft-sh/vcluster/pkg/cli"
	cliconfig "github.com/loft-sh/vcluster/pkg/cli/config"
	"github.com/loft-sh/vcluster/pkg/cli/find"
	"github.com/loft-sh/vcluster/pkg/cli/flags"
	"github.com/sirupsen/logrus"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const (
	// vclusterAPIServerPort is the API server port exposed by the vCluster pod.
	vclusterAPIServerPort = 8443
	// vclusterWaitTimeout is the default maximum time to wait for vCluster readiness.
	// Overridable via the KSAIL_NESTED_READY_TIMEOUT environment variable (see
	// nested.ReadyTimeoutEnvVar / vclusterReadyTimeout) so CI can grant a slow-but-healthy
	// nested cluster more headroom under runner contention without changing the default.
	vclusterWaitTimeout = 10 * time.Minute
	// vclusterWaitInterval is the polling interval when waiting for the cluster.
	vclusterWaitInterval = 5 * time.Second
)

var errHelmHostMismatch = errors.New("vCluster Helm context points to a different host")

// KubernetesProvisioner provisions vCluster instances on a host Kubernetes cluster
// using the vCluster SDK's Helm driver. Unlike the Docker-based Provisioner (Vind),
// this deploys vCluster as a standard Helm release into a namespace on the host cluster.
//
// Kubeconfig is extracted manually from the vc-<name> Secret and a port-forward is
// established to the vCluster pod, bypassing ConnectHelm which blocks indefinitely.
type KubernetesProvisioner struct {
	clusterName      string
	hostContext      string
	kubeconfigPath   string
	hostClientset    kubernetes.Interface
	restConfig       *rest.Config
	k8sProvider      *kubernetesprovider.Provider
	dynamicClient    dynamic.Interface
	gatewayClassName string
	valuesPath       string
	disableFlannel   bool
}

// KubernetesProvisionerConfig holds configuration for creating a KubernetesProvisioner.
type KubernetesProvisionerConfig struct {
	// ClusterName is the nested vCluster name.
	ClusterName string
	// HostContext is the kubeconfig context for the host Kubernetes cluster.
	HostContext string
	// KubeconfigPath is the path to the kubeconfig file.
	KubeconfigPath string
	// HostClientset is the Kubernetes client for the host cluster.
	HostClientset kubernetes.Interface
	// RestConfig is the REST config for the host cluster (needed for port-forwarding).
	RestConfig *rest.Config
	// K8sProvider is the Kubernetes infrastructure provider (needed for port-forwarding).
	K8sProvider *kubernetesprovider.Provider
	// DynamicClient is the dynamic client for Gateway API resources.
	DynamicClient dynamic.Interface
	// GatewayClassName is the Gateway class for API exposure (empty = no gateway).
	GatewayClassName string
	// ValuesPath is the optional path to a vcluster.yaml values file.
	ValuesPath string
	// DisableFlannel disables the built-in flannel CNI in the vCluster.
	DisableFlannel bool
}

// NewKubernetesProvisioner creates a KubernetesProvisioner for vCluster-on-Kubernetes.
func NewKubernetesProvisioner(cfg KubernetesProvisionerConfig) (*KubernetesProvisioner, error) {
	kubeconfigPath, err := k8s.ResolveKubeconfigPath(cfg.KubeconfigPath)
	if err != nil {
		return nil, fmt.Errorf("resolve kubeconfig path: %w", err)
	}

	return &KubernetesProvisioner{
		clusterName:      cfg.ClusterName,
		hostContext:      cfg.HostContext,
		kubeconfigPath:   kubeconfigPath,
		hostClientset:    cfg.HostClientset,
		restConfig:       cfg.RestConfig,
		k8sProvider:      cfg.K8sProvider,
		dynamicClient:    cfg.DynamicClient,
		gatewayClassName: cfg.GatewayClassName,
		valuesPath:       cfg.ValuesPath,
		disableFlannel:   cfg.DisableFlannel,
	}, nil
}

// Create provisions a vCluster on the host Kubernetes cluster using the Helm driver.
// After chart installation, it manually extracts the kubeconfig from the vc-<name>
// Secret and sets up a port-forward to the vCluster pod (bypassing ConnectHelm which
// blocks indefinitely on port-forwarding).
func (p *KubernetesProvisioner) Create(
	ctx context.Context,
	name string,
) error {
	// sequential setup steps
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	err := p.k8sProvider.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.createNestedCluster(ctx, clusterName, namespace)
	})
	if err != nil {
		return fmt.Errorf("create vCluster: %w", err)
	}

	return nil
}

// Delete removes the vCluster from the host cluster using the Helm driver.
func (p *KubernetesProvisioner) Delete(ctx context.Context, name string) error {
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	helmFlags, err := p.verifiedHelmDeleteFlags(ctx, namespace)
	if err != nil {
		return err
	}

	err = p.k8sProvider.WithNestedAPILifecycle(ctx, namespace, func(ctx context.Context) error {
		return p.deleteNestedCluster(ctx, clusterName, namespace, helmFlags)
	})
	if err != nil {
		return fmt.Errorf("delete vCluster: %w", err)
	}

	return nil
}

// Exists checks whether the vCluster namespace exists on the host cluster.
func (p *KubernetesProvisioner) Exists(ctx context.Context, name string) (bool, error) {
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	namespace := NamespacePrefix + clusterName

	nsExists, err := nested.NamespaceExists(ctx, p.hostClientset, namespace)
	if err != nil {
		return false, fmt.Errorf("check namespace: %w", err)
	}

	if !nsExists {
		return false, nil
	}

	// Also check that the vCluster release exists in the namespace
	globalFlags := p.newHostGlobalFlags(namespace)
	logger := p.newLogger()

	_, findErr := find.GetVCluster(ctx, globalFlags.Context, clusterName, namespace, logger)
	if findErr != nil {
		// GetVCluster returns an error when the vCluster is not found — this is
		// expected and means the cluster does not exist.
		return false, nil //nolint:nilerr // error means "not found"
	}

	return true, nil
}

// Kubeconfig returns a kubeconfig for the named vCluster reachable from inside the host cluster
// (where the operator runs), with the API server rewritten to the in-cluster Service address
// (https://<name>.vcluster-<name>.svc:443) and the TLS server name set to the cert's SAN. It
// satisfies the clusterprovisioner.Connector capability and returns clustererr.ErrKubeconfigNotReady
// while the vc-<name> Secret has not been published yet.
func (p *KubernetesProvisioner) Kubeconfig(ctx context.Context, name string) ([]byte, error) {
	clusterName := p.clusterName
	if clusterName == "" {
		clusterName = name
	}

	if clusterName == "" {
		return nil, fmt.Errorf("%w: vcluster name not set", clustererr.ErrConfigNil)
	}

	conn := ConnectionFor(clusterName)

	raw, err := nested.FetchKubeconfigSecret(
		ctx, p.hostClientset, conn.Namespace, conn.SecretName, KubeconfigSecretKey,
	)
	if err != nil {
		return nil, fmt.Errorf("vcluster: %w", err)
	}

	config, err := clientcmd.Load(raw)
	if err != nil {
		return nil, fmt.Errorf("parse vcluster kubeconfig: %w", err)
	}

	for _, cluster := range config.Clusters {
		cluster.Server = conn.Endpoint
		cluster.TLSServerName = InClusterServerName
	}

	out, err := clientcmd.Write(*config)
	if err != nil {
		return nil, fmt.Errorf("serialize vcluster kubeconfig: %w", err)
	}

	return out, nil
}

// Start is not supported for Helm-based vClusters (they run as pods).
func (p *KubernetesProvisioner) Start(_ context.Context, _ string) error {
	return fmt.Errorf(
		"start not supported for vCluster on Kubernetes (pods are always running): %w",
		clustererr.ErrOperationNotSupported,
	)
}

// Stop is not supported for Helm-based vClusters (they run as pods).
func (p *KubernetesProvisioner) Stop(_ context.Context, _ string) error {
	return fmt.Errorf("stop not supported for vCluster on Kubernetes (pods are always running): %w",
		clustererr.ErrOperationNotSupported)
}

// List returns all vCluster instances discovered by the SDK.
func (p *KubernetesProvisioner) List(ctx context.Context) ([]string, error) {
	logger := p.newLogger()

	vclusters, err := find.ListVClusters(ctx, p.hostContext, "", "", logger)
	if err != nil {
		return nil, fmt.Errorf("list vClusters: %w", err)
	}

	var names []string
	for _, vc := range vclusters {
		names = append(names, vc.Name)
	}

	return names, nil
}

// dumpNestedVClusterFailureDiagnostics is an opt-in (KSAIL_NESTED_DEBUG) diagnostic that dumps
// the vCluster namespace's pod states, events, and logs when the kubeconfig Secret never
// appears. It reveals why the vCluster control-plane pod fails to become Ready on a given host
// (image pull, scheduling, or crash). No-op unless the env var is set.
func (p *KubernetesProvisioner) dumpNestedVClusterFailureDiagnostics(
	ctx context.Context,
	namespace string,
) {
	nested.DumpFailureDiagnostics(ctx, p.hostClientset, namespace)
}

// vclusterReadyTimeout returns the readiness wait budget for nested vCluster
// instances, honoring the KSAIL_NESTED_READY_TIMEOUT override and falling back
// to vclusterWaitTimeout.
func vclusterReadyTimeout() time.Duration {
	return nested.ReadyTimeout(vclusterWaitTimeout)
}

// waitForKubeconfigSecret polls for the vc-<name> Secret until it contains
// the kubeconfig data, matching the approach used by the vCluster SDK itself.
func (p *KubernetesProvisioner) waitForKubeconfigSecret(
	ctx context.Context, clusterName, namespace string,
) ([]byte, error) {
	secretName := SecretPrefix + clusterName

	//nolint:wrapcheck // helper already wraps with "wait for kubeconfig secret" context
	return nested.WaitForKubeconfigSecret(
		ctx, p.hostClientset, namespace, secretName, KubeconfigSecretKey,
		vclusterWaitInterval, vclusterReadyTimeout(),
	)
}

// rewriteVClusterKubeconfig parses the vCluster-generated kubeconfig, rewrites the
// server URL to use the stable exposure address, and renames all entries for uniqueness.
func rewriteVClusterKubeconfig(
	kubeconfigBytes []byte,
	serverURL string,
	clusterName string,
) ([]byte, error) {
	config, err := clientcmd.Load(kubeconfigBytes)
	if err != nil {
		return nil, fmt.Errorf("parse vCluster kubeconfig: %w", err)
	}

	contextName := KubernetesContextName(clusterName)

	// Build a new config with renamed entries
	newConfig := clientcmdapi.NewConfig()
	newConfig.CurrentContext = contextName

	// Copy and rename cluster entries
	for _, cluster := range config.Clusters {
		newCluster := cluster.DeepCopy()
		newCluster.Server = serverURL
		newConfig.Clusters[contextName] = newCluster
	}

	// Copy and rename auth info (user) entries
	for _, authInfo := range config.AuthInfos {
		newConfig.AuthInfos[contextName] = authInfo.DeepCopy()
	}

	// Create the new context
	newConfig.Contexts[contextName] = &clientcmdapi.Context{
		Cluster:  contextName,
		AuthInfo: contextName,
	}

	out, err := clientcmd.Write(*newConfig)
	if err != nil {
		return nil, fmt.Errorf("serialize rewritten kubeconfig: %w", err)
	}

	return out, nil
}

// newHostGlobalFlags creates global flags configured for the host cluster.
func (p *KubernetesProvisioner) newHostGlobalFlags(namespace string) *flags.GlobalFlags {
	configPath, err := cliconfig.DefaultFilePath()
	if err != nil {
		configPath = ""
	}

	return &flags.GlobalFlags{
		Config:    configPath,
		Context:   p.hostContext,
		Namespace: namespace,
	}
}

func (p *KubernetesProvisioner) verifiedHelmDeleteFlags(
	ctx context.Context, namespace string,
) (*flags.GlobalFlags, error) {
	helmFlags := p.newHostGlobalFlags(namespace)
	// DeleteHelm loads the process kubeconfig. Resolve the same context before
	// deleting anything and check it against the provider that owns the grant.
	loader := clientcmd.NewNonInteractiveDeferredLoadingClientConfig(
		clientcmd.NewDefaultClientConfigLoadingRules(),
		&clientcmd.ConfigOverrides{CurrentContext: helmFlags.Context},
	)

	helmHost, err := loader.ClientConfig()
	if err != nil {
		return nil, fmt.Errorf("resolve vCluster Helm host: %w", err)
	}

	err = verifyHelmHost(ctx, p.restConfig, helmHost)
	if err != nil {
		return nil, err
	}

	if helmFlags.Context == "" {
		raw, err := loader.RawConfig()
		if err != nil {
			return nil, fmt.Errorf("read vCluster Helm context: %w", err)
		}

		helmFlags.Context = raw.CurrentContext
	}

	return helmFlags, nil
}

func verifyHelmHost(ctx context.Context, providerHost, helmHost *rest.Config) error {
	if !sameHelmAPIEndpoint(providerHost, helmHost) {
		return errHelmHostMismatch
	}

	request, err := http.NewRequestWithContext(ctx, http.MethodGet, helmHost.Host, nil)
	if err != nil {
		return fmt.Errorf("compare vCluster host connection: %w", err)
	}

	helmProxy, err := resolveHelmHostProxy(request, helmHost)
	if err != nil {
		return err
	}

	providerProxy, err := resolveHelmHostProxy(request, providerHost)
	if err != nil {
		return err
	}

	if helmProxy != providerProxy {
		return errHelmHostMismatch
	}

	return nil
}

func sameHelmAPIEndpoint(providerHost, helmHost *rest.Config) bool {
	return providerHost != nil && helmHost.Host == providerHost.Host &&
		helmHost.ServerName == providerHost.ServerName && helmHost.Insecure == providerHost.Insecure &&
		helmHost.CAFile == providerHost.CAFile && bytes.Equal(helmHost.CAData, providerHost.CAData)
}

func resolveHelmHostProxy(request *http.Request, host *rest.Config) (string, error) {
	proxy := host.Proxy
	if proxy == nil {
		proxy = http.ProxyFromEnvironment
	}

	server, err := proxy(request)
	if err != nil {
		return "", fmt.Errorf("resolve vCluster host proxy: %w", err)
	}

	if server == nil {
		return "", nil
	}

	return server.String(), nil
}

// newLogger creates a loft-sh/log Logger that writes to stdout.
func (p *KubernetesProvisioner) newLogger() loftlog.Logger {
	return loftlog.NewStreamLogger(os.Stdout, os.Stderr, logrus.InfoLevel)
}

// KubernetesContextName is the kubeconfig context a vCluster created on the Kubernetes provider
// is written under. It differs from the Docker driver's "vcluster-docker_<name>", so callers that
// resolve the created context must use this rather than the distribution default.
func KubernetesContextName(clusterName string) string {
	return "vcluster-" + clusterName
}

//nolint:funlen,cyclop // sequential setup with many error-checks and branches
func (p *KubernetesProvisioner) createNestedCluster(
	ctx context.Context, clusterName, namespace string,
) error {
	// Preserve the host kubeconfig's current-context (which MergeKubeconfig would otherwise
	// overwrite with the nested cluster) when the host is resolved from current-context. With an
	// explicit host context configured, leave the user pointed at the new nested cluster.
	restoreContext, err := k8s.PreserveCurrentContextUnlessExplicit(p.kubeconfigPath, p.hostContext)
	if err != nil {
		return fmt.Errorf("preserve host kubeconfig context: %w", err)
	}

	defer restoreContext()

	// Step 1: Pre-create the namespace with KSail labels so it is discoverable
	// via `ksail cluster list --provider Kubernetes`. Setting CreateNamespace: false
	// below prevents the Helm driver from creating it without our labels.
	nsObj := &corev1.Namespace{
		Name:   namespace,
		Labels: kubernetesprovider.CommonLabels(clusterName),
	}

	_, nsErr := p.hostClientset.CoreV1().Namespaces().Create(
		ctx, nsObj, metav1.CreateOptions{},
	)
	if nsErr != nil && !apierrors.IsAlreadyExists(nsErr) {
		return fmt.Errorf("pre-create vCluster namespace %s: %w", namespace, nsErr)
	}

	// Step 1b: Resolve a stable, server-side exposure (Gateway → NodePort) for the vCluster API
	// server. The LoadBalancer tier is skipped to avoid the host LB controller (e.g. K3s
	// klipper-lb) binding the API server port on the node. The Service targets the vCluster pods,
	// which the Helm release creates; the address is resolved up-front for the proxy cert SANs.
	exposure, err := p.k8sProvider.ResolveExposure(
		ctx, p.dynamicClient,
		kubernetesprovider.APIExposureSpec{
			ClusterName:      clusterName,
			Namespace:        namespace,
			BackendSelector:  map[string]string{"app": "vcluster", "release": clusterName},
			APIPort:          vclusterAPIServerPort,
			GatewayClassName: p.gatewayClassName,
			HostAddress:      p.restConfig.Host,
			SkipLoadBalancer: true,
		},
	)
	if err != nil {
		return fmt.Errorf("expose vCluster API server: %w", exposure.CleanupOnFailure(ctx, err))
	}

	// Step 2: Deploy the vCluster Helm chart
	opts := &cli.CreateOptions{
		ChartVersion:    vclusterconfigmanager.ChartVersion(),
		ChartName:       "vcluster",
		ChartRepo:       "https://charts.loft.sh",
		Connect:         false,
		CreateNamespace: false,
	}

	// Resolve the storage precedence (explicit vcluster.yaml > host StorageClass auto-detect >
	// emptyDir default) before deploying. This fails fast if the user requested persistent
	// storage the host cannot provide, and otherwise decides whether to force emptyDir.
	disablePersistence, err := resolvePersistenceDisabled(ctx, p.hostClientset, p.valuesPath)
	if err != nil {
		return fmt.Errorf("resolve vCluster persistence: %w", exposure.CleanupOnFailure(ctx, err))
	}

	valuesFiles, cleanup, err := buildValuesFiles(
		p.valuesPath, p.disableFlannel, exposure.Address, disablePersistence,
	)
	if err != nil {
		return fmt.Errorf("prepare values files: %w", exposure.CleanupOnFailure(ctx, err))
	}
	defer cleanup()

	opts.Values = valuesFiles

	globalFlags := p.newHostGlobalFlags(namespace)
	logger := p.newLogger()

	_, _ = fmt.Fprintf(os.Stdout,
		"► creating vCluster %q in namespace %s on host context %s\n",
		clusterName, namespace, p.hostContext,
	)

	err = cli.CreateHelm(ctx, opts, globalFlags, clusterName, logger)
	if err != nil {
		return fmt.Errorf("create vCluster via Helm: %w", exposure.CleanupOnFailure(ctx, err))
	}

	// Step 3: Wait for the kubeconfig Secret to appear
	_, _ = fmt.Fprintln(os.Stdout, "► waiting for vCluster kubeconfig secret")

	kubeconfigData, err := p.waitForKubeconfigSecret(ctx, clusterName, namespace)
	if err != nil {
		p.dumpNestedVClusterFailureDiagnostics(ctx, namespace)

		return fmt.Errorf("get kubeconfig secret: %w", exposure.CleanupOnFailure(ctx, err))
	}

	// Step 4: Rewrite kubeconfig to point at the stable exposure address.
	contextName := KubernetesContextName(clusterName)

	rewrittenKubeconfig, err := rewriteVClusterKubeconfig(
		kubeconfigData, exposure.ServerURL(), clusterName,
	)
	if err != nil {
		return fmt.Errorf("rewrite vCluster kubeconfig: %w", exposure.CleanupOnFailure(ctx, err))
	}

	// Step 5: Verify the saved endpoint is ready before publishing its kubeconfig.
	_, _ = fmt.Fprintln(os.Stdout, "► waiting for vCluster API server")

	err = mergeReadyVClusterKubeconfig(
		ctx, p.kubeconfigPath, rewrittenKubeconfig, vclusterWaitInterval, vclusterReadyTimeout(),
	)
	if err != nil {
		p.dumpNestedVClusterFailureDiagnostics(ctx, namespace)

		return fmt.Errorf("publish vCluster kubeconfig: %w", exposure.CleanupOnFailure(ctx, err))
	}

	_, _ = fmt.Fprintf(os.Stdout, "✓ vCluster %q ready (context: %s)\n", clusterName, contextName)

	return nil
}

func (p *KubernetesProvisioner) deleteNestedCluster(
	ctx context.Context, clusterName, namespace string, helmFlags *flags.GlobalFlags,
) error {
	err := p.k8sProvider.RevokeNestedAPIGrant(ctx, namespace)
	if err != nil {
		return fmt.Errorf("revoke nested API before deletion: %w", err)
	}

	deleteOpts := &cli.DeleteOptions{
		DeleteNamespace: true,
		DeleteContext:   true,
		IgnoreNotFound:  true,
	}

	logger := p.newLogger()

	_, _ = fmt.Fprintf(
		os.Stdout,
		"► deleting vCluster %q from namespace %s\n",
		clusterName,
		namespace,
	)

	// platformClient is nil — no platform integration for local clusters.
	err = cli.DeleteHelm(ctx, nil, deleteOpts, helmFlags, clusterName, logger)
	if err != nil {
		return fmt.Errorf("delete vCluster via Helm: %w", err)
	}

	// Clean up kubeconfig entries
	contextName := KubernetesContextName(clusterName)
	_ = k8s.CleanupKubeconfig(p.kubeconfigPath, contextName, contextName, contextName, os.Stdout)

	_, _ = fmt.Fprintf(os.Stdout, "✓ vCluster %q deleted\n", clusterName)

	return nil
}
