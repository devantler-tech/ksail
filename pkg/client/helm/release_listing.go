package helm

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"golang.org/x/sync/errgroup"
	helmv4action "helm.sh/helm/v4/pkg/action"
	helmv4release "helm.sh/helm/v4/pkg/release"
	helmv4driver "helm.sh/helm/v4/pkg/storage/driver"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/metadata"
	"k8s.io/client-go/rest"
)

// maxConcurrentReleaseReads bounds the parallel reads of release payloads.
const maxConcurrentReleaseReads = 8

// storedRelease is a release together with the storage object that holds it.
type storedRelease struct {
	ReleaseInfo

	storageNamespace string
	storageKey       string
}

// listStoredReleases lists the latest revision of every Helm release. The
// labels of Helm's storage objects name the latest revision, so the payloads
// (each up to 1 MB) of older retained revisions are never downloaded or decoded.
func (c *Client) listStoredReleases(ctx context.Context, driver string) ([]ReleaseInfo, error) {
	restConfig, err := c.settings.RESTClientGetter().ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("get REST config for listing helm releases: %w", err)
	}

	// The reads below are bounded by their own concurrency limit. client-go's
	// default of 5 requests a second would make them slower than a full list.
	restConfig = rest.CopyConfig(restConfig)
	restConfig.QPS = -1

	client, err := metadata.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create metadata client for listing helm releases: %w", err)
	}

	resource := schema.GroupVersionResource{Version: "v1", Resource: "secrets"}
	if isConfigMapReleaseStorage(driver) {
		resource.Resource = "configmaps"
	}

	objects, err := client.Resource(resource).
		List(ctx, metav1.ListOptions{LabelSelector: "owner=helm"})
	if err != nil {
		return nil, fmt.Errorf("failed to list helm releases: %w", err)
	}

	releases, err := latestStoredReleases(objects.Items)
	if err != nil {
		return nil, err
	}

	return readReleaseNamespaces(ctx, restConfig, driver, releases)
}

// readReleaseNamespaces replaces each storage namespace with the namespace the
// release itself targets. Flux can store a release in one namespace and install
// it into another, and only the payload names the second.
func readReleaseNamespaces(
	ctx context.Context,
	restConfig *rest.Config,
	driver string,
	stored []storedRelease,
) ([]ReleaseInfo, error) {
	clientset, err := kubernetes.NewForConfig(restConfig)
	if err != nil {
		return nil, fmt.Errorf("create client for reading helm releases: %w", err)
	}

	result := make([]ReleaseInfo, len(stored))

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(maxConcurrentReleaseReads)

	for index, release := range stored {
		group.Go(func() error {
			// Helm's storage drivers take no context, so stop between reads.
			err := groupCtx.Err()
			if err != nil {
				return fmt.Errorf("read helm releases: %w", err)
			}

			namespace, err := readReleaseNamespace(clientset, driver, release)
			if err != nil {
				return fmt.Errorf(
					"read helm release storage %s/%s: %w",
					release.storageNamespace, release.storageKey, err,
				)
			}

			result[index] = release.ReleaseInfo
			result[index].Namespace = namespace

			return nil
		})
	}

	err = group.Wait()
	if err != nil {
		return nil, fmt.Errorf("failed to list helm releases: %w", err)
	}

	slices.SortStableFunc(result, func(a, b ReleaseInfo) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Namespace, b.Namespace))
	})

	return result, nil
}

func readReleaseNamespace(
	clientset kubernetes.Interface,
	driver string,
	stored storedRelease,
) (string, error) {
	var storage helmv4driver.Queryor

	core := clientset.CoreV1()
	if isConfigMapReleaseStorage(driver) {
		storage = helmv4driver.NewConfigMaps(core.ConfigMaps(stored.storageNamespace))
	} else {
		storage = helmv4driver.NewSecrets(core.Secrets(stored.storageNamespace))
	}

	release, err := storage.Get(stored.storageKey)
	if err != nil {
		return "", fmt.Errorf("get release: %w", err)
	}

	accessor, err := helmv4release.NewAccessor(release)
	if err != nil {
		return "", fmt.Errorf("access release: %w", err)
	}

	return accessor.Namespace(), nil
}

// latestStoredReleases keeps the highest revision per release, as `helm list`
// does. An unreadable revision is an error rather than a skipped object, because
// skipping it could report an older revision's status as the current one.
func latestStoredReleases(objects []metav1.PartialObjectMetadata) ([]storedRelease, error) {
	type releaseID struct{ namespace, name string }

	latest := make(map[releaseID]storedRelease, len(objects))

	for i := range objects {
		object := &objects[i]

		revision, err := strconv.Atoi(object.Labels["version"])
		if err != nil {
			return nil, fmt.Errorf(
				"read revision of helm release storage %s/%s: %w",
				object.Namespace, object.Name, err,
			)
		}

		release := releaseID{namespace: object.Namespace, name: object.Labels["name"]}

		current, exists := latest[release]
		if exists && current.Revision >= revision {
			continue
		}

		latest[release] = storedRelease{
			Name:             release.name,
			Revision:         revision,
			Status:           object.Labels["status"],
			storageNamespace: object.Namespace,
			storageKey:       object.Name,
		}
	}

	// Two storage namespaces can hold the same release at the same revision. Keep
	// the API server's order, so such a pair never swaps between two runs.
	return slices.SortedFunc(maps.Values(latest), func(a, b storedRelease) int {
		return cmp.Or(
			cmp.Compare(a.storageNamespace, b.storageNamespace),
			cmp.Compare(a.storageKey, b.storageKey),
		)
	}), nil
}

// listReleasesWithHelm lists releases through Helm itself, for storage drivers
// that keep no Kubernetes objects.
func (c *Client) listReleasesWithHelm(driver string) ([]ReleaseInfo, error) {
	// Helm v4's List.AllNamespaces field is declared but never referenced in
	// Run(), so setting it has no effect. The only way to query releases across
	// all namespaces is to reinitialise the action configuration with an empty
	// namespace, which causes the underlying Secrets storage driver to call
	// client.CoreV1().Secrets("") — equivalent to v1.NamespaceAll.
	previousNamespace := c.settings.Namespace()
	c.settings.SetNamespace("")

	reinitErr := c.actionConfig.Init(
		c.settings.RESTClientGetter(),
		"",
		driver,
	)
	if reinitErr != nil {
		restoreErr := c.restoreNamespace(previousNamespace)
		if restoreErr != nil {
			c.debugLog("failed to restore helm namespace after list init failure: %v", restoreErr)
		}

		return nil, fmt.Errorf("failed to list helm releases: %w", reinitErr)
	}

	defer func() {
		restoreErr := c.restoreNamespace(previousNamespace)
		if restoreErr != nil {
			c.debugLog("failed to restore helm namespace after listing releases: %v", restoreErr)
		}
	}()

	listClient := helmv4action.NewList(c.actionConfig)
	listClient.All = true

	releases, err := listClient.Run()
	if err != nil {
		return nil, fmt.Errorf("failed to list helm releases: %w", err)
	}

	result := make([]ReleaseInfo, 0, len(releases))

	for _, rel := range releases {
		accessor, accErr := helmv4release.NewAccessor(rel)
		if accErr != nil {
			return nil, fmt.Errorf("failed to access helm release from list result: %w", accErr)
		}

		result = append(result, ReleaseInfo{
			Name:      accessor.Name(),
			Namespace: accessor.Namespace(),
			Revision:  accessor.Version(),
			Status:    accessor.Status(),
		})
	}

	return result, nil
}
