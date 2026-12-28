package helm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"strconv"
	"strings"
	"time"

	helmv4action "helm.sh/helm/v4/pkg/action"
	helmv4cli "helm.sh/helm/v4/pkg/cli"
	helmv4kube "helm.sh/helm/v4/pkg/kube"
	helmv4postrenderer "helm.sh/helm/v4/pkg/postrenderer"
	helmv4registry "helm.sh/helm/v4/pkg/registry"
	helmv4release "helm.sh/helm/v4/pkg/release"
	v1 "helm.sh/helm/v4/pkg/release/v1"
	helmv4driver "helm.sh/helm/v4/pkg/storage/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
)

const (
	// DefaultTimeout defines the fallback Helm chart installation timeout.
	DefaultTimeout = 5 * time.Minute
)

// ValidateKubernetesReleaseStorageDriver rejects Helm backends whose release
// records have no Kubernetes UID. Identity-bound lifecycle operations must run
// only with Secret or ConfigMap storage so they can distinguish a same-name
// replacement from the release incarnation KSail actually mutated.
func ValidateKubernetesReleaseStorageDriver(driver string) error {
	driver = normalizeReleaseStorageDriver(driver)
	switch {
	case driver == "", driver == "secret", driver == "secrets", isConfigMapReleaseStorage(driver):
		return nil
	default:
		return fmt.Errorf("%w: %q", ErrReleaseStorageDriverUnsupported, driver)
	}
}

// isConfigMapReleaseStorage reports whether a normalized HELM_DRIVER value selects ConfigMap
// release storage.
func isConfigMapReleaseStorage(driver string) bool {
	return driver == "configmap" || driver == "configmaps"
}

func normalizeReleaseStorageDriver(driver string) string {
	return strings.ToLower(strings.TrimSpace(driver))
}

func configuredReleaseStorageDriver() string {
	return normalizeReleaseStorageDriver(os.Getenv("HELM_DRIVER"))
}

// usesKubernetesReleaseStorage reports whether Helm keeps its releases in
// Secrets or ConfigMaps.
func usesKubernetesReleaseStorage() bool {
	return ValidateKubernetesReleaseStorageDriver(configuredReleaseStorageDriver()) == nil
}

// Client represents the default helm implementation used by KSail.
type Client struct {
	actionConfig *helmv4action.Configuration
	settings     *helmv4cli.EnvSettings
	kubeConfig   string
	kubeContext  string
	debugLog     func(string, ...any)
}

var _ Interface = (*Client)(nil)

// NewClient creates a Helm client using the provided kubeconfig and context.
func NewClient(kubeConfig, kubeContext string) (*Client, error) {
	return newClient(kubeConfig, kubeContext, nil)
}

// NewTemplateOnlyClient creates a Helm client for templating operations only.
// It does not require a kubeconfig and cannot perform install/uninstall operations.
// Use this for extracting images from charts in CI environments without cluster access.
func NewTemplateOnlyClient() (*Client, error) {
	settings := helmv4cli.New()
	actionConfig := new(helmv4action.Configuration)

	// Initialize with a no-op kube client for templating-only operations
	actionConfig.KubeClient = &helmv4kube.Client{}
	actionConfig.Releases = nil // Not needed for templating

	// Initialize registry client so OCI chart references (oci://) can be resolved
	registryClient, err := helmv4registry.NewClient()
	if err != nil {
		return nil, fmt.Errorf("failed to create registry client for template client: %w", err)
	}

	actionConfig.RegistryClient = registryClient

	return &Client{
		actionConfig: actionConfig,
		settings:     settings,
		kubeConfig:   "",
		kubeContext:  "",
		debugLog:     func(string, ...any) {},
	}, nil
}

func newClient(
	kubeConfig, kubeContext string,
	debug func(string, ...any),
) (*Client, error) {
	// Initialize Helm v4 settings and action configuration
	debugLog := debug
	if debugLog == nil {
		debugLog = func(string, ...any) {}
	}

	settings := helmv4cli.New()

	if kubeConfig != "" {
		settings.KubeConfig = kubeConfig
	}

	if kubeContext != "" {
		settings.KubeContext = kubeContext
	}

	actionConfig := new(helmv4action.Configuration)

	initErr := initActionConfig(actionConfig, settings.RESTClientGetter(), settings.Namespace())
	if initErr != nil {
		return nil, fmt.Errorf("failed to initialize helm v4 action config: %w", initErr)
	}

	return &Client{
		actionConfig: actionConfig,
		settings:     settings,
		kubeConfig:   kubeConfig,
		kubeContext:  kubeContext,
		debugLog:     debugLog,
	}, nil
}

// RefreshDiscovery invalidates cached Kubernetes API discovery so subsequent
// operations observe CRDs (and other API resources) registered since the client
// was created. See the Interface documentation for why this is required for
// multi-chart installs that separate CRDs from the resources that use them.
func (c *Client) RefreshDiscovery() error {
	// Drop the on-disk discovery cache shared across RESTClientGetter instances
	// for this cluster, so a freshly built RESTMapper re-reads it from the API.
	// Fail fast if the discovery client can't be built rather than proceeding with a
	// possibly stale cache (which would resurface the CRD/RESTMapper race downstream).
	discoveryClient, err := c.settings.RESTClientGetter().ToDiscoveryClient()
	if err != nil {
		return fmt.Errorf("get discovery client for cache invalidation: %w", err)
	}

	discoveryClient.Invalidate()

	// Rebuild settings to obtain a RESTClientGetter with a fresh, unmemoized
	// RESTMapper. genericclioptions.ConfigFlags memoizes both its discovery
	// client and REST mapper, so reusing the existing getter would keep serving
	// the stale in-memory mapping even after the on-disk cache is invalidated.
	// Preserve the current namespace so this only refreshes discovery and does
	// not reset behavioral config set elsewhere (e.g. via SetNamespace).
	namespace := c.settings.Namespace()

	settings := helmv4cli.New()
	if c.kubeConfig != "" {
		settings.KubeConfig = c.kubeConfig
	}

	if c.kubeContext != "" {
		settings.KubeContext = c.kubeContext
	}

	settings.SetNamespace(namespace)

	c.settings = settings

	initErr := initActionConfig(c.actionConfig, settings.RESTClientGetter(), settings.Namespace())
	if initErr != nil {
		return fmt.Errorf("reinitialize helm action config after discovery refresh: %w", initErr)
	}

	return nil
}

// InstallChart installs a Helm chart using the provided specification.
func (c *Client) InstallChart(ctx context.Context, spec *ChartSpec) (*ReleaseInfo, error) {
	return c.installRelease(ctx, spec, false)
}

// InstallOrUpgradeChart upgrades a Helm chart when present and installs it otherwise.
func (c *Client) InstallOrUpgradeChart(ctx context.Context, spec *ChartSpec) (*ReleaseInfo, error) {
	return c.installRelease(ctx, spec, true)
}

// TemplateChart renders a Helm chart's templates without installing it.
// Configured API-version migrations use server dry-run and may require cluster access.
// That dry run skips Helm ownership validation with TakeOwnership; callers must
// validate ownership before writing resources managed outside the release.
// It returns the rendered YAML manifests as a string.
// This is useful for extracting container images from charts.
func (c *Client) TemplateChart(ctx context.Context, spec *ChartSpec) (string, error) {
	if spec == nil {
		return "", errChartSpecRequired
	}

	ctxErr := ctx.Err()
	if ctxErr != nil {
		return "", fmt.Errorf("template chart context cancelled: %w", ctxErr)
	}

	client, err := c.templateInstall(spec)
	if err != nil {
		return "", err
	}

	chart, vals, err := c.loadChartAndValues(ctx, spec, client)
	if err != nil {
		return "", fmt.Errorf("load chart and values: %w", err)
	}

	rel, err := client.RunWithContext(ctx, chart, vals)
	if err != nil {
		return "", fmt.Errorf("template chart %q: %w", spec.ChartName, err)
	}

	accessor, accErr := helmv4release.NewAccessor(rel)
	if accErr != nil {
		return "", fmt.Errorf("create release accessor: %w", accErr)
	}

	return accessor.Manifest(), nil
}

// UninstallRelease removes a Helm release by name within the provided namespace.
func (c *Client) UninstallRelease(ctx context.Context, releaseName, namespace string) error {
	if releaseName == "" {
		return errReleaseNameRequired
	}

	ctxErr := ctx.Err()
	if ctxErr != nil {
		return fmt.Errorf("uninstall release context cancelled: %w", ctxErr)
	}

	cleanup, err := c.switchNamespace(namespace)
	if err != nil {
		return err
	}

	defer cleanup()

	client := helmv4action.NewUninstall(c.actionConfig)
	client.KeepHistory = false
	client.WaitStrategy = helmv4kube.HookOnlyStrategy
	client.Timeout = DefaultTimeout

	waitContext, cancel := context.WithTimeout(ctx, DefaultTimeout)
	defer cancel()

	client.WaitOptions = []helmv4kube.WaitOption{helmv4kube.WithWaitContext(waitContext)}

	_, uninstallErr := client.Run(releaseName)
	if uninstallErr != nil {
		// Helm drops the cancellation from its error when it comes before its watcher has started.
		ctxErr = ctx.Err()
		if ctxErr != nil && !errors.Is(uninstallErr, ctxErr) {
			uninstallErr = fmt.Errorf("%w: %w", ctxErr, uninstallErr)
		}

		return fmt.Errorf("uninstall release %q: %w", releaseName, uninstallErr)
	}

	return nil
}

// ReleaseExists checks whether the latest Helm release revision with the given
// name is deployed in the specified namespace. Failed, pending, uninstalled,
// and superseded history must not be treated as a live component.
func (c *Client) ReleaseExists(
	ctx context.Context,
	releaseName, namespace string,
) (bool, error) {
	if releaseName == "" {
		return false, errReleaseNameRequired
	}

	if usesKubernetesReleaseStorage() {
		return c.latestStoredReleaseDeployed(ctx, releaseName, namespace)
	}

	return c.latestReleaseDeployed(releaseName, namespace)
}

// ListReleases returns the latest revision of every Helm release across all
// namespaces and statuses. Use this instead of multiple ReleaseExists calls to
// reduce API roundtrips when detecting many components at once.
func (c *Client) ListReleases(ctx context.Context) ([]ReleaseInfo, error) {
	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("list releases context cancelled: %w", err)
	}

	if c.actionConfig == nil || c.actionConfig.Releases == nil {
		return nil, errListReleasesUnsupported
	}

	driver := configuredReleaseStorageDriver()
	if ValidateKubernetesReleaseStorageDriver(driver) == nil {
		return c.listStoredReleases(ctx, driver)
	}

	return c.listReleasesWithHelm(driver)
}

// GetReleaseStorageLabels returns a matching Flux HelmRelease's ownership
// labels, or the latest Helm storage object's labels when Flux does not own
// the release. Flux need not label Helm storage, so inspect its declared owner
// before assuming that ordinary Helm labels mean KSail ownership. Argo CD writes
// no Helm records at all, so when an in-cluster Argo CD Application tracks any
// object of the release, the storage labels also carry [ArgoCDManagedByLabel].
// The storage backend is determined by the HELM_DRIVER
// environment variable: "configmap"/"configmaps" queries ConfigMaps, "memory"
// always returns ErrNoReleaseStorage (no Kubernetes objects), and the default
// queries Secrets. Returns (nil, ErrNoReleaseStorage) when no matching storage
// objects exist.
func (c *Client) GetReleaseStorageLabels(
	ctx context.Context,
	releaseName, namespace string,
) (map[string]string, error) {
	if releaseName == "" {
		return nil, errReleaseNameRequired
	}

	if namespace == "" {
		namespace = c.settings.Namespace()
	}

	err := ValidateKubernetesReleaseStorageDriver(configuredReleaseStorageDriver())
	if err != nil {
		return nil, err
	}

	// Every request below only reads, so a dropped answer is worth another try.
	return retryDroppedRead(ctx, func() (map[string]string, error) {
		return c.readReleaseStorageLabels(ctx, releaseName, namespace)
	})
}

// GetReleaseStorageMetadata returns labels and the Kubernetes UID from the
// latest Helm release storage object (Secret or ConfigMap).
func (c *Client) GetReleaseStorageMetadata(
	ctx context.Context,
	releaseName, namespace string,
) (*ReleaseStorageMetadata, error) {
	if releaseName == "" {
		return nil, errReleaseNameRequired
	}

	if namespace == "" {
		namespace = c.settings.Namespace()
	}

	driver := configuredReleaseStorageDriver()

	err := ValidateKubernetesReleaseStorageDriver(driver)
	if err != nil {
		return nil, err
	}

	restConfig, err := c.settings.RESTClientGetter().ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("get REST config for release storage labels: %w", err)
	}

	client, err := metadata.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create metadata client for release storage labels: %w", err)
	}

	selector := fmt.Sprintf("name=%s,owner=helm", releaseName)

	return fetchReleaseStorageMetadata(ctx, client, driver, namespace, selector)
}

// GetReleaseValues returns the user-supplied values for the latest revision of
// the named release. It reinitialises the action configuration to the target
// namespace (same pattern as ListReleases) and restores it afterwards.
func (c *Client) GetReleaseValues(
	ctx context.Context,
	releaseName, namespace string,
) (map[string]any, error) {
	if releaseName == "" {
		return nil, errReleaseNameRequired
	}

	if c.actionConfig == nil || c.actionConfig.Releases == nil {
		return nil, errGetReleaseValuesUnsupported
	}

	err := ctx.Err()
	if err != nil {
		return nil, fmt.Errorf("get release values context cancelled: %w", err)
	}

	revision, err := c.latestReleaseRevision(ctx, releaseName, namespace)
	if err != nil {
		return nil, fmt.Errorf("get release values for %s/%s: %w", namespace, releaseName, err)
	}

	cleanup, err := c.switchNamespace(namespace)
	if err != nil {
		return nil, err
	}

	defer cleanup()

	getValues := helmv4action.NewGetValues(c.actionConfig)
	getValues.Version = revision

	values, err := getValues.Run(releaseName)
	if err != nil {
		return nil, fmt.Errorf("get release values for %s/%s: %w", namespace, releaseName, err)
	}

	return values, nil
}

func (c *Client) readReleaseStorageLabels(
	ctx context.Context,
	releaseName, namespace string,
) (map[string]string, error) {
	labels, err := c.fluxReleaseOwnershipLabels(ctx, releaseName, namespace)
	if !errors.Is(err, errFluxReleaseNotOwned) {
		return labels, err
	}

	stored, err := c.GetReleaseStorageMetadata(ctx, releaseName, namespace)
	if err != nil {
		return nil, err
	}

	if _, labelled := stored.Labels[ArgoCDManagedByLabel]; labelled {
		return stored.Labels, nil
	}

	// Argo CD writes no Helm records, so an Application that adopted this release leaves its
	// record unlabelled: ask Argo CD whether it tracks the release's objects.
	argoLabels, err := c.argoCDReleaseOwnershipLabels(ctx, releaseName, namespace)
	if errors.Is(err, errArgoCDReleaseNotOwned) {
		return stored.Labels, nil
	}

	if err != nil {
		return nil, err
	}

	owned := make(map[string]string, len(stored.Labels)+len(argoLabels))
	maps.Copy(owned, stored.Labels)
	maps.Copy(owned, argoLabels)

	return owned, nil
}

// latestStoredReleaseDeployed reads the latest revision's status from the
// labels of its storage object. Helm's own history downloads and decodes every
// retained revision, each up to 1 MB.
func (c *Client) latestStoredReleaseDeployed(
	ctx context.Context,
	releaseName, namespace string,
) (bool, error) {
	latest, err := c.GetReleaseStorageMetadata(ctx, releaseName, namespace)
	if errors.Is(err, ErrNoReleaseStorage) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("failed to check release history for %q: %w", releaseName, err)
	}

	return strings.EqualFold(latest.Labels["status"], "deployed"), nil
}

// latestReleaseDeployed reads the latest revision's status through Helm, for
// storage drivers that keep no Kubernetes objects.
func (c *Client) latestReleaseDeployed(releaseName, namespace string) (bool, error) {
	cleanup, err := c.switchNamespace(namespace)
	if err != nil {
		return false, err
	}

	defer cleanup()

	histClient := helmv4action.NewHistory(c.actionConfig)

	releases, err := histClient.Run(releaseName)
	if err != nil {
		if errors.Is(err, helmv4driver.ErrReleaseNotFound) {
			return false, nil
		}

		return false, fmt.Errorf("failed to check release history for %q: %w", releaseName, err)
	}

	latestVersion := -1
	latestStatus := ""

	for _, release := range releases {
		accessor, accessorErr := helmv4release.NewAccessor(release)
		if accessorErr != nil {
			return false, fmt.Errorf(
				"failed to access release history for %q: %w",
				releaseName,
				accessorErr,
			)
		}

		if accessor.Version() > latestVersion {
			latestVersion = accessor.Version()
			latestStatus = accessor.Status()
		}
	}

	return latestVersion >= 0 && strings.EqualFold(latestStatus, "deployed"), nil
}

// latestReleaseRevision returns the latest revision of the release, so Helm can
// read that one instead of downloading every retained revision to find it. It
// returns 0, which makes Helm look for itself, when Kubernetes holds no storage
// object for the release or Helm uses another storage driver.
func (c *Client) latestReleaseRevision(
	ctx context.Context,
	releaseName, namespace string,
) (int, error) {
	if !usesKubernetesReleaseStorage() {
		return 0, nil
	}

	latest, err := c.GetReleaseStorageMetadata(ctx, releaseName, namespace)
	if errors.Is(err, ErrNoReleaseStorage) {
		return 0, nil
	}

	if err != nil {
		return 0, err
	}

	revision, err := strconv.Atoi(latest.Labels["version"])
	if err != nil {
		return 0, fmt.Errorf("read latest revision: %w", err)
	}

	return revision, nil
}

type releaseStorageItem struct {
	Labels map[string]string
	UID    string
}

// releaseStorageResource names the Kubernetes resource that holds Helm releases
// for a normalized storage driver.
func releaseStorageResource(driver string) schema.GroupVersionResource {
	if isConfigMapReleaseStorage(driver) {
		return schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	}

	return schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
}

// fetchReleaseStorageMetadata queries either ConfigMaps or Secrets based on
// the configured Helm storage driver. It reads only their metadata, never the
// release payloads.
func fetchReleaseStorageMetadata(
	ctx context.Context,
	client metadata.Interface,
	driver, namespace, selector string,
) (*ReleaseStorageMetadata, error) {
	driver = normalizeReleaseStorageDriver(driver)

	err := ValidateKubernetesReleaseStorageDriver(driver)
	if err != nil {
		return nil, err
	}

	resource := releaseStorageResource(driver)

	objects, err := client.Resource(resource).Namespace(namespace).
		List(ctx, metav1.ListOptions{LabelSelector: selector})
	if err != nil {
		return nil, fmt.Errorf(
			"list helm release %s in namespace %q: %w", resource.Resource, namespace, err,
		)
	}

	items := make([]releaseStorageItem, 0, len(objects.Items))
	for i := range objects.Items {
		items = append(items, releaseStorageItem{
			Labels: objects.Items[i].Labels,
			UID:    string(objects.Items[i].UID),
		})
	}

	return latestReleaseStorageMetadata(items)
}

func latestReleaseStorageMetadata(
	items []releaseStorageItem,
) (*ReleaseStorageMetadata, error) {
	if len(items) == 0 {
		return nil, ErrNoReleaseStorage
	}

	bestIdx := 0
	bestVersion := -1

	for i, item := range items {
		v, _ := strconv.Atoi(item.Labels["version"])
		if v > bestVersion {
			bestIdx = i
			bestVersion = v
		}
	}

	return &ReleaseStorageMetadata{
		Labels:            items[bestIdx].Labels,
		Identity:          items[bestIdx].UID,
		HistoryIdentities: releaseStorageIdentities(items),
	}, nil
}

func releaseStorageIdentities(items []releaseStorageItem) []string {
	identities := make([]string, 0, len(items))
	for _, item := range items {
		if identity := strings.TrimSpace(item.UID); identity != "" {
			identities = append(identities, identity)
		}
	}

	return identities
}

func (c *Client) installRelease(
	ctx context.Context,
	spec *ChartSpec,
	upgrade bool,
) (*ReleaseInfo, error) {
	if spec == nil {
		return nil, errChartSpecRequired
	}

	cleanup, err := c.switchNamespace(spec.Namespace)
	if err != nil {
		return nil, err
	}

	defer cleanup()

	var postRenderer *apiVersionPostRenderer
	if len(spec.APIVersionMigrations) > 0 {
		postRenderer, err = c.newAPIVersionPostRenderer(spec.APIVersionMigrations)
		if err != nil {
			return nil, err
		}
	}

	// Check if release exists when doing upgrade
	var rel *v1.Release

	if upgrade {
		recorded, lookupErr := c.releaseRecorded(spec.ReleaseName)
		if lookupErr != nil {
			return nil, lookupErr
		}

		if recorded {
			rel, err = c.upgradeRelease(ctx, spec, postRenderer)
		} else {
			rel, err = c.performInstall(ctx, spec, postRenderer)
		}
	} else {
		rel, err = c.performInstall(ctx, spec, postRenderer)
	}

	if err != nil {
		return nil, err
	}

	return releaseToInfo(rel), nil
}

func (c *Client) performInstall(
	ctx context.Context,
	spec *ChartSpec,
	postRenderer *apiVersionPostRenderer,
) (*v1.Release, error) {
	client := helmv4action.NewInstall(c.actionConfig)
	client.ReleaseName = spec.ReleaseName
	client.Namespace = spec.Namespace
	client.CreateNamespace = spec.CreateNamespace
	client.PostRenderer = optionalAPIVersionPostRenderer(postRenderer)

	applyCommonActionConfig(installActionAdapter{client}, spec)

	// Note: Atomic is not supported in Helm v4 Install action

	chart, vals, err := c.loadChartAndValues(ctx, spec, client)
	if err != nil {
		return nil, err
	}

	runFn := func() (any, error) {
		return client.RunWithContext(ctx, chart, vals)
	}

	return executeAndExtractRelease(runFn)
}

func (c *Client) upgradeRelease(
	ctx context.Context,
	spec *ChartSpec,
	postRenderer *apiVersionPostRenderer,
) (*v1.Release, error) {
	lastApplyMethod, err := c.lastReleaseApplyMethod(spec.ReleaseName)
	if err != nil {
		return nil, fmt.Errorf("read apply method of release %q: %w", spec.ReleaseName, err)
	}

	client := newUpgradeAction(c.actionConfig, spec, lastApplyMethod)
	client.PostRenderer = optionalAPIVersionPostRenderer(postRenderer)

	chart, vals, err := c.loadChartAndValues(ctx, spec, client)
	if err != nil {
		return nil, err
	}

	runFn := func() (any, error) {
		return client.RunWithContext(ctx, spec.ReleaseName, chart, vals)
	}

	return executeAndExtractRelease(runFn)
}

// lastReleaseApplyMethod returns how the latest revision of a release was applied ("ssa" or
// "csa"), or "" for a release with no recorded method. A missing release also returns "", as
// the upgrade itself reports it. Any other read failure is an error: guessing "" would leave
// ForceConflicts off for a release Helm may still upgrade with server-side apply.
func (c *Client) lastReleaseApplyMethod(releaseName string) (string, error) {
	if c.actionConfig == nil || c.actionConfig.Releases == nil {
		return "", nil
	}

	last, err := c.actionConfig.Releases.Last(releaseName)
	if errors.Is(err, helmv4driver.ErrReleaseNotFound) {
		return "", nil
	}

	if err != nil {
		return "", fmt.Errorf("read latest revision: %w", err)
	}

	rel, ok := last.(*v1.Release)
	if !ok || rel == nil {
		return "", nil
	}

	return rel.ApplyMethod, nil
}

// newUpgradeAction configures the Helm upgrade KSail runs to bring a release back to its
// declared state. The upgrade keeps Helm's default apply method: a release last applied with
// server-side apply is upgraded with server-side apply, and one last applied client-side stays
// client-side. Under server-side apply a field another manager has applied (for example the
// Helm CLI) would otherwise reject KSail's apply, so for those releases the upgrade takes the
// fields back, as the Helm CLI does with --force-conflicts. Client-side apply has no field
// conflicts, and Helm refuses ForceConflicts without server-side apply, so it stays off there.
// KSail installers skip releases a GitOps controller owns (helmutil.SkipIfGitOpsManaged) before
// they upgrade: a record that names its owner, a matching Flux HelmRelease, or an Argo CD
// Application that tracks the release's objects.
func newUpgradeAction(
	cfg *helmv4action.Configuration,
	spec *ChartSpec,
	lastApplyMethod string,
) *helmv4action.Upgrade {
	client := helmv4action.NewUpgrade(cfg)
	client.Namespace = spec.Namespace
	client.ForceConflicts = lastApplyMethod == string(v1.ApplyMethodServerSideApply)

	applyCommonActionConfig(upgradeActionAdapter{client}, spec)

	// Note: Atomic is not supported in Helm v4 Upgrade action
	client.SkipCRDs = !spec.UpgradeCRDs // Inverted logic in v4

	return client
}

func (c *Client) templateInstall(spec *ChartSpec) (*helmv4action.Install, error) {
	// Client-only rendering replaces storage and discovery in its configuration.
	// Keep those temporary changes away from subsequent real operations.
	templateConfig := helmv4action.NewConfiguration(
		helmv4action.ConfigurationSetLogger(c.actionConfig.Logger().Handler()),
	)
	templateConfig.RESTClientGetter = c.actionConfig.RESTClientGetter
	templateConfig.Releases = c.actionConfig.Releases
	templateConfig.KubeClient = c.actionConfig.KubeClient
	templateConfig.RegistryClient = c.actionConfig.RegistryClient
	templateConfig.CustomTemplateFuncs = c.actionConfig.CustomTemplateFuncs
	templateConfig.HookOutputFunc = c.actionConfig.HookOutputFunc
	client := helmv4action.NewInstall(templateConfig)

	client.ReleaseName = spec.ReleaseName
	if client.ReleaseName == "" {
		client.ReleaseName = "template-release"
	}

	client.Namespace = spec.Namespace
	if client.Namespace == "" {
		client.Namespace = "default"
	}

	client.DryRunStrategy = helmv4action.DryRunClient

	client.PostRenderer = spec.TemplatePostRenderer
	client.PostRenderStrategy = spec.TemplatePostRenderStrategy
	client.Replace = true // Skip name uniqueness check

	if len(spec.APIVersionMigrations) > 0 {
		// Prerequisite charts select admission resources using live capabilities.
		// Server dry-run renders them without publishing a release or resources.
		client.DryRunStrategy = helmv4action.DryRunServer
		// Rendering does not adopt or write objects. Install's Helm ownership
		// check cannot apply to resources the caller manages outside a release;
		// the caller must validate ownership before its actual resource writes.
		client.TakeOwnership = true

		renderer, rendererErr := c.newAPIVersionPostRenderer(spec.APIVersionMigrations)
		if rendererErr != nil {
			return nil, fmt.Errorf("resolve template API migrations: %w", rendererErr)
		}

		client.PostRenderer = templateMigrationRenderer{spec.TemplatePostRenderer, renderer}
	}

	// Set version if provided
	if spec.Version != "" {
		client.Version = spec.Version
	}

	return client, nil
}

type templateMigrationRenderer struct {
	primary   helmv4postrenderer.PostRenderer
	migration *apiVersionPostRenderer
}

func (r templateMigrationRenderer) Run(manifests *bytes.Buffer) (*bytes.Buffer, error) {
	if r.primary == nil {
		return r.migration.Run(manifests)
	}

	rendered, err := r.primary.Run(manifests)
	if err != nil {
		return nil, fmt.Errorf("apply template post-renderer: %w", err)
	}

	return r.migration.Run(rendered)
}
