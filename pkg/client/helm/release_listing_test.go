package helm_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/client/helm"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func storedRelease(namespace, name, version, status string) metav1.PartialObjectMetadata {
	return metav1.PartialObjectMetadata{
		APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadata",
		Name:      "sh.helm.release.v1." + name + ".v" + version,
		Namespace: namespace,
		Labels: map[string]string{
			"owner": "helm", "name": name, "version": version, "status": status,
		},
	}
}

// targetNamespaceAnnotation tells the test server which namespace the release
// payload names, when that differs from the namespace that stores it.
const targetNamespaceAnnotation = "test/target-namespace"

// releasePayload returns the storage object's data the way Helm stores it:
// base64-encoded JSON, encoded once more by Kubernetes for a Secret.
func releasePayload(object metav1.PartialObjectMetadata, resource string) map[string]any {
	namespace := object.Annotations[targetNamespaceAnnotation]
	if namespace == "" {
		namespace = object.Namespace
	}

	release := base64.StdEncoding.EncodeToString(
		[]byte(`{"name":"` + object.Labels["name"] + `","namespace":"` + namespace + `"}`),
	)
	if resource == "secrets" {
		release = base64.StdEncoding.EncodeToString([]byte(release))
	}

	return map[string]any{
		"apiVersion": "v1",
		"metadata":   object.ObjectMeta,
		"data":       map[string]string{"release": release},
	}
}

// listReleasesFrom runs the real ListReleases against an API server that lists
// only metadata at path and serves the payload of the latest revisions only, so
// listing full objects or reading an older revision fails.
func listReleasesFrom(
	t *testing.T, driver, path string, objects ...metav1.PartialObjectMetadata,
) ([]helm.ReleaseInfo, error) {
	t.Helper()
	t.Setenv("HELM_DRIVER", driver)

	kubeconfigPath := newTestHelmKubeconfigWithHandler(t, func(
		resp http.ResponseWriter, req *http.Request,
	) {
		resource := path[strings.LastIndex(path, "/")+1:]

		for _, object := range objects {
			if object.Annotations["test/superseded"] == "" && req.URL.Path ==
				"/api/v1/namespaces/"+object.Namespace+"/"+resource+"/"+object.Name {
				resp.Header().Set("Content-Type", "application/json")
				assert.NoError(t, json.NewEncoder(resp).Encode(releasePayload(object, resource)))

				return
			}
		}

		if req.URL.Path != path || req.URL.Query().Get("labelSelector") != "owner=helm" {
			http.NotFound(resp, req)

			return
		}

		assert.Contains(t, req.Header.Get("Accept"), "as=PartialObjectMetadataList")

		resp.Header().Set("Content-Type", "application/json")
		assert.NoError(t, json.NewEncoder(resp).Encode(metav1.PartialObjectMetadataList{
			APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList",
			Items: objects,
		}))
	})

	client, err := helm.NewClient(kubeconfigPath, "fake")
	require.NoError(t, err)

	releases, err := client.ListReleases(t.Context())
	if err != nil {
		return nil, err //nolint:wrapcheck // the test asserts the client's own error
	}

	return releases, nil
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_ReadsLatestRevisionFromMetadata(t *testing.T) {
	want := []helm.ReleaseInfo{
		{Name: "cilium", Namespace: "kube-system", Revision: 10, Status: "failed"},
		{Name: "shared", Namespace: "one", Revision: 1, Status: "deployed"},
		{Name: "shared", Namespace: "two", Revision: 3, Status: "deployed"},
	}

	for _, testCase := range []struct{ driver, resource string }{
		{driver: "", resource: "secrets"},
		{driver: "secrets", resource: "secrets"},
		{driver: "configmap", resource: "configmaps"},
	} {
		t.Run("driver "+testCase.driver, func(t *testing.T) {
			// Revision 10 must beat 9, which a text comparison would get wrong,
			// and the payload of 9 must never be read.
			superseded := storedRelease("kube-system", "cilium", "9", "deployed")
			superseded.Annotations = map[string]string{"test/superseded": "true"}

			releases, err := listReleasesFrom(t, testCase.driver, "/api/v1/"+testCase.resource,
				storedRelease("kube-system", "cilium", "10", "failed"),
				superseded,
				storedRelease("two", "shared", "3", "deployed"),
				storedRelease("one", "shared", "1", "deployed"),
			)

			require.NoError(t, err)
			assert.Equal(t, want, releases)
		})
	}
}

// Flux stores a release in the HelmRelease's namespace and can install it into
// another. Callers look a release up by the namespace it is installed in.
//
//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_ReportsTheTargetNamespace(t *testing.T) {
	stored := storedRelease("flux-system", "cert-manager", "2", "deployed")
	stored.Annotations = map[string]string{targetNamespaceAnnotation: "cert-manager"}

	releases, err := listReleasesFrom(t, "", "/api/v1/secrets", stored)

	require.NoError(t, err)
	assert.Equal(t, []helm.ReleaseInfo{
		{Name: "cert-manager", Namespace: "cert-manager", Revision: 2, Status: "deployed"},
	}, releases)
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_ReportsUnreadablePayload(t *testing.T) {
	unreadable := storedRelease("kube-system", "cilium", "1", "deployed")
	unreadable.Annotations = map[string]string{"test/superseded": "true"}

	_, err := listReleasesFrom(t, "", "/api/v1/secrets",
		storedRelease("one", "shared", "1", "deployed"), unreadable)

	require.ErrorContains(t, err, "read helm release storage kube-system/")
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_RejectsUnreadableRevision(t *testing.T) {
	_, err := listReleasesFrom(t, "", "/api/v1/secrets",
		storedRelease("kube-system", "cilium", "1", "deployed"),
		storedRelease("kube-system", "cilium", "next", "failed"),
	)

	require.ErrorContains(t, err, "read revision of helm release storage kube-system/")
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_ReportsListFailure(t *testing.T) {
	_, err := listReleasesFrom(t, "", "/not-served")

	require.ErrorContains(t, err, "failed to list helm releases")
}

// TestListReleases_KeepsOneOrderForEqualRevisions covers a release stored in two
// namespaces at the same revision, for example after Flux takes it over. Callers
// keep the last entry, so the order must not change between two runs.
//
//nolint:paralleltest // helper sets HELM_DRIVER.
func TestListReleases_KeepsOneOrderForEqualRevisions(t *testing.T) {
	first := storedRelease("cert-manager", "cert-manager", "1", "deployed")
	second := storedRelease("flux-system", "cert-manager", "1", "failed")
	second.Annotations = map[string]string{targetNamespaceAnnotation: "cert-manager"}

	for range 20 {
		releases, err := listReleasesFrom(t, "", "/api/v1/secrets", first, second)

		require.NoError(t, err)
		assert.Equal(t, []helm.ReleaseInfo{
			{Name: "cert-manager", Namespace: "cert-manager", Revision: 1, Status: "deployed"},
			{Name: "cert-manager", Namespace: "cert-manager", Revision: 1, Status: "failed"},
		}, releases)
	}
}
