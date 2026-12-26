package backup_test

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/devantler-tech/ksail/v7/pkg/svc/backup"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

const coreResources = `{"kind":"APIResourceList","apiVersion":"v1","groupVersion":"v1","resources":[
{"name":"configmaps","singularName":"configmap","namespaced":true,"kind":"ConfigMap","verbs":["get","list"]},
{"name":"secrets","singularName":"secret","namespaced":true,"kind":"Secret","verbs":["get","list"]}]}`

// backUpCoreCluster backs up a cluster that serves only the given responses.
func backUpCoreCluster(t *testing.T, responses map[string]string) (string, error) {
	t.Helper()
	t.Setenv("KUBECACHEDIR", t.TempDir())

	server := httptest.NewServer(http.HandlerFunc(
		func(writer http.ResponseWriter, request *http.Request) {
			writer.Header().Set("Content-Type", "application/json")

			response, known := responses[request.URL.Path]
			if !known {
				writer.WriteHeader(http.StatusForbidden)

				response = `{"kind":"Status","apiVersion":"v1","status":"Failure","reason":"Forbidden",` +
					`"message":"not allowed","code":403}`
			}

			_, _ = io.WriteString(writer, response)
		},
	))
	t.Cleanup(server.Close)

	config := clientcmdapi.NewConfig()
	config.Clusters["dev"] = &clientcmdapi.Cluster{Server: server.URL}
	config.Contexts["dev"] = &clientcmdapi.Context{Cluster: "dev"}
	config.CurrentContext = "dev"

	kubeconfig := filepath.Join(t.TempDir(), "kubeconfig")
	require.NoError(t, clientcmd.WriteToFile(*config, kubeconfig))

	archive := filepath.Join(t.TempDir(), "backup.tar.gz")
	require.NoError(t, os.WriteFile(archive, []byte("the last good backup"), 0o600))

	err := backup.NewBackupper(backup.BackupOptions{
		KubeconfigPath: kubeconfig, OutputPath: archive,
	}).Backup(t.Context(), io.Discard)

	return archive, err //nolint:wrapcheck // The tests look at this error itself
}

// TestBackup_FailsWhenAResourceTypeCannotBeRead reproduces #9352: the backup lacked the Secrets, but
// reported success and replaced the last good archive.
//
//nolint:paralleltest // Uses t.Setenv
func TestBackup_FailsWhenAResourceTypeCannotBeRead(t *testing.T) {
	archive, err := backUpCoreCluster(t, map[string]string{
		"/api":               `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis":              `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`,
		"/api/v1":            coreResources,
		"/api/v1/configmaps": `{"kind":"ConfigMapList","apiVersion":"v1","metadata":{},"items":[]}`,
	})
	require.ErrorIs(t, err, backup.ErrUnreadResources)
	require.ErrorContains(t, err, "could not read: secrets\n")
	require.ErrorContains(t, err, "not allowed")

	content, readErr := os.ReadFile(archive) //nolint:gosec // A file of this test
	require.NoError(t, readErr)
	assert.Equal(t, "the last good backup", string(content))
}

// The text "No resources found" in one ConfigMap must not drop all of them.
//
//nolint:paralleltest // Uses t.Setenv
func TestBackup_KeepsResourcesWithTheTextOfAnEmptyAnswer(t *testing.T) {
	archive, err := backUpCoreCluster(t, map[string]string{
		"/api":            `{"kind":"APIVersions","versions":["v1"]}`,
		"/apis":           `{"kind":"APIGroupList","apiVersion":"v1","groups":[]}`,
		"/api/v1":         coreResources,
		"/api/v1/secrets": `{"kind":"SecretList","apiVersion":"v1","metadata":{},"items":[]}`,
		"/api/v1/configmaps": `{"kind":"ConfigMapList","apiVersion":"v1","metadata":{},"items":[` +
			`{"metadata":{"name":"texts","namespace":"web"},"data":{"empty":"No resources found"}}]}`,
	})
	require.NoError(t, err)

	extracted, metadata, err := backup.ExtractBackupArchive(archive)
	require.NoError(t, err)

	t.Cleanup(func() { _ = os.RemoveAll(extracted) })

	assert.Equal(t, 1, metadata.ResourceCount)
	assert.Equal(t, []string{"configmaps"}, metadata.ResourceTypes)
}
