package helm

import (
	"bytes"
	"context"
	"time"

	helmv4action "helm.sh/helm/v4/pkg/action"
	chartv2 "helm.sh/helm/v4/pkg/chart/v2"
	helmv4cli "helm.sh/helm/v4/pkg/cli"
	helmv4kube "helm.sh/helm/v4/pkg/kube"
	helmpostrenderer "helm.sh/helm/v4/pkg/postrenderer"
	releasecommon "helm.sh/helm/v4/pkg/release/common"
	v1 "helm.sh/helm/v4/pkg/release/v1"
	helmv4driver "helm.sh/helm/v4/pkg/storage/driver"
	"k8s.io/client-go/discovery"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
)

// Expose unexported functions for testing.
//
//nolint:gochecknoglobals // export_test.go pattern exposes internal helpers as globals.
var (
	ParseChartRef            = parseChartRef
	BuildChartPathOptions    = buildChartPathOptions
	ApplyChartPathOptions    = applyChartPathOptions
	MergeSetValues           = mergeSetValues
	MergeSetJSONValues       = mergeSetJSONValues
	MergeValuesYaml          = mergeValuesYaml
	MergeMapsInto            = mergeMapsInto
	ReleaseToInfo            = releaseToInfo
	ExecuteAndExtractRelease = executeAndExtractRelease
	ApplyCommonActionConfig  = applyCommonActionConfig
	LocateChartWithRetry     = locateChartWithRetry
	NewConfiguredUpgrade     = newUpgradeAction
)

// Expose unexported error sentinels and repository helpers for test assertions.
var (
	ErrUnexpectedReleaseType       = errUnexpectedReleaseType
	ErrReleaseNameRequired         = errReleaseNameRequired
	ErrChartSpecRequired           = errChartSpecRequired
	ErrRepositoryEntryRequired     = errRepositoryEntryRequired
	ErrRepositoryNameRequired      = errRepositoryNameRequired
	ErrRepositoryCacheUnset        = errRepositoryCacheUnset
	ErrRepositoryConfigUnset       = errRepositoryConfigUnset
	ErrListReleasesUnsupported     = errListReleasesUnsupported
	ErrGetReleaseValuesUnsupported = errGetReleaseValuesUnsupported
	//nolint:gochecknoglobals // export_test.go exposes package internals as globals for tests.
	ConvertRepositoryEntry = convertRepositoryEntry
	//nolint:gochecknoglobals // export_test.go exposes package internals as globals for tests.
	LoadOrInitRepositoryFile = loadOrInitRepositoryFile
	//nolint:gochecknoglobals // export_test.go exposes package internals as globals for tests.
	ValidateRepositoryRequest = validateRepositoryRequest
)

// TestableActionConfig captures calls to actionConfig for verification in tests.
type TestableActionConfig struct {
	WaitStrategy helmv4kube.WaitStrategy
	WaitForJobs  bool
	Timeout      time.Duration
	Version      string
	Labels       map[string]string
}

func (t *TestableActionConfig) setWaitStrategy(s helmv4kube.WaitStrategy) { t.WaitStrategy = s }
func (t *TestableActionConfig) setWaitForJobs(w bool)                     { t.WaitForJobs = w }
func (t *TestableActionConfig) setTimeout(d time.Duration)                { t.Timeout = d }
func (t *TestableActionConfig) setVersion(v string)                       { t.Version = v }
func (t *TestableActionConfig) setLabels(labels map[string]string)        { t.Labels = labels }

// NewInstallActionAdapter creates an installActionAdapter wrapping an Install action.
func NewInstallActionAdapter() (actionConfig, *helmv4action.Install) {
	install := &helmv4action.Install{}

	return installActionAdapter{install}, install
}

// NewUpgradeActionAdapter creates an upgradeActionAdapter wrapping an Upgrade action.
func NewUpgradeActionAdapter() (actionConfig, *helmv4action.Upgrade) {
	upgrade := &helmv4action.Upgrade{}

	return upgradeActionAdapter{upgrade}, upgrade
}

// NewInstallAction creates an Install action for testing applyChartPathOptions.
func NewInstallAction() *helmv4action.Install {
	return &helmv4action.Install{}
}

// NewUpgradeAction creates an Upgrade action for testing applyChartPathOptions.
func NewUpgradeAction() *helmv4action.Upgrade {
	return &helmv4action.Upgrade{}
}

// NewTestRelease creates a v1.Release for testing releaseToInfo.
func NewTestRelease(
	name, namespace, chartName, appVersion, notes string,
	status releasecommon.Status,
	version int,
	lastDeployed time.Time,
) *v1.Release {
	return &v1.Release{
		Name:      name,
		Namespace: namespace,
		Version:   version,
		Info: &v1.Info{
			Status:       status,
			LastDeployed: lastDeployed,
			Notes:        notes,
		},
		Chart: &chartv2.Chart{
			Metadata: &chartv2.Metadata{
				Name:       chartName,
				AppVersion: appVersion,
			},
		},
	}
}

// NewClientFromParts creates a Client directly from an already-initialized
// actionConfig and settings. Intended for unit tests that pre-seed Helm state
// (e.g., into a memory storage driver) before exercising Client methods.
func NewClientFromParts(cfg *helmv4action.Configuration, settings *helmv4cli.EnvSettings) *Client {
	return &Client{
		actionConfig: cfg,
		settings:     settings,
		debugLog:     func(string, ...any) {},
	}
}

// FetchReleaseStorageMetadata exposes the storage-selection helper for tests.
func FetchReleaseStorageMetadata(
	ctx context.Context,
	client metadata.Interface,
	driver, namespace, selector string,
) (*ReleaseStorageMetadata, error) {
	return fetchReleaseStorageMetadata(ctx, client, driver, namespace, selector)
}

// ResolveAPIVersionMigrationsForTest exposes migration resolution for tests.
func ResolveAPIVersionMigrationsForTest(
	discoveryClient discovery.DiscoveryInterface,
	migrations []APIVersionMigration,
) (int, error) {
	resolved, err := resolveAPIVersionMigrations(discoveryClient, migrations)

	return len(resolved), err
}

// ResolveFreshAPIVersionMigrationsForTest exposes fresh migration resolution for tests.
func ResolveFreshAPIVersionMigrationsForTest(
	discoveryClient discovery.CachedDiscoveryInterface,
	migrations []APIVersionMigration,
) (int, error) {
	resolved, err := resolveFreshAPIVersionMigrations(discoveryClient, migrations)

	return len(resolved), err
}

// RenderAPIVersionMigrationsForTest resolves and applies migrations for tests.
func RenderAPIVersionMigrationsForTest(
	discoveryClient discovery.DiscoveryInterface,
	migrations []APIVersionMigration,
	manifest string,
) (string, error) {
	resolved, err := resolveAPIVersionMigrations(discoveryClient, migrations)
	if err != nil {
		return "", err
	}

	renderer := &apiVersionPostRenderer{migrations: resolved}

	output, err := renderer.Run(bytes.NewBufferString(manifest))
	if err != nil {
		return "", err
	}

	return output.String(), nil
}

// OptionalAPIVersionPostRendererForTest exposes the nil-interface boundary.
func OptionalAPIVersionPostRendererForTest(enabled bool) helmpostrenderer.PostRenderer {
	var renderer *apiVersionPostRenderer
	if enabled {
		renderer = &apiVersionPostRenderer{}
	}

	return optionalAPIVersionPostRenderer(renderer)
}

// LastReleaseApplyMethod exposes the apply-method lookup the upgrade path uses.
func (c *Client) LastReleaseApplyMethod(releaseName string) (string, error) {
	return c.lastReleaseApplyMethod(releaseName)
}

// NewRetryingReleaseReads wraps a storage driver the way a cluster client does.
func NewRetryingReleaseReads(driver helmv4driver.Driver) helmv4driver.Driver {
	return retryingReleaseReads{Driver: driver}
}

// StoppedWorkloadsOf compares the workloads of a manifest with the cluster, for testing.
func StoppedWorkloadsOf(
	ctx context.Context, clientset kubernetes.Interface, manifest, namespace string,
) ([]string, error) {
	declared, err := manifestObjects(manifest)
	if err != nil {
		return nil, err
	}

	return stoppedWorkloads(ctx, clientset, declared, namespace)
}
