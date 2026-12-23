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

// newHistoryClient returns a client for an API server that holds the given
// revisions of kube-system/cilium. It lists metadata only and serves the payload
// of the revision named latest, so listing full releases or reading an older
// revision fails the test.
func newHistoryClient(
	t *testing.T, driver, latest string, revisions ...metav1.PartialObjectMetadata,
) *helm.Client {
	t.Helper()
	t.Setenv("HELM_DRIVER", driver)

	resource := "secrets"
	if driver == "configmap" {
		resource = "configmaps"
	}

	storage := "/api/v1/namespaces/kube-system/" + resource

	kubeconfigPath := newTestHelmKubeconfigWithHandler(t, func(
		resp http.ResponseWriter, req *http.Request,
	) {
		resp.Header().Set("Content-Type", "application/json")

		switch req.URL.Path {
		case "/version":
			assert.NoError(t, json.NewEncoder(resp).Encode(map[string]string{"major": "1"}))
		case storage:
			assert.Equal(t, "name=cilium,owner=helm", req.URL.Query().Get("labelSelector"))
			assert.Contains(t, req.Header.Get("Accept"), "as=PartialObjectMetadataList")
			assert.NoError(t, json.NewEncoder(resp).Encode(metav1.PartialObjectMetadataList{
				APIVersion: "meta.k8s.io/v1", Kind: "PartialObjectMetadataList",
				Items: revisions,
			}))
		case storage + "/sh.helm.release.v1.cilium.v" + latest:
			release := base64.StdEncoding.EncodeToString([]byte(
				`{"name":"cilium","namespace":"kube-system","config":{"revision":"` + latest + `"}}`,
			))
			if resource == "secrets" {
				release = base64.StdEncoding.EncodeToString([]byte(release))
			}

			assert.NoError(t, json.NewEncoder(resp).Encode(map[string]any{
				"apiVersion": "v1",
				"data":       map[string]string{"release": release},
			}))
		default:
			if strings.HasPrefix(req.URL.Path, storage) {
				assert.Fail(t, "read a superseded revision", req.URL.Path)
			}

			http.NotFound(resp, req)
		}
	})

	client, err := helm.NewClient(kubeconfigPath, "fake")
	require.NoError(t, err)

	return client
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestReleaseLookups_ReadOnlyTheLatestRevision(t *testing.T) {
	for _, driver := range []string{"", "configmap"} {
		t.Run("driver "+driver, func(t *testing.T) {
			// Revision 10 must beat 9, which a text comparison would get wrong.
			client := newHistoryClient(t, driver, "10",
				storedRelease("kube-system", "cilium", "10", "deployed"),
				storedRelease("kube-system", "cilium", "9", "superseded"),
			)

			exists, err := client.ReleaseExists(t.Context(), "cilium", "kube-system")
			require.NoError(t, err)
			assert.True(t, exists)

			values, err := client.GetReleaseValues(t.Context(), "cilium", "kube-system")
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"revision": "10"}, values)
		})
	}
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestReleaseExists_IgnoresAnOlderDeployedRevision(t *testing.T) {
	for _, status := range []string{"failed", "pending-upgrade", "uninstalled"} {
		t.Run(status, func(t *testing.T) {
			client := newHistoryClient(t, "", "2",
				storedRelease("kube-system", "cilium", "1", "deployed"),
				storedRelease("kube-system", "cilium", "2", status),
			)

			exists, err := client.ReleaseExists(t.Context(), "cilium", "kube-system")
			require.NoError(t, err)
			assert.False(t, exists)
		})
	}
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestReleaseLookups_ReportAMissingRelease(t *testing.T) {
	client := newHistoryClient(t, "", "")

	exists, err := client.ReleaseExists(t.Context(), "cilium", "kube-system")
	require.NoError(t, err)
	assert.False(t, exists)
}

//nolint:paralleltest // helper sets HELM_DRIVER.
func TestReleaseLookups_ReportAnUnreadableRevision(t *testing.T) {
	client := newHistoryClient(t, "", "next",
		storedRelease("kube-system", "cilium", "next", "deployed"))

	_, err := client.GetReleaseValues(t.Context(), "cilium", "kube-system")
	require.ErrorContains(t, err, "read latest revision")
}
