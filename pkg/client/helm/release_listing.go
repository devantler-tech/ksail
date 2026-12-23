package helm

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"

	helmv4action "helm.sh/helm/v4/pkg/action"
	helmv4release "helm.sh/helm/v4/pkg/release"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/metadata"
)

// listStoredReleases lists the latest revision of every Helm release from the
// labels of Helm's storage objects. Helm stores the name, revision and status
// there, so the release payloads (each up to 1 MB, for every retained revision)
// are never downloaded or decoded.
func (c *Client) listStoredReleases(ctx context.Context, driver string) ([]ReleaseInfo, error) {
	restConfig, err := c.settings.RESTClientGetter().ToRESTConfig()
	if err != nil {
		return nil, fmt.Errorf("get REST config for listing helm releases: %w", err)
	}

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

	return latestStoredReleases(objects.Items)
}

// latestStoredReleases keeps the highest revision per release, as `helm list`
// does. An unreadable revision is an error rather than a skipped object, because
// skipping it could report an older revision's status as the current one.
func latestStoredReleases(objects []metav1.PartialObjectMetadata) ([]ReleaseInfo, error) {
	type releaseID struct{ namespace, name string }

	latest := make(map[releaseID]ReleaseInfo, len(objects))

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

		latest[release] = ReleaseInfo{
			Name:      release.name,
			Namespace: release.namespace,
			Revision:  revision,
			Status:    object.Labels["status"],
		}
	}

	result := make([]ReleaseInfo, 0, len(latest))
	for _, release := range latest {
		result = append(result, release)
	}

	slices.SortFunc(result, func(a, b ReleaseInfo) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Namespace, b.Namespace))
	})

	return result, nil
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
