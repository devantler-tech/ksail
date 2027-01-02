package vclusterprovisioner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	ksailhelm "github.com/devantler-tech/ksail/v7/pkg/client/helm"
	kubernetesprovider "github.com/devantler-tech/ksail/v7/pkg/svc/provider/kubernetes"
	"github.com/loft-sh/vcluster/pkg/cli"
	"github.com/loft-sh/vcluster/pkg/cli/find"
	"github.com/loft-sh/vcluster/pkg/cli/localkubernetes"
	loftkube "github.com/loft-sh/vcluster/pkg/platform/kube"
	"github.com/loft-sh/vcluster/pkg/util/translate"
	helmaction "helm.sh/helm/v4/pkg/action"
	helmkube "helm.sh/helm/v4/pkg/kube"
	"helm.sh/helm/v4/pkg/release/common"
	helmrelease "helm.sh/helm/v4/pkg/release/v1"
	helmdriver "helm.sh/helm/v4/pkg/storage/driver"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/discovery/cached/memory"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/restmapper"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

var (
	errNestedVClusterDeletionPrevented = errors.New("vCluster deletion is prevented")
	errNestedHelmKubeconfigUnavailable = errors.New(
		"the vCluster Helm client uses the provider REST configuration",
	)
	errNestedVClusterNamespaceIdentity = errors.New("the vCluster namespace UID is unavailable")
	errNestedVClusterReleaseIdentity   = errors.New(
		"the stored release identity does not match the vCluster",
	)
	errNestedVClusterReleaseRestored = errors.New(
		"the vCluster release reappeared during cleanup",
	)
)

const (
	vclusterChartName              = "vcluster"
	vclusterDeletionPreventedValue = "true"
)

// The vCluster SDK's DeleteHelm reloads the process kubeconfig. Use the same
// provider connection as the firewall grant throughout release discovery,
// uninstall, and cleanup, including when KSail runs inside a cluster.
func (p *KubernetesProvisioner) deleteNestedHelmRelease(
	ctx context.Context,
	name, namespace string,
) error {
	hostConfig := rest.CopyConfig(p.restConfig)

	host, err := loftkube.NewForConfig(hostConfig)
	if err != nil {
		return fmt.Errorf("create vCluster deletion host client: %w", err)
	}

	releases, err := nestedVClusterControllers(ctx, host, namespace)
	if err != nil {
		return err
	}

	blocked, found := releases[name]
	if blocked {
		return fmt.Errorf("%w: %q", errNestedVClusterDeletionPrevented, name)
	}

	helmConfig, err := nestedHelmActionConfig(hostConfig, namespace)
	if err != nil {
		return err
	}

	stored, err := storedNestedVClusterRelease(helmConfig, name, namespace)
	if !found && errors.Is(err, helmdriver.ErrReleaseNotFound) {
		return p.deleteUninstalledVCluster(ctx, name, namespace, len(releases) != 0)
	}

	if err != nil {
		return err
	}

	err = checkVClusterPlatformDeletion(ctx, host, name, namespace)
	if err != nil {
		return err
	}

	namespaceUID, err := nestedVClusterNamespaceUID(ctx, host, namespace)
	if err != nil {
		return err
	}

	return p.uninstallNestedVCluster(ctx, host, helmConfig, stored, namespaceUID)
}

// deleteUninstalledVCluster removes what a create that failed before the chart was installed left.
// The namespace stays while another vCluster runs in it.
func (p *KubernetesProvisioner) deleteUninstalledVCluster(
	ctx context.Context, name, namespace string, shared bool,
) error {
	if shared {
		return p.revokeVClusterGrant(ctx, namespace)
	}

	err := p.k8sProvider.RevokeNestedAPIGrantForNamespaceDeletion(ctx, namespace, name)
	if err != nil {
		return fmt.Errorf("revoke nested API before namespace deletion: %w", err)
	}

	return p.deleteLeftoverNamespace(ctx, name, namespace)
}

func nestedVClusterNamespaceUID(
	ctx context.Context,
	host kubernetes.Interface,
	namespace string,
) (types.UID, error) {
	selected, err := host.CoreV1().Namespaces().Get(ctx, namespace, metav1.GetOptions{})
	if apierrors.IsForbidden(err) {
		// A namespace-scoped caller can still uninstall the exact release.
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("verify vCluster namespace before uninstall: %w", err)
	}

	if selected.UID == "" {
		return "", fmt.Errorf(
			"verify vCluster namespace before uninstall: %w",
			errNestedVClusterNamespaceIdentity,
		)
	}

	return selected.UID, nil
}

func storedNestedVClusterRelease(
	cfg *helmaction.Configuration,
	name, namespace string,
) (*helmrelease.Release, error) {
	stored, err := cfg.Releases.Last(name)
	if apierrors.IsNotFound(err) {
		err = helmdriver.ErrReleaseNotFound
	}

	if err != nil {
		return nil, fmt.Errorf("read vCluster Helm release %q: %w", name, err)
	}

	release, ok := stored.(*helmrelease.Release)
	if !ok || release.Info == nil || release.Name != name || release.Namespace != namespace ||
		release.Chart == nil || release.Chart.Metadata == nil ||
		release.Chart.Metadata.Name != vclusterChartName {
		return nil, fmt.Errorf("%q in %q: %w", name, namespace, errNestedVClusterReleaseIdentity)
	}

	return release, nil
}

func nestedVClusterControllers(
	ctx context.Context, host kubernetes.Interface, namespace string,
) (map[string]bool, error) {
	list := metav1.ListOptions{LabelSelector: find.VirtualClusterSelector}

	statefulSets, err := host.AppsV1().StatefulSets(namespace).List(ctx, list)
	if err != nil {
		return nil, fmt.Errorf("list vCluster StatefulSets in %s: %w", namespace, err)
	}

	deployments, err := host.AppsV1().Deployments(namespace).List(ctx, list)
	if err != nil {
		return nil, fmt.Errorf("list vCluster Deployments in %s: %w", namespace, err)
	}

	releases := make(map[string]bool)

	record := func(metadata metav1.ObjectMeta) {
		name := metadata.Labels["release"]
		if name != "" {
			releases[name] = releases[name] ||
				metadata.Annotations[find.NonDeletableAnnotation] == vclusterDeletionPreventedValue
		}
	}

	for _, workload := range statefulSets.Items {
		record(workload.ObjectMeta)
	}

	for _, workload := range deployments.Items {
		record(workload.ObjectMeta)
	}

	return releases, nil
}

func checkVClusterPlatformDeletion(
	ctx context.Context, host loftkube.Interface, name, namespace string,
) error {
	instances, err := host.Loft().
		StorageV1().
		VirtualClusterInstances("").
		List(ctx, metav1.ListOptions{
			FieldSelector: "metadata.name=" + name,
		})
	if apierrors.IsNotFound(err) || apierrors.IsForbidden(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("check vCluster platform deletion protection: %w", err)
	}

	for _, instance := range instances.Items {
		ref := instance.Spec.ClusterRef
		if ref.Namespace == namespace && ref.VirtualCluster == name &&
			instance.Annotations[find.NonDeletableAnnotation] == vclusterDeletionPreventedValue {
			return fmt.Errorf("%w: %q", errNestedVClusterDeletionPrevented, name)
		}
	}

	return nil
}

func (p *KubernetesProvisioner) revokeVClusterGrant(ctx context.Context, namespace string) error {
	err := p.k8sProvider.RevokeNestedAPIGrant(ctx, namespace)
	if err != nil {
		return fmt.Errorf("revoke nested API before deletion: %w", err)
	}

	return nil
}

func (p *KubernetesProvisioner) uninstallNestedVCluster(
	ctx context.Context, host kubernetes.Interface, helmConfig *helmaction.Configuration,
	release *helmrelease.Release, namespaceUID types.UID,
) error {
	name, namespace := release.Name, release.Namespace
	getValues := helmaction.NewGetValues(helmConfig)
	getValues.AllValues = true
	getValues.Version = release.Version

	values, err := getValues.Run(name)
	if err != nil {
		return fmt.Errorf("read vCluster Helm release before deletion: %w", err)
	}

	err = p.revokeVClusterGrant(ctx, namespace)
	if err != nil {
		return err
	}

	if release.Info.Status != common.StatusUninstalled {
		_, _ = fmt.Fprintf(os.Stdout, "► deleting vCluster %q from namespace %s\n", name, namespace)

		err = runNestedHelmUninstall(ctx, helmConfig, name)
		if err != nil {
			return err
		}
	}

	err = verifyNestedVClusterUninstalled(helmConfig, release)
	if err != nil {
		return err
	}

	return p.cleanupNestedVCluster(ctx, host, helmConfig, release, namespaceUID, values)
}

func verifyNestedVClusterUninstalled(
	cfg *helmaction.Configuration, release *helmrelease.Release,
) error {
	current, err := storedNestedVClusterRelease(cfg, release.Name, release.Namespace)
	if err != nil {
		return err
	}

	if current.Info.Status != common.StatusUninstalled ||
		current.Version != release.Version || !current.Info.FirstDeployed.Equal(release.Info.FirstDeployed) {
		return fmt.Errorf(
			"%q in %q: %w",
			release.Name,
			release.Namespace,
			errNestedVClusterReleaseRestored,
		)
	}

	return nil
}

func runNestedHelmUninstall(ctx context.Context, cfg *helmaction.Configuration, name string) error {
	uninstall := helmaction.NewUninstall(cfg)
	// Keep the values and the uninstalled status until ancillary cleanup succeeds.
	uninstall.KeepHistory = true
	uninstall.Timeout = ksailhelm.DefaultTimeout
	uninstall.WaitStrategy = helmkube.HookOnlyStrategy
	uninstall.WaitOptions = []helmkube.WaitOption{helmkube.WithWaitContext(ctx)}

	_, err := uninstall.Run(name)
	if err != nil {
		return fmt.Errorf("uninstall vCluster Helm release: %w", err)
	}

	return nil
}

func (p *KubernetesProvisioner) cleanupNestedVCluster(
	ctx context.Context, host kubernetes.Interface, helmConfig *helmaction.Configuration,
	release *helmrelease.Release, namespaceUID types.UID, values map[string]any,
) error {
	name, namespace := release.Name, release.Namespace

	logger := p.newLogger()
	if p.hostContext != "" {
		proxyName := find.VClusterConnectBackgroundProxyName(name, namespace, p.hostContext)
		_ = localkubernetes.CleanupBackgroundProxy(proxyName, logger)
	}

	err := deleteNestedVClusterPriorityClasses(ctx, host, name, namespace)
	if err != nil {
		return err
	}

	syncNamespaces, _, _ := unstructured.NestedBool(
		values,
		"sync",
		"toHost",
		"namespaces",
		"enabled",
	)
	if syncNamespaces {
		hostConfig := rest.CopyConfig(p.restConfig)

		syncHost, err := kubernetes.NewForConfig(hostConfig)
		if err != nil {
			return fmt.Errorf("create vCluster synced namespace client: %w", err)
		}

		err = cli.CleanupSyncedNamespaces(ctx, namespace, name, hostConfig, syncHost, logger)
		if err != nil {
			return fmt.Errorf("clean up vCluster synced namespaces: %w", err)
		}
	}

	releases, err := nestedVClusterControllers(ctx, host, namespace)
	if err != nil {
		return err
	}

	// A successful Helm uninstall can leave its workload terminating.
	delete(releases, name)

	err = verifyNestedVClusterUninstalled(helmConfig, release)
	if err != nil {
		return err
	}

	if len(releases) != 0 || namespaceUID == "" {
		return cleanupRetainedVClusterNamespace(ctx, host, helmConfig, release)
	}

	// Namespace deletion also removes the CoreDNS objects managed separately from the chart.
	return deleteNestedVClusterNamespace(ctx, host, namespace, namespaceUID)
}

func cleanupRetainedVClusterNamespace(
	ctx context.Context,
	host kubernetes.Interface,
	helmConfig *helmaction.Configuration,
	release *helmrelease.Release,
) error {
	err := purgeUninstalledNestedVClusterHistory(ctx, host, helmConfig, release)
	if err != nil {
		return err
	}

	_, _ = fmt.Fprintf(
		os.Stderr,
		"warning: kept vCluster namespace %q. Check for remaining Service/%s and CoreDNS resources.\n",
		release.Namespace,
		kubernetesprovider.APIServiceName,
	)

	return nil
}

func deleteNestedVClusterPriorityClasses(
	ctx context.Context, host kubernetes.Interface, name, namespace string,
) error {
	classes := host.SchedulingV1().PriorityClasses()
	marker := translate.MarkerLabel + "=" + translate.SafeConcatName(namespace, "x", name)

	owned, err := classes.List(ctx, metav1.ListOptions{LabelSelector: marker})
	if apierrors.IsForbidden(err) {
		return nil
	}

	if err != nil {
		return fmt.Errorf("list vCluster PriorityClasses: %w", err)
	}

	for _, class := range owned.Items {
		err = classes.Delete(ctx, class.Name, metav1.DeleteOptions{
			Preconditions: &metav1.Preconditions{UID: &class.UID},
		})
		if err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete vCluster PriorityClass: %w", err)
		}
	}

	return nil
}

func deleteNestedVClusterNamespace(
	ctx context.Context,
	host kubernetes.Interface,
	name string,
	uid types.UID,
) error {
	if uid == "" {
		return fmt.Errorf(
			"delete vCluster namespace %q: %w",
			name,
			errNestedVClusterNamespaceIdentity,
		)
	}

	err := host.CoreV1().Namespaces().Delete(ctx, name, metav1.DeleteOptions{
		Preconditions: &metav1.Preconditions{UID: &uid},
	})
	if err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("delete vCluster namespace: %w", err)
	}

	return nil
}

func nestedHelmActionConfig(
	host *rest.Config,
	namespace string,
) (*helmaction.Configuration, error) {
	driver := strings.ToLower(strings.TrimSpace(os.Getenv("HELM_DRIVER")))

	err := ksailhelm.ValidateKubernetesReleaseStorageDriver(driver)
	if err != nil {
		return nil, fmt.Errorf("configure nested Helm release storage: %w", err)
	}

	discover, err := discovery.NewDiscoveryClientForConfig(host)
	if err != nil {
		return nil, fmt.Errorf("create nested Helm discovery client: %w", err)
	}

	getter := nestedHelmClientGetter{
		host:      host,
		namespace: namespace,
		discovery: memory.NewMemCacheClient(discover),
	}

	cfg := new(helmaction.Configuration)

	err = cfg.Init(getter, namespace, driver)
	if err != nil {
		return nil, fmt.Errorf("configure nested Helm release: %w", err)
	}

	return cfg, nil
}

type nestedHelmClientGetter struct {
	host      *rest.Config
	namespace string
	discovery discovery.CachedDiscoveryInterface
}

func (g nestedHelmClientGetter) ToRESTConfig() (*rest.Config, error) {
	return g.ClientConfig()
}

func (g nestedHelmClientGetter) ToDiscoveryClient() (discovery.CachedDiscoveryInterface, error) {
	return g.discovery, nil
}

func (g nestedHelmClientGetter) ToRESTMapper() (meta.RESTMapper, error) {
	return restmapper.NewDeferredDiscoveryRESTMapper(g.discovery), nil
}

func (g nestedHelmClientGetter) ToRawKubeConfigLoader() clientcmd.ClientConfig {
	return g
}

func (g nestedHelmClientGetter) ClientConfig() (*rest.Config, error) {
	return rest.CopyConfig(g.host), nil
}

func (g nestedHelmClientGetter) Namespace() (string, bool, error) {
	return g.namespace, true, nil
}

func (g nestedHelmClientGetter) RawConfig() (clientcmdapi.Config, error) {
	return clientcmdapi.Config{}, errNestedHelmKubeconfigUnavailable
}

func (g nestedHelmClientGetter) ConfigAccess() clientcmd.ConfigAccess {
	return nil
}
