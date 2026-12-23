package helm_test

import (
	"encoding/json"
	"net/http"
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

// listReleasesFrom runs the real ListReleases against an API server that only
// answers metadata requests for path, so a request for full objects fails.
func listReleasesFrom(
	t *testing.T, driver, path string, objects ...metav1.PartialObjectMetadata,
) ([]helm.ReleaseInfo, error) {
	t.Helper()
	t.Setenv("HELM_DRIVER", driver)

	kubeconfigPath := newTestHelmKubeconfigWithHandler(t, func(
		resp http.ResponseWriter, req *http.Request,
	) {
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
			// Revision 10 must beat 9, which a text comparison would get wrong.
			releases, err := listReleasesFrom(t, testCase.driver, "/api/v1/"+testCase.resource,
				storedRelease("kube-system", "cilium", "10", "failed"),
				storedRelease("kube-system", "cilium", "9", "deployed"),
				storedRelease("two", "shared", "3", "deployed"),
				storedRelease("one", "shared", "1", "deployed"),
			)

			require.NoError(t, err)
			assert.Equal(t, want, releases)
		})
	}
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
